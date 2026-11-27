package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type collaborationModel struct {
	run atomic.Pointer[collaborationScenario]
}
type collaborationScenario struct {
	f                                                    botE2EHub
	a, b                                                 store.Bot
	left, right                                          store.Conversation
	exchange, cycle, quiet, interrupt, userStop          string
	sequence                                             atomic.Int32
	summary                                              atomic.Bool
	supervisorSafe                                       atomic.Bool
	woke                                                 atomic.Bool
	peerStarted, peerCanceled, userStarted, userCanceled chan struct{}
}

func (*collaborationModel) Name() string { return "scripted-collaboration" }
func collaborationCalls(name string, args ...any) provider.Response {
	parts := make([]provider.Part, 0, len(args))
	for i, x := range args {
		raw, _ := json.Marshal(x)
		parts = append(parts, provider.Part{ToolCall: &provider.ToolCall{ID: fmt.Sprintf("p4-%d", i), Name: name, Args: raw}})
	}
	return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: parts}}
}
func (s *collaborationModel) Stream(ctx context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	v := s.run.Load()
	silent := func() (provider.Response, error) { return collaborationCalls("stay_silent", map[string]string{}), nil }
	if v == nil || len(req.Messages) == 0 {
		return silent()
	}
	last := req.Messages[len(req.Messages)-1]
	var all strings.Builder
	for _, m := range req.Messages {
		all.WriteString(m.PlainText())
		all.WriteByte('\n')
	}
	tail := last.PlainText()
	if strings.Contains(all.String(), "订阅的任务已完成：p4-dependency") {
		v.woke.Store(true)
	}
	if last.Role == provider.RoleTool {
		for _, part := range last.Parts {
			if x := part.ToolResult; x != nil && x.IsError {
				return provider.Response{}, errors.New("scripted collaboration tool was refused: " + x.Content)
			}
		}
		return silent()
	}
	to := v.b.ID
	if req.SessionID == v.right.ID {
		to = v.a.ID
	}
	send := func(cid, intent, priority, body, summary string) map[string]any {
		return map[string]any{"collaboration_id": cid, "to": "bot:" + to, "intent": intent, "priority": priority, "body": body, "summary": summary}
	}
	if req.SessionID == v.left.ID {
		// These markers are exact current instructions; old user messages are
		// visible as history but must not repeat the initial action.
		switch {
		case strings.Contains(tail, "collaboration_queue"):
		case strings.Contains(all.String(), "P4_EXCHANGE") && v.sequence.CompareAndSwap(0, 1):
			first := send(v.exchange, "tell", "low", "peer-private-old", "Previous item")
			first["merge_key"] = "subject"
			second := send(v.exchange, "tell", "normal", "peer-private-latest", "Latest item")
			second["merge_key"] = "subject"
			expiry := send(v.exchange, "tell", "normal", "peer-private-expired", "Expired item")
			expiry["ttl_seconds"] = 1
			return collaborationCalls("collaboration_send", first, second, expiry, send(v.exchange, "ask", "normal", "peer-private-question body", "Check the acceptance result")), nil
		case strings.Contains(all.String(), "P4_SUBSCRIBE") && v.sequence.CompareAndSwap(1, 2):
			return collaborationCalls("collaboration_subscribe", map[string]string{"task_id": "p4-dependency"}), nil
		case strings.Contains(all.String(), "P4_INTERRUPT") && v.sequence.CompareAndSwap(2, 3):
			return collaborationCalls("collaboration_send", send(v.interrupt, "tell", "interrupt", "Peer asks to narrow the coordination scope", "Narrow the scope")), nil
		}
	}
	if req.SessionID != v.left.ID && req.SessionID != v.right.ID && strings.Contains(tail, "collaboration_summary") {
		if strings.Contains(all.String(), "peer-private-") {
			return provider.Response{}, errors.New("supervisor received the full peer body")
		}
		v.supervisorSafe.Store(strings.Contains(tail, "Check the acceptance result"))
	}
	if !strings.Contains(tail, "collaboration_queue") {
		return silent()
	}
	switch {
	case strings.Contains(tail, v.exchange) && req.SessionID == v.right.ID:
		if strings.Contains(tail, "1 过期，1 被替代") && !strings.Contains(tail, "peer-private-") && !strings.Contains(tail, "Expired item") && !strings.Contains(tail, "Previous item") {
			v.summary.Store(true)
		}
		rows, err := v.f.Store.CollaborationMessages(ctx, v.exchange, 0)
		if err != nil {
			return provider.Response{}, err
		}
		for _, m := range rows {
			if m.Intent == "ask" {
				return collaborationCalls("collaboration_answer", map[string]string{"ref": m.ID, "body": "Acceptance passed; peer-only evidence below"}), nil
			}
		}
		return provider.Response{}, errors.New("question was missing from the peer session")
	case strings.Contains(tail, v.cycle):
		n := v.sequence.Add(1)
		return collaborationCalls("collaboration_send", send(v.cycle, "tell", "interrupt", fmt.Sprintf("Distinct turn evidence %d", n), fmt.Sprintf("Cycle %d", n))), nil
	case strings.Contains(tail, v.interrupt) && strings.Contains(tail, "Block this peer turn"):
		close(v.peerStarted)
		<-ctx.Done()
		close(v.peerCanceled)
		return provider.Response{}, ctx.Err()
	case strings.Contains(tail, v.userStop) && strings.Contains(tail, "Block until user stops"):
		close(v.userStarted)
		<-ctx.Done()
		close(v.userCanceled)
		return provider.Response{}, ctx.Err()
	}
	return silent()
}

func waitP4(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(18 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

func TestDesktopBotCollaborationCoreE2E(t *testing.T) {
	model := &collaborationModel{}
	f := newBotE2EHubWithTimeout(t, 45*time.Second, model, nil, nil)
	ctx := f.ctx
	a, err := f.Store.BotForProject(ctx, "project-one")
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Store.BotForProject(ctx, "project-two")
	if err != nil {
		t.Fatal(err)
	}
	right, err := f.Store.BotMainConversation(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	v := &collaborationScenario{f: f, a: a, b: b, left: f.lead, right: right, peerStarted: make(chan struct{}), peerCanceled: make(chan struct{}), userStarted: make(chan struct{}), userCanceled: make(chan struct{})}
	router := &botchat.Router{Log: f.Log}
	write := func(fn func(*store.Writer) error) {
		t.Helper()
		if _, err := f.Log.Write(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(w *store.Writer) error {
		for label, target := range map[string]*string{"exchange": &v.exchange, "cycle": &v.cycle, "quiet": &v.quiet, "interrupt": &v.interrupt, "user-stop": &v.userStop} {
			c, err := w.CreateCollaboration(a.ID, b.ID, label, time.Now())
			if err != nil {
				return err
			}
			*target = c.ID
		}
		return nil
	})
	model.run.Store(v)
	post := func(cid, id, body string) {
		t.Helper()
		payload, _ := json.Marshal(botchat.UserMessage{ClientMessageID: id, Body: body})
		f.call(http.MethodPost, "/api/v1/conversations/"+cid+"/messages", string(payload), 202, nil)
	}
	peer := func(w *store.Writer, cid, body, summary, priority string) error {
		_, _, err := router.RunCollaborationTool(ctx, w, a, &botchat.CollaborationSendArgs{ID: cid, To: b.ID, Intent: "tell", Body: body, Summary: summary, Priority: priority}, true)
		return err
	}
	get := func(id string) store.Collaboration {
		t.Helper()
		c, err := f.Store.Collaboration(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	post(v.left.ID, "p4-exchange", "P4_EXCHANGE")
	waitP4(t, "two-way tell/ask and answer", func() bool {
		ms, err := f.Store.CollaborationMessages(ctx, v.exchange, 0)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(ms, func(m store.CollaborationMessage) bool {
			return m.Sender == b.ID && strings.HasPrefix(m.Body, "Acceptance passed")
		})
	})
	if !v.summary.Load() {
		t.Fatal("recipient did not get a compact summary excluding superseded, expired and raw peer text")
	}
	var rawItem string
	if err := f.Store.DB().QueryRowContext(ctx, `SELECT json_extract(snapshot,'$.collaboration_inbox_item') FROM bot_turns WHERE bot_id=? AND json_extract(snapshot,'$.collaboration')=? ORDER BY turn_no LIMIT 1`, b.ID, v.exchange).Scan(&rawItem); err != nil {
		t.Fatal(err)
	}
	var item store.InboxItem
	if err := json.Unmarshal([]byte(rawItem), &item); err != nil || item.Authority != "data" || item.Actor != "system" || item.Intent != "collaboration_queue" || item.Ref == "" || !strings.Contains(item.Body, "1 过期，1 被替代") || strings.Contains(item.Body, "peer-private-") {
		t.Fatalf("Hub checkpoint does not carry a single trusted queue item: %+v (%v)", item, err)
	}

	var detail struct {
		Collaboration store.Collaboration
		Messages      []store.CollaborationMessage
		Events        []event.Event
	}
	f.call(http.MethodGet, "/api/v1/bot/collaborations/"+v.exchange, "", 200, &detail)
	if len(detail.Messages) != 5 || len(detail.Events) < 5 || detail.Collaboration.ID != v.exchange {
		t.Fatalf("HTTP detail: %+v", detail)
	}
	var sawQueue bool
	for !sawQueue {
		_, raw, err := f.ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		if json.Unmarshal(raw, &ev) != nil || ev.Type != event.BotCollaborationQueueChanged {
			continue
		}
		var change store.CollaborationChange
		if ev.Decode(&change) == nil && change.CollaborationID == v.exchange && change.Reason == "superseded" {
			if strings.Contains(string(raw), "peer-private-") {
				t.Fatal("peer body leaked in collaboration WS event")
			}
			sawQueue = true
		}
	}

	sup, err := f.Store.BotMainConversation(ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	post(sup.ID, "p4-supervisor", "Observe collaboration summary")
	waitP4(t, "supervisor gets summary only", v.supervisorSafe.Load)

	task := event.New(event.TaskCreated, event.ActorSystem, v.left.ThreadID, event.TaskCreatedPayload{ProjectID: "project-one", Title: "Dependency", Kind: event.TaskKindCode, Status: event.TaskPlanned})
	task.TaskID = "p4-dependency"
	if _, err := f.Log.Append(ctx, task); err != nil {
		t.Fatal(err)
	}
	post(v.left.ID, "p4-subscribe", "P4_SUBSCRIBE")
	waitP4(t, "dependency subscription recorded", func() bool {
		var n int
		err := f.Store.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_collaboration_subscriptions WHERE task_id=?`, task.TaskID).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
	done := event.New(event.TaskStatus, event.ActorSystem, v.left.ThreadID, event.TaskStatusPayload{From: event.TaskPlanned, To: event.TaskDone})
	done.TaskID = task.TaskID
	if _, err := f.Log.Append(ctx, done); err != nil {
		t.Fatal(err)
	}
	waitP4(t, "task event wakes subscriber", v.woke.Load)

	write(func(w *store.Writer) error {
		return peer(w, v.interrupt, "long collaboration request", "Block this peer turn", "interrupt")
	})
	waitP4(t, "peer stream entered", func() bool {
		select {
		case <-v.peerStarted:
			return true
		default:
			return false
		}
	})
	post(v.left.ID, "p4-interrupt", "P4_INTERRUPT")
	waitP4(t, "interrupt canceled exact peer generation", func() bool {
		select {
		case <-v.peerCanceled:
			return true
		default:
			return false
		}
	})

	write(func(w *store.Writer) error {
		return peer(w, v.cycle, "first cycle turn", "Start pair limit cycle", "interrupt")
	})
	waitP4(t, "12 turn hard stop", func() bool { return get(v.cycle).ReadOnly })
	if c := get(v.cycle); c.Rounds != 12 || c.StopReason != "pair_turn_limit" {
		t.Fatalf("pair cap: %+v", c)
	}
	for i := 1; i <= 3; i++ {
		write(func(w *store.Writer) error {
			return peer(w, v.quiet, fmt.Sprintf("quiet request %d", i), "No response needed", "interrupt")
		})
		waitP4(t, "quiet round completed", func() bool {
			c := get(v.quiet)
			return c.Rounds == i && (i == 3 && c.ReadOnly || i < 3 && c.NoProgress == i)
		})
	}
	if c := get(v.quiet); c.StopReason != "no_progress" {
		t.Fatalf("stall: %+v", c)
	}

	write(func(w *store.Writer) error {
		return peer(w, v.userStop, "waiting for authenticated control", "Block until user stops", "interrupt")
	})
	waitP4(t, "user-stop target active", func() bool {
		select {
		case <-v.userStarted:
			return true
		default:
			return false
		}
	})
	turn, err := f.Store.ActiveBotTurn(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(botchat.UserMessage{ClientMessageID: "p4-user-stop", Kind: botchat.KindStop, Body: "Stop coordination", ExpectedTurnNo: turn.TurnNo})
	f.call(http.MethodPost, "/api/v1/conversations/"+right.ID+"/messages", string(body), 202, nil)
	waitP4(t, "user control canceled exact generation", func() bool {
		select {
		case <-v.userCanceled:
			return true
		default:
			return false
		}
	})
	if c := get(v.userStop); !c.ReadOnly || c.StopReason != "user_stopped" {
		t.Fatalf("user stop did not close collaboration: %+v", c)
	}
	if c := get(v.cycle); c.StopReason != "pair_turn_limit" {
		t.Fatalf("user stop rewrote terminal reason: %+v", c)
	}

	var capID string
	write(func(w *store.Writer) error {
		c, err := w.CreateCollaboration(a.ID, b.ID, "overflow", time.Now())
		if err != nil {
			return err
		}
		capID = c.ID
		for i := 0; i < 51; i++ {
			priority := "normal"
			if i == 0 {
				priority = "low"
			}
			if err := peer(w, c.ID, fmt.Sprintf("distinct payload %d", i), fmt.Sprintf("queue %d", i), priority); err != nil {
				return err
			}
		}
		return nil
	})
	ms, err := f.Store.CollaborationMessages(ctx, capID, 0)
	if err != nil || len(ms) != 51 || ms[0].State != "dropped" {
		t.Fatalf("queue exceeded cap or removed wrong item: %d %v", len(ms), err)
	}
}
