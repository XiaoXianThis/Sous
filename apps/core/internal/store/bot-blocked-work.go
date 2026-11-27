package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

const botBlockedWorkSchema = `
CREATE TABLE bot_todos_v35 (
 id TEXT PRIMARY KEY NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('plan','ask','blocked_change','access','blocked_work')),
 source_id TEXT NOT NULL, conversation_id TEXT NOT NULL REFERENCES conversations(id),
 message_id TEXT NOT NULL REFERENCES messages(id),
 created_at INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0,
 reason_code TEXT NOT NULL DEFAULT '', revision INTEGER NOT NULL DEFAULT 0,
 UNIQUE(kind,source_id),
 CHECK((kind='blocked_work' AND reason_code<>'' AND revision>0) OR (kind<>'blocked_work' AND reason_code='' AND revision=0))
);
INSERT INTO bot_todos_v35(rowid,id,kind,source_id,conversation_id,message_id,created_at,closed_at)
 SELECT rowid,id,kind,source_id,conversation_id,message_id,created_at,closed_at FROM bot_todos;
DROP TABLE bot_todos;
ALTER TABLE bot_todos_v35 RENAME TO bot_todos;
`

func migrateBotBlockedWork(ctx context.Context, tx *sql.Tx) error {
	// SQLite drops explicit indexes and triggers with the old table. Replay
	// their stored definitions after copying the rows without firing them.
	rows, err := tx.QueryContext(ctx, `SELECT sql FROM sqlite_schema WHERE tbl_name='bot_todos'
 AND type IN ('index','trigger') AND sql IS NOT NULL ORDER BY rowid`)
	if err != nil {
		return err
	}
	var definitions []string
	if err := collectRows(rows, func(r *sql.Rows) error {
		var ddl string
		if err := r.Scan(&ddl); err != nil {
			return err
		}
		definitions = append(definitions, ddl)
		return nil
	}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, botBlockedWorkSchema); err != nil {
		return err
	}
	for _, ddl := range definitions {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}

const blockedWorkTodoKind = "blocked_work"

const (
	BlockedWorkModelProtocolMismatch = "model_protocol_mismatch"
	BlockedWorkVerificationFailed    = "agent_verification_failed"
	BlockedWorkVerificationMissing   = "agent_verification_command_missing"
	// The client restarted while the assistant sat idle after a finished
	// turn: nothing was interrupted, so recovery must not prompt it again.
	BlockedWorkSessionEndedIdle = "agent_session_ended_idle"
	BlockedWorkReviewDecision   = "review_needs_decision"
	BlockedWorkReviewInput      = "review_input_unavailable"
)

// BlockedWorkText is the task-facing explanation of a machine block reason.
// Unknown codes do not belong in task cards or prompts.
func BlockedWorkText(reason string) string {
	if reason == guestwork.FailureProxyFakeIP {
		return guestwork.ProxyFakeIPTitle
	}
	if text := blockedWorkText(reason); text != "" {
		return text
	}
	return "助手工作已暂停，已保留现场，请人工检查。"
}

func blockedWorkText(reason string) string {
	switch reason {
	case guestwork.FailureVMStart, guestwork.FailureImage, guestwork.FailureCopy, guestwork.FailureNetwork, guestwork.FailureAgentInstall, guestwork.FailureRuntime:
		return guestwork.FailureText(reason)
	case BlockedWorkReviewInput:
		return "待复审成果已失效，或无法应用到当前目标提交；没有启动复审，请检查候选。"
	case BlockedWorkReviewDecision:
		return "复审已结束，但没有可确认的验收结论，需要你决定。"
	case BlockedWorkModelProtocolMismatch:
		return "仅支持 Chat Completions 时，请将子 agent 的模型 API 类型改为 OpenAI Chat。"
	case BlockedWorkVerificationFailed:
		return "隔离环境中的验收命令未通过；已保留现场。请检查命令是否可运行，自然语言验收条件请填在验收说明中，再重试。"
	case BlockedWorkVerificationMissing:
		return "隔离环境里找不到验收命令（退出码 127）：隔离环境只带基础系统，没有 Go、Node 等工具链；已保留现场。请改用环境中能运行的命令，或把验收条件写进验收说明，再重试。"
	case BlockedWorkSessionEndedIdle:
		return "客户端重启时助手正处于空闲（上一轮已完成），会话已结束；没有中断的工作需要恢复，也不会自动重新开始。需要继续时请重新派发。"
	case "detached_head":
		return "项目当前没有检出分支，请切到一个分支后重试。"
	case "binding_changed":
		return "助手原来的额度池绑定已变化；已保留现场，请核对设置后重试。"
	case "unreported_changes":
		return "发现未报告的改动；已保留现场，请核对后再继续。"
	case "recovery_evidence_incomplete":
		return "无法核对助手的运行或恢复证据，本任务不会自动续跑。请在团队子线程叫停；如果不能叫停，可退出并重开客户端，让它重新核对旧会话是否已退出。确认已叫停后再检查副本并决定是否重新派发；若仍无法叫停，请保留现场，不要重复派发。"
	case "recovery_uncertain", "evidence_incomplete":
		return "无法核对助手的运行或恢复证据；已保留现场，请人工检查。"
	default:
		return ""
	}
}

func (w *Writer) blockedWorkTodo(taskID string) (BotTodo, error) {
	t := BotTodo{Kind: blockedWorkTodoKind, SourceID: taskID}
	err := w.tx.QueryRowContext(w.ctx, `SELECT t.id,c.bot_id,t.conversation_id,t.message_id,t.created_at,t.closed_at,t.reason_code,t.revision
 FROM bot_todos t JOIN conversations c ON c.id=t.conversation_id WHERE t.kind=? AND t.source_id=?`, t.Kind, t.SourceID).
		Scan(&t.ID, &t.BotID, &t.ConversationID, &t.MessageID, &t.CreatedAt, &t.ClosedAt, &t.ReasonCode, &t.Revision)
	return t, botNotFound(err)
}

// PutBlockedWorkTodo records a new observation for one P3 task after the
// caller has marked it blocked in the same writer. It keeps the todo ID and
// replaces the anchor, never rewriting the old system message.
func (w *Writer) PutBlockedWorkTodo(taskID, reasonCode string) (BotTodo, error) {
	if !w.botAgents {
		return BotTodo{}, ErrBotAgentsDisabled
	}
	body := blockedWorkText(reasonCode)
	if !agentKey(taskID) || body == "" {
		return BotTodo{}, ErrBotConflict
	}
	var t BotTodo
	err := w.botAgentSavepoint(func() error {
		owner, err := w.agentWorkOwner(taskID)
		if err != nil {
			return err
		}
		if !owner.p3() || !owner.Active || owner.State != "blocked" {
			return ErrBotConflict
		}
		c, err := w.BotMainConversation(owner.BotID)
		if err != nil {
			return err
		}
		t, err = w.blockedWorkTodo(taskID)
		if errors.Is(err, ErrNotFound) {
			t.ID = blockedWorkTodoKind + ":" + taskID
		} else if err != nil {
			return err
		}
		if t.BotID != "" && t.BotID != owner.BotID {
			return ErrBotConflict
		}
		t.BotID, t.ConversationID, t.MessageID = owner.BotID, c.ID, ids.New()
		t.ReasonCode, t.Revision, t.ClosedAt = reasonCode, t.Revision+1, 0
		base := event.New(event.MessageAssistant, event.ActorSystem, c.ThreadID, event.MessagePayload{MessageID: t.MessageID, Content: body})
		t.CreatedAt = base.TS
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: t.MessageID, From: "system", Origin: "system", Kind: "info",
			Flags: []byte(`{"presentation":"todo"}`), About: []event.BotObject{{Type: "task", ID: taskID}},
			Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
		}); err != nil {
			return err
		}
		return w.appendBlockedWorkTodo(t, "upsert", reasonCode, base.TS)
	})
	if err != nil {
		return BotTodo{}, err
	}
	return t, nil
}

// CloseBlockedWorkTodo follows a P3 task out of blocked in the same writer.
// A task without an open blocked_work todo is a no-op.
func (w *Writer) CloseBlockedWorkTodo(taskID string) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	t, err := w.blockedWorkTodo(taskID)
	if errors.Is(err, ErrNotFound) || err == nil && t.ClosedAt != 0 {
		return nil
	}
	if err != nil {
		return err
	}
	return w.botAgentSavepoint(func() error {
		return w.appendBlockedWorkTodo(t, "remove", "", 0)
	})
}

func (w *Writer) appendBlockedWorkTodo(t BotTodo, action, reason string, at int64) error {
	ev := event.New(event.BotTodoChanged, event.ActorSystem, "", event.BotTodoChangedPayload{
		TodoID: t.ID, Kind: t.Kind, SourceID: t.SourceID, ConversationID: t.ConversationID,
		MessageID: t.MessageID, Action: action, ReasonCode: reason, Revision: t.Revision,
	})
	if at > 0 {
		ev.TS = at
	}
	_, err := w.Append(ev)
	return err
}

func projectBlockedWorkTodo(w *Writer, ev event.Event, p event.BotTodoChangedPayload) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	if ev.Actor != event.ActorSystem || p.TodoID != blockedWorkTodoKind+":"+p.SourceID || p.Revision <= 0 {
		return ErrBotConflict
	}
	owner, err := w.agentWorkOwner(p.SourceID)
	if err != nil {
		return err
	}
	if !owner.p3() {
		return ErrBotConflict
	}
	switch p.Action {
	case "upsert":
		if !owner.Active || owner.State != "blocked" || blockedWorkText(p.ReasonCode) == "" {
			return ErrBotConflict
		}
		return projectBlockedWorkTodoUpsert(w, p, owner.BotID)
	case "remove":
		if owner.State == "blocked" || p.ReasonCode != "" {
			return ErrBotConflict
		}
		return w.agentExec(`UPDATE bot_todos SET closed_at=? WHERE id=? AND kind=? AND source_id=? AND conversation_id=? AND message_id=?
 AND revision=? AND closed_at=0 AND EXISTS(SELECT 1 FROM conversations c WHERE c.id=bot_todos.conversation_id AND c.bot_id=?)`,
			ev.TS, p.TodoID, p.Kind, p.SourceID, p.ConversationID, p.MessageID, p.Revision, owner.BotID)
	default:
		return ErrBotConflict
	}
}

func projectBlockedWorkTodoUpsert(w *Writer, p event.BotTodoChangedPayload, botID string) error {
	c, err := w.BotMainConversation(botID)
	if err != nil {
		return err
	}
	if p.ConversationID != c.ID || c.ArchivedAt != 0 {
		return ErrBotConflict
	}
	var seq, at int64
	err = w.tx.QueryRowContext(w.ctx, `SELECT m.event_seq,m.created_at FROM bot_messages b JOIN messages m ON m.id=b.id
 JOIN events e ON e.seq=m.event_seq JOIN bot_inbox i ON i.message_id=b.id
 WHERE b.id=? AND b.conversation_id=? AND m.thread_id=? AND b.sender='system' AND b.origin='system' AND b.kind='info'
 AND e.type=? AND e.actor=? AND m.content=? AND i.recipient='user' AND i.copy=0 AND i.authority='data'
 AND EXISTS(SELECT 1 FROM json_each(b.about) WHERE json_extract(value,'$.type')='task' AND json_extract(value,'$.id')=?)`,
		p.MessageID, c.ID, c.ThreadID, event.MessageAssistant, event.ActorSystem, blockedWorkText(p.ReasonCode), p.SourceID).Scan(&seq, &at)
	if err != nil {
		return errOrConflictUnlessDB(botNotFound(err))
	}
	old, err := w.blockedWorkTodo(p.SourceID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if p.Revision != old.Revision+1 || old.ID != "" && old.BotID != botID {
		return ErrBotConflict
	}
	return w.agentExec(`INSERT INTO bot_todos(id,kind,source_id,conversation_id,message_id,created_at,reason_code,revision) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(kind,source_id) DO UPDATE SET conversation_id=excluded.conversation_id,message_id=excluded.message_id,
 created_at=excluded.created_at,reason_code=excluded.reason_code,revision=excluded.revision,closed_at=0
 WHERE bot_todos.id=excluded.id AND (SELECT event_seq FROM messages WHERE id=bot_todos.message_id)<?`,
		p.TodoID, p.Kind, p.SourceID, p.ConversationID, p.MessageID, at, p.ReasonCode, p.Revision, seq)
}
