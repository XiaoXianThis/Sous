//go:build !sous_e2e

package main

import "testing"

func TestNormalDesktopHasNoE2EHooks(t *testing.T) {
	t.Setenv("SOUS_E2E_PROJECT", t.TempDir())
	if desktopTestMain != nil || desktopTestProject != nil {
		t.Fatal("normal desktop must not register an E2E entry point or project override")
	}
}
