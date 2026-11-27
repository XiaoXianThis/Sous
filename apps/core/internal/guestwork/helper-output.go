package guestwork

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	helperLinePrefix   = regexp.MustCompile(`^(?:>\s*|#{1,6}\s+|[-+*]\s+|[0-9]+[.)]\s+|\[[xX ]\]\s+)+`)
	terminalDecoration = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	rawHelperLine      = regexp.MustCompile(`^(?:(?:TRACE|DEBUG|INFO|WARN(?:ING)?|ERROR|FATAL)\s|(?i:\[?(?:trace|debug|info|warn(?:ing)?|error|fatal|stderr)(?:\]|:|\s{2,})|\[?\d{4}[-/]\d\d[-/]\d\d[T ]\d\d:\d\d:\d\d|\{\s*"(?:level|timestamp|time|severity)"\s*:|sous-diag\s|Model metadata for .+ not found\b))`)
)

// TrimHelperLinePrefix removes leading Markdown block and list markers.
func TrimHelperLinePrefix(line string) string { return helperLinePrefix.ReplaceAllString(line, "") }

// SplitHelperOutput separates diagnostic lines embedded in ACP response text
// from a helper-authored summary. It does not ingest child process stderr.
func SplitHelperOutput(text string) (summary, log string) {
	var safe, diagnostic []string
	text = terminalDecoration.ReplaceAllString(strings.ReplaceAll(text, "\r\n", "\n"), "")
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) && r != '\t' {
				return -1
			}
			return r
		}, line)
		candidate := strings.TrimLeft(TrimHelperLinePrefix(strings.TrimSpace(line)), "*_`~ ")
		if rawHelperLine.MatchString(candidate) {
			diagnostic = append(diagnostic, line)
		} else {
			safe = append(safe, line)
		}
	}
	return strings.TrimSpace(strings.Join(safe, "\n")), strings.Join(diagnostic, "\n")
}
