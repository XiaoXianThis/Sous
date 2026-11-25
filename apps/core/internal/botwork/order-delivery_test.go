package botwork

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

func TestOrderDeliveryPublishesCanonicalSpecWithoutAdapter(t *testing.T) {
	want := autowork.OrderDeliveryToolSpec()
	got := botchat.P3ToolSpecs(botchat.RoleLead, botchat.ModeChat, true, botchat.AgentToolProfile{}, botchat.ToolSpec(want))
	if len(got) != 1 || got[0].Name != want.Name || string(got[0].Schema) != string(want.Schema) {
		t.Fatalf("P3 gate did not publish the canonical queue schema: %+v", got)
	}
}

func TestOrderDeliveryAdapterRequiresLiveAuthorityAndBotStep(t *testing.T) {
	if h := OrderDeliveryHandler(nil); h.Check != nil || h.CheckReplay != nil || h.Execute != nil {
		t.Fatal("missing authority hook enabled order_delivery")
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := eventlog.New(st, event.NewBus())
	ctx := t.Context()
	args, err := autowork.DecodeOrderDeliveryArgs(json.RawMessage(`{"task_id":"task","queue_version":1,"after_task_id":""}`))
	if err != nil {
		t.Fatal(err)
	}
	turn := supervisor.BotTurnContext{Authorization: botchat.Turn{BotID: "lead", ProjectID: "project", Mode: botchat.ModeChat},
		TurnNo: 1, Conversation: store.Conversation{ID: "main", BotID: "lead"}}
	key := supervisor.BotStepKey{ConversationID: "main", TurnNo: 1, Ordinal: 0}
	_, err = log.Write(ctx, func(w *store.Writer) error {
		allowed := false
		checks := 0
		h := OrderDeliveryHandler(func(_ context.Context, got *store.Writer, tc supervisor.BotTurnContext, task string) error {
			if got != w || tc.Authorization.ProjectID != "project" || task != "task" {
				t.Fatalf("lost writer or trusted scope: %v, %+v, %q", got, tc.Authorization, task)
			}
			checks++
			if !allowed {
				return botchat.ErrDenied
			}
			return nil
		})
		if err := h.Check(ctx, w, turn, args); !errors.Is(err, botchat.ErrDenied) {
			t.Fatalf("live denial was ignored: %v", err)
		}
		allowed = true
		if _, err := h.Execute(ctx, w, turn, key, args); !errors.Is(err, botchat.ErrDenied) {
			t.Fatalf("order executed without a persisted intended step: %v", err)
		}
		if err := h.CheckReplay(ctx, w, turn, key, args); !errors.Is(err, botchat.ErrDenied) {
			t.Fatalf("order replay succeeded without a persisted committed step: %v", err)
		}
		turn.Authorization.Mode = botchat.ModeTriage
		if err := h.Check(ctx, w, turn, args); !errors.Is(err, botchat.ErrDenied) || checks != 3 {
			t.Fatalf("triage reached the ordering authority: %v (checks %d)", err, checks)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
