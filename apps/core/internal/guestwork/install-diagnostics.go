package guestwork

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
)

const installProbeFailurePrefix = "ACP initialize 探测失败"

var installPath = regexp.MustCompile(`(?i)(?:file://)?(?:/[\w.-]+/|[a-z]:[\\/]|\\\\)[^\n"'<>),;]*`)

// CleanInstallProbeFailure recognizes the probe's bounded stderr diagnostic.
// The Python probe masks its own output; mask once more before displaying or
// storing this line, since it travels alongside installer stdout.
func CleanInstallProbeFailure(line string) string {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, installProbeFailurePrefix) {
		return ""
	}
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, line)
	line = installPath.ReplaceAllString(redact.Mask(line), "<路径>")
	return strings.TrimSpace(strings.ToValidUTF8(line[:min(len(line), 1152)], ""))
}
