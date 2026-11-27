package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type CollaborationQuestion struct {
	SourceID        string `json:"id"`
	ConversationID  string `json:"conversation_id"`
	CollaborationID string `json:"collaboration_id,omitempty"`
	OwnerBot        string `json:"-"`
	Holder          string `json:"to"`
	Sender          string `json:"from"`
	Summary         string `json:"summary,omitempty"`
	HolderLayer     string `json:"holder_layer"`
	Deadline        *int64 `json:"deadline"`
	State           string `json:"status"`
	UserMessageID   string `json:"user_message_id,omitempty"`
	CreatedAt       int64  `json:"created_at"`
	UpdatedAt       int64  `json:"updated_at"`
}

func CollaborationQuestionLayer(actor string) string {
	switch actor {
	case "user":
		return "user"
	case event.BotSupervisorID:
		return "supervisor"
	}
	if strings.HasPrefix(actor, "agent:") {
		return "subagent"
	}
	return "lead"
}

type CollaborationQuestionEscalation struct {
	QuestionID      string `json:"question_id"`
	ConversationID  string `json:"conversation_id"`
	CollaborationID string `json:"collaboration_id,omitempty"`
	FromLayer       string `json:"from_layer"`
	ToLayer         string `json:"to_layer"`
	WaitedMinutes   int64  `json:"waited_minutes"`
	At              int64  `json:"at"`
	Automatic       bool   `json:"automatic"`
}

const collaborationQuestionSelect = `SELECT source_id,conversation_id,COALESCE(collaboration_id,''),owner_bot,holder,sender,deadline,state,COALESCE(user_message_id,''),created_at,updated_at,COALESCE(
 (SELECT summary FROM bot_collaboration_messages WHERE id=source_id),
 (SELECT substr(content,1,160) FROM messages WHERE id=source_id),'') FROM bot_collaboration_questions`

func scanCollaborationQuestion(row botRow) (CollaborationQuestion, error) {
	var q CollaborationQuestion
	err := row.Scan(&q.SourceID, &q.ConversationID, &q.CollaborationID, &q.OwnerBot, &q.Holder, &q.Sender, &q.Deadline, &q.State, &q.UserMessageID, &q.CreatedAt, &q.UpdatedAt, &q.Summary)
	q.HolderLayer = CollaborationQuestionLayer(q.Holder)
	q.Summary = strings.Join(strings.Fields(q.Summary), " ")
	return q, botNotFound(err)
}

func (s *Store) CollaborationQuestions(ctx context.Context, id string) ([]CollaborationQuestion, error) {
	return collaborationQuestionRows(ctx, s.db, collaborationQuestionSelect+` WHERE collaboration_id=? ORDER BY created_at,source_id LIMIT 200`, id)
}

func collaborationQuestionRows(ctx context.Context, q botQuerier, query string, args ...any) ([]CollaborationQuestion, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CollaborationQuestion{}
	for rows.Next() {
		v, err := scanCollaborationQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (w *Writer) CollaborationQuestion(source string) (CollaborationQuestion, error) {
	return scanCollaborationQuestion(w.tx.QueryRowContext(w.ctx, collaborationQuestionSelect+` WHERE source_id=?`, source))
}

// BeginCollaborationQuestion is called with the canonical source thread and
// owner, not a hierarchy supplied by the model. A direct report of the
// supervisor starts at that supervisor rather than inventing a lead.
func (w *Writer) BeginCollaborationQuestion(source string, c Conversation, collaborationID, sender string, child bool, now time.Time) (CollaborationQuestion, error) {
	holder := event.BotSupervisorID
	wait := 30 * time.Minute
	if (child || collaborationID != "") && c.BotID != event.BotSupervisorID {
		holder = c.BotID
		if child {
			wait = 10 * time.Minute
		}
	}
	if !child && c.BotID == event.BotSupervisorID {
		holder = "user"
	}
	deadline := any(now.Add(wait).UnixMilli())
	if holder == "user" {
		deadline = nil
	}
	res, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_collaboration_questions(source_id,conversation_id,collaboration_id,owner_bot,holder,sender,deadline,created_at,updated_at) VALUES(?,?,NULLIF(?,''),?,?,?,?,?,?) ON CONFLICT(source_id) DO NOTHING`, source, c.ID, collaborationID, c.BotID, holder, sender, deadline, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return CollaborationQuestion{}, err
	}
	q, err := w.CollaborationQuestion(source)
	if err != nil {
		return q, err
	}
	if q.ConversationID != c.ID || q.OwnerBot != c.BotID || q.CollaborationID != collaborationID {
		return q, ErrCollaborationDenied
	}
	n, err := res.RowsAffected()
	if err != nil {
		return q, err
	}
	if n == 1 {
		if err := w.collaborationQuestionSignal(q, "question_opened", now); err != nil {
			return q, err
		}
	}
	return q, nil
}

func (w *Writer) DueCollaborationQuestions(now time.Time) ([]CollaborationQuestion, error) {
	return collaborationQuestionRows(w.ctx, w.tx, collaborationQuestionSelect+` WHERE state='open' AND deadline<=? ORDER BY deadline,source_id LIMIT 100`, now.UnixMilli())
}

// EscalateCollaborationQuestion moves exactly one level. The caller must
// enqueue the destination notice or user todo in the same writer transaction.
const botCollaborationQuestionEscalated event.Type = "bot.collaboration.question.escalated"

func (w *Writer) EscalateCollaborationQuestion(source, actor string, automatic bool, now time.Time) (CollaborationQuestion, error) {
	q, err := w.CollaborationQuestion(source)
	if err != nil {
		return q, err
	}
	if q.State != "open" || q.Holder == "user" || (!automatic && q.Holder != actor) {
		return q, ErrCollaborationDenied
	}
	if automatic && (q.Deadline == nil || *q.Deadline > now.UnixMilli()) {
		return q, ErrCollaborationInvalid
	}
	from := q.Holder
	to := event.BotSupervisorID
	deadline := any(now.Add(30 * time.Minute).UnixMilli())
	if from == event.BotSupervisorID {
		to = "user"
		deadline = nil
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_questions SET holder=?,deadline=?,updated_at=? WHERE source_id=?`, to, deadline, now.UnixMilli(), source); err != nil {
		return q, err
	}
	c, err := w.Conversation(q.ConversationID)
	if err != nil {
		return q, err
	}
	ev := event.New(botCollaborationQuestionEscalated, event.ActorSystem, c.ThreadID, CollaborationQuestionEscalation{QuestionID: source, ConversationID: c.ID, CollaborationID: q.CollaborationID, FromLayer: CollaborationQuestionLayer(from), ToLayer: CollaborationQuestionLayer(to), WaitedMinutes: max(0, now.UnixMilli()-q.UpdatedAt) / time.Minute.Milliseconds(), At: now.UnixMilli(), Automatic: automatic})
	ev.TS = now.UnixMilli()
	if _, err := w.Append(ev); err != nil {
		return q, err
	}
	if err := w.collaborationQuestionSignal(q, "question_escalated", now); err != nil {
		return q, err
	}

	if q.CollaborationID != "" {
		coll, err := readCollaboration(w.ctx, w.tx, q.CollaborationID)
		if err != nil {
			return q, err
		}
		if !coll.ReadOnly {
			if _, err := w.collaborationEvent(event.BotCollaborationChanged, CollaborationChange{CollaborationID: coll.ID, BotIDs: coll.Participants, Reason: "question_escalated", MessageID: source}); err != nil {
				return q, err
			}
		}
	}
	return w.CollaborationQuestion(source)
}

func (w *Writer) collaborationQuestionSignal(q CollaborationQuestion, reason string, now time.Time) error {
	c, err := w.Conversation(q.ConversationID)
	if err != nil {
		return err
	}
	signal := event.New(event.BotCollaborationQuestionChanged, event.ActorSystem, c.ThreadID, map[string]string{"conversation_id": c.ID, "question_id": q.SourceID, "reason": reason})
	signal.TS = now.UnixMilli()
	_, err = w.Append(signal)
	return err
}

func (w *Writer) LinkCollaborationUserQuestion(source, message string) error {
	res, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_questions SET user_message_id=? WHERE source_id=? AND holder='user' AND state='open' AND user_message_id IS NULL`, message, source)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrCollaborationDenied
	}
	return err
}

func (w *Writer) FinishCollaborationQuestion(source, actor, state string, now time.Time) error {
	if state != "answered" && state != "closed" {
		return ErrCollaborationInvalid
	}
	q, err := w.CollaborationQuestion(source)
	if err != nil {
		return err
	}
	if q.Holder != actor && !(actor == q.OwnerBot && state == "closed") {
		return ErrCollaborationDenied
	}
	if q.State == state {
		return nil
	}
	if q.State != "open" {
		return ErrCollaborationClosed
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_questions SET state=?,deadline=NULL,updated_at=? WHERE source_id=?`, state, now.UnixMilli(), source); err != nil {
		return err
	}
	return w.collaborationQuestionSignal(q, "question_"+state, now)
}

// SubscribeCollaborationTask authorizes the stable task ID in the requesting
// bot's existing project scope. The caller wakes the bot if already complete.
func (w *Writer) SubscribeCollaborationTask(actor, task string, now time.Time) (bool, error) {
	b, err := w.Bot(actor)
	if err != nil {
		return false, err
	}
	if b.ArchivedAt != 0 {
		return false, ErrCollaborationDenied
	}
	var project, status string
	err = w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(project_id,''),status FROM tasks WHERE id=?`, task).Scan(&project, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrCollaborationDenied
	}
	if err != nil {
		return false, err
	}
	if actor != event.BotSupervisorID && (project == "" || project != b.ProjectID) {
		return false, ErrCollaborationDenied
	}
	complete := status == event.TaskDone
	var fulfilled any
	if complete {
		fulfilled = now.UnixMilli()
	}
	res, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_collaboration_subscriptions(bot_id,task_id,fulfilled_at) VALUES(?,?,?) ON CONFLICT(bot_id,task_id) DO NOTHING`, actor, task, fulfilled)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1 && complete, err
}

type CollaborationTaskWake struct{ BotID, TaskID string }

// The persisted task projection is authoritative; reconciling it also safely
// delivers completions that arrived before startup or during a crash.
func (w *Writer) ReadyCollaborationTaskWakes(now time.Time) ([]CollaborationTaskWake, error) {
	rows, err := w.tx.QueryContext(w.ctx, `SELECT s.bot_id,s.task_id FROM bot_collaboration_subscriptions s JOIN tasks t ON t.id=s.task_id JOIN bots b ON b.id=s.bot_id WHERE s.fulfilled_at IS NULL AND t.status=? AND b.archived_at=0 AND (b.id=? OR b.project_id=t.project_id) ORDER BY s.bot_id,s.task_id LIMIT 100`, event.TaskDone, event.BotSupervisorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CollaborationTaskWake{}
	for rows.Next() {
		var v CollaborationTaskWake
		if err := rows.Scan(&v.BotID, &v.TaskID); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, v := range out {
		if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_subscriptions SET fulfilled_at=? WHERE bot_id=? AND task_id=? AND fulfilled_at IS NULL`, now.UnixMilli(), v.BotID, v.TaskID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) OpenCollaborationQuestions(ctx context.Context) ([]CollaborationQuestion, error) {
	return collaborationQuestionRows(ctx, s.db, collaborationQuestionSelect+` WHERE state='open' ORDER BY created_at,source_id LIMIT 200`)
}

func (s *Store) CollaborationQuestionEvents(ctx context.Context, threadID string) ([]CollaborationQuestionEscalation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT CAST(payload AS BLOB) FROM events WHERE type=? AND thread_id=? ORDER BY seq`, botCollaborationQuestionEscalated, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CollaborationQuestionEscalation{}
	for rows.Next() {
		var e event.Event
		if err := rows.Scan(&e.Payload); err != nil {
			return nil, err
		}
		var p CollaborationQuestionEscalation
		if err := e.Decode(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RevealAgentQuestion adds the first user delivery of the original question.
// Only the escalation writer can call it, with a holder already advanced to
// user. The bound child message and stored wait state remain canonical.
func (w *Writer) RevealAgentQuestion(q CollaborationQuestion, now time.Time) error {
	if q.Holder != "user" || q.State != "open" || q.UserMessageID != "" {
		return ErrCollaborationInvalid
	}
	res, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_inbox(message_id,recipient,copy,authority,message_seq,ready_at,state)
 SELECT m.id,'user',0,'data',m.message_seq,?,'sending' FROM bot_messages m JOIN bot_collaboration_questions q ON q.source_id=m.id AND q.conversation_id=m.conversation_id
 WHERE m.id=? AND m.origin='agent' AND m.kind='ask' AND q.holder='user' AND q.state='open'`, now.UnixMilli(), q.SourceID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrCollaborationDenied
	}
	return w.LinkCollaborationUserQuestion(q.SourceID, q.SourceID)
}

func (w *Writer) CollaborationQuestionByUserMessage(message string) (CollaborationQuestion, error) {
	return scanCollaborationQuestion(w.tx.QueryRowContext(w.ctx, collaborationQuestionSelect+` WHERE user_message_id=?`, message))
}

func (s *Store) CollaborationQuestionContent(ctx context.Context, actor, source string) (string, error) {
	var body string
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN q.collaboration_id IS NULL THEN m.content ELSE p.summary END
 FROM bot_collaboration_questions q LEFT JOIN messages m ON m.id=q.source_id
 LEFT JOIN bot_collaboration_messages p ON p.id=q.source_id AND p.collaboration_id=q.collaboration_id
 WHERE q.source_id=? AND q.holder=? AND q.state='open'`, source, actor).Scan(&body)
	return body, botNotFound(err)
}

// CollaborationQuestionDeadline exposes the current human-visible layer, not
// the unrelated guest authorization deadline of a child MCP wait.
func (s *Store) CollaborationQuestionDeadline(ctx context.Context, message string) (int64, bool, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(deadline,0) FROM bot_collaboration_questions WHERE source_id=? OR user_message_id=?`, message, message).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return at, err == nil, err
}
