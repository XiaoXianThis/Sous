package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// countingScript wraps the handoff script and counts every model call.
type countingScript struct {
	botHandoffScript
	calls *atomic.Int32
}

func (s countingScript) Stream(ctx context.Context, req provider.Request, d func(provider.Delta)) (provider.Response, error) {
	if req.System != "Connection check." {
		s.calls.Add(1)
	}
	return s.botHandoffScript.Stream(ctx, req, d)
}

// After a restart the relay is still answered by the lead, nothing is moved or
// answered again, and the supervisor still adds no turn text.
func TestSupervisorRelaySurvivesRestart(t *testing.T) {
	t.Setenv("SOUS_BOT_CHAT", "1")
	home := t.TempDir()
	t.Setenv("SOUS_HOME", home)
	var calls atomic.Int32
	script := countingScript{calls: &calls}
	catalog := hub.LocalAgents{Default: leadagent.Name, BotChat: true,
		Choices: map[string]hub.AgentFactory{leadagent.Name: func(d hub.AgentDeps) (hub.AgentModule, error) {
			return desktopLead(d, leadagent.Options{Model: leadagent.Model{ID: "scripted", Identity: "scripted-v1", Provider: script}})
		}}}
	setup := func(ctx context.Context, h *hub.Hub) error {
		_, err := h.Log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "project-one", Name: "project-one"}))
		return err
	}
	f, stop := deepRestartHub(t, home, catalog, setup)
	sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	var posted botchat.PostedMessage
	f.call("POST", "/api/v1/conversations/"+sup.ID+"/messages", `{"client_message_id":"relay-restart","body":"`+handoffRequest+`"}`, http.StatusAccepted, &posted)
	deepWait(t, "lead answer before restart", func() bool {
		r, err := f.Store.BotHandoffRelay(f.ctx, posted.MessageID)
		return err == nil && r != nil && r.State == "replied" && r.Reply == handoffAnswer
	})
	before := calls.Load()
	stop()

	g, _ := deepRestartHub(t, home, catalog, nil)
	var page struct{ Messages []relayView }
	g.call("GET", "/api/v1/conversations/"+sup.ID+"/messages", "", http.StatusOK, &page)
	var root *relayView
	for i, m := range page.Messages {
		if m.From == "bot:"+event.BotSupervisorID && m.Kind == "chat" {
			t.Fatalf("supervisor turn text appeared after restart: %+v", m)
		}
		if m.ID == posted.MessageID {
			root = &page.Messages[i]
		}
	}
	if root == nil || root.Relay == nil || root.Relay.State != "replied" || root.Relay.Reply != handoffAnswer {
		t.Fatalf("relay state lost on restart: %+v", root)
	}
	for _, r := range root.Receipts {
		if r.State == "replied" {
			t.Fatalf("original replied by the supervisor after restart: %+v", r)
		}
	}
	var aliases, replies int
	if err := g.Store.DB().QueryRowContext(g.ctx, `SELECT
		(SELECT count(*) FROM messages WHERE original_message_id=?),
		(SELECT count(*) FROM bot_messages b JOIN messages m ON m.id=b.id WHERE b.sender LIKE 'bot:%' AND m.bot_reply_id IS NOT NULL)`,
		posted.MessageID).Scan(&aliases, &replies); err != nil {
		t.Fatal(err)
	}
	if aliases != 1 || replies != 1 || calls.Load() != before {
		t.Fatalf("restart moved or answered again: aliases=%d replies=%d calls=%d->%d", aliases, replies, before, calls.Load())
	}
}
