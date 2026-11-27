package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type relayView struct {
	ID       string             `json:"id"`
	From     string             `json:"from"`
	Kind     string             `json:"kind"`
	ReplyTo  string             `json:"reply_to_id"`
	Receipts []event.BotReceipt `json:"receipts"`
	Relay    *struct {
		ConversationID string `json:"conversation_id"`
		MessageID      string `json:"message_id"`
		Recipient      string `json:"recipient"`
		State          string `json:"state"`
		ReplyMessageID string `json:"reply_message_id"`
		Reply          string `json:"reply"`
	} `json:"relay"`
}

// A moved message is answered by the lead: the supervisor adds no turn text,
// and the original is marked replied only through the lead's linked reply.
func TestSupervisorRelayAnswerComesFromLead(t *testing.T) {
	f := newBotE2EHub(t, botHandoffScript{}, nil, nil)
	sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	var posted botchat.PostedMessage
	f.call("POST", "/api/v1/conversations/"+sup.ID+"/messages", `{"client_message_id":"relay-e2e","body":"`+handoffRequest+`"}`, 202, &posted)

	var root relayView
	deadline := time.Now().Add(8 * time.Second)
	for {
		var page struct{ Messages []relayView }
		f.call("GET", "/api/v1/conversations/"+sup.ID+"/messages", "", 200, &page)
		for _, m := range page.Messages {
			if m.ID == posted.MessageID {
				root = m
			}
			if m.From == "bot:"+event.BotSupervisorID && m.Kind == "chat" {
				t.Fatalf("supervisor restated the moved message in the user's conversation: %+v", m)
			}
		}
		if root.Relay != nil && root.Relay.State == "replied" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lead reply never reached the original: %+v", root)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if root.Relay.ConversationID != f.lead.ID || root.Relay.Recipient != "bot:"+f.lead.BotID || root.Relay.Reply != handoffAnswer {
		t.Fatalf("relay does not point at the lead's own answer: %+v", root.Relay)
	}
	for _, r := range root.Receipts {
		if r.Recipient == "bot:"+event.BotSupervisorID && r.State == "replied" {
			t.Fatalf("supervisor turn text marked the original replied: %+v", r)
		}
	}

	// The lead got the user's words verbatim as an instruction, and answered it.
	alias, err := f.Store.ResolveMessage(f.ctx, f.lead.ID, root.Relay.MessageID)
	if err != nil || alias.OriginalMessageID != posted.MessageID || alias.From != "user" || alias.Content != handoffRequest {
		t.Fatalf("lead did not receive the user's original words: %+v (%v)", alias, err)
	}
	reply, err := f.Store.ResolveMessage(f.ctx, f.lead.ID, root.Relay.ReplyMessageID)
	if err != nil || reply.ReplyToID != alias.ID || reply.From != "bot:"+f.lead.BotID {
		t.Fatalf("reply not owned by the lead: %+v (%v)", reply, err)
	}

	db := f.Store.DB()
	count := func(q string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM messages WHERE original_message_id=?`, posted.MessageID); n != 1 {
		t.Fatalf("original moved %d times", n)
	}
	if n := count(`SELECT count(*) FROM bot_messages WHERE kind='delegate'`); n != 0 {
		t.Fatalf("relay dispatched %d delegations", n)
	}
	if n := count(`SELECT count(*) FROM tasks`); n != 0 {
		t.Fatalf("relay started %d tasks", n)
	}

	// Replaying the same handoff returns the existing copy instead of a second one.
	router := botchat.Router{Log: f.Log}
	if _, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
		_, err := router.AppendHandoff(f.ctx, w, sup.ID, botchat.Actor{Kind: botchat.ActorBot, ID: botchat.SupervisorID},
			botchat.HandoffArgs{MessageID: posted.MessageID, To: "bot:" + f.lead.BotID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM messages WHERE original_message_id=?`, posted.MessageID); n != 1 {
		t.Fatalf("repeated handoff made %d copies", n)
	}

	// The relay is derived from durable rows, so a fresh read gives the same answer.
	again, err := f.Store.BotHandoffRelay(context.Background(), posted.MessageID)
	if err != nil || again == nil || again.State != "replied" || again.ReplyMessageID != root.Relay.ReplyMessageID {
		t.Fatalf("relay changed on reread: %+v (%v)", again, err)
	}
	raw, _ := json.Marshal(again)
	if strings.Contains(string(raw), "model_failure") {
		t.Fatalf("answered relay still reports a failure: %s", raw)
	}
}
