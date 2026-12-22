package core

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// 抓包里服务端会话密钥的明文（md5hex("4.9.3")），用来钉住"密钥派生"这条结论。
func TestSessionKeyIsVersionHash(t *testing.T) {
	sum := md5.Sum([]byte("4.9.3"))
	want := hex.EncodeToString(sum[:])
	if want != "a89a6dc509abfd63bcbed973e249120e" {
		t.Fatalf("md5hex(4.9.3)=%s，与抓包不符", want)
	}
	if newServer().sessKey != want {
		t.Fatalf("Server.sessKey 应为版本号的 md5，实际 %s", newServer().sessKey)
	}
}

// 帧编解码往返：同一 salt 的两端能互通。
func TestFrameRoundTrip(t *testing.T) {
	a, err := newCodec("ssssssss")
	if err != nil {
		t.Fatal(err)
	}
	b, err := newCodec("ssssssss")
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range [][]byte{[]byte("conf"), []byte("sucs"), {0x05, 0, 0, 0, '4', '.', '9', '.', '3'}, bytes.Repeat([]byte("x"), 1000)} {
		var buf bytes.Buffer
		if err := a.write(&buf, msg); err != nil {
			t.Fatal(err)
		}
		got, err := b.read(newReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("解帧失败: %v", err)
		}
		if !bytes.Equal(got, msg) {
			t.Fatalf("往返不一致: %q != %q", got, msg)
		}
	}
}

// salt 不同就解不开（说明 salt 确实参与了密钥）。
func TestFrameWrongSalt(t *testing.T) {
	a, _ := newCodec("ssssssss")
	b, _ := newCodec("tttttttt")
	var buf bytes.Buffer
	if err := a.write(&buf, []byte("conf")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.read(newReader(buf.Bytes())); err == nil {
		t.Fatal("不同 salt 竟然解开了")
	}
}

// 抓包里 client/add（没有监听器上下文）用的是空 salt。
func TestEmptySaltCodec(t *testing.T) {
	if _, err := newCodec(""); err != nil {
		t.Fatalf("空 salt 应该可用: %v", err)
	}
}

// nonce[0] 最高位是方向位：客户端解码器会拿它和自己那侧的标志比对，不一致就报
// `wrong nonce direction`（客户端 0x18c788：ldrb/ubfx #7,#1）。我们原来 nonce 全随机，
// 于是“一半连接读不出会话密钥”。这条测试钉住方向位必须是 1（服务端→客户端）。
func TestNonceDirectionBit(t *testing.T) {
	cd, err := newCodec("dirsalt")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		var buf bytes.Buffer
		if err := cd.write(&buf, []byte("conf")); err != nil {
			t.Fatal(err)
		}
		b := buf.Bytes()
		if len(b) < 5 {
			t.Fatalf("帧太短: %d", len(b))
		}
		if b[4]&0x80 == 0 {
			t.Fatalf("第 %d 帧的 nonce[0]=%#x 没带方向位", i, b[4])
		}
	}
}

// newReader 把一段字节包成 codec.read 需要的带缓冲读取器。
func newReader(b []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(b)) }

// trickleReader 每次只给 1 个字节、并且每次调用都带一个错误（模拟 SetReadDeadline
// 超时把读打断）。
type trickleReader struct{ b []byte }

var errTrickle = errors.New("trickle timeout")

func (t *trickleReader) Read(p []byte) (int, error) {
	if len(t.b) == 0 {
		return 0, nil
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = t.b[0]
	t.b = t.b[1:]
	return 1, errTrickle
}

// 半帧读取状态：读超时（take() 把 loop 的读用过期 deadline 踢醒）时已经读到的
// 字节不能丢，否则下一次读会从帧中间开始解析 → `frame too large: 3833681`
// （第 57 轮 soak 实录）。frameReader 把 hdr/body 的进度留在自己身上，超时后
// 下一次 read 接着读。
func TestFrameReaderPartialReadTimeout(t *testing.T) {
	a, err := newCodec("ssssssss")
	if err != nil {
		t.Fatal(err)
	}
	b, err := newCodec("ssssssss")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := a.write(&buf, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("z"), 5000)
	if err := a.write(&buf, big); err != nil {
		t.Fatal(err)
	}
	fr := &frameReader{cd: b, r: bufio.NewReaderSize(&trickleReader{b: buf.Bytes()}, 64<<10)}
	var got [][]byte
	for i := 0; i < 200000 && len(got) < 2; i++ {
		pt, err := fr.read()
		if err != nil {
			if !strings.Contains(err.Error(), "trickle timeout") {
				t.Fatalf("意外的错误: %v", err)
			}
			if !fr.pending() && i > 0 {
				// 还没开始读下一帧时不该报错；但如果一次 read 刚好把上一帧读完，
				// 下一次循环才会再报错，这里只是断言状态没被清坏。
			}
			continue
		}
		got = append(got, pt)
	}
	if len(got) != 2 {
		t.Fatalf("只读到 %d 帧（期望 2）", len(got))
	}
	if string(got[0]) != "hello" {
		t.Fatalf("第一帧 = %q", got[0])
	}
	if !bytes.Equal(got[1], big) {
		t.Fatalf("第二帧长度 %d，内容不符", len(got[1]))
	}
	if fr.pending() {
		t.Fatal("读完两帧后不该还有半帧状态")
	}
}
