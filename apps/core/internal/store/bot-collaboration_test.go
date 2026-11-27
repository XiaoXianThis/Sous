package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type collaborationFixture struct {
	t *testing.T
	*Store
	a, b Bot
	c    Collaboration
	now  time.Time
}

func newCollaborationFixture(t *testing.T) collaborationFixture {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	botAppend(t, s, botThread("main", "main", "", "", 1), botProject("a"), botProject("b"))
	botWrite(t, s, (*Writer).EnableBotChat)
	a, _ := botConv(t, s, "a")
	b, _ := botConv(t, s, "b")
	f := collaborationFixture{t: t, Store: s, a: a, b: b, now: time.Unix(1700000000, 0)}
	botWrite(t, s, func(w *Writer) error { f.c, err = w.CreateCollaboration(a.ID, b.ID, "fixture", f.now); return err })
	return f
}
func (f collaborationFixture) write(fn func(*Writer) error) { f.t.Helper(); botWrite(f.t, f.Store, fn) }
func (f collaborationFixture) reject(want error, fn func(*Writer) error) {
	f.t.Helper()
	_, _, err := f.Write(context.Background(), fn)
	if !errors.Is(err, want) {
		f.t.Fatalf("got %v; want %v", err, want)
	}
}
func (f collaborationFixture) send(body, intent, priority, key, supersedes string, ttl time.Duration) CollaborationMessage {
	f.t.Helper()
	var m CollaborationMessage
	f.write(func(w *Writer) error {
		var err error
		m, _, err = w.SendCollaboration(f.a.ID, CollaborationSend{CollaborationID: f.c.ID, Recipient: f.b.ID, Body: body, Intent: intent, Priority: priority, MergeKey: key, Supersedes: supersedes, TTL: ttl, Summary: "Short separate summary. Discard this sentence."}, f.now)
		return err
	})
	return m
}
func TestCollaborationQueueAuthorityReplacementExpiryAndPrivacy(t *testing.T) {
	f := newCollaborationFixture(t)
	first := f.send("secret body one", "tell", "normal", "topic", "", 0)
	second := f.send("secret body two", "ask", "low", "topic", "", 0)
	third := f.send("secret body three", "tell", "interrupt", "", second.ID, 0)
	expired := f.send("this must expire", "tell", "normal", "", "", time.Second)
	if first.ExpiresAt != f.now.Add(30*time.Minute).UnixMilli() || second.ExpiresAt != f.now.Add(2*time.Hour).UnixMilli() {
		t.Fatalf("wrong TTL: %+v %+v", first, second)
	}
	f.write(func(w *Writer) error {
		m, dup, err := w.SendCollaboration(f.a.ID, CollaborationSend{CollaborationID: f.c.ID, Recipient: f.b.ID, Intent: "tell", Body: "  secret  body three "}, f.now)
		if err != nil {
			return err
		}
		if !dup || m.ID != third.ID {
			t.Fatalf("dedup %+v %v", m, dup)
		}
		return nil
	})
	for _, intent := range []string{"steer", "delegate", "stop", "progress"} {
		f.reject(ErrCollaborationInvalid, func(w *Writer) error {
			_, _, err := w.SendCollaboration(f.a.ID, CollaborationSend{CollaborationID: f.c.ID, Recipient: f.b.ID, Body: "no", Intent: intent}, f.now)
			return err
		})
	}
	f.reject(ErrCollaborationDenied, func(w *Writer) error {
		_, err := w.CollaborationMessageForParticipant(event.BotSupervisorID, third.ID)
		return err
	})
	f.reject(ErrCollaborationDenied, func(w *Writer) error {
		_, _, err := w.SendCollaboration(f.b.ID, CollaborationSend{CollaborationID: f.c.ID, Recipient: f.a.ID, Intent: "tell", Body: "opposite", Supersedes: third.ID}, f.now)
		return err
	})
	f.write(func(w *Writer) error {
		q, err := w.ClaimCollaborationTurn(f.c.ID, f.b.ID, "test-turn", f.now.Add(time.Second), 0)
		if err != nil {
			return err
		}
		if q.Total != 4 || len(q.Pending) != 1 || q.Pending[0].ID != third.ID || q.Pending[0].Ref != third.ID || q.Pending[0].Authority != "data" || q.Pending[0].Actor != f.a.ID || q.Pending[0].Body != "" || !slices.Equal(q.Expired, []string{expired.ID}) || !slices.Equal(q.Superseded, []string{first.ID, second.ID}) {
			t.Fatalf("bad queue summary: %+v", q)
		}
		return w.FinishCollaborationTurn("test-turn", "worked", true, false, f.now)
	})
	q, err := f.CollaborationQueue(context.Background(), f.b.ID, f.now.Add(time.Second))
	if err != nil || q.Total != 0 {
		t.Fatalf("queue replayed: %+v %v", q, err)
	}
	summaries, err := f.CollaborationSummaries(context.Background(), 0, 50)
	if err != nil || len(summaries) != 4 {
		t.Fatalf("summaries: %+v %v", summaries, err)
	}
	for _, m := range summaries {
		if m.Body != "" || strings.Contains(m.Summary, "secret body") || m.Summary != "Short separate summary." {
			t.Fatalf("summary disclosure: %+v", m)
		}
	}
	f.write(func(w *Writer) error { return w.CloseCollaboration(f.c.ID, f.a.ID, f.now) })
	f.reject(ErrCollaborationClosed, func(w *Writer) error {
		_, _, err := w.SendCollaboration(f.a.ID, CollaborationSend{CollaborationID: f.c.ID, Recipient: f.b.ID, Body: "after close", Intent: "tell"}, f.now)
		return err
	})
}

func TestCollaborationQueueCapDropsOldestLow(t *testing.T) {
	f := newCollaborationFixture(t)
	low := f.send("oldest low", "tell", "low", "", "", 0)
	for i := 1; i < CollaborationQueueLimit; i++ {
		f.send(fmt.Sprint("item ", i), "tell", "normal", "", "", 0)
	}
	f.send("one more", "tell", "interrupt", "", "", 0)
	q, err := f.CollaborationQueue(context.Background(), f.b.ID, f.now)
	if err != nil || len(q.Pending) != 50 || !slices.Equal(q.Dropped, []string{low.ID}) || q.Pending[0].Priority != "interrupt" {
		t.Fatalf("cap: %+v %v", q, err)
	}
	f.reject(ErrCollaborationQueueFull, func(w *Writer) error {
		_, _, err := w.SendCollaboration(f.a.ID, CollaborationSend{CollaborationID: f.c.ID, Recipient: f.b.ID, Body: "refused", Intent: "tell"}, f.now)
		return err
	})
	evs, err := f.CollaborationEvents(context.Background(), f.c.ID, 0)
	if err != nil || !slices.ContainsFunc(evs, func(e event.Event) bool {
		var c CollaborationChange
		return e.Decode(&c) == nil && c.Reason == "dropped" && c.MessageID == low.ID
	}) {
		t.Fatalf("missing drop event: %v", err)
	}
}

func TestCollaborationTurnBudgets(t *testing.T) {
	for _, tc := range []struct {
		name, stop string
		n          int
		progress   bool
	}{{"pair", "pair_turn_limit", 12, true}, {"stall", "no_progress", 3, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCollaborationFixture(t)
			for i := 0; i < tc.n; i++ {
				f.send(fmt.Sprint("turn ", i), "tell", "normal", "", "", 0)
				id := fmt.Sprint("turn-", i)
				f.write(func(w *Writer) error {
					if _, err := w.ClaimCollaborationTurn(f.c.ID, f.b.ID, id, f.now, 0); err != nil {
						return err
					}
					return w.FinishCollaborationTurn(id, "", tc.progress, false, f.now)
				})
			}
			c, err := f.Collaboration(context.Background(), f.c.ID)
			if err != nil || !c.ReadOnly || c.Rounds != tc.n || c.StopReason != tc.stop {
				t.Fatalf("ended: %+v %v", c, err)
			}
		})
	}
	t.Run("rolling limit", func(t *testing.T) {
		f := newCollaborationFixture(t)
		f.send("first", "tell", "normal", "", "", 0)
		f.write(func(w *Writer) error {
			if _, err := w.ClaimCollaborationTurn(f.c.ID, f.b.ID, "first", f.now, 1); err != nil {
				return err
			}
			return w.FinishCollaborationTurn("first", "", false, true, f.now)
		})
		f.send("second", "tell", "normal", "", "", 2*time.Hour)
		f.reject(ErrCollaborationBudget, func(w *Writer) error {
			_, err := w.ClaimCollaborationTurn(f.c.ID, f.b.ID, "next", f.now.Add(time.Hour-time.Millisecond), 1)
			return err
		})
		f.write(func(w *Writer) error {
			_, err := w.ClaimCollaborationTurn(f.c.ID, f.b.ID, "next", f.now.Add(time.Hour), 1)
			return err
		})
	})
}

func TestCollaborationQuestionDeadlinesAndTaskSubscription(t *testing.T) {
	f := newCollaborationFixture(t)
	_, c := botConv(t, f.Store, "b")
	f.write(func(w *Writer) error {
		q, err := w.BeginCollaborationQuestion("child-question", c, "", "agent:child", true, f.now)
		if err == nil && (q.Holder != f.b.ID || q.HolderLayer != "lead" || *q.Deadline != f.now.Add(10*time.Minute).UnixMilli()) {
			t.Fatalf("lead holder %+v", q)
		}
		return err
	})
	f.reject(ErrCollaborationInvalid, func(w *Writer) error {
		_, err := w.EscalateCollaborationQuestion("child-question", "", true, f.now.Add(10*time.Minute-time.Millisecond))
		return err
	})
	f.write(func(w *Writer) error {
		q, err := w.EscalateCollaborationQuestion("child-question", "", true, f.now.Add(10*time.Minute))
		if err == nil && (q.HolderLayer != "supervisor" || *q.Deadline != f.now.Add(40*time.Minute).UnixMilli()) {
			t.Fatalf("supervisor holder %+v", q)
		}
		return err
	})
	f.reject(ErrCollaborationInvalid, func(w *Writer) error {
		_, err := w.EscalateCollaborationQuestion("child-question", "", true, f.now.Add(40*time.Minute-time.Millisecond))
		return err
	})
	f.write(func(w *Writer) error {
		q, err := w.EscalateCollaborationQuestion("child-question", "", true, f.now.Add(40*time.Minute))
		if err == nil && (q.HolderLayer != "user" || q.Deadline != nil) {
			t.Fatalf("user holder %+v", q)
		}
		return err
	})
	f.reject(ErrCollaborationDenied, func(w *Writer) error {
		_, err := w.EscalateCollaborationQuestion("child-question", "", true, f.now.Add(time.Hour))
		return err
	})
	es, err := f.CollaborationQuestionEvents(context.Background(), c.ThreadID)
	if err != nil || len(es) != 2 || es[0].FromLayer != "lead" || es[0].ToLayer != "supervisor" || es[0].WaitedMinutes != 10 || es[1].WaitedMinutes != 30 {
		t.Fatalf("events: %+v %v", es, err)
	}
	for _, task := range []string{"done", "later"} {
		status := event.TaskPlanned
		if task == "done" {
			status = event.TaskDone
		}
		e := event.New(event.TaskCreated, event.ActorSystem, c.ThreadID, event.TaskCreatedPayload{Title: task, Kind: event.TaskKindCode, Status: status, ProjectID: "b"})
		e.TaskID = task
		botAppend(t, f.Store, e)
	}
	f.reject(ErrCollaborationDenied, func(w *Writer) error { _, err := w.SubscribeCollaborationTask(f.a.ID, "done", f.now); return err })
	f.write(func(w *Writer) error {
		done, err := w.SubscribeCollaborationTask(f.b.ID, "done", f.now)
		if err != nil {
			return err
		}
		if !done {
			t.Fatal("already completed task did not wake")
		}
		done, err = w.SubscribeCollaborationTask(f.b.ID, "later", f.now)
		if done {
			t.Fatal("unfinished task woke")
		}
		return err
	})
	e := event.New(event.TaskStatus, event.ActorSystem, c.ThreadID, event.TaskStatusPayload{From: event.TaskPlanned, To: event.TaskDone})
	e.TaskID = "later"
	botAppend(t, f.Store, e)
	f.write(func(w *Writer) error {
		ready, err := w.ReadyCollaborationTaskWakes(f.now)
		if err != nil {
			return err
		}
		if !slices.Equal(ready, []CollaborationTaskWake{{BotID: f.b.ID, TaskID: "later"}}) {
			t.Fatalf("wakes %+v", ready)
		}
		return nil
	})
	f.write(func(w *Writer) error {
		ready, err := w.ReadyCollaborationTaskWakes(f.now)
		if len(ready) != 0 {
			t.Fatalf("duplicate wake %+v", ready)
		}
		return err
	})
}

func TestCollaborationMigrationPreservesLegacyMeeting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range append(append([]string{}, migrations[:40]...), `CREATE TABLE schema_version(version INTEGER NOT NULL); INSERT INTO schema_version VALUES(40);
 INSERT INTO threads(id,title,kind,created_at,updated_at,meeting_topic) VALUES('meeting','title','meeting',100,200,'historic topic');
 INSERT INTO messages(id,thread_id,role,content,event_seq,created_at) VALUES('historic','meeting','user','old body',1,101);`) {
		if _, err := db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.Collaboration(context.Background(), "legacy-meeting:meeting")
	if err != nil || !c.ReadOnly || c.Topic != "historic topic" || c.LegacyThreadID != "meeting" || *c.EndedAt != 200 {
		t.Fatalf("legacy projection: %+v %v", c, err)
	}
	m, err := s.MessageByID(context.Background(), "historic")
	if err != nil || m.Content != "old body" {
		t.Fatalf("legacy body: %+v %v", m, err)
	}
}

func TestCollaborationUserStopAndHourlyPauseAreDistinct(t *testing.T) {
	f := newCollaborationFixture(t)
	f.send("first", "tell", "normal", "", "", 0)
	f.write(func(w *Writer) error {
		if _, err := w.ClaimCollaborationTurn(f.c.ID, f.b.ID, "initial", f.now, 1); err != nil {
			return err
		}
		return w.FinishCollaborationTurn("initial", "", false, true, f.now)
	})
	f.send("waiting", "tell", "normal", "", "", 2*time.Hour)
	f.write(func(w *Writer) error { return w.ReconcileCollaborationPauses(f.now, 1) })
	check := func(id string) Collaboration {
		t.Helper()
		c, err := f.Collaboration(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := check(f.c.ID); c.ReadOnly || c.PausedReason != "hourly_quota" || c.ResumeAt == nil || *c.ResumeAt != f.now.Add(time.Hour).UnixMilli() {
		t.Fatalf("pause: %+v", c)
	}
	before := f.now.Add(time.Hour - time.Millisecond)
	f.write(func(w *Writer) error { return w.ReconcileCollaborationPauses(before, 1) })
	if c := check(f.c.ID); c.PausedReason != "hourly_quota" || c.ResumeAt == nil || *c.ResumeAt != f.now.Add(time.Hour).UnixMilli() {
		t.Fatalf("resumed before the rolling hour elapsed: %+v", c)
	}
	f.write(func(w *Writer) error { return w.ReconcileCollaborationPauses(f.now.Add(time.Hour), 1) })
	if c := check(f.c.ID); c.ReadOnly || c.PausedReason != "" || c.ResumeAt != nil {
		t.Fatalf("resume: %+v", c)
	}
	var closed string
	f.write(func(w *Writer) error {
		c, err := w.CreateCollaboration(f.a.ID, f.b.ID, "closed already", f.now)
		if err != nil {
			return err
		}
		closed = c.ID
		return w.CloseCollaboration(c.ID, f.a.ID, f.now)
	})
	f.write(func(w *Writer) error { return w.StopBotCollaborations(f.a.ID, f.now) })
	if c := check(f.c.ID); !c.ReadOnly || c.StopReason != "user_stopped" {
		t.Fatalf("stop: %+v", c)
	}
	if c := check(closed); !c.ReadOnly || c.StopReason != "closed" {
		t.Fatalf("stop rewrote earlier reason: %+v", c)
	}
	evs := botWrite(t, f.Store, func(w *Writer) error { return w.StopBotCollaborations(f.a.ID, f.now.Add(2*time.Hour)) })
	if len(evs) != 0 {
		t.Fatalf("stop was not idempotent: %+v", evs)
	}
}

func TestStopCollaborationClosesPausedSessionExactlyOnce(t *testing.T) {
	f := newCollaborationFixture(t)
	f.send("first", "tell", "normal", "", "", 0)
	f.write(func(w *Writer) error {
		if _, err := w.ClaimCollaborationTurn(f.c.ID, f.b.ID, "initial", f.now, 1); err != nil {
			return err
		}
		return w.FinishCollaborationTurn("initial", "", false, true, f.now)
	})
	f.send("waiting", "tell", "normal", "", "", 2*time.Hour)
	f.write(func(w *Writer) error { return w.ReconcileCollaborationPauses(f.now, 1) })
	paused, err := f.Collaboration(context.Background(), f.c.ID)
	if err != nil || paused.ReadOnly || paused.ResumeAt == nil {
		t.Fatalf("expected paused session: %+v %v", paused, err)
	}
	stop := func(now time.Time) func(*Writer) error {
		return func(w *Writer) error {
			c, err := w.StopCollaboration(f.c.ID, now)
			if err != nil {
				return err
			}
			if !c.ReadOnly || c.StopReason != "user_stopped" || c.EndedAt == nil || *c.EndedAt != f.now.UnixMilli() || c.ResumeAt != nil || c.PausedReason != "" {
				t.Fatalf("terminal state: %+v", c)
			}
			return nil
		}
	}
	events := botWrite(t, f.Store, stop(f.now))
	if len(events) != 3 || events[0].Type != event.BotCollaborationChanged || events[1].Type != event.BotCollaborationQueueChanged || events[2].Type != event.BotCollaborationQueueChanged {
		t.Fatalf("expected one collaboration and two queue refreshes: %+v", events)
	}
	if events := botWrite(t, f.Store, stop(f.now.Add(time.Hour))); len(events) != 0 {
		t.Fatalf("repeated stop emitted events: %+v", events)
	}
}

func TestCollaborationSummaryCannotEchoWholeBody(t *testing.T) {
	if got := collaborationSummary("Summary: THE   PRIVATE BODY", "The private body"); got != "有一条平级协作消息" {
		t.Fatalf("forwarded original body as summary: %q", got)
	}
}
