package nodehub

import (
	"context"
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/proto"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type approvalTodoFixture struct {
	*Hub
	t      *testing.T
	ctx    context.Context
	thread string
}

func newApprovalTodoFixture(t *testing.T, enabled bool) *approvalTodoFixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := eventlog.New(st, event.NewBus())
	h, err := New(log, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	thread, err := log.EnsureMainThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if enabled {
		if err := log.EnableBotChat(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return &approvalTodoFixture{Hub: h, ctx: ctx, thread: thread, t: t}
}

func (f *approvalTodoFixture) run() string {
	f.t.Helper()
	q := event.New(event.RunQueued, event.ActorSystem, f.thread, event.RunQueuedPayload{NodeID: "fixture", Agent: "agent", Kind: "general", Prompt: "fixture"})
	q.RunID = ids.New()
	started := event.New(event.RunStarted, event.ActorSystem, f.thread, event.RunStartedPayload{})
	started.RunID = q.RunID
	if _, err := f.log.Append(f.ctx, q, started); err != nil {
		f.t.Fatal(err)
	}
	return q.RunID
}

func (f *approvalTodoFixture) request(run, review string) (string, error) {
	id := ids.New()
	p := event.ApprovalRequestedPayload{ApprovalID: id, Title: "fixture approval", Review: review, Category: "exec-other",
		Options: []event.ApprovalOption{{OptionID: "yes", Kind: "allow_once"}, {OptionID: "no", Kind: "reject_once"}}}
	ev := event.New(event.ApprovalRequested, event.ActorSystem, f.thread, p)
	ev.RunID = run
	c := &nodeConn{hub: f.Hub}
	frame := proto.Frame{ID: ids.New()}
	if err := c.store(f.ctx, frame, ev); err != nil {
		return id, err
	}
	return id, c.store(f.ctx, frame, ev) // duplicate frames must not duplicate the todo
}

func (f *approvalTodoFixture) todo(id string, want int) {
	f.t.Helper()
	var n int
	err := f.log.Store.DB().QueryRow(`SELECT count(*) FROM bot_todos WHERE kind='access' AND source_id=? AND closed_at=0`, id).Scan(&n)
	if err != nil || n != want {
		f.t.Fatalf("open todo %s: got %d, want %d (%v)", id, n, want, err)
	}
}

func TestApprovalTodoLifecycle(t *testing.T) {
	f := newApprovalTodoFixture(t, true)
	for _, tc := range []struct {
		name, review, status string
		finish               func(*approvalTodoFixture, string, string) error
	}{
		{"user approved", "user", "decided", func(f *approvalTodoFixture, _, id string) error { return f.Decide(f.ctx, id, "yes", "") }},
		{"user refused", "user", "decided", func(f *approvalTodoFixture, _, id string) error { return f.Decide(f.ctx, id, "no", "") }},
		{"approver handled", "ai", "decided", func(f *approvalTodoFixture, _, id string) error {
			return f.DecideAs(f.ctx, id, "no", "", event.ActorApprover)
		}},
		{"escalation expires on pause", "ai", "expired", func(f *approvalTodoFixture, run, id string) error {
			if err := f.Escalate(f.ctx, id, "user decision required"); err != nil {
				return err
			}
			f.todo(id, 1)
			return f.Pause(f.ctx, run, "fixture pause", event.ActorUser)
		}},
		{"run ends", "user", "expired", func(f *approvalTodoFixture, run, _ string) error {
			ev := event.New(event.RunEnded, event.ActorSystem, f.thread, event.RunEndedPayload{Status: event.RunStatusFailed})
			ev.RunID = run
			return (&nodeConn{hub: f.Hub}).store(f.ctx, proto.Frame{ID: ids.New()}, ev)
		}},
		{"offline cancel", "user", "expired", func(f *approvalTodoFixture, run, _ string) error { return f.Cancel(f.ctx, run, "fixture cancel") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := *f
			f.t = t
			run := f.run()
			id, err := f.request(run, tc.review)
			if err != nil {
				t.Fatal(err)
			}
			if tc.review == "user" {
				f.todo(id, 1)
			} else {
				f.todo(id, 0)
			}
			if err := tc.finish(&f, run, id); err != nil {
				t.Fatal(err)
			}
			f.todo(id, 0)
			if a, err := f.log.Store.Approval(f.ctx, id); err != nil || a.Status != tc.status {
				t.Fatalf("approval status %q, want %q (%v)", a.Status, tc.status, err)
			}
		})
	}
}

func TestApprovalTodoFailureRollsBackApproval(t *testing.T) {
	f := newApprovalTodoFixture(t, true)
	run := f.run()
	_, err := f.log.Store.DB().Exec(`CREATE TRIGGER break_todo BEFORE INSERT ON bot_todos BEGIN SELECT RAISE(ABORT, 'fixture todo error'); END`)
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.request(run, "user")
	if err == nil {
		t.Fatal("expected todo projection failure")
	}
	if _, err := f.log.Store.Approval(f.ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("approval was not rolled back: %v", err)
	}
}

func TestFlagOffApprovalDoesNotWriteBotTodos(t *testing.T) {
	f := newApprovalTodoFixture(t, false)
	run := f.run()
	id, err := f.request(run, "user")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Decide(f.ctx, id, "yes", ""); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.log.Store.DB().QueryRow(`SELECT count(*) FROM events WHERE type LIKE 'bot.%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("flag off wrote %d bot events (%v)", n, err)
	}
}
