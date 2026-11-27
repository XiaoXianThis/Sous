package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	projectkey "github.com/XiaoXianThis/Sous/apps/core/internal/project"
)

type BotDelegation struct {
	event.BotDelegationPayload
	CreatedAt int64
	ClosedAt  int64
}

const botDelegationCols = `id,message_id,issuer,assignee,bot_id,project_id,COALESCE(parent_id,''),source_kind,source_seq,task_index,scope,expires_at,revision,state,created_at,closed_at`

func scanBotDelegation(row botRow) (BotDelegation, error) {
	var d BotDelegation
	var scope string
	err := row.Scan(&d.DelegationID, &d.MessageID, &d.Issuer, &d.Assignee, &d.BotID, &d.ProjectID,
		&d.ParentID, &d.SourceKind, &d.SourceSeq, &d.TaskIndex, &scope, &d.ExpiresAt, &d.Revision, &d.State, &d.CreatedAt, &d.ClosedAt)
	d.Scope = json.RawMessage(scope)
	return d, botNotFound(err)
}

func botDelegation(ctx context.Context, q botQuerier, id string) (BotDelegation, error) {
	return scanBotDelegation(q.QueryRowContext(ctx, `SELECT `+botDelegationCols+` FROM bot_delegations WHERE id=?`, id))
}

func (s *Store) BotDelegation(ctx context.Context, id string) (BotDelegation, error) {
	return botDelegation(ctx, s.db, id)
}

func (w *Writer) BotDelegation(id string) (BotDelegation, error) {
	return botDelegation(w.ctx, w.tx, id)
}

func projectBotDelegation(w *Writer, ev event.Event) error {
	var p event.BotDelegationPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	if p.DelegationID == "" || p.Revision < 1 || p.ProjectID == "" || p.ProjectID == projectkey.MiscID || !botParticipant(p.Issuer) || !(botParticipant(p.Assignee) || helperAssignee(p.Assignee)) || p.Issuer == p.Assignee {
		return ErrBotConflict
	}
	b, err := scanBot(w.tx.QueryRowContext(w.ctx, `SELECT `+botCols+` FROM bots WHERE id=?`, p.BotID))
	if err != nil {
		return err
	}
	if b.ArchivedAt != 0 || b.Kind != "lead" || b.ProjectID != p.ProjectID {
		return ErrBotConflict
	}
	old, err := w.BotDelegation(p.DelegationID)
	if err == nil {
		if old.Revision+1 != p.Revision || old.MessageID != p.MessageID || old.Issuer != p.Issuer || old.Assignee != p.Assignee || old.BotID != p.BotID ||
			old.ProjectID != p.ProjectID || old.ParentID != p.ParentID || old.SourceKind != p.SourceKind || old.SourceSeq != p.SourceSeq ||
			!sameTaskIndex(old.TaskIndex, p.TaskIndex) || old.State != "active" || p.ExpiresAt > old.ExpiresAt || p.State == "active" && p.ExpiresAt <= ev.TS {
			return ErrBotConflict
		}
		if err := requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE bot_delegations SET scope=?,expires_at=?,revision=?,state=?,closed_at=CASE WHEN ?='active' THEN 0 ELSE ? END WHERE id=?`,
			botJSON(p.Scope, "{}"), p.ExpiresAt, p.Revision, p.State, p.State, ev.TS, p.DelegationID)); err != nil {
			return err
		}
		return w.settleDelegationReceipts(p, ev)
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	if p.Revision != 1 || p.ExpiresAt <= ev.TS || p.State != "active" || p.TaskIndex != nil && p.SourceKind != "plan_approved" {
		return ErrBotConflict
	}
	var sender, kind, conversationBot string
	if err := w.tx.QueryRowContext(w.ctx, `SELECT m.sender,m.kind,c.bot_id FROM bot_messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=?`, p.MessageID).Scan(&sender, &kind, &conversationBot); err != nil {
		return botNotFound(err)
	}
	if kind != "delegate" || sender != p.Issuer || conversationBot != p.BotID ||
		!(p.Assignee == "bot:"+p.BotID && p.Issuer == "bot:"+event.BotSupervisorID || p.Issuer == "bot:"+p.BotID && (strings.HasPrefix(p.Assignee, "agent:") || helperAssignee(p.Assignee))) {
		return ErrBotConflict
	}
	switch p.SourceKind {
	case "user_grant":
		if p.ParentID != "" {
			return ErrBotConflict
		}
		// The local sequence is the direct delivery or verified handoff alias.
		// Authority without actual inbound routing (including copies) is not a root.
		var valid bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN messages m ON m.id=b.id
		 JOIN bot_inbox i ON i.message_id=b.id JOIN messages r ON r.id=COALESCE(m.original_message_id,m.id)
		 JOIN events e ON e.seq=r.event_seq WHERE b.message_seq=? AND b.origin='user' AND b.sender='user' AND i.recipient=?
		 AND i.copy=0 AND i.authority='instruction' AND e.actor='user' AND e.type='message.user')`, p.SourceSeq, p.Issuer).Scan(&valid); err != nil || !valid {
			return errOrConflict(err)
		}
	case "plan_approved":
		if p.ParentID != "" || p.TaskIndex == nil || *p.TaskIndex < 0 {
			return ErrBotConflict
		}
		var valid bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN plans p ON p.id=json_extract(e.payload,'$.plan_id')
		 WHERE e.seq=? AND e.type='plan.approved' AND e.actor='user' AND p.approved_seq=e.seq AND p.project_id=?
		 AND p.status IN ('approved','executing') AND json_array_length(p.body,'$.tasks')>?)`, p.SourceSeq, p.ProjectID, *p.TaskIndex).Scan(&valid); err != nil || !valid {
			return errOrConflict(err)
		}
	case "delegate":
		parent, err := w.BotDelegation(p.ParentID)
		if err != nil {
			return err
		}
		if parent.Assignee != p.Issuer || parent.ProjectID != p.ProjectID || parent.State != "active" ||
			p.ExpiresAt > parent.ExpiresAt || parent.ExpiresAt <= ev.TS || p.SourceSeq != parent.SourceSeq {
			return ErrBotConflict
		}
	default:
		return ErrBotConflict
	}
	if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_delegations(id,message_id,issuer,assignee,bot_id,project_id,parent_id,source_kind,source_seq,task_index,scope,expires_at,revision,state,created_at)
	 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, p.DelegationID, p.MessageID, p.Issuer, p.Assignee, p.BotID, p.ProjectID,
		null(p.ParentID), p.SourceKind, p.SourceSeq, p.TaskIndex, botJSON(p.Scope, "{}"), p.ExpiresAt, p.Revision, p.State, ev.TS); err != nil {
		return err
	}
	return requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE bot_messages SET delegation_id=? WHERE id=? AND delegation_id IS NULL`, p.DelegationID, p.MessageID))
}

// A P2 helper can be selected before it has a real session; helper IDs
// are delegation targets only and cannot be addresses in bot_inbox.
func helperAssignee(id string) bool {
	return strings.HasPrefix(id, "helper:") && len(id) > len("helper:")
}

func sameTaskIndex(a, b *int) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func projectBotAutoWork(w *Writer, ev event.Event) error {
	var p event.BotAutoWorkAssignedPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	d, err := w.BotDelegation(p.DelegationID)
	if err != nil {
		return err
	}
	if d.BotID != p.BotID || !(strings.HasPrefix(d.Assignee, "agent:") || helperAssignee(d.Assignee)) || d.State != "active" || d.ExpiresAt <= ev.TS || len(p.Policy) == 0 {
		return ErrBotConflict
	}
	return requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE auto_work SET bot_id=?,delegation_id=?,bot_policy=?
	 WHERE id=? AND project_id=? AND bot_id IS NULL AND delegation_id IS NULL`, p.BotID, p.DelegationID, string(p.Policy), p.TaskID, d.ProjectID))
}

type BotTurn struct {
	event.BotTurnStartedPayload
	State     string
	CreatedAt int64
	EndedAt   int64
	Reason    string
}

const botTurnCols = `conversation_id,turn_no,bot_id,mode,inputs,snapshot,input_seq,perm_version,binding_version,state,is_auto,auto_streak,created_at,COALESCE(ended_at,0),reason`

func scanBotTurn(row botRow) (BotTurn, error) {
	var t BotTurn
	var inputs, snapshot string
	err := row.Scan(&t.ConversationID, &t.TurnNo, &t.BotID, &t.Mode, &inputs, &snapshot, &t.InputSeq, &t.PermVersion,
		&t.BindingVersion, &t.State, &t.IsAuto, &t.AutoStreak, &t.CreatedAt, &t.EndedAt, &t.Reason)
	t.Inputs, t.Snapshot = json.RawMessage(inputs), json.RawMessage(snapshot)
	return t, botNotFound(err)
}

func (s *Store) ActiveBotTurn(ctx context.Context, botID string) (BotTurn, error) {
	return activeBotTurn(ctx, s.db, botID)
}

func (w *Writer) ActiveBotTurn(botID string) (BotTurn, error) {
	return activeBotTurn(w.ctx, w.tx, botID)
}

func activeBotTurn(ctx context.Context, q botQuerier, botID string) (BotTurn, error) {
	return scanBotTurn(q.QueryRowContext(ctx, `SELECT `+botTurnCols+` FROM bot_turns WHERE bot_id=? AND state='started'`, botID))
}

func (s *Store) LatestBotTurn(ctx context.Context, botID string) (BotTurn, error) {
	return scanBotTurn(s.db.QueryRowContext(ctx, `SELECT `+botTurnCols+` FROM bot_turns WHERE bot_id=? ORDER BY created_at DESC,input_seq DESC,turn_no DESC LIMIT 1`, botID))
}

func (w *Writer) NextBotTurnNo(conversationID string) (int64, error) {
	var n int64
	err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(max(turn_no),0)+1 FROM bot_turns WHERE conversation_id=?`, conversationID).Scan(&n)
	return n, err
}

type BotTurnStep struct {
	event.BotTurnStepPayload
	CreatedAt int64
	UpdatedAt int64
}

func botTurnStep(ctx context.Context, q botQuerier, conversationID string, turnNo int64, ordinal int) (BotTurnStep, error) {
	row := q.QueryRowContext(ctx, `SELECT conversation_id,turn_no,ordinal,tool,args_hash,state,COALESCE(result,''),COALESCE(effect_ref,''),created_at,updated_at
	 FROM bot_turn_steps WHERE conversation_id=? AND turn_no=? AND ordinal=?`, conversationID, turnNo, ordinal)
	var st BotTurnStep
	err := row.Scan(&st.ConversationID, &st.TurnNo, &st.Ordinal, &st.Tool, &st.ArgsHash, &st.State, &st.Result, &st.EffectRef, &st.CreatedAt, &st.UpdatedAt)
	return st, botNotFound(err)
}

func (s *Store) BotTurnStep(ctx context.Context, conversationID string, turnNo int64, ordinal int) (BotTurnStep, error) {
	return botTurnStep(ctx, s.db, conversationID, turnNo, ordinal)
}

func (w *Writer) BotTurnStep(conversationID string, turnNo int64, ordinal int) (BotTurnStep, error) {
	return botTurnStep(w.ctx, w.tx, conversationID, turnNo, ordinal)
}

// BotTurnRepliedTo checks the durable tool effect, including on replay.
func (w *Writer) BotTurnRepliedTo(conversationID string, turnNo int64, messageID string) (bool, error) {
	var replied bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_turn_steps s JOIN messages m ON m.id=s.effect_ref
	 WHERE s.conversation_id=? AND s.turn_no=? AND s.tool='reply' AND s.state='committed' AND m.bot_reply_id=?)`,
		conversationID, turnNo, messageID).Scan(&replied)
	return replied, err
}

func projectBotTurn(w *Writer, ev event.Event) error {
	switch ev.Type {
	case event.BotTurnStarted:
		var p event.BotTurnStartedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		n, err := w.NextBotTurnNo(p.ConversationID)
		if err != nil {
			return err
		}
		if p.TurnNo != n || p.BindingVersion == "" || p.AutoStreak < 0 || p.InputSeq <= 0 || p.InputSeq >= ev.Seq {
			return ErrBotConflict
		}
		if w.botAgents {
			// ReadyInbox is a scan; the claim and ask terminal fact serialize here.
			if err := w.checkAgentAskWakeClaim(p); err != nil {
				return err
			}
		}
		if err := requireBotRow(w.tx.ExecContext(w.ctx, `INSERT INTO bot_turns(conversation_id,turn_no,bot_id,mode,inputs,snapshot,input_seq,perm_version,binding_version,state,is_auto,auto_streak,created_at)
		 SELECT c.id,?,?,?, ?,?,?,?,?,'started',?,?,? FROM conversations c JOIN bots b ON b.id=c.bot_id
		 WHERE c.id=? AND b.id=? AND c.archived_at=0 AND b.archived_at=0 AND b.perm_version=?`, p.TurnNo, p.BotID, p.Mode,
			botJSON(p.Inputs, "[]"), botJSON(p.Snapshot, "{}"), p.InputSeq, p.PermVersion, p.BindingVersion, p.IsAuto, p.AutoStreak, ev.TS, p.ConversationID, p.BotID, p.PermVersion)); err != nil {
			return err
		}
		return w.queueBotPublic(event.BotTurnState, ev.ThreadID, ev.TS, event.BotTurnStatePayload{BotID: p.BotID, ConversationID: p.ConversationID, TurnNo: p.TurnNo, State: "started"})
	case event.BotTurnModelRetry:
		var p event.BotTurnModelRetryPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return w.queueBotPublic(event.BotTurnState, ev.ThreadID, ev.TS, event.BotTurnStatePayload{
			BotID: p.BotID, ConversationID: p.ConversationID, TurnNo: p.TurnNo, State: "retrying", ReasonCode: "model_failed",
		})
	case event.BotTurnFinished:
		var p event.BotTurnStatePayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		if p.State != "done" && p.State != "blocked" && p.State != "stopped" {
			return ErrBotConflict
		}
		if err := requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE bot_turns SET state=?,ended_at=?,reason=? WHERE conversation_id=? AND turn_no=? AND bot_id=? AND state='started'`,
			p.State, ev.TS, p.ReasonCode, p.ConversationID, p.TurnNo, p.BotID)); err != nil {
			return err
		}
		return w.queueBotPublic(event.BotTurnState, ev.ThreadID, ev.TS, p)
	case event.BotTurnStep:
		var p event.BotTurnStepPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		if p.Tool == "" || p.ArgsHash == "" || p.Ordinal < 0 {
			return ErrBotConflict
		}
		var started bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_turns WHERE conversation_id=? AND turn_no=? AND state='started')`, p.ConversationID, p.TurnNo).Scan(&started); err != nil || !started {
			return errOrConflict(err)
		}
		old, err := w.BotTurnStep(p.ConversationID, p.TurnNo, p.Ordinal)
		if err == nil {
			if old.Tool != p.Tool || old.ArgsHash != p.ArgsHash {
				return ErrBotConflict
			}
			if old.State == p.State && old.Result == p.Result && old.EffectRef == p.EffectRef {
				return nil
			}
			if old.State != "intended" || p.State == "intended" {
				return ErrBotConflict
			}
			return requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE bot_turn_steps SET state=?,result=?,effect_ref=?,updated_at=? WHERE conversation_id=? AND turn_no=? AND ordinal=?`,
				p.State, null(p.Result), null(p.EffectRef), ev.TS, p.ConversationID, p.TurnNo, p.Ordinal))
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		_, err = w.tx.ExecContext(w.ctx, `INSERT INTO bot_turn_steps(conversation_id,turn_no,ordinal,tool,args_hash,state,result,effect_ref,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			p.ConversationID, p.TurnNo, p.Ordinal, p.Tool, p.ArgsHash, p.State, null(p.Result), null(p.EffectRef), ev.TS, ev.TS)
		if err != nil || p.Tool != "@model" || p.Ordinal < BotModelOrdinal || p.State != "committed" {
			return err
		}
		retry, err := w.LatestBotModelAutoRetry(p.ConversationID, p.TurnNo)
		if err != nil || retry.Attempt == 0 || p.Ordinal != BotModelOrdinal+retry.AfterRequest {
			return err
		}
		return w.queueBotPublic(event.BotTurnState, ev.ThreadID, ev.TS, event.BotTurnStatePayload{
			BotID: retry.BotID, ConversationID: p.ConversationID, TurnNo: p.TurnNo, State: "resumed",
		})
	case event.BotInboxProcessed:
		var p event.BotInboxProcessedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		for _, id := range p.MessageIDs {
			if err := requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE bot_inbox SET processed_at=COALESCE(processed_at,?) WHERE message_id=? AND recipient=? AND (copy=1 OR state IN ('read','replied'))`, ev.TS, id, p.Recipient)); err != nil {
				return err
			}
		}
	}
	return nil
}

type BotTodo struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind"`
	SourceID       string     `json:"source_id"`
	BotID          string     `json:"bot_id"`
	ConversationID string     `json:"conversation_id"`
	MessageID      string     `json:"message_id"`
	CreatedAt      int64      `json:"created_at"`
	ClosedAt       int64      `json:"closed_at,omitempty"`
	MergeTodo      *MergeTodo `json:"merge_todo,omitempty"`
	ReasonCode     string     `json:"reason_code,omitempty"`
	Revision       int64      `json:"revision,omitempty"`
}

func (s *Store) BotTodos(ctx context.Context, kind, botID string, limit int) ([]BotTodo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.kind,t.source_id,c.bot_id,t.conversation_id,t.message_id,t.created_at,t.closed_at,t.reason_code,t.revision,COALESCE(b.flags,'{}')
	 FROM bot_todos t JOIN conversations c ON c.id=t.conversation_id LEFT JOIN bot_messages b ON b.id=t.message_id AND t.kind='blocked_change'
	 WHERE t.closed_at=0 AND (?='' OR t.kind=?) AND (?='' OR c.bot_id=?) ORDER BY t.created_at DESC,t.id LIMIT ?`, kind, kind, botID, botID, limit)
	if err != nil {
		return nil, err
	}
	out := []BotTodo{}
	err = collectRows(rows, func(r *sql.Rows) error {
		var t BotTodo
		var flags string
		if err := r.Scan(&t.ID, &t.Kind, &t.SourceID, &t.BotID, &t.ConversationID, &t.MessageID, &t.CreatedAt, &t.ClosedAt, &t.ReasonCode, &t.Revision, &flags); err != nil {
			return err
		}
		if t.Kind == mergeTodoKind {
			var err error
			t.MergeTodo, err = readMergeTodoFlags(flags)
			if err != nil {
				return err
			}
		}
		out = append(out, t)
		return nil
	})
	return out, err
}

func projectBotTodo(w *Writer, ev event.Event) error {
	var p event.BotTodoChangedPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	if p.TodoID == "" || p.SourceID == "" {
		return ErrBotConflict
	}
	if p.Kind == blockedWorkTodoKind {
		if a, ok := HelperInstallTodoAgent(p.SourceID); ok {
			return projectHelperInstallTodo(w, ev, p, a)
		}
		return projectBlockedWorkTodo(w, ev, p)
	}
	if p.Revision != 0 || p.ReasonCode != "" && (p.ReasonCode != event.BotTodoReasonStopped || ev.Actor != event.ActorSystem || p.Kind != "ask" || p.Action != "remove") {
		return ErrBotConflict
	}
	switch p.Action {
	case "upsert":
		m, err := resolveMessage(w.ctx, w.tx, p.ConversationID, p.MessageID)
		if err != nil {
			return err
		}
		if p.Kind == mergeTodoKind {
			detail, err := readMergeTodoFlags(string(m.Flags))
			if err != nil {
				return err
			}
			if detail != nil {
				return projectMergeTodoUpsert(w, ev, p, m, *detail)
			}
		}
		return requireBotRow(w.tx.ExecContext(w.ctx, `INSERT INTO bot_todos(id,kind,source_id,conversation_id,message_id,created_at) VALUES(?,?,?,?,?,?)
		 ON CONFLICT(kind,source_id) DO UPDATE SET closed_at=0 WHERE id=excluded.id AND message_id=excluded.message_id AND conversation_id=excluded.conversation_id`, p.TodoID, p.Kind, p.SourceID, p.ConversationID, p.MessageID, ev.TS))
	case "remove":
		return requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE bot_todos SET closed_at=CASE WHEN closed_at=0 THEN ? ELSE closed_at END WHERE id=? AND kind=? AND source_id=? AND conversation_id=? AND message_id=?`, ev.TS, p.TodoID, p.Kind, p.SourceID, p.ConversationID, p.MessageID))
	}
	return ErrBotConflict
}
