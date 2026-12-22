// Package dl 客户端生成（对应原程序 download 控制器 + core 内嵌配置拼接）。
//
// 反推结论（dev/corecfg.py 交叉验证）：
//
//	core（stageless 载荷）里有一段 0x5000 字节的配置槽：
//	  [16B key][0x4FF0B AES-128-CBC(json + 0x00 填充)]   iv = key = md5(vkey)
//	JSON 字段：server/type/vkey/proxy/salt/l/e/d/h
//	vkey 为空时 core 启动后静默退出，所以生成时必须写入监听器的 Vkey。
//	stage（loader）不含配置槽，只有 [port 2B 大端][ip 32B NUL 填充] 直接拼在文件里。
package dl

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
)

// SlotSize 配置槽总长；Header 为 md5(vkey) 前缀。
const (
	SlotSize = 0x5000
	Header   = 16
	CtSize   = SlotSize - Header
)

// CoreConfig 与 core 内嵌 JSON 一一对应（字段顺序无关，key 名必须一致）。
type CoreConfig struct {
	Server string `json:"server"`
	Type   string `json:"type"`
	Vkey   string `json:"vkey"`
	Proxy  string `json:"proxy"`
	Salt   string `json:"salt"`
	L      bool   `json:"l"`
	E      bool   `json:"e"`
	D      int    `json:"d"`
	H      int    `json:"h"`
}

var ErrNoSlot = errors.New("未找到内嵌配置槽")

// Key 返回 md5(vkey)，同时用作 AES key 与 IV。
func Key(vkey string) []byte {
	sum := md5.Sum([]byte(vkey))
	return sum[:]
}

// Placeholder 是模板里配置槽的填充字节：0x5000 个 0x19。
const Placeholder = 0x19

// Locate 定位配置槽偏移：先用 hint/已知长度表，再找 0x19 填充区，最后全量扫描。
// 判据：AES-128-CBC(key=iv=前 16B) 解密首块后 XOR key 得到 `{"se`。
func Locate(data []byte, hint int) (int, error) {
	cands := make([]int, 0, 4)
	if hint > 0 && hint+SlotSize <= len(data) {
		cands = append(cands, hint)
	}
	if h, ok := knownSlot[len(data)]; ok {
		cands = append(cands, h)
	}
	for _, off := range cands {
		if matchSlot(data, off) || isFiller(data, off) {
			return off, nil
		}
	}
	// 填充区扫描：模板里配置槽是 0x5000 个 0x19，且每份模板只有一处
	for off := 0; off+SlotSize <= len(data); off++ {
		if data[off] != Placeholder || data[off+SlotSize-1] != Placeholder {
			continue
		}
		if isFiller(data, off) {
			return off, nil
		}
	}
	// 已打过补丁的数据再走一次（幂等）
	for off := 0; off+SlotSize <= len(data); off++ {
		if matchSlot(data, off) {
			return off, nil
		}
	}
	return 0, ErrNoSlot
}

// HasSlot 判断载荷是否带配置槽（stageless / dll / shellcode.exe 有，stage/.bin/.c/.raw.txt 没有）。
func HasSlot(data []byte) bool {
	_, err := Locate(data, 0)
	return err == nil
}

func isFiller(data []byte, off int) bool {
	if off < 0 || off+SlotSize > len(data) {
		return false
	}
	for _, b := range data[off : off+SlotSize] {
		if b != Placeholder {
			return false
		}
	}
	return true
}

// knownSlot 模板长度 → 槽偏移（官方构建，仅作加速）。
var knownSlot = map[int]int{
	7864320: 0x4c6339, // linux_amd64
	7471104: 0x4574e3, // linux_arm64
	7362514: 0x3383d7, // darwin_arm64
}

func matchSlot(data []byte, off int) bool {
	if off < 0 || off+SlotSize > len(data) {
		return false
	}
	key := data[off : off+Header]
	block, err := aes.NewCipher(key)
	if err != nil {
		return false
	}
	out := make([]byte, 16)
	block.Decrypt(out, data[off+Header:off+Header+16])
	for i := range out {
		out[i] ^= key[i] // CBC 首块：Pt = Dec(Ct) XOR IV
	}
	return string(out[:4]) == `{"se`
}

// Read 读出配置槽内容（并校验 JSON 完整性）。
func Read(data []byte, hint int) (CoreConfig, int, error) {
	var cfg CoreConfig
	off, err := Locate(data, hint)
	if err != nil {
		return cfg, 0, err
	}
	key := data[off : off+Header]
	block, err := aes.NewCipher(key)
	if err != nil {
		return cfg, 0, err
	}
	pt := make([]byte, CtSize)
	cipher.NewCBCDecrypter(block, key).CryptBlocks(pt, data[off+Header:off+SlotSize])
	if pt[0] != '{' {
		return cfg, off, fmt.Errorf("配置槽解密失败 @0x%x", off)
	}
	end := len(pt)
	for i := range pt {
		if pt[i] == 0 {
			end = i
			break
		}
	}
	if err := json.Unmarshal(pt[:end], &cfg); err != nil {
		return cfg, off, fmt.Errorf("配置 JSON 解析失败: %w", err)
	}
	return cfg, off, nil
}

// Write 覆盖配置槽：key = md5(vkey)，IV 同 key，NUL 填充到 0x4FF0。
func Write(data []byte, off int, cfg CoreConfig) error {
	if off <= 0 || off+SlotSize > len(data) {
		return fmt.Errorf("槽偏移越界: 0x%x", off)
	}
	key := Key(cfg.Vkey)
	js, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if len(js) > CtSize {
		return fmt.Errorf("配置过大: %d > %d", len(js), CtSize)
	}
	pad := make([]byte, CtSize)
	copy(pad, js)
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	cipher.NewCBCEncrypter(block, key).CryptBlocks(pad, pad)
	copy(data[off:off+Header], key)
	copy(data[off+Header:off+SlotSize], pad)
	return nil
}

// PatchCore 定位并改写配置槽；返回最终写入的 cfg（便于日志与断言）。
func PatchCore(data []byte, cfg CoreConfig) (CoreConfig, error) {
	off, err := Locate(data, 0)
	if err != nil {
		return cfg, err
	}
	if err := Write(data, off, cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}
