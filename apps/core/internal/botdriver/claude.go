package botdriver

import (
	"context"
	"debug/elf"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ClaudeInstallation denotes a user-supplied installation. Discovery does not
// install anything, run the binary, read auth state or enable qualification.
type ClaudeInstallation struct {
	Executable string
}

func DetectClaude() (ClaudeInstallation, bool) {
	p, err := exec.LookPath("claude")
	if err != nil || !filepath.IsAbs(p) {
		return ClaudeInstallation{}, false
	}
	return ClaudeInstallation{Executable: p}, true
}

// GuestCompatible distinguishes a native Linux arm64 binary from the usual
// macOS Mach-O install. Compatibility alone is not permission to import or run
// a user installation; the production Guest does neither.
func (i ClaudeInstallation) GuestCompatible() bool {
	if !filepath.IsAbs(i.Executable) {
		return false
	}
	f, err := elf.Open(i.Executable)
	if err != nil {
		return false
	}
	defer f.Close()
	return f.Class == elf.ELFCLASS64 && f.Machine == elf.EM_AARCH64 && (f.Type == elf.ET_EXEC || f.Type == elf.ET_DYN)
}

var cliVersion = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+) \(Claude Code\)$`)

// probeClaudeCLI is the pending adapter seam, exercised only by a fake
// executable. It must eventually run inside the approved isolated runtime,
// not on the user's host. No model traffic is part of version discovery.
func (i ClaudeInstallation) probeClaudeCLI(ctx context.Context, scratch, role string) (Profile, error) {
	st, err := os.Stat(i.Executable)
	if err != nil || !st.Mode().IsRegular() || !filepath.IsAbs(i.Executable) || !filepath.IsAbs(scratch) || (role != RoleHead && role != RoleLead) {
		return Profile{}, ErrNotQualified
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, i.Executable, "--version")
	cmd.Dir = scratch
	cmd.Env = []string{"HOME=" + scratch, "CLAUDE_CONFIG_DIR=" + scratch}
	raw, err := cmd.Output()
	if err != nil {
		return Profile{}, errors.New("Claude Code version probe failed")
	}
	fields := cliVersion.FindStringSubmatch(strings.TrimSpace(string(raw)))
	if len(fields) != 2 {
		return Profile{}, errors.New("unrecognized Claude Code version")
	}
	return Profile{Driver: DriverClaude, CLIVersion: fields[1], Role: role}, nil
}
