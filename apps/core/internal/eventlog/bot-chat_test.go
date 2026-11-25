package eventlog

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestEnableBotChatPublishesCommittedEventsInOrder(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	log := New(s, event.NewBus())
	if _, err := log.EnsureMainThread(ctx); err != nil {
		t.Fatal(err)
	}
	var seen int
	var previous int64
	stop := log.Listen(func(ev event.Event) {
		if !s.BotChatEnabled() || ev.Seq <= previous {
			t.Errorf("listener saw an uncommitted or out-of-order bot event: %s %d", ev.Type, ev.Seq)
		}
		if _, err := s.BotMainConversation(ctx, event.BotSupervisorID); err != nil {
			t.Errorf("incomplete backfill visible to listener: %v", err)
		}
		seen++
		previous = ev.Seq
	})
	defer stop()
	if err := log.EnableBotChat(ctx); err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("backfill published no events")
	}
	n := seen
	if err := log.EnableBotChat(ctx); err != nil || seen != n {
		t.Fatalf("second startup call repeated events: %d → %d: %v", n, seen, err)
	}
}

func TestBotAuditEventsNeverReachStreamAndDeltaIsEphemeral(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	log := New(s, event.NewBus())
	live, stop := log.Bus.Subscribe(32)
	defer stop()
	if err := log.EnableBotChat(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := s.BotMainConversation(ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	turn := event.New(event.BotTurnStarted, event.ActorSystem, c.ThreadID, event.BotTurnStartedPayload{
		ConversationID: c.ID, BotID: c.BotID, TurnNo: 1, Mode: "triage", InputSeq: 1,
		PermVersion: 1, BindingVersion: "test", IsAuto: true,
	})
	step := event.New(event.BotTurnStep, event.ActorSystem, c.ThreadID, event.BotTurnStepPayload{
		ConversationID: c.ID, TurnNo: 1, Ordinal: 0, Tool: "inbox_list", ArgsHash: "hash", State: "committed",
	})
	if _, err := log.Append(ctx, turn, step); err != nil {
		t.Fatal(err)
	}
	delta := event.New(event.BotMessageDelta, event.ActorSystem, c.ThreadID, event.BotMessageDeltaPayload{Text: "draft"})
	if _, err := log.Append(ctx, delta); err == nil {
		t.Fatal("stored an ephemeral delta")
	}
	log.Emit(turn) // internal types may not be emitted as temporary events either.
	log.Emit(delta)
	var liveTypes []event.Type
	for len(live) > 0 {
		ev := <-live
		if ev.Type.IsBot() && !ev.Type.BotPublic() {
			t.Fatalf("private type reached live stream: %s", ev.Type)
		}
		if ev.Type == event.BotMessageDelta && ev.Seq != 0 {
			t.Fatalf("delta advanced a live cursor: %d", ev.Seq)
		}
		liveTypes = append(liveTypes, ev.Type)
	}
	if !slices.Contains(liveTypes, event.BotMessageDelta) || !slices.Contains(liveTypes, event.BotTurnState) {
		t.Fatalf("missing public events: %v", liveTypes)
	}
	var replayTypes []event.Type
	var since int64
	for {
		page, err := s.EventsSince(ctx, since, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		replayTypes = append(replayTypes, page[0].Type)
		since = page[0].Seq
	}
	if !slices.Equal(replayTypes, liveTypes[:len(liveTypes)-1]) {
		t.Fatalf("live vs replay: %v vs %v", liveTypes, replayTypes)
	}
	audit, err := s.AuditEventsSince(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []event.Type{event.BotBackfilled, event.BotTurnStarted, event.BotTurnStep} {
		if !slices.ContainsFunc(audit, func(ev event.Event) bool { return ev.Type == typ }) {
			t.Fatalf("missing audit fact: %s", typ)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	off, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer off.Close()
	if replay, err := off.EventsSince(ctx, 0, 100); err != nil || slices.ContainsFunc(replay, func(ev event.Event) bool { return ev.Type.IsBot() }) {
		t.Fatalf("off-mode event replay contained bot facts: %+v %v", replay, err)
	}
}
