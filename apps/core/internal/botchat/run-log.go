package botchat

import (
	"context"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const RunLogPresentation = "run_log"

// SplitHelperOutput separates embedded ACP diagnostics from a helper's summary.
func SplitHelperOutput(text string) (summary, log string) {
	return guestwork.SplitHelperOutput(text)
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
