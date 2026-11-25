package hub

import (
	"database/sql"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentTeamAndConversationSeparateWorkStateFromPhase(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := eventlog.New(st, event.NewBus())
	write := func(f func(*store.Writer) error) {
		t.Helper()
		if _, err := log.Write(ctx, f); err != nil {
			t.Fatal(err)
		}
	}

	var child store.Conversation
	write(func(w *store.Writer) error {
		if _, err := w.Append(event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "proj", Name: "Fixture"})); err != nil {
			return err
		}
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		bot, err := w.BotForProject("proj")
		if err != nil {
			return err
		}
		main, err := w.BotMainConversation(bot.ID)
		if err != nil {
			return err
		}
		if _, err := w.Append(event.New(event.ThreadCreated, event.ActorSystem, "child-thread", event.ThreadCreatedPayload{
			Kind: event.KindBotAgent, ProjectID: "proj", Title: "Agent",
		})); err != nil {
			return err
		}
		if _, err := w.Append(event.New(event.BotConversationPut, event.ActorSystem, "child-thread", event.BotConversationPutPayload{
			ConversationID: "child", BotID: bot.ID, Kind: "agent", ParentID: main.ID, SubjectID: "task", Members: []string{"agent:agent"},
		})); err != nil {
			return err
		}
		child, err = w.Conversation("child")
		if err != nil {
			return err
		}
		task := event.New(event.TaskCreated, event.ActorSystem, main.ThreadID, event.TaskCreatedPayload{
			ProjectID: "proj", Title: "Task", Kind: event.TaskKindCode, Status: event.TaskPlanned,
		})
		task.TaskID = "task"
		saved, err := w.Append(task)
		if err != nil {
			return err
		}
		pool := store.PoolBinding{PoolID: "pool", Source: store.PoolProvider, SourceRef: "fixture-slot", BindingRevision: 1}
		if err := w.PutQuotaPool(store.PoolState{Binding: pool, Configured: 1, Effective: 1}, 0); err != nil {
			return err
		}
		// Seed committed work and session projections; this test does not run the scheduler.
		if _, err := w.Tx().Exec(`INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,created_at,bot_id,execution_protocol)
 VALUES('task','proj',?,'',?,'goal','verify','epoch','model','running',?,?,?)`, main.ThreadID, saved.Seq, saved.TS, bot.ID, store.BotAgentWorkProtocol); err != nil {
			return err
		}
		if _, err := w.Tx().Exec(`INSERT INTO bot_agent_copies(id,task_id,physical_key,record)
 VALUES('copy','task','fixture','{"State":"active","Mode":"isolated_rw"}')`); err != nil {
			return err
		}
		_, err = w.Tx().Exec(`INSERT INTO bot_agent_sessions(id,task_id,conversation_id,bot_id,copy_id,pool_id,record)
 VALUES('agent','task','child',?,'copy','pool',json_object('ID','agent','TaskID','task','ConversationID','child','State','ready','SessionIncarnation',1,'Version',?))`, bot.ID, saved.Seq)
		return err
	})

	views := agentTeamViews{runtime: &desktopAgentRuntime{
		queue: &agentLaunchQueue{service: &autowork.Service{Slots: 1}}, router: &botchat.Router{},
	}}
	for _, tc := range []struct{ work, session, phase string }{
		{autowork.StateRunning, "waiting_quota", "waiting_quota"},
		{autowork.StateRunning, "idle", "idle"},
		{autowork.StateRunning, "interrupted", ""},
		{autowork.StateRunning, "blocked", ""},
		{autowork.StateBlocked, "idle", ""},
	} {
		t.Run(tc.work+"/"+tc.session, func(t *testing.T) {
			if _, err := log.Write(ctx, func(w *store.Writer) error {
				if _, err := w.Tx().Exec(`UPDATE auto_work SET state=? WHERE id='task'`, tc.work); err != nil {
					return err
				}
				_, err := w.Tx().Exec(`UPDATE bot_agent_sessions SET record=json_set(record,'$.State',?) WHERE id='agent'`, tc.session)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			tx, err := st.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			team, err := views.Team(ctx, tx, child.BotID, true)
			if err != nil || len(team.Items) != 1 {
				t.Fatalf("team items: %+v (%v)", team.Items, err)
			}
			item := team.Items[0]
			if item.State != tc.work || item.Phase != tc.phase || (item.IdleSince > 0) != (tc.phase == "idle") {
				t.Fatalf("unexpected team item: %+v", item)
			}
			agent, err := views.AgentConversation(ctx, tx, child)
			if err != nil || agent == nil || agent.State != tc.work || agent.Phase != tc.phase || agent.IdleSince != item.IdleSince {
				t.Fatalf("unexpected conversation agent: %+v (%v)", agent, err)
			}
		})
	}
}
