package main

import (
	"bytes"
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const qualificationACPFlag = "--qualification-acp"

func buildGuestArtifact(t *testing.T, bin string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", append(args, "-o", bin, ".")...)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "SOUS_TEST_P3_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cross-compile Linux arm64 Guest: %v\n%s", err, out)
	}
	return bin
}

func buildProductionGuest(t *testing.T, bin string) string {
	t.Helper()
	// Match the normal build-guest-agent task, not the test-binary entry point.
	return buildGuestArtifact(t, bin, "build", "-trimpath", "-ldflags", "-s -w")
}

func assertQualificationArtifact(t *testing.T, bin string, want bool) {
	t.Helper()
	f, err := elf.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Machine != elf.EM_AARCH64 || f.Class != elf.ELFCLASS64 {
		t.Fatalf("unexpected Guest artifact: %s %s", f.Machine, f.Class)
	}
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	// The flag is consumed by the test-only entry point. The synthetic session
	// ID is referenced by the fake ACP itself, not the production resolver.
	for _, marker := range []string{qualificationACPFlag, fixtureSession} {
		if got := bytes.Contains(b, []byte(marker)); got != want {
			t.Fatalf("artifact contains %q: got %t, want %t", marker, got, want)
		}
	}
}

func TestProductionGuestArtifactExcludesQualification(t *testing.T) {
	out := t.TempDir()
	assertQualificationArtifact(t, buildProductionGuest(t, filepath.Join(out, "production-guest")), false)
	assertQualificationArtifact(t, buildGuestArtifact(t, filepath.Join(out, "qualification-guest"), "test", "-c"), true)
}
