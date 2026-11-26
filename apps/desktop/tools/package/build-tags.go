package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

const e2ePackagingMarker = "reject-e2e.go"

var e2ePackagingBuild bool

func checkPackagingBuild(dir string) error {
	if e2ePackagingBuild {
		return errors.New("refusing to package a sous_e2e build")
	}
	// A packager built without tags can still inherit GOFLAGS at runtime.
	// Let Go resolve the effective flags and build constraints, as it does
	// for the child go build, including flags from the user's Go environment.
	cmd := exec.Command("go", "list", "-f", `{{join .GoFiles "\n"}}`, "./tools/package")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("check desktop packaging build tags: %w", err)
	}
	for _, file := range strings.Fields(string(out)) {
		if file == e2ePackagingMarker {
			return errors.New("refusing to package a sous_e2e build")
		}
	}
	return nil
}
