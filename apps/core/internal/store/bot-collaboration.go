package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

const CollaborationQueueLimit = 50

var (
	ErrCollaborationClosed    = errors.New("collaboration is read-only")
	ErrCollaborationDenied    = errors.New("collaboration access denied")
	ErrCollaborationInvalid   = errors.New("invalid collaboration request")
	ErrCollaborationQueueFull = errors.New("collaboration recipient queue full")
	ErrCollaborationBudget    = errors.New("collaboration turn budget exhausted")
)

type Collaboration struct {
	ID             string   `json:"id"`
	Participants   []string `json:"participants"`
	Topic          string   `json:"topic"`
	StartedAt      int64    `json:"started_at"`
	EndedAt        *int64   `json:"ended_at,omitempty"`
	ReadOnly       bool     `json:"read_only"`
	LegacyThreadID string   `json:"legacy_thread_id,omitempty"`
	StopReason     string   `json:"stop_reason,omitempty"`
	PausedReason   string   `json:"paused_reason,omitempty"`
	ResumeAt       *int64   `json:"resume_at,omitempty"`
	Rounds         int      `json:"rounds"`
	NoProgress     int      `json:"-"`
}

type CollaborationChange struct {
	CollaborationID string   `json:"collaboration_id"`
	BotIDs          []string `json:"bot_ids,omitempty"`
	BotID           string   `json:"bot_id,omitempty"`
	Reason          string   `json:"reason"`
	MessageID       string   `json:"message_id,omitempty"`
}

type CollaborationMessage struct {
	ID              string `json:"id"`
	Seq             int64  `json:"seq"`
	CollaborationID string `json:"collaboration_id"`
	Sender          string `json:"sender"`
	Recipient       string `json:"recipient"`
	Intent          string `json:"intent"`
	Priority        string `json:"priority"`
	Body            string `json:"body"`
	Summary         string `json:"summary"`
	CreatedAt       int64  `json:"created_at"`
	ExpiresAt       int64  `json:"expires_at"`
	Supersedes      string `json:"supersedes,omitempty"`
	MergeKey        string `json:"merge_key,omitempty"`
	State           string `json:"state"`
}

type CollaborationSend struct {
	CollaborationID, Recipient, Intent, Priority, Body, Summary, Supersedes, MergeKey string
	TTL                                                                               time.Duration
}

// CollaborationIntent is represented as data irrespective of its priority.
// These are inputs to the Hub's adapter, never user-supplied authority fields.
type CollaborationInbox struct {
	Total      int         `json:"total"`
	Pending    []InboxItem `json:"pending"`
	Expired    []string    `json:"expired"`
	Superseded []string    `json:"superseded"`
	Dropped    []string    `json:"dropped"`
}

const collaborationSelect = `SELECT c.id,c.topic,c.started_at,c.ended_at,COALESCE(c.legacy_thread_id,''),c.stop_reason,c.rounds,c.no_progress,c.pause_until FROM bot_collaborations c`
const collaborationMessageSelect = `SELECT id,seq,collaboration_id,sender,recipient,intent,priority,body,summary,created_at,expires_at,supersedes,merge_key,state FROM bot_collaboration_messages`

func scanCollaboration(row botRow) (Collaboration, error) {
	c := Collaboration{Participants: []string{}}
	err := row.Scan(&c.ID, &c.Topic, &c.StartedAt, &c.EndedAt, &c.LegacyThreadID, &c.StopReason, &c.Rounds, &c.NoProgress, &c.ResumeAt)
	c.ReadOnly = c.EndedAt != nil
	if !c.ReadOnly && c.ResumeAt != nil {
		c.PausedReason = "hourly_quota"
	}
	return c, botNotFound(err)
}

func collaborationMembers(ctx context.Context, q botQuerier, id string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT bot_id FROM bot_collaboration_members WHERE collaboration_id=? ORDER BY bot_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var bot string
		if err := rows.Scan(&bot); err != nil {
			return nil, err
		}
		out = append(out, bot)
	}
	return out, rows.Err()
}

func readCollaboration(ctx context.Context, q botQuerier, id string) (Collaboration, error) {
	c, err := scanCollaboration(q.QueryRowContext(ctx, collaborationSelect+` WHERE c.id=?`, id))
	if err != nil {
		return c, err
	}
	c.Participants, err = collaborationMembers(ctx, q, id)
	return c, err
}

func (s *Store) Collaboration(ctx context.Context, id string) (Collaboration, error) {
	return readCollaboration(ctx, s.db, id)
}

func (s *Store) Collaborations(ctx context.Context, bot string) ([]Collaboration, error) {
	rows, err := s.db.QueryContext(ctx, collaborationSelect+` WHERE (c.legacy_thread_id IS NULL OR EXISTS(SELECT 1 FROM bot_collaboration_members WHERE collaboration_id=c.id)) AND (?='' OR EXISTS(SELECT 1 FROM bot_collaboration_members WHERE collaboration_id=c.id AND bot_id=?)) ORDER BY c.started_at DESC,c.id LIMIT 200`, bot, bot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Collaboration{}
	for rows.Next() {
		c, err := scanCollaboration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Participants, err = collaborationMembers(ctx, s.db, out[i].ID)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func scanCollaborationMessage(row botRow) (CollaborationMessage, error) {
	var m CollaborationMessage
	err := row.Scan(&m.ID, &m.Seq, &m.CollaborationID, &m.Sender, &m.Recipient, &m.Intent, &m.Priority, &m.Body, &m.Summary, &m.CreatedAt, &m.ExpiresAt, &m.Supersedes, &m.MergeKey, &m.State)
	return m, botNotFound(err)
}

func (s *Store) CollaborationMessages(ctx context.Context, id string, after int64) ([]CollaborationMessage, error) {
	rows, err := s.db.QueryContext(ctx, collaborationMessageSelect+` WHERE collaboration_id=? AND seq>? ORDER BY seq LIMIT 200`, id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CollaborationMessage{}
	for rows.Next() {
		m, err := scanCollaborationMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) CollaborationEvents(ctx context.Context, id string, after int64) ([]event.Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq,id,ts,type,CAST(payload AS BLOB) FROM events WHERE type IN (?,?) AND json_extract(payload,'$.collaboration_id')=? AND seq>? ORDER BY seq LIMIT 200`, event.BotCollaborationChanged, event.BotCollaborationQueueChanged, id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []event.Event{}
	for rows.Next() {
		ev := event.Event{Actor: event.ActorSystem}
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.TS, &ev.Type, &ev.Payload); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (w *Writer) collaborationEvent(t event.Type, payload CollaborationChange) (event.Event, error) {
	return w.Append(event.New(t, event.ActorSystem, "", payload))
}

func (w *Writer) CreateCollaboration(actor, peer, topic string, now time.Time) (Collaboration, error) {
	topic = strings.TrimSpace(topic)
	if actor == peer || topic == "" || len(topic) > 400 {
		return Collaboration{}, ErrCollaborationInvalid
	}
	for _, id := range []string{actor, peer} {
		b, err := w.Bot(id)
		if errors.Is(err, ErrNotFound) {
			return Collaboration{}, ErrCollaborationDenied
		}
		if err != nil {
			return Collaboration{}, err
		}
		if b.Kind != "lead" || b.ArchivedAt != 0 {
			return Collaboration{}, ErrCollaborationDenied
		}
	}
	id := ids.New()
	if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_collaborations(id,topic,started_at) VALUES(?,?,?)`, id, topic, now.UnixMilli()); err != nil {
		return Collaboration{}, err
	}
	if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_collaboration_members VALUES(?,?),(?,?)`, id, actor, id, peer); err != nil {
		return Collaboration{}, err
	}
	c, err := readCollaboration(w.ctx, w.tx, id)
	if err != nil {
		return c, err
	}
	_, err = w.collaborationEvent(event.BotCollaborationChanged, CollaborationChange{CollaborationID: id, BotIDs: c.Participants, Reason: "started"})
	return c, err
}

func (w *Writer) checkCollaborationActor(c Collaboration, actor string) error {
	for _, member := range c.Participants {
		if member != actor {
			continue
		}
		b, err := w.Bot(actor)
		if err != nil {
			return err
		}
		if b.ArchivedAt != 0 {
			return ErrCollaborationDenied
		}
		return nil
	}
	return ErrCollaborationDenied
}

func collaborationDigest(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(strings.Fields(value), " "))))
}

// Bound the summary to one sentence and never use the raw body as a fallback
// for supervisors. A sender that does not summarize still generates metadata.
func collaborationSummary(value, body string) string {
	for _, line := range strings.Split(value, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			continue
		}
		if i := strings.IndexAny(line, ".!?。！？"); i >= 0 {
			_, n := utf8.DecodeRuneInString(line[i:])
			line = line[:i+n]
		}
		if normalizedBody := strings.Join(strings.Fields(body), " "); normalizedBody != "" && strings.Contains(strings.ToLower(line), strings.ToLower(normalizedBody)) {
			break
		}
		r := []rune(line)
		if len(r) > 160 {
			return string(r[:160]) + "…"
		}
		return line
	}
	return "有一条平级协作消息"
}

func (w *Writer) SendCollaboration(actor string, in CollaborationSend, now time.Time) (message CollaborationMessage, dedup bool, err error) {
	c, err := readCollaboration(w.ctx, w.tx, in.CollaborationID)
	if err != nil {
		return message, false, err
	}
	if err := w.checkCollaborationActor(c, actor); err != nil {
		return message, false, err
	}
	if c.ReadOnly {
		return message, false, ErrCollaborationClosed
	}
	if in.Recipient == actor {
		return message, false, ErrCollaborationInvalid
	}
	if err := w.checkCollaborationActor(c, in.Recipient); err != nil {
		return message, false, err
	}
	switch in.Intent {
	case "tell":
		if in.TTL == 0 {
			in.TTL = 30 * time.Minute
		}
	case "ask":
		if in.TTL == 0 {
			in.TTL = 2 * time.Hour
		}
	default:
		return message, false, ErrCollaborationInvalid
	}
	if in.Priority == "" {
		in.Priority = "normal"
	}
	switch in.Priority {
	case "normal", "low", "interrupt":
	default:
		return message, false, ErrCollaborationInvalid
	}
	if in.TTL < time.Millisecond || in.TTL > 24*time.Hour || strings.TrimSpace(in.Body) == "" || len(in.Body) > 16000 || len(in.MergeKey) > 128 {
		return message, false, ErrCollaborationInvalid
	}
	if err := w.ExpireCollaborationQueue(now); err != nil {
		return message, false, err
	}
	digest := collaborationDigest(in.Intent + "\n" + in.Body)
	existing, err := scanCollaborationMessage(w.tx.QueryRowContext(w.ctx, collaborationMessageSelect+` WHERE collaboration_id=? AND sender=? AND recipient=? AND digest=? AND expires_at>? AND state IN ('pending','claimed') ORDER BY seq DESC LIMIT 1`, c.ID, actor, in.Recipient, digest, now.UnixMilli()))
	if err == nil {
		return existing, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return message, false, err
	}
	if in.Supersedes != "" {
		target, err := scanCollaborationMessage(w.tx.QueryRowContext(w.ctx, collaborationMessageSelect+` WHERE id=? AND collaboration_id=? AND sender=? AND recipient=?`, in.Supersedes, c.ID, actor, in.Recipient))
		if errors.Is(err, ErrNotFound) {
			return message, false, ErrCollaborationDenied
		}
		if err != nil {
			return message, false, err
		}
		if target.State == "pending" {
			if err := w.transitionCollaborationQueue(target.ID, c.ID, in.Recipient, "superseded", now); err != nil {
				return message, false, err
			}
		}
	}
	if in.MergeKey != "" {
		rows, err := w.tx.QueryContext(w.ctx, `SELECT id FROM bot_collaboration_messages WHERE collaboration_id=? AND sender=? AND recipient=? AND merge_key=? AND state='pending' ORDER BY seq`, c.ID, actor, in.Recipient, in.MergeKey)
		if err != nil {
			return message, false, err
		}
		list, err := w.readCollaborationIDs(rows)
		if err != nil {
			return message, false, err
		}
		for _, id := range list {
			if err := w.transitionCollaborationQueue(id, c.ID, in.Recipient, "superseded", now); err != nil {
				return message, false, err
			}
		}
	}
	var n int
	if err := w.tx.QueryRowContext(w.ctx, `SELECT count(*) FROM bot_collaboration_messages WHERE recipient=? AND state='pending'`, in.Recipient).Scan(&n); err != nil {
		return message, false, err
	}
	if n >= CollaborationQueueLimit {
		var id, cid string
		err := w.tx.QueryRowContext(w.ctx, `SELECT id,collaboration_id FROM bot_collaboration_messages WHERE recipient=? AND state='pending' AND priority='low' ORDER BY seq LIMIT 1`, in.Recipient).Scan(&id, &cid)
		if errors.Is(err, sql.ErrNoRows) {
			return message, false, ErrCollaborationQueueFull
		}
		if err != nil {
			return message, false, err
		}
		if err := w.transitionCollaborationQueue(id, cid, in.Recipient, "dropped", now); err != nil {
			return message, false, err
		}
	}
	message = CollaborationMessage{ID: ids.New(), CollaborationID: c.ID, Sender: actor, Recipient: in.Recipient, Intent: in.Intent, Priority: in.Priority, Body: in.Body, Summary: collaborationSummary(in.Summary, in.Body), CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(in.TTL).UnixMilli(), Supersedes: in.Supersedes, MergeKey: in.MergeKey, State: "pending"}
	ev, err := w.collaborationEvent(event.BotCollaborationChanged, CollaborationChange{CollaborationID: c.ID, BotIDs: c.Participants, Reason: "message", MessageID: message.ID})
	if err != nil {
		return message, false, err
	}
	message.Seq = ev.Seq
	_, err = w.tx.ExecContext(w.ctx, `INSERT INTO bot_collaboration_messages(id,seq,collaboration_id,sender,recipient,intent,priority,body,summary,digest,created_at,expires_at,supersedes,merge_key,state) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, message.ID, message.Seq, c.ID, actor, in.Recipient, in.Intent, in.Priority, in.Body, message.Summary, digest, message.CreatedAt, message.ExpiresAt, in.Supersedes, in.MergeKey, message.State)
	if err != nil {
		return message, false, err
	}
	_, err = w.collaborationEvent(event.BotCollaborationQueueChanged, CollaborationChange{CollaborationID: c.ID, BotID: in.Recipient, Reason: "queued", MessageID: message.ID})
	return message, false, err
}

func (w *Writer) readCollaborationIDs(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (w *Writer) transitionCollaborationQueue(id, cid, bot, state string, now time.Time) error {
	res, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_messages SET state=? WHERE id=? AND state='pending'`, state, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if n == 0 || err != nil {
		return err
	}
	// An undelivered replaced/expired question cannot later ask a manager or
	// create a human todo. Once independently escalated it remains a real ask.
	if q, err := w.CollaborationQuestion(id); err == nil {
		if q.State == "open" && q.Holder == q.OwnerBot {
			if err := w.FinishCollaborationQuestion(id, q.OwnerBot, "closed", now); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}

	_, err = w.collaborationEvent(event.BotCollaborationQueueChanged, CollaborationChange{CollaborationID: cid, BotID: bot, Reason: state, MessageID: id})
	return err
}

func (w *Writer) ExpireCollaborationQueue(now time.Time) error {
	rows, err := w.tx.QueryContext(w.ctx, `SELECT id,collaboration_id,recipient FROM bot_collaboration_messages WHERE state='pending' AND expires_at<=? ORDER BY seq`, now.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	var changes [][3]string
	for rows.Next() {
		var a [3]string
		if err := rows.Scan(&a[0], &a[1], &a[2]); err != nil {
			return err
		}
		changes = append(changes, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, a := range changes {
		if err := w.transitionCollaborationQueue(a[0], a[1], a[2], "expired", now); err != nil {
			return err
		}
	}
	return nil
}

func readCollaborationQueue(ctx context.Context, q botQuerier, bot, cid string, now time.Time) (CollaborationInbox, error) {
	inbox := CollaborationInbox{Pending: []InboxItem{}, Expired: []string{}, Superseded: []string{}, Dropped: []string{}}
	rows, err := q.QueryContext(ctx, `SELECT id,seq,collaboration_id,sender,intent,priority,summary,expires_at,supersedes,merge_key,CASE WHEN state='pending' AND expires_at<=? THEN 'expired' ELSE state END FROM bot_collaboration_messages WHERE recipient=? AND EXISTS(SELECT 1 FROM bot_collaborations c WHERE c.id=collaboration_id AND c.ended_at IS NULL) AND (?='' OR collaboration_id=?) AND (state='pending' OR (reported=0 AND state IN ('expired','superseded','dropped'))) ORDER BY CASE priority WHEN 'interrupt' THEN 0 WHEN 'normal' THEN 1 ELSE 2 END,seq`, now.UnixMilli(), bot, cid, cid)
	if err != nil {
		return inbox, err
	}
	defer rows.Close()
	for rows.Next() {
		item := InboxItem{Authority: "data"}
		var state string
		if err := rows.Scan(&item.ID, &item.Seq, &item.CollaborationID, &item.Actor, &item.Intent, &item.Priority, &item.Summary, &item.ExpiresAt, &item.Supersedes, &item.MergeKey, &state); err != nil {
			return inbox, err
		}
		item.Ref = item.ID
		inbox.Total++
		switch state {
		case "pending":
			inbox.Pending = append(inbox.Pending, item)
		case "expired":
			inbox.Expired = append(inbox.Expired, item.ID)
		case "superseded":
			inbox.Superseded = append(inbox.Superseded, item.ID)
		case "dropped":
			inbox.Dropped = append(inbox.Dropped, item.ID)
		}
	}
	return inbox, rows.Err()
}

func (s *Store) CollaborationQueue(ctx context.Context, bot string, now time.Time) (CollaborationInbox, error) {
	return readCollaborationQueue(ctx, s.db, bot, "", now)
}

func (s *Store) CollaborationQueueFor(ctx context.Context, bot, id string, now time.Time) (CollaborationInbox, error) {
	return readCollaborationQueue(ctx, s.db, bot, id, now)
}

// CollaborationSummaries is the only collaboration history projection for
// the supervisor driver. It deliberately does not select the message body.
func (s *Store) CollaborationSummaries(ctx context.Context, after int64, limit int) ([]InboxItem, error) {
	order := " ASC"
	if limit < 0 {
		limit = -limit
		order = " DESC"
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,seq,collaboration_id,sender,intent,priority,summary FROM bot_collaboration_messages WHERE seq>? ORDER BY seq`+order+` LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InboxItem{}
	for rows.Next() {
		item := InboxItem{Authority: "data"}
		if err := rows.Scan(&item.ID, &item.Seq, &item.CollaborationID, &item.Actor, &item.Intent, &item.Priority, &item.Summary); err != nil {
			return nil, err
		}
		item.Ref = item.ID
		out = append(out, item)
	}
	return out, rows.Err()
}

// WithCollaborationMutation reuses the writer's savepoint bookkeeping so a
// rejected tool cannot commit half a supersede or publish rolled-back events.
func (w *Writer) WithCollaborationMutation(fn func() error) error { return w.botAgentSavepoint(fn) }
