package autowork

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A failed runner can report an allowlisted category, not raw stderr.
func TestRunnerReasonReachesTheUser(t *testing.T) {
	home := t.TempDir()
	rt := filepath.Join(home, "auto-runtime")
	if err := os.Mkdir(rt, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"msb", "libkrunfw.dylib", "image.tar"} {
		if err := os.WriteFile(filepath.Join(rt, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runner := filepath.Join(home, "runner")
	script := "#!/bin/sh\nread line\necho 'sous-diag image' >&2\necho 'private test marker' >&2\nexit 1\n"
	if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Service{cfg: Config{Home: home, Runner: runner, RuntimeHome: filepath.Join(t.TempDir(), "rt")}}
	_, err := s.execute(context.Background(), job{ID: "t1", Goal: "look", Verify: "true", Helper: "lite"}, grant{Directory: home, Identity: "1:2:3:4"}, Model{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if got := friendly(err); got != "工作机镜像无法读取或导入，请检查随包镜像。" {
		t.Fatalf("friendly(err) = %q", got)
	}
}

func TestTailBufferKeepsTheEndAndValidText(t *testing.T) {
	b := &tailBuffer{max: 8}
	_, _ = b.Write([]byte("0123456789"))
	if b.String() != "23456789" {
		t.Fatalf("got %q", b.String())
	}
	b = &tailBuffer{max: 4}
	_, _ = b.Write([]byte("a出错")) // cut inside the first multibyte rune
	if s := b.String(); !strings.HasSuffix(s, "错") || strings.ContainsRune(s, '\uFFFD') {
		t.Fatalf("got %q", s)
	}
	if got := friendly(errStr(strings.Repeat("错", 200))); got != "隔离执行未能完成，请检查本机诊断。" {
		t.Fatalf("friendly fallback produced %q", got)
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }
