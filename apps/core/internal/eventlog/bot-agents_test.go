package eventlog

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestBotAgentsPublicStreamAndPrivateJournal(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	bus := event.NewBus()
	stream, unsubscribe := bus.Subscribe(16)
	defer unsubscribe()
	log := New(st, bus)
	if _, err := log.Write(ctx, (*store.Writer).EnableBotChat); err != nil {
		t.Fatal(err)
	}
	for len(stream) != 0 {
		<-stream
	}
	var private []event.Type
	stop := log.Listen(func(e event.Event) { private = append(private, e.Type) })
	defer stop()
	pool := store.PoolState{Binding: store.PoolBinding{PoolID: "pool", Source: store.PoolProvider, SourceRef: "hidden-slot", BindingRevision: 1},
		Configured: 1, Effective: 1}
	written, err := log.Write(ctx, func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		return w.PutQuotaPool(pool, 0)
	})
	if err != nil || len(written) != 2 || written[0].Type != event.BotAgentPoolPut || written[1].Type != event.BotQuotaChanged || written[0].Seq >= written[1].Seq {
		t.Fatalf("unexpected transaction: %+v %v", written, err)
	}
	if !slices.Equal(private, []event.Type{event.BotAgentPoolPut, event.BotQuotaChanged}) {
		t.Fatalf("internal listener missed the committed private fact: %v", private)
	}
	if len(stream) != 1 {
		t.Fatalf("live bus delivered %d records, want one public invalidation", len(stream))
	}
	live := <-stream
	if live.Seq != written[1].Seq || live.Type != event.BotQuotaChanged || strings.Contains(string(live.Payload), "hidden-slot") {
		t.Fatalf("unexpected public payload: %+v", live)
	}
	since := written[0].Seq - 1
	replay, err := st.EventsSince(ctx, since, 1)
	if err != nil || len(replay) != 1 || replay[0].Seq != live.Seq {
		t.Fatalf("private row consumed the public page limit: %+v %v", replay, err)
	}
	audit, err := st.AuditEventsSince(ctx, since, 1)
	if err != nil || len(audit) != 1 || audit[0].Seq != written[0].Seq {
		t.Fatalf("audit lost the private row: %+v %v", audit, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	parked, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer parked.Close()
	if _, _, err := parked.Write(ctx, (*store.Writer).EnableBotChat); err != nil {
		t.Fatal(err)
	}
	replay, err = parked.EventsSince(ctx, since, 10)
	if err != nil || slices.ContainsFunc(replay, func(e event.Event) bool { return e.Type.IsBotAgents() }) {
		t.Fatalf("P3 events replayed without opt-in: %+v %v", replay, err)
	}
	audit, err = parked.AuditEventsSince(ctx, since, 10)
	if err != nil || !slices.ContainsFunc(audit, func(e event.Event) bool { return e.Type == event.BotAgentPoolPut }) {
		t.Fatalf("parking discarded audit history: %+v %v", audit, err)
	}
}
