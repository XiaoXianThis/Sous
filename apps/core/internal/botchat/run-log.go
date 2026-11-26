package botchat

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const RunLogPresentation = "run_log"

var (
	terminalDecoration = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	rawHelperLine      = regexp.MustCompile(`^(?:(?:TRACE|DEBUG|INFO|WARN(?:ING)?|ERROR|FATAL)\s|(?i:\[?(?:trace|debug|info|warn(?:ing)?|error|fatal|stderr)(?:\]|:|\s{2,})|\[?\d{4}[-/]\d\d[-/]\d\d[T ]\d\d:\d\d:\d\d|\{\s*"(?:level|timestamp|time|severity)"\s*:|sous-diag\s|Model metadata for .+ not found\b))`)
)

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
		candidate := summaryPrefix.ReplaceAllString(strings.TrimSpace(line), "")
		candidate = strings.TrimLeft(candidate, "*_`~ ")
		if rawHelperLine.MatchString(candidate) {
			diagnostic = append(diagnostic, line)
		} else {
			safe = append(safe, line)
		}
	}
	return strings.TrimSpace(strings.Join(safe, "\n")), strings.Join(diagnostic, "\n")
}

// appendAgentRunLog puts a bounded plaintext excerpt in the authenticated
// child timeline only. It has no inbox routes or base message content: parent
// bots, prompt/recovery readers, previews and generic message events must not
// render or forward it. The public event merely invalidates the child view.
func appendAgentRunLog(ctx context.Context, w *store.Writer, a store.AgentRef, at time.Time, text string) error {
	text = redact.Mask(text)
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 64 {
		lines = lines[len(lines)-64:]
	}
	for i, line := range lines {
		if runes := []rune(line); len(runes) > 512 {
			lines[i] = string(runes[:512]) + "…"
		}
	}
	c, err := w.Conversation(a.ConversationID)
	if err != nil {
		return err
	}
	if c.Kind != "agent" || c.SubjectID != a.TaskID || c.BotID != a.BotID {
		return ErrDenied
	}
	if c.ArchivedAt != 0 {
		return nil
	}
	_, err = appendMessage(ctx, w, at, c, Actor{Kind: ActorSystem, ID: "system"}, event.MessagePayload{}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(KindInfo),
		Flags: encodeFlags(MessageFlags{Presentation: RunLogPresentation, RunLog: strings.Join(lines, "\n")}),
	})
	return err
}
