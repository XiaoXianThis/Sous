package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	projectkey "github.com/XiaoXianThis/Sous/apps/core/internal/project"
)

var (
	ErrBotChatDisabled = errors.New("bot chat is not enabled")
	ErrBotConflict     = errors.New("bot chat state changed")
)

type botQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type botRow interface{ Scan(...any) error }

const BuiltinBotDriver = "builtin"

type Bot struct {
	ID             string          `json:"id"`
	Driver         string          `json:"driver"`
	Kind           string          `json:"kind"`
	ProjectID      string          `json:"project_id,omitempty"`
	Name           string          `json:"name"`
	Avatar         json.RawMessage `json:"avatar"`
	Persona        string          `json:"persona"`
	Perms          json.RawMessage `json:"-"`
	PermVersion    int64           `json:"perm_version"`
	ProfileVersion int64           `json:"profile_version"`
	CreatedAt      int64           `json:"created_at"`
	UpdatedAt      int64           `json:"updated_at"`
	ArchivedAt     int64           `json:"archived_at,omitempty"`
}

const botCols = `id,kind,COALESCE(project_id,''),name,avatar,persona,perms,perm_version,profile_version,created_at,updated_at,archived_at,driver`

func scanBot(row botRow) (Bot, error) {
	var b Bot
	var avatar, perms string
	err := row.Scan(&b.ID, &b.Kind, &b.ProjectID, &b.Name, &avatar, &b.Persona, &perms, &b.PermVersion, &b.ProfileVersion, &b.CreatedAt, &b.UpdatedAt, &b.ArchivedAt, &b.Driver)
	b.Avatar, b.Perms = json.RawMessage(avatar), json.RawMessage(perms)
	return b, botNotFound(err)
}

func botNotFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func botForProject(ctx context.Context, q botQuerier, projectID string) (Bot, error) {
	if projectID == "" || projectID == projectkey.MiscID {
		return scanBot(q.QueryRowContext(ctx, `SELECT `+botCols+` FROM bots WHERE id=?`, event.BotSupervisorID))
	}
	return scanBot(q.QueryRowContext(ctx, `SELECT `+botCols+` FROM bots WHERE project_id=?`, projectID))
}

func (s *Store) Bot(ctx context.Context, id string) (Bot, error) {
	return scanBot(s.db.QueryRowContext(ctx, `SELECT `+botCols+` FROM bots WHERE id=?`, id))
}

func (s *Store) BotForProject(ctx context.Context, projectID string) (Bot, error) {
	return botForProject(ctx, s.db, projectID)
}

func (w *Writer) Bot(id string) (Bot, error) {
	return scanBot(w.tx.QueryRowContext(w.ctx, `SELECT `+botCols+` FROM bots WHERE id=?`, id))
}

func (w *Writer) BotForProject(projectID string) (Bot, error) {
	return botForProject(w.ctx, w.tx, projectID)
}

func (s *Store) Bots(ctx context.Context, includeArchived bool) ([]Bot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+botCols+` FROM bots WHERE ? OR archived_at=0 ORDER BY id='sup' DESC,updated_at DESC,id`, includeArchived)
	if err != nil {
		return nil, err
	}
	out := []Bot{}
	err = collectRows(rows, func(r *sql.Rows) error {
		b, err := scanBot(r)
		if err == nil {
			out = append(out, b)
		}
		return err
	})
	return out, err
}

type Conversation struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	BotID      string `json:"bot_id"`
	ThreadID   string `json:"-"`
	ParentID   string `json:"parent_id,omitempty"`
	SubjectID  string `json:"subject_id,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	LastSeq    int64  `json:"last_message_seq"`
	UpdatedAt  int64  `json:"updated_at"`
	ArchivedAt int64  `json:"archived_at,omitempty"`
}

const conversationCols = `id,kind,bot_id,thread_id,COALESCE(parent_id,''),COALESCE(subject_id,''),created_at,last_seq,updated_at,archived_at`

func scanConversation(row botRow) (Conversation, error) {
	var v Conversation
	err := row.Scan(&v.ID, &v.Kind, &v.BotID, &v.ThreadID, &v.ParentID, &v.SubjectID, &v.CreatedAt, &v.LastSeq, &v.UpdatedAt, &v.ArchivedAt)
	return v, botNotFound(err)
}

func botMainConversation(ctx context.Context, q botQuerier, botID string) (Conversation, error) {
	return scanConversation(q.QueryRowContext(ctx, `SELECT `+conversationCols+` FROM conversations WHERE bot_id=? AND kind='main'`, botID))
}

func (s *Store) BotMainConversation(ctx context.Context, botID string) (Conversation, error) {
	return botMainConversation(ctx, s.db, botID)
}

func (s *Store) Conversation(ctx context.Context, id string) (Conversation, error) {
	return scanConversation(s.db.QueryRowContext(ctx, `SELECT `+conversationCols+` FROM conversations WHERE id=?`, id))
}

func (w *Writer) Conversation(id string) (Conversation, error) {
	return scanConversation(w.tx.QueryRowContext(w.ctx, `SELECT `+conversationCols+` FROM conversations WHERE id=?`, id))
}

func (w *Writer) BotMainConversation(botID string) (Conversation, error) {
	return botMainConversation(w.ctx, w.tx, botID)
}

func (s *Store) ConversationForThread(ctx context.Context, threadID string) (Conversation, error) {
	return scanConversation(s.db.QueryRowContext(ctx, `SELECT `+conversationCols+` FROM conversations WHERE thread_id=?`, threadID))
}

func (s *Store) ConversationForSubject(ctx context.Context, kind, subjectID string) (Conversation, error) {
	return scanConversation(s.db.QueryRowContext(ctx, `SELECT `+conversationCols+` FROM conversations WHERE kind=? AND subject_id=?`, kind, subjectID))
}

// Conversations lists main conversations, or a main conversation's children.
func (s *Store) Conversations(ctx context.Context, parentID string, includeArchived bool) ([]Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+conversationCols+` FROM conversations WHERE ifnull(parent_id,'')=? AND (? OR archived_at=0)
	 ORDER BY bot_id='sup' DESC,last_seq DESC,created_at DESC,id`, parentID, includeArchived)
	if err != nil {
		return nil, err
	}
	out := []Conversation{}
	err = collectRows(rows, func(r *sql.Rows) error {
		c, err := scanConversation(r)
		if err == nil {
			out = append(out, c)
		}
		return err
	})
	return out, err
}

type LegacyPart struct {
	ConversationID string `json:"conversation_id"`
	ThreadID       string `json:"thread_id"`
	Kind           string `json:"kind"`
	Position       int    `json:"position"`
	CutoffSeq      int64  `json:"cutoff_seq"`
}

func (s *Store) LegacyParts(ctx context.Context, conversationID string) ([]LegacyPart, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT conversation_id,thread_id,kind,position,cutoff_seq FROM conversation_legacy_parts WHERE conversation_id=? ORDER BY position`, conversationID)
	if err != nil {
		return nil, err
	}
	out := []LegacyPart{}
	err = collectRows(rows, func(r *sql.Rows) error {
		var p LegacyPart
		if err := r.Scan(&p.ConversationID, &p.ThreadID, &p.Kind, &p.Position, &p.CutoffSeq); err != nil {
			return err
		}
		out = append(out, p)
		return nil
	})
	return out, err
}

func (s *Store) LegacyPartForThread(ctx context.Context, threadID string) (LegacyPart, error) {
	var p LegacyPart
	err := s.db.QueryRowContext(ctx, `SELECT conversation_id,thread_id,kind,position,cutoff_seq FROM conversation_legacy_parts WHERE thread_id=?`, threadID).
		Scan(&p.ConversationID, &p.ThreadID, &p.Kind, &p.Position, &p.CutoffSeq)
	return p, botNotFound(err)
}

// BotLegacySegments returns only segment summaries, not the source messages
// or old profile snapshots. A caller must independently authorize the bot.
func (s *Store) BotLegacySegments(ctx context.Context, conversationID string, limit int) ([]Segment, error) {
	if limit <= 0 {
		return []Segment{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.thread_id,s.segment,s.covers_up_to,s.summary,s.reason,s.model,s.input_tokens,s.event_seq,s.created_at
	 FROM conversation_legacy_parts l JOIN thread_segments s ON s.thread_id=l.thread_id
	 WHERE l.conversation_id=? AND l.kind='history' AND s.segment=(SELECT max(x.segment) FROM thread_segments x
	 WHERE x.thread_id=l.thread_id AND x.covers_up_to<=l.cutoff_seq) ORDER BY l.position DESC LIMIT ?`, conversationID, limit)
	if err != nil {
		return nil, err
	}
	out := []Segment{}
	err = collectRows(rows, func(r *sql.Rows) error {
		var s Segment
		if err := r.Scan(&s.ThreadID, &s.Segment, &s.CoversUpTo, &s.Summary, &s.Reason, &s.Model, &s.InputTokens, &s.Seq, &s.CreatedAt); err != nil {
			return err
		}
		out = append(out, s)
		return nil
	})
	return out, err
}

// BotAutoWorkOwnership distinguishes adopted history (no delegation) from
// new jobs, which legacy workers must not claim when the feature is off.
type BotAutoWorkOwnership struct {
	TaskID       string
	BotID        string
	DelegationID string
	Policy       json.RawMessage
}

func (s *Store) BotAutoWorkOwnership(ctx context.Context, taskID string) (BotAutoWorkOwnership, error) {
	out := BotAutoWorkOwnership{TaskID: taskID}
	var policy string
	err := s.db.QueryRowContext(ctx, `SELECT ifnull(bot_id,''),ifnull(delegation_id,''),bot_policy FROM auto_work WHERE id=?`, taskID).Scan(&out.BotID, &out.DelegationID, &policy)
	out.Policy = json.RawMessage(policy)
	return out, botNotFound(err)
}

func botJSON(raw json.RawMessage, fallback string) string {
	if len(raw) != 0 {
		return string(raw)
	}
	return fallback
}

func requireBotRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrBotConflict
	}
	return nil
}

func botParticipant(s string) bool {
	return s == "user" || (strings.HasPrefix(s, "bot:") && len(s) > 4) || (strings.HasPrefix(s, "agent:") && len(s) > 6)
}

func projectBotChat(w *Writer, ev event.Event) error {
	if !w.botChat {
		return ErrBotChatDisabled
	}
	switch ev.Type {
	case event.BotBackfilled:
		return backfillBotChat(w, ev)
	case event.BotPut:
		return projectBotPut(w, ev)
	case event.BotConversationPut:
		return projectConversationPut(w, ev)
	case event.BotMessageRouted:
		return projectBotMessage(w, ev)
	case event.BotMessageReceipt:
		return projectBotReceipt(w, ev)
	case event.BotConversationRead:
		return projectBotRead(w, ev)
	case event.BotTodoChanged:
		return projectBotTodo(w, ev)
	case event.BotDelegationPut:
		return projectBotDelegation(w, ev)
	case event.BotAutoWorkAssigned:
		return projectBotAutoWork(w, ev)
	case event.BotTurnStarted, event.BotTurnFinished, event.BotTurnModelRetry, event.BotTurnStep, event.BotInboxProcessed:
		return projectBotTurn(w, ev)
	}
	return fmt.Errorf("unknown bot projection %q", ev.Type)
}

func projectBotPut(w *Writer, ev event.Event) error {
	var p event.BotPutPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	b, err := scanBot(w.tx.QueryRowContext(w.ctx, `SELECT `+botCols+` FROM bots WHERE id=?`, p.BotID))
	created := errors.Is(err, ErrNotFound)
	if err != nil && !created {
		return err
	}
	reason := "profile"
	if created {
		if ev.Actor != event.ActorSystem || p.Name == nil || p.ProjectID == projectkey.MiscID || p.ExpectedPermVersion != nil || p.ExpectedProfile != nil {
			return ErrBotConflict
		}
		kind := "supervisor"
		if p.ProjectID != "" {
			kind = "lead"
			var exists bool
			if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=?)`, p.ProjectID).Scan(&exists); err != nil {
				return err
			} else if !exists {
				return ErrNotFound
			}
		}
		if _, err = w.tx.ExecContext(w.ctx, `INSERT INTO bots(id,kind,project_id,name,avatar,persona,perms,profile_version,created_at,updated_at,archived_at)
		 VALUES(?,?,?,?,?,COALESCE(?,''),?,?,?,?,COALESCE(?,0))`, p.BotID, kind, null(p.ProjectID), p.Name, botJSON(p.Avatar, "{}"), p.Persona,
			botJSON(p.Perms, "{}"), ev.Seq, ev.TS, ev.TS, p.ArchivedAt); err != nil {
			return err
		}
		reason = "created"
	} else {
		profile := p.Name != nil || len(p.Avatar) != 0 || p.Persona != nil
		perms := len(p.Perms) != 0
		lifecycle := p.ArchivedAt != nil
		switch {
		case p.ProjectID != "" && p.ProjectID != b.ProjectID:
			return ErrBotConflict
		case lifecycle && (ev.Actor != event.ActorSystem || b.ID == event.BotSupervisorID || profile || perms):
			return ErrBotConflict
		case !lifecycle && ev.Actor != event.ActorUser:
			return ErrBotConflict
		case profile == perms && !lifecycle:
			return ErrBotConflict
		case profile && (p.ExpectedProfile == nil || *p.ExpectedProfile != b.ProfileVersion):
			return ErrBotConflict
		case perms && (p.ExpectedPermVersion == nil || *p.ExpectedPermVersion != b.PermVersion):
			return ErrBotConflict
		}
		if _, err := w.tx.ExecContext(w.ctx, `UPDATE bots SET name=COALESCE(?,name),avatar=COALESCE(?,avatar),persona=COALESCE(?,persona),
		 perms=COALESCE(?,perms), profile_version=CASE WHEN ? THEN ? ELSE profile_version END,
		 perm_version=perm_version+?, updated_at=?, archived_at=COALESCE(?,archived_at) WHERE id=?`,
			p.Name, null(string(p.Avatar)), p.Persona, null(string(p.Perms)), profile, ev.Seq, perms, ev.TS, p.ArchivedAt, p.BotID); err != nil {
			return err
		}
		if perms {
			reason = "permissions"
		}
		if lifecycle {
			reason = "restored"
			if *p.ArchivedAt != 0 {
				reason = "archived"
				if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_delegations SET state='stopped',closed_at=? WHERE project_id=? AND state='active'`, ev.TS, b.ProjectID); err != nil {
					return err
				}
			}
			if _, err := w.tx.ExecContext(w.ctx, `UPDATE conversations SET archived_at=? WHERE bot_id=?`, p.ArchivedAt, b.ID); err != nil {
				return err
			}
		}
	}
	b, err = scanBot(w.tx.QueryRowContext(w.ctx, `SELECT `+botCols+` FROM bots WHERE id=?`, p.BotID))
	if err != nil {
		return err
	}
	// Append after the current event is recorded (see syncBotLifecycle).
	return w.queueBotPublic(event.BotChanged, "", ev.TS, event.BotChangedPayload{BotID: b.ID,
		ProjectID: b.ProjectID, ProfileVersion: b.ProfileVersion, PermVersion: b.PermVersion, Archived: b.ArchivedAt != 0, Reason: reason})
}

func projectConversationPut(w *Writer, ev event.Event) error {
	var p event.BotConversationPutPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	b, err := scanBot(w.tx.QueryRowContext(w.ctx, `SELECT `+botCols+` FROM bots WHERE id=?`, p.BotID))
	if err != nil {
		return err
	}
	var threadKind, threadProject string
	var created, updated int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT kind,project_id,created_at,updated_at FROM threads WHERE id=?`, ev.ThreadID).Scan(&threadKind, &threadProject, &created, &updated); err != nil {
		return botNotFound(err)
	}
	if threadProject == projectkey.MiscID {
		threadProject = ""
	}
	if threadProject != b.ProjectID || (p.Kind == "main" && threadKind != event.KindBotMain) ||
		(p.Kind == "topic" && threadKind != event.KindTopic) || (p.Kind == "agent" && threadKind != event.KindBotAgent) {
		return ErrBotConflict
	}
	if p.Kind != "main" {
		main, err := botMainConversation(w.ctx, w.tx, b.ID)
		if err != nil {
			return err
		}
		if p.ParentID != main.ID {
			return ErrBotConflict
		}
	}
	if p.Kind == "topic" {
		var valid bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM topics WHERE id=? AND discussion_thread_id=?)`, p.SubjectID, ev.ThreadID).Scan(&valid); err != nil || !valid {
			return errOrConflict(err)
		}
	}
	var last int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(max(event_seq),0) FROM messages WHERE thread_id=?`, ev.ThreadID).Scan(&last); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO conversations(id,kind,bot_id,thread_id,parent_id,subject_id,created_at,last_seq,updated_at,archived_at)
	 VALUES(?,?,?,?,?,?,?,?,?,?)`, p.ConversationID, p.Kind, b.ID, ev.ThreadID, null(p.ParentID), null(p.SubjectID), created, last, updated, b.ArchivedAt); err != nil {
		return err
	}
	members := append([]string{"user", "bot:" + b.ID}, p.Members...)
	for _, m := range members {
		if !botParticipant(m) || (m != "user" && m != "bot:"+b.ID && !(p.Kind == "agent" && strings.HasPrefix(m, "agent:"))) {
			return ErrBotConflict
		}
		if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO conversation_members(conversation_id,participant,joined_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, p.ConversationID, m, ev.TS); err != nil {
			return err
		}
	}
	return w.queueBotPublic(event.BotConversationChanged, ev.ThreadID, ev.TS, event.BotConversationChangedPayload{
		ConversationID: p.ConversationID, BotID: p.BotID, ParentID: p.ParentID, LastMessageSeq: last, Reason: "created",
	})
}

func (w *Writer) stampBotCompaction(ev *event.Event) error {
	var p event.CompactedPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	var sharedTopic bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM conversations WHERE kind='topic' AND thread_id=?)`, ev.ThreadID).Scan(&sharedTopic); err != nil {
		return err
	}
	if sharedTopic != p.BotChat {
		p.BotChat = sharedTopic
		var err error
		ev.Payload, err = json.Marshal(p)
		return err
	}
	return nil
}

func (w *Writer) queueBotPublic(typ event.Type, threadID string, ts int64, payload any) error {
	ev := event.New(typ, event.ActorSystem, threadID, payload)
	ev.TS = ts
	w.botPublic = append(w.botPublic, ev)
	return nil
}

func errOrConflict(err error) error {
	if err != nil {
		return err
	}
	return ErrBotConflict
}
