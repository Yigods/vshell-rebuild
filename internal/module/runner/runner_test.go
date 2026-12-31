package runner

import (
	"strings"
	"testing"
)

func TestPluginHelpers(t *testing.T) {
	if pluginKind("a.exe") != "exe" || pluginKind("a.NET") != "net" || pluginKind("a.DLL") != "dll" {
		t.Fatal("pluginKind mismatch")
	}
	if !hasSuffixFold("A.NeT", ".net") || hasSuffixFold("abc", ".exe") {
		t.Fatal("hasSuffixFold mismatch")
	}
	if foreignExt(".exe") == "" || foreignExt("") != "" || foreignExt(".txt") != "" {
		t.Fatal("foreignExt mismatch")
	}
	if !strings.Contains(string(pluginReqPayload("aa", `C:\x`, "arg", "false")), `"Z4":"false"`) {
		t.Fatal("pluginReqPayload Z4")
	}
}
