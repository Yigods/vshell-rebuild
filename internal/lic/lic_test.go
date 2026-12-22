package lic

import (
	"os"
	"strings"
	"testing"
	"time"
)

const officialMachine = "6h2pVOuJc0L12oVwYqDqQfBJuzrBZ8iV"

func officialLicence(t *testing.T) string {
	b, err := os.ReadFile("../../../vshell_4.9.3/激活码.txt")
	if err != nil {
		t.Skipf("缺少激活码文件: %v", err)
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "license="))
}

// 官方签发的激活码必须能解出并与文档记录一致
func TestDecodeOfficial(t *testing.T) {
	info, err := Decode(officialMachine, officialLicence(t))
	if err != nil {
		t.Fatalf("官方激活码解码失败: %v", err)
	}
	if info.AuthorizedName != "public" || info.LimitedTime != "20991201" ||
		!info.PassCheckUUID || info.ClientNum != 99 || !info.Vip {
		t.Fatalf("字段与文档不符: %+v", info)
	}
	t.Logf("AuthorizedName=%s LimitedTime=%s ClientNum=%d Vip=%v",
		info.AuthorizedName, info.LimitedTime, info.ClientNum, info.Vip)
}

func TestCheckOK(t *testing.T) {
	if _, err := Check(officialMachine, officialLicence(t), time.Now()); err != nil {
		t.Fatalf("应通过校验: %v", err)
	}
}

// 密钥由机器码派生：换机器连解密都失败，表现为 License Invalid
func TestWrongMachine(t *testing.T) {
	token, err := Encode("another-machine", Info{AuthorizedName: "bind", LimitedTime: "20991201", ClientNum: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Check(officialMachine, token, time.Now()); err != ErrInvalid {
		t.Fatalf("期望 ErrInvalid，实得 %v", err)
	}
}

// PassCheckUUID=false 且解密成功时，ObjUUID 必须等于本机码
func TestMachineBound(t *testing.T) {
	token, err := Encode(officialMachine, Info{
		AuthorizedName: "bind", LimitedTime: "20991201", ObjUUID: "other-machine", ClientNum: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Check(officialMachine, token, time.Now()); err != ErrMachine {
		t.Fatalf("期望 ErrMachine，实得 %v", err)
	}
	token2, _ := Encode(officialMachine, Info{
		AuthorizedName: "bind", LimitedTime: "20991201", ObjUUID: officialMachine, ClientNum: 1,
	})
	if _, err := Check(officialMachine, token2, time.Now()); err != nil {
		t.Fatalf("绑定本机应通过: %v", err)
	}
}

func TestExpired(t *testing.T) {
	lic, _ := Encode(officialMachine, Info{AuthorizedName: "old", LimitedTime: "20240101", PassCheckUUID: true})
	if _, err := Check(officialMachine, lic, time.Now()); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("期望过期错误，实得 %v", err)
	}
}

func TestGarbage(t *testing.T) {
	if _, err := Check(officialMachine, "not-base64!!", time.Now()); err != ErrInvalid {
		t.Fatalf("期望 ErrInvalid，实得 %v", err)
	}
}
