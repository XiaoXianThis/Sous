//go:build darwin

package localrun

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
)

var teamLine = regexp.MustCompile(`(?m)^TeamIdentifier=([A-Z0-9]{10})$`)

// signingTeam returns the Developer ID team of a signed file, "" when it is
// unsigned, ad-hoc, self-signed or its signature does not verify.
func signingTeam(path string) string {
	if exec.Command("/usr/bin/codesign", "--verify", "--strict", path).Run() != nil {
		return ""
	}
	out, err := exec.Command("/usr/bin/codesign", "-dvv", path).CombinedOutput()
	if err != nil {
		return ""
	}
	if !strings.Contains(string(out), "Authority=Developer ID Application:") {
		return ""
	}
	m := teamLine.FindSubmatch(out)
	if m == nil {
		return ""
	}
	return string(m[1])
}

func sameTeamSignature(path string) bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	team := signingTeam(self)
	return team != "" && signingTeam(path) == team
}
