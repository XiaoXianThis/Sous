package hub

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

type agentSummarySource struct{ st *store.Store }

// AgentSummaryLoop binds background inference to the actual lead compactor
// slot. Never substitute the agent's pool or allow a new revision mid-run.
func (d AgentDeps) AgentSummaryLoop(compactor store.PoolBinding) func(context.Context, *supervisor.Supervisor) {
	if d.AutoWork == nil || d.AgentTools == nil {
		return nil
	}
	return func(ctx context.Context, s *supervisor.Supervisor) {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if !d.Log.Store.BotAgentsEnabled() {
				continue
			}
			pool, err := agentPoolBySource(ctx, d.Log, compactor)
			if err != nil {
				continue
			}
			budget := d.AutoWork.AgentSummaryBudget(pool.Binding, "Sous")
			if err := refreshAgentSummaries(ctx, s, d.Log.Store, budget); err != nil && ctx.Err() == nil {
				slog.Warn("bot agents: refresh summaries", "err", err)
			}
		}
	}
}

func agentPoolBySource(ctx context.Context, log *eventlog.Log, pin store.PoolBinding) (pool store.PoolState, err error) {
	if pin.SourceRef == "" || pin.BindingRevision <= 0 {
		return pool, store.ErrNotFound
	}
	_, err = log.Write(ctx, func(w *store.Writer) error {
		p, err := w.QuotaPoolForSource(pin.SourceRef)
		if err != nil {
			return err
		}
		if (pin.PoolID != "" && pin.PoolID != p.Binding.PoolID) || p.Binding.Source != pin.Source || p.Binding.BindingRevision != pin.BindingRevision {
			return store.ErrBotConflict
		}
		pool = p
		return nil
	})
	return
}

func refreshAgentSummaries(ctx context.Context, s *supervisor.Supervisor, st *store.Store, budget autowork.AgentSummaryQuota) error {
	bots, err := st.Bots(ctx, false)
	if err != nil {
		return err
	}
	var refreshErr error
	for _, bot := range bots {
		refs, err := st.BotAgents(ctx, bot.ID)
		if err != nil {
			return err
		}
		for _, a := range refs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if a.SessionIncarnation <= 0 {
				continue
			}
			if _, err := s.RefreshAgentSummary(ctx, a.ID, agentSummarySource{st}, budget); err != nil && refreshErr == nil && !errors.Is(err, store.ErrNotFound) {
				refreshErr = err
			}
		}
	}
	return refreshErr
}

// Each page and its historical ask snapshot come from one read transaction.
// Only reports authored by the agent and scoped server facts enter the summary.
func (s agentSummarySource) AgentSummaryFacts(ctx context.Context, a store.AgentRef, after int64, limit int) (out supervisor.AgentSummaryBatch, err error) {
	if after < 0 || limit <= 0 || limit > 32 {
		return out, store.ErrBotConflict
	}
	tx, err := s.st.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var childThread, workThread string
	err = tx.QueryRowContext(ctx, `SELECT c.thread_id,x.thread_id
	 FROM bot_agent_sessions a JOIN conversations c ON c.id=a.conversation_id
	 JOIN auto_work x ON x.id=a.task_id JOIN bots b ON b.id=a.bot_id
	 WHERE a.id=? AND c.id=? AND c.kind='agent' AND c.bot_id=a.bot_id AND c.subject_id=x.id
	 AND x.id=? AND x.project_id=? AND b.project_id=x.project_id AND x.bot_id=b.id AND b.id=?
	 AND json_extract(a.record,'$.ProjectID')=x.project_id AND x.execution_protocol=?`,
		a.ID, a.ConversationID, a.TaskID, a.ProjectID, a.BotID, store.BotAgentWorkProtocol).Scan(&childThread, &workThread)
	if err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `WITH facts AS (
	 SELECT b.message_seq AS seq,'report' AS kind,substr(m.content,1,1024) AS text
	 FROM bot_messages b JOIN messages m ON m.id=b.id AND m.event_seq=b.message_seq
	 WHERE b.conversation_id=?1 AND m.thread_id=?2 AND b.origin='agent' AND b.sender='agent:'||?3 AND b.kind='report'
	 AND b.message_seq>?7
	 UNION ALL
	 SELECT e.seq,CASE WHEN e.type=?8 THEN 'ask' WHEN e.type=?9 THEN 'verified'
	   WHEN e.type=?10 AND json_extract(e.payload,'$.to') IN ('blocked','failed','interrupted') THEN 'blocked'
	   WHEN e.type=?11 AND json_extract(e.payload,'$.value.State') IN ('blocked','interrupted') THEN 'blocked'
	   ELSE 'phase' END,
	 CASE e.type WHEN ?8 THEN '' WHEN ?9 THEN CASE json_extract(e.payload,'$.pass') WHEN 1 THEN '审查通过' ELSE '审查未通过' END
	   WHEN ?10 THEN coalesce(json_extract(e.payload,'$.to'),'') WHEN ?11 THEN coalesce(json_extract(e.payload,'$.value.State'),'')
	   WHEN ?12 THEN coalesce(json_extract(e.payload,'$.value.State'),'') END
	 FROM events e WHERE e.seq>?7 AND (
	   (e.type IN (?9,?10) AND e.task_id=?4 AND (e.thread_id IS NULL OR e.thread_id IN (?2,?5)))
	   OR (e.type=?11 AND e.task_id=?4 AND json_extract(e.payload,'$.value.ID')=?3
	       AND json_extract(e.payload,'$.value.ConversationID')=?1 AND json_extract(e.payload,'$.value.ProjectID')=?6)
	   OR (e.type=?12 AND e.task_id=?4 AND json_extract(e.payload,'$.value.TaskID')=?4
	       AND json_extract(e.payload,'$.value.ProjectID')=?6)
	   OR (e.type=?8 AND json_extract(e.payload,'$.value.AgentID')=?3 AND EXISTS (
	     SELECT 1 FROM bot_agent_asks q JOIN bot_messages m ON m.id=q.message_id
	     WHERE q.agent_id=?3 AND m.conversation_id=?1 AND q.message_id=json_extract(e.payload,'$.value.MessageID'))))
	 ) SELECT seq,kind,text FROM facts ORDER BY seq LIMIT ?13`,
		a.ConversationID, childThread, a.ID, a.TaskID, workThread, a.ProjectID, after,
		event.BotAgentAskPut, event.TaskReviewed, event.TaskStatus, event.BotAgentSessionPut, event.BotAgentMergePut, limit)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	through := after
	for rows.Next() {
		f := supervisor.AgentSummaryFact{AgentID: a.ID, ConversationID: a.ConversationID, ProjectID: a.ProjectID, TaskID: a.TaskID}
		if err := rows.Scan(&f.Seq, &f.Kind, &f.Text); err != nil {
			return out, err
		}
		through = f.Seq
		out.Facts = append(out.Facts, f)
	}
	if err := rows.Err(); err != nil || through == after {
		return out, err
	}
	// The current projection preserves the terminal watermark. Reconstruct
	// opening from the ask event, not the earlier routed message's sequence.
	asks, err := tx.QueryContext(ctx, `SELECT q.message_id,count(*) OVER()
	 FROM bot_agent_asks q JOIN bot_messages m ON m.id=q.message_id
	 WHERE q.agent_id=?1 AND m.conversation_id=?2
	 AND (json_extract(q.record,'$.TerminalSeq')=0 OR json_extract(q.record,'$.TerminalSeq')>?3)
	 AND EXISTS (SELECT 1 FROM events e WHERE e.type=?4 AND e.seq>m.message_seq AND e.seq<=?3
	   AND json_extract(e.payload,'$.value.AgentID')=?1 AND json_extract(e.payload,'$.value.MessageID')=q.message_id
	   AND json_extract(e.payload,'$.value.State')='open')
	 ORDER BY q.deadline,q.message_id LIMIT 8`, a.ID, a.ConversationID, through, event.BotAgentAskPut)
	if err != nil {
		return out, err
	}
	defer asks.Close()
	for asks.Next() {
		var id string
		if err := asks.Scan(&id, &out.AskCount); err != nil {
			return out, err
		}
		out.OpenAskIDs = append(out.OpenAskIDs, id)
	}
	return out, asks.Err()
}
