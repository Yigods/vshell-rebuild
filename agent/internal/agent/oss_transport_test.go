package agent

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type ossMockStore struct {
	mu     sync.Mutex
	objs   map[string][]byte
	logoOn bool
}

func newOSSMockStore() *ossMockStore {
	return &ossMockStore{objs: map[string][]byte{}, logoOn: true}
}

func (s *ossMockStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		d, ok := s.objs[path]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(d)
	case http.MethodPut:
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		s.mu.Lock()
		s.objs[path] = body
		if strings.HasSuffix(path, "/"+md5hexStrTest(ossHandshakeKey)+"w.jpg") && s.logoOn {
			if _, _, err := net.SplitHostPort(string(body)); err == nil {
				s.objs[strings.TrimSuffix(path, "w.jpg")+"r.jpg"] = append(append([]byte(nil), body...), "|sso|ok"...)
			}
		}
		s.mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objs, path)
		s.mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func md5hexStrTest(k string) string {
	sum := md5.Sum([]byte(k))
	return hex.EncodeToString(sum[:])
}

func TestOSSLocalKey(t *testing.T) {
	k := ossLocalKey("http://127.0.0.1:18999/o")
	h, p, err := net.SplitHostPort(k)
	if err != nil {
		t.Fatalf("key %q not host:port: %v", k, err)
	}
	if h == "" || p == "" {
		t.Fatalf("bad key %q", k)
	}
}

func TestOSSHandshakeAndData(t *testing.T) {
	store := newOSSMockStore()
	srv := httptest.NewServer(store)
	defer srv.Close()

	p := &ossPacketConn{
		key:    "10.1.2.3:41234",
		hc:     nil,
		pace:   30 * time.Millisecond,
		in:     make(chan []byte, 8),
		closed: make(chan struct{}),
		wake:   make(chan struct{}, 1),
	}
	hc, err := newOSSHTTP(srv.URL + "/bucket")
	if err != nil {
		t.Fatal(err)
	}
	p.hc = hc
	if err := p.handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	// 校验对象路径：<base>/<md5(key)>w.jpg / r.jpg
	store.mu.Lock()
	if _, ok := store.objs["/bucket/"+md5hexStrTest("10.1.2.3:41234")+"r.jpg"]; ok {
		t.Fatalf("unexpected r.jpg before server write")
	}
	store.mu.Unlock()

	p.start()
	defer p.Close()

	// 客户端 WriteTo → mock 对象出现 md5(key)w.jpg
	if _, err := p.WriteTo([]byte("hello-kcp"), ossAddr{key: p.key}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	wantPath := "/bucket/" + md5hexStrTest("10.1.2.3:41234") + "w.jpg"
	for {
		store.mu.Lock()
		got, ok := store.objs[wantPath]
		store.mu.Unlock()
		if ok && bytes.Equal(got, []byte("hello-kcp")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("write did not reach object store")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 模拟服务端下发：写 <md5(key)>r.jpg，客户端 poller 收到
	rPath := "/bucket/" + md5hexStrTest("10.1.2.3:41234") + "r.jpg"
	store.mu.Lock()
	store.objs[rPath] = []byte("reply-1")
	store.mu.Unlock()
	select {
	case b := <-p.in:
		if string(b) != "reply-1" {
			t.Fatalf("got %q", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no inbound packet")
	}
	// 相同内容不应重复投递
	select {
	case b := <-p.in:
		t.Fatalf("unexpected duplicate %q", b)
	case <-time.After(200 * time.Millisecond):
	}
	// 新内容投递
	store.mu.Lock()
	store.objs[rPath] = []byte("reply-2")
	store.mu.Unlock()
	select {
	case b := <-p.in:
		if string(b) != "reply-2" {
			t.Fatalf("got %q", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no second inbound packet")
	}
}

func TestOSSObjectURL(t *testing.T) {
	hc, err := newOSSHTTP("http://example.com/oss/")
	if err != nil {
		t.Fatal(err)
	}
	got := hc.objectURL("1.2.3.4:55", "w.jpg")
	sum := md5.Sum([]byte("1.2.3.4:55"))
	want := "http://example.com/oss/" + fmt.Sprintf("%x", sum[:]) + "w.jpg"
	if got != want || !strings.HasSuffix(got, "w.jpg") {
		t.Fatalf("url %q want %q", got, want)
	}
}
