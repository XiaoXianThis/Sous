package botdriver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestClaudeUserInstallSeamUsesOnlyFakeExecutable(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root)
	if _, ok := DetectClaude(); ok {
		t.Fatal("absent installation was detected")
	}
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	name := "claude"
	if runtime.GOOS == "windows" {
		goTool += ".exe"
		name += ".exe"
	}
	path := filepath.Join(root, name)
	src := filepath.Join(root, "fixture.go")
	if err := os.WriteFile(src, []byte(`package main
import ("fmt"; "os")
func main() {
	if len(os.Args)!=2 || os.Args[1]!="--version" || os.Getenv("ANTHROPIC_API_KEY")!="" || os.Getenv("CLAUDE_CONFIG_DIR")!=os.Getenv("HOME") { os.Exit(20) }
	fmt.Println("2.1.326 (Claude Code)")
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(t.Context(), goTool, "build", "-o", path, src)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile fake CLI: %v: %s", err, out)
	}
	install, ok := DetectClaude()
	if !ok || install.Executable != path {
		t.Fatalf("detected fixture: %+v (%v)", install, ok)
	}
	t.Setenv("ANTHROPIC_API_KEY", "must-not-be-inherited")
	prof, err := install.probeClaudeCLI(t.Context(), root, RoleHead)
	if err != nil || prof != (Profile{Driver: DriverClaude, CLIVersion: "2.1.326", Role: RoleHead}) {
		t.Fatalf("version candidate: %+v %v", prof, err)
	}
	if runtime.GOOS != "linux" && install.GuestCompatible() {
		t.Fatal("a non-Linux binary passed Linux Guest compatibility")
	}
	if err := Run(t.Context(), nil, prof, Turn{}, Services{}); !errors.Is(err, ErrNotQualified) {
		t.Fatalf("install presence made an unqualified candidate selectable: %v", err)
	}
}
