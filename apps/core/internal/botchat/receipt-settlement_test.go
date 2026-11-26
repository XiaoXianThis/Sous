package botchat

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentStopSettlesReceiptsAtomicallyAndSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts.db")
	f := newWriterAgentFixtureAt(t, path, false)
	read := f.post(f.child, UserMessage{Body: "already processed", Delivery: "queue"}).MessageID
	first := writerAgentPrompt(t, f, "processed", read)
	if err := f.ObserveAgentTurn(f.ctx, f.binding, first.TurnNo, AgentTurnObservation{Accepted: true, Processed: true, End: "done", EvidenceID: "processed"}); err != nil {
		t.Fatal(err)
	}
	delivered := f.post(f.child, UserMessage{Body: "accepted", Delivery: "queue"}).MessageID
	turn := writerAgentPrompt(t, f, "accepted", delivered)
	if err := f.ObserveAgentTurn(f.ctx, f.binding, turn.TurnNo, AgentTurnObservation{Accepted: true, EvidenceID: "accepted"}); err != nil {
		t.Fatal(err)
	}
	queued := f.post(f.child, UserMessage{Body: "queued follow-up", Delivery: "queue"}).MessageID
	piggyback := f.post(f.child, UserMessage{Body: "piggyback follow-up", Delivery: "piggyback"}).MessageID
	want := map[string]string{read: "read", delivered: "delivered", queued: "undelivered", piggyback: "undelivered"}
	check := func() {
		t.Helper()
		for id, state := range want {
			got := f.receipts(id)
			if len(got) != 1 || got[0].State != state {
				t.Fatalf("receipt %s: %+v, want %s", id, got, state)
			}
			if state == "undelivered" && (got[0].Reason != "stopped" || got[0].DeliveredAt != 0 || got[0].ReadAt != 0) {
				t.Fatalf("terminal receipt %s claims delivery: %+v", id, got[0])
			}
		}
	}
	var pushed []event.BotMessageReceiptPayload
	unlisten := f.Log.Listen(func(ev event.Event) {
		if ev.Type == event.BotMessageReceipt {
			var p event.BotMessageReceiptPayload
			if err := ev.Decode(&p); err == nil {
				pushed = append(pushed, p)
			}
		}
	})
	defer unlisten()
	stop := f.post(f.child, UserMessage{Kind: KindStop, Body: "stop", DelegationID: f.agent.DelegationID})
	check()
	if len(pushed) != 2 || pushed[0].MessageID != queued || pushed[1].MessageID != piggyback ||
		pushed[0].Receipt.Reason != "stopped" || pushed[1].Receipt.Reason != "stopped" {
		t.Fatalf("stop did not publish exactly the new receipts: %+v", pushed)
	}
	if err := f.Log.Store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(path)
	check()

	// Simulate a pre-upgrade DB where stop committed with stale receipt
	// projections, leaving the ACP delivery facts intact.
	if _, err := f.Log.Store.DB().Exec(`UPDATE bot_inbox SET state='sending',reason='',delivered_at=NULL,read_at=NULL
	 WHERE recipient=? AND message_id IN (?,?,?,?)`, "agent:"+f.agent.ID, read, delivered, queued, piggyback); err != nil {
		t.Fatal(err)
	}
	if err := f.Log.EnableBotChat(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.write(func(w *store.Writer) error { return w.EnableBotAgents() })
	reconcile := func() []event.Event {
		t.Helper()
		evs, err := f.Log.Write(f.ctx, func(w *store.Writer) error { return w.ReconcileBotReceipts(f.now().UnixMilli()) })
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}
	if evs := reconcile(); len(evs) != 4 {
		t.Fatalf("unexpected startup settlements: %+v", evs)
	} else {
		for _, ev := range evs {
			if ev.Type != event.BotMessageReceipt || ev.Seq <= stop.Seq {
				t.Fatalf("startup emitted the wrong event: %+v", ev)
			}
		}
	}
	if evs := reconcile(); len(evs) != 0 {
		t.Fatalf("startup repair was not idempotent: %+v", evs)
	}
	check()
}

func TestBotStopSettlesOnlyPreStopUnsentRoutes(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	sup, lead := f.conv(""), f.project("p", "App")
	root := f.post(sup, UserMessage{Body: "work in App"})
	actor := Actor{Kind: ActorBot, ID: SupervisorID}
	rootSeq := f.message(sup.ID, root.MessageID).Seq
	delivered := f.post(lead, UserMessage{Body: "in the inbox"}).MessageID
	if err := f.DeliverInbox(f.ctx, "bot:"+lead.BotID); err != nil {
		t.Fatal(err)
	}
	f.write(func(w *store.Writer) error {
		brief, err := appendMessage(f.ctx, w, f.now(), lead, actor, event.MessagePayload{Content: "Delegate"}, event.BotMessageRoutedPayload{
			MessageID: "stop-brief", Kind: "delegate", Routes: []event.BotRoute{{Recipient: "bot:" + lead.BotID, Authority: "instruction"}},
		})
		if err != nil {
			return err
		}
		scope, _ := json.Marshal(Scope{Objects: []ObjectRef{{Type: ObjectProject, ID: "p"}}, Operations: []Operation{OpExecute}})
		return appendAt(w, f.now(), event.BotDelegationPut, participant(actor), lead.ThreadID, event.BotDelegationPayload{
			DelegationID: "stop-delegation", MessageID: brief.MessageID, Issuer: participant(actor), Assignee: "bot:" + lead.BotID,
			BotID: lead.BotID, ProjectID: "p", SourceKind: "user_grant", SourceSeq: rootSeq,
			Scope: scope, ExpiresAt: f.now().Add(time.Hour).UnixMilli(), Revision: 1, State: "active",
		})
	})
	queued := f.post(lead, UserMessage{Body: "not yet in inbox"}).MessageID
	check := func(id, state, reason string) {
		t.Helper()
		routes, err := f.Log.Store.BotMessageRoutes(f.ctx, id)
		if err != nil || len(routes) != 1 || routes[0].Receipt.State != state || routes[0].Receipt.Reason != reason {
			t.Fatalf("receipt for %s: %+v / %v, want %s %s", id, routes, err, state, reason)
		}
	}
	applyStop := func(w *store.Writer) error {
		_, err := f.AppendControl(f.ctx, w, ControlRequest{Actor: actor, Kind: KindStop, DelegationID: "stop-delegation", Body: "Stop"})
		return err
	}
	abort := errors.New("abort transaction")
	if _, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
		if err := applyStop(w); err != nil {
			return err
		}
		return abort
	}); !errors.Is(err, abort) {
		t.Fatal(err)
	}
	check(queued, "sending", "")
	f.write(applyStop)
	check(delivered, "delivered", "")
	check(queued, "undelivered", "stopped")
	later := f.post(lead, UserMessage{Body: "new request after stop"}).MessageID
	f.write(func(w *store.Writer) error { return w.ReconcileBotReceipts(f.now().UnixMilli()) })
	check(later, "sending", "")
	if err := f.DeliverInbox(f.ctx, "bot:"+lead.BotID); err != nil {
		t.Fatal(err)
	}
	check(later, "delivered", "")
	check(queued, "undelivered", "stopped")
	inbox, err := f.Log.Store.BotInbox(f.ctx, "bot:"+lead.BotID, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range inbox {
		if row.MessageID == queued || row.Receipt.State == "undelivered" {
			t.Fatalf("settled input became claimable: %+v", row)
		}
	}
}
