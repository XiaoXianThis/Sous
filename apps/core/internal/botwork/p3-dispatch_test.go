package botwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

func TestP3DispatcherGatesOrderBeforeCanonicalDecodeAndChecksLiveTurn(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := eventlog.New(st, event.NewBus())
	if _, err := log.EnsureMainThread(ctx); err != nil {
		t.Fatal(err)
	}
	if err := log.EnableBotChat(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "p", Name: "Project"})); err != nil {
		t.Fatal(err)
	}
	bot, err := st.BotForProject(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	main, err := st.BotMainConversation(ctx, bot.ID)
	if err != nil {
		t.Fatal(err)
	}
	r := &botchat.Router{Log: log} // Ordering must not require a runtime profile.
	input, err := r.PostUser(ctx, main.ID, botchat.UserMessage{ClientMessageID: "root", Body: "review tasks"})
	if err != nil {
		t.Fatal(err)
	}
	turn := supervisor.BotTurnContext{Conversation: main, TurnNo: 1, InputSeq: input.Seq, Authorization: botchat.Turn{
		Mode: botchat.ModeChat, BotID: bot.ID, ProjectID: "p", Generation: input.Seq, PermVersion: bot.PermVersion, DirectoryEpoch: autowork.BotDirectoryEpoch("epoch"),
	}}
	_, err = log.Write(ctx, func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		// Seed the same legacy directory grant row that AutoWork's registrar writes.
		if _, err := w.Tx().ExecContext(ctx, `INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES('p',?,'fixture','model','epoch',0)`, t.TempDir()); err != nil {
			return err
		}
		_, err := w.Append(event.New(event.BotTurnStarted, event.ActorSystem, main.ThreadID, event.BotTurnStartedPayload{
			ConversationID: main.ID, TurnNo: turn.TurnNo, BotID: bot.ID, Mode: string(botchat.ModeChat),
			InputSeq: input.Seq, PermVersion: bot.PermVersion, BindingVersion: "fixture",
		}))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	enabled, checks := false, 0
	dispatch := NewP3Dispatcher(P3DispatcherOptions{Router: r, Enabled: func() bool { return enabled }, Permissions: func(_ context.Context, row store.Bot) (botchat.BotPerms, error) {
		checks++
		return botchat.BotPerms{BotID: row.ID, ProjectID: row.ProjectID, Version: row.PermVersion, Active: true, Projects: []string{"p"}, Operations: []botchat.Operation{botchat.OpExecute}}, nil
	}})
	invalid := provider.ToolCall{Name: "order_delivery", Args: json.RawMessage(`{"task_id":"task","queue_version":1,"after_task_id":"","force":true}`)}
	valid := provider.ToolCall{Name: "order_delivery", Args: json.RawMessage(`{"task_id":"task","queue_version":1,"after_task_id":""}`)}
	key := supervisor.BotStepKey{ConversationID: main.ID, TurnNo: turn.TurnNo, Ordinal: 0}
	_, err = log.Write(ctx, func(w *store.Writer) error {
		if _, err := dispatch(ctx, w, turn, key, invalid, P3Check); !errors.Is(err, botchat.ErrDenied) || checks != 0 {
			t.Fatalf("disabled control reached the decoder or policy: %v, checks=%d", err, checks)
		}
		enabled = true
		if _, err := dispatch(ctx, w, turn, key, invalid, P3Check); !errors.Is(err, botchat.ErrInvalid) || checks != 0 {
			t.Fatalf("controlled order bypassed B's closed schema: %v, checks=%d", err, checks)
		}
		if _, err := dispatch(ctx, w, turn, key, valid, P3Execute); !errors.Is(err, botchat.ErrDenied) || checks != 0 {
			t.Fatalf("execution had no intended step: %v, checks=%d", err, checks)
		}
		stale := turn
		stale.Authorization.DirectoryEpoch++
		if _, err := dispatch(ctx, w, stale, key, valid, P3Check); !errors.Is(err, botchat.ErrStaleVersion) || checks != 1 {
			t.Fatalf("stale directory reached the order handler: %v, checks=%d", err, checks)
		}
		if _, err := dispatch(ctx, w, turn, key, valid, P3Check); !errors.Is(err, botchat.ErrDenied) || checks != 2 {
			t.Fatalf("no profile should be needed to reach target ownership: %v, checks=%d", err, checks)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var placedVersion int64
	_, err = log.Write(ctx, func(w *store.Writer) error {
		root, err := w.ResolveMessage(main.ID, input.MessageID)
		if err != nil {
			return err
		}
		if err := putDispatchCandidate(ctx, w, main, root.Seq); err != nil {
			return err
		}
		q, err := w.MergeQueue("p")
		if err != nil {
			return err
		}
		valid.Args = fmt.Appendf(nil, `{"task_id":"task","queue_version":%d,"after_task_id":""}`, q.Version)
		if _, err := dispatch(ctx, w, turn, supervisor.BotStepKey{}, valid, P3Check); err != nil {
			return fmt.Errorf("check owned candidate: %w", err)
		}
		step := event.BotTurnStepPayload{ConversationID: main.ID, TurnNo: turn.TurnNo, Tool: valid.Name, Ordinal: key.Ordinal, ArgsHash: "fixture", State: "intended"}
		if _, err := w.Append(event.New(event.BotTurnStep, event.ActorSystem, main.ThreadID, step)); err != nil {
			return err
		}
		out, err := dispatch(ctx, w, turn, key, valid, P3Execute)
		if err != nil {
			return fmt.Errorf("execute owned candidate order: %w", err)
		}
		var placed autowork.OrderDeliveryResult
		if err := json.Unmarshal([]byte(out.Content), &placed); err != nil || placed.MergeState != "queued" || placed.QueueVersion <= q.Version || out.EffectRef != "task" {
			t.Fatalf("unexpected order result: %+v / %v", out, err)
		}
		placedVersion = placed.QueueVersion
		step.State, step.EffectRef, step.Result = "committed", out.EffectRef, out.Content
		_, err = w.Append(event.New(event.BotTurnStep, event.ActorSystem, main.ThreadID, step))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if events, err := log.Write(ctx, func(w *store.Writer) error {
		_, err := dispatch(ctx, w, turn, key, valid, P3Replay)
		return err
	}); err != nil || len(events) != 0 {
		t.Fatalf("replay did not reuse the durable result without writing: %d events / %v", len(events), err)
	}
	q, err := st.MergeQueue(ctx, "p")
	if err != nil || q.Version != placedVersion || len(q.Entries) != 1 || q.Entries[0].Rank != 1 || q.Entries[0].ReviewSeq != 0 {
		t.Fatalf("order changed more than the queue: %+v / %v", q, err)
	}
}

func putDispatchCandidate(ctx context.Context, w *store.Writer, c store.Conversation, source int64) error {
	const project, task, delegation, helper = "p", "task", "delegation", "codex"
	created := event.New(event.TaskCreated, event.ActorSupervisor, c.ThreadID, event.TaskCreatedPayload{
		ProjectID: project, Title: "Task", Kind: event.TaskKindCode, Status: event.TaskPlanned,
	})
	created.TaskID = task
	created, err := w.Append(created)
	if err != nil {
		return err
	}
	// The legacy registration uses this row; the remaining fixture uses projections.
	if _, err := w.Tx().ExecContext(ctx, `INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,helper,created_at)
	 VALUES(?,?,?,'',?,'goal','verify','epoch','model','queued',?,?)`, task, project, c.ThreadID, source, helper, created.TS); err != nil {
		return err
	}
	issuer := "bot:" + c.BotID
	d := event.BotMessageRoutedPayload{MessageID: "brief", ConversationID: c.ID, From: issuer, Origin: "bot", Kind: "delegate"}
	message := event.New(event.MessageAssistant, event.ActorSupervisor, c.ThreadID, event.MessagePayload{MessageID: d.MessageID, Content: "brief"})
	if _, _, err := w.AppendBotMessage(message, d); err != nil {
		return err
	}
	for _, ev := range []event.Event{
		event.New(event.BotDelegationPut, issuer, c.ThreadID, event.BotDelegationPayload{
			DelegationID: delegation, MessageID: d.MessageID, Issuer: issuer, Assignee: "helper:" + helper, BotID: c.BotID, ProjectID: project,
			SourceKind: "user_grant", SourceSeq: source, Scope: json.RawMessage(`{"objects":[{"type":"project","id":"p"}],"operations":["execute"]}`),
			ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), State: "active", Revision: 1,
		}),
		event.New(event.BotAutoWorkAssigned, event.ActorSystem, c.ThreadID, event.BotAutoWorkAssignedPayload{TaskID: task, BotID: c.BotID, DelegationID: delegation, Policy: json.RawMessage(`{}`)}),
		event.New(event.ThreadCreated, event.ActorSystem, "child-thread", event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: project}),
		event.New(event.BotConversationPut, event.ActorSystem, "child-thread", event.BotConversationPutPayload{
			ConversationID: "child", BotID: c.BotID, Kind: "agent", ParentID: c.ID, SubjectID: task, Members: []string{"user", issuer, "agent:agent"},
		}),
	} {
		if _, err := w.Append(ev); err != nil {
			return err
		}
	}
	if err := w.MarkBotAgentWork(task); err != nil {
		return err
	}
	pool := store.PoolState{Binding: store.PoolBinding{PoolID: "pool", Source: store.PoolProvider, SourceRef: "fixture-slot", BindingRevision: 1}, Label: "fixture", Configured: 1, Effective: 1}
	if err := w.PutQuotaPool(pool, 0); err != nil {
		return err
	}
	pool, err = w.QuotaPool(pool.Binding.PoolID)
	if err != nil {
		return err
	}
	if err := w.AcquireResourceLease(store.ResourceLease{ID: "lease", Kind: store.WorkExecution, TaskID: task, ProjectID: project, BotID: c.BotID, Pool: pool.Binding, RuntimeEpoch: 1},
		store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: pool.Version, Now: time.Now().UnixMilli()}); err != nil {
		return err
	}
	if err := w.PutCopyLease(store.CopyLease{ID: "copy", TaskID: task, AgentID: "agent", ProjectID: project, PhysicalKey: "fixture", DirectoryEpoch: "epoch",
		Mode: store.CopySerialRW, State: "active", BaseManifestDigest: "base", RuntimeEpoch: 1, CandidateRev: 1}, 0); err != nil {
		return err
	}
	if err := w.PutAgent(store.AgentRef{ID: "agent", TaskID: task, BotID: c.BotID, ProjectID: project, ConversationID: "child", DelegationID: delegation,
		HelperID: helper, AdapterVersion: "unverified", Pool: pool.Binding, CopyID: "copy", RuntimeEpoch: 1, State: "starting"}, 0); err != nil {
		return err
	}
	seq, err := w.RecordCheckpoint(store.Checkpoint{CopyID: "copy", RuntimeEpoch: 1, CandidateRev: 1, ManifestDigest: "source", Paths: []string{"src/file.go"}, ObservedAt: time.Now().UnixMilli()})
	if err != nil {
		return err
	}
	return w.PutMergeCandidate(store.MergeCandidate{TaskID: task, ProjectID: project, CopyID: "copy", Revision: 1, RuntimeEpoch: 1,
		SourceCheckpointSeq: seq, ReadySeq: created.Seq, ManifestDigest: "candidate", State: "queued"}, 0)
}
