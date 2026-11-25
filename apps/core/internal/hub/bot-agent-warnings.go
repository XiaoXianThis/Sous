package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Listen only for committed facts. The callback never runs a query or a
// writer; one worker coalesces bursts and re-reads the current project state.
func (r *desktopAgentRuntime) startScopeWarnings(ctx context.Context) func() {
	log := r.queue.log
	ctx, cancel := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	unlisten := log.Listen(func(ev event.Event) {
		switch ev.Type {
		case event.BotAutoWorkAssigned, event.BotDelegationPut, event.BotChanged, event.BotTeamChanged,
			event.BotAgentSessionPut, event.BotAgentSessionLost, event.BotAgentCopyPut, event.BotAgentCheckpoint:
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(15 * time.Second) // Expiry or a failed refresh need no new event to settle.
		defer ticker.Stop()
		for ctx.Err() == nil {
			projects, err := scopeWarningProjects(ctx, log)
			if err != nil && ctx.Err() == nil {
				slog.Warn("bot agents: list warning projects", "err", err)
			}
			for _, project := range projects {
				if err := reconcileScopeWarnings(ctx, log, project); err != nil && ctx.Err() == nil {
					slog.Warn("bot agents: reconcile scope warnings", "project", project, "err", err)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-ticker.C:
			}
		}
	}()
	return func() {
		unlisten()
		cancel()
		<-done
	}
}

func scopeWarningProjects(ctx context.Context, log *eventlog.Log) ([]string, error) {
	rows, err := log.Store.DB().QueryContext(ctx, `SELECT a.project_id FROM bot_agent_sessions s JOIN auto_work a ON a.id=s.task_id
	 WHERE a.execution_protocol=? AND a.state IN ('queued','running','interrupted')
	 AND json_extract(s.record,'$.State') NOT IN ('stopped','ended','closed') GROUP BY a.project_id HAVING count(*)>1
	 UNION SELECT project_id FROM bot_scope_warnings WHERE active=1 AND kind IN ('declared_overlap','observed_overlap')`, store.BotAgentWorkProtocol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		projects = append(projects, id)
	}
	return projects, rows.Err()
}

func reconcileScopeWarnings(ctx context.Context, log *eventlog.Log, project string) error {
	_, err := log.Write(ctx, func(w *store.Writer) error {
		work, err := readScopeWarningWork(ctx, w, project)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(work))
		for _, item := range work {
			ids = append(ids, item.TaskID)
		}
		return autowork.SyncScopeWarnings(ctx, scopeWarningWriter{w: w, tasks: ids}, project, work)
	})
	return err
}

func readScopeWarningWork(ctx context.Context, w *store.Writer, project string) ([]autowork.ScopeWork, error) {
	rows, err := w.Tx().QueryContext(ctx, `SELECT a.id,s.copy_id,json_extract(s.record,'$.RuntimeEpoch'),d.scope,COALESCE(p.record,'null')
	 FROM auto_work a JOIN bot_agent_sessions s ON s.task_id=a.id AND s.bot_id=a.bot_id
	 JOIN bots b ON b.id=s.bot_id AND b.project_id=a.project_id AND b.archived_at=0
	 JOIN bot_delegations d ON d.id=a.delegation_id AND d.bot_id=b.id AND d.project_id=a.project_id
	 JOIN bot_agent_copies c ON c.id=s.copy_id AND c.task_id=a.id
	 LEFT JOIN bot_agent_checkpoints p ON p.seq=json_extract(c.record,'$.CheckpointSeq') AND p.copy_id=c.id
	 WHERE a.project_id=? AND a.execution_protocol=? AND a.state IN ('queued','running','interrupted')
	 AND json_extract(s.record,'$.State') NOT IN ('stopped','ended','closed') AND c.state NOT IN ('retained','released','deleted')
	 AND d.state='active' AND d.expires_at>? ORDER BY a.id LIMIT ?`, project, store.BotAgentWorkProtocol, time.Now().UnixMilli(), desktopAgentBotLimit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var work []autowork.ScopeWork
	for rows.Next() {
		var item autowork.ScopeWork
		var declared, checkpoint string
		if err := rows.Scan(&item.TaskID, &item.CopyID, &item.RuntimeEpoch, &declared, &checkpoint); err != nil {
			return nil, err
		}
		var scope botchat.Scope
		if err := json.Unmarshal([]byte(declared), &scope); err != nil {
			return nil, err
		}
		// An older or invalid advisory declaration is unknown. It must not
		// prevent reconciliation of other task pairs or trusted checkpoints.
		item.Declared, _ = autowork.NormalizeScope(scope.Paths)
		if err := json.Unmarshal([]byte(checkpoint), &item.Checkpoint); err != nil {
			return nil, err
		}
		work = append(work, item)
	}
	return work, rows.Err()
}

type scopeWarningWriter struct {
	w     *store.Writer
	tasks []string
}

func (a scopeWarningWriter) ScopeWarnings(_ context.Context, project string, _ bool, limit int) ([]store.ScopeWarning, error) {
	return a.w.ScopeWarningsForWork(project, a.tasks, limit)
}

func (a scopeWarningWriter) SaveScopeWarning(_ context.Context, warning store.ScopeWarning, version int64) error {
	return a.w.PutScopeWarning(warning, version)
}
