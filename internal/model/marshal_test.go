package model

import (
	"encoding/json"
	"reflect"
	"testing"
)

// 所有对外模型都必须能被 encoding/json 序列化（历史上 Rate 里的 chan 字段曾导致空响应）。
func TestMarshalModels(t *testing.T) {
	for _, v := range []any{
		&Client{}, &Listener{}, &Tunnel{}, &Host{}, &User{}, &Flow{}, &Health{}, &Target{}, &Rate{},
	} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Errorf("%T 无法序列化: %v", v, err)
			continue
		}
		if err := json.Unmarshal(b, v); err != nil && !reflect.ValueOf(v).IsNil() {
			t.Errorf("%T 回读失败: %v", v, err)
		}
	}
}

// Rate 的 JSON 形态必须与线上一致：只有 PyZh_GL。
func TestRateShape(t *testing.T) {
	b, _ := json.Marshal(Rate{})
	if string(b) != `{"PyZh_GL":0}` {
		t.Fatalf("Rate JSON = %s", b)
	}
}
