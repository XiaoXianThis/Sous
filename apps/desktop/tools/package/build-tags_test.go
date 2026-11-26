package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckPackagingBuild(t *testing.T) {
	dir := filepath.Join("..", "..")
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	const refusal = "refusing to package a sous_e2e build"
	if err := checkPackagingBuild(dir); e2ePackagingBuild {
		if err == nil || err.Error() != refusal {
			t.Fatalf("tagged packager: got %v, want %q", err, refusal)
		}
		return
	} else if err != nil {
		t.Fatalf("default packager: %v", err)
	}

	t.Setenv("GOFLAGS", "-tags=unrelated,sous_e2e")
	if err := checkPackagingBuild(dir); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("inherited build tag: got %v, want %q", err, refusal)
	}
}
