package botchat

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestCollaborationPeerQuestionEscalatesAsSummaryAndUserCanAnswer(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	left, right := f.project("first", "First"), f.project("second", "Second")
	var id, ref string
	f.write(func(w *store.Writer) error {
		b, err := w.Bot(left.BotID)
		if err != nil {
			return err
		}
		c, err := w.CreateCollaboration(left.BotID, right.BotID, "question", f.now())
		if err != nil {
			return err
		}
		id = c.ID
		result, _, err := f.RunCollaborationTool(f.ctx, w, b, &CollaborationSendArgs{ID: id, To: right.BotID, Intent: "ask", Body: "do not disclose this whole request", Summary: "Choose the supported option"}, true)
		if err != nil {
			return err
		}
		var out struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(result), &out); err != nil {
			return err
		}
		ref = out.ID
		return nil
	})
	f.clock.Add((30 * time.Minute).Milliseconds())
	if err := f.TickCollaborations(f.ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := f.Log.Store.OpenCollaborationQuestions(f.ctx)
	if err != nil || len(rows) != 1 || rows[0].SourceID != ref || rows[0].Holder != SupervisorID || rows[0].Deadline == nil {
		t.Fatalf("expected supervisor only: %+v %v", rows, err)
	}
	label, err := f.Log.Store.CollaborationQuestionContent(f.ctx, SupervisorID, ref)
	if err != nil || label != "Choose the supported option" {
		t.Fatalf("supervisor was not restricted to one line: %q %v", label, err)
	}
	if _, err := f.Log.Store.CollaborationQuestionContent(f.ctx, left.BotID, ref); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("former sender learned another holder's data: %v", err)
	}
	f.clock.Add((30 * time.Minute).Milliseconds())
	if err := f.TickCollaborations(f.ctx); err != nil {
		t.Fatal(err)
	}
	rows, err = f.Log.Store.OpenCollaborationQuestions(f.ctx)
	if err != nil || len(rows) != 1 || rows[0].Holder != "user" || rows[0].Deadline != nil || rows[0].UserMessageID == "" {
		t.Fatalf("expected indefinite owner todo: %+v %v", rows, err)
	}
	sup, err := f.Log.Store.BotMainConversation(f.ctx, SupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	ask := f.message(sup.ID, rows[0].UserMessageID)
	if ask.Content != label || ask.Content == "do not disclose this whole request" {
		t.Fatalf("unexpected owner ask: %+v", ask)
	}
	f.post(sup, UserMessage{ReplyToID: ask.ID, Body: "The owner chose option A"})
	rows, err = f.Log.Store.OpenCollaborationQuestions(f.ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("owner answer did not resolve: %+v %v", rows, err)
	}
	notices := f.timeline(left.ID)
	if len(notices) == 0 || !strings.Contains(notices[len(notices)-1].Content, "The owner chose option A") {
		t.Fatalf("answer was not routed back to original asker: %+v", notices)
	}
}
