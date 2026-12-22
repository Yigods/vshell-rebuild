package logx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingWriterRotationAndKeep(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	w, err := newRotatingWriter(path, 12, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("aaaaaa\n")); err != nil { // 7
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("bbbbbb\n")); err != nil { // 7 -> 超 12 触发轮转
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path + ".1")
	if string(b) != "aaaaaa\n" {
		t.Fatalf("log.1=%q", b)
	}
	b, _ = os.ReadFile(path)
	if string(b) != "bbbbbb\n" {
		t.Fatalf("log=%q", b)
	}
	if _, err := w.Write([]byte("cccccc\n")); err != nil {
		t.Fatal(err)
	}
	// 再轮转：log.1=bbbbbb，log.2=aaaaaa
	b, _ = os.ReadFile(path + ".1")
	if string(b) != "bbbbbb\n" {
		t.Fatalf("log.1 after second=%q", b)
	}
	b, _ = os.ReadFile(path + ".2")
	if string(b) != "aaaaaa\n" {
		t.Fatalf("log.2=%q", b)
	}
}

func TestRotatingWriterKeepZeroTruncates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	w, err := newRotatingWriter(path, 4, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, _ = w.Write([]byte("12345"))
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("keep=0 should not keep .1: %v", err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), "12345") && len(b) > 0 {
		t.Fatalf("unexpected log content %q", b)
	}
}
