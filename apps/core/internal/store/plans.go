package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

// Topics and plans (decision 0034): signals, project topics, topic links
// and plans. Project topics live in the topics table with a project_id;
// their discussion thread is a thread of kind topic whose meeting_topic is
// the topic, so every message there belongs to it.

// Signal is one piece of outside material in a project's inbox.
type Signal struct {
	ID          string   `json:"id"`
	ProjectID   string   `json:"project_id"`
	Source      string   `json:"source"`
	ExternalID  string   `json:"external_id,omitempty"`
	Author      string   `json:"author,omitempty"`
	URL         string   `json:"url,omitempty"`
	Content     string   `json:"content"`
	Attachments []string `json:"attachments"`
	Fingerprint string   `json:"-"`
	Urgent      bool     `json:"urgent"`
	Status      string   `json:"status"`
	Kind        string   `json:"kind,omitempty"`
	Urgency     string   `json:"urgency,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	TopicID     string   `json:"topic_id,omitempty"`
	ReceivedSeq int64    `json:"received_seq"`
	CreatedAt   int64    `json:"created_at"`
	TriagedAt   int64    `json:"triaged_at,omitempty"`
	UpdatedAt   int64    `json:"updated_at"`
}

// ProjectTopic is a topic of a project, discussed in a thread of its own.
type ProjectTopic struct {
	ID          string      `json:"id"`
	ProjectID   string      `json:"project_id"`
	ThreadID    string      `json:"thread_id"`
	Title       string      `json:"title"`
	Kind        string      `json:"kind,omitempty"`
	Status      string      `json:"status"`
	Stage       string      `json:"stage"`
	CloseReason string      `json:"close_reason,omitempty"`
	Summary     string      `json:"summary,omitempty"`
	Heat        int         `json:"heat"`
	Board       event.Board `json:"board"`
	Origin      string      `json:"origin,omitempty"`
	FirstSeq    int64       `json:"first_seq"`
	CreatedAt   int64       `json:"created_at"`
	UpdatedAt   int64       `json:"updated_at"`
}

// TopicLink relates two project topics.
type TopicLink struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Kind      string `json:"kind"`
	CreatedAt int64  `json:"created_at"`
}

// Plan is one version of a plan.
type Plan struct {
	ID            string         `json:"id"`
	ProjectID     string         `json:"project_id"`
	TopicID       string         `json:"topic_id"`
	TopicIDs      []string       `json:"topic_ids"`
	PreviousID    string         `json:"previous_id,omitempty"`
	PredecessorID string         `json:"predecessor_id,omitempty"`
	Version       int            `json:"version"`
	Title         string         `json:"title"`
	Status        string         `json:"status"`
	Body          event.PlanBody `json:"body"`
	Note          string         `json:"note,omitempty"`
	ApprovedBy    string         `json:"approved_by,omitempty"`
	ApprovedVia   string         `json:"approved_via,omitempty"`
	ApprovedSeq   int64          `json:"approved_seq,omitempty"`
	ApprovedAt    int64          `json:"approved_at,omitempty"`
	RejectReason  string         `json:"reject_reason,omitempty"`
	TaskIDs       []string       `json:"task_ids"`
	SubmittedAt   int64          `json:"submitted_at,omitempty"`
	CreatedAt     int64          `json:"created_at"`
	UpdatedAt     int64          `json:"updated_at"`
}

// PlanComment is the user's comment on one paragraph of a plan.
type PlanComment struct {
	ID        string `json:"id"`
	PlanID    string `json:"plan_id"`
	Section   string `json:"section"`
	Index     int    `json:"index"`
	Text      string `json:"text"`
	CreatedAt int64  `json:"created_at"`
}

func projectPlans(w *Writer, ev event.Event) error {
	ctx, tx := w.ctx, w.tx
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	}
	switch ev.Type {
	case event.SignalReceived:
		var p event.SignalPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		atts, _ := json.Marshal(nonNilStrings(p.Attachments))
		return exec(`INSERT INTO signals(id, project_id, source, external_id, author, url, content, attachments, fingerprint, urgent, status, received_seq, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.SignalID, p.ProjectID, p.Source, p.ExternalID, p.Author, p.URL, p.Content, string(atts), p.Fingerprint, p.Urgent, event.SignalPending, ev.Seq, ev.TS, ev.TS)

	case event.SignalTriaged:
		var p event.SignalTriagedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		var old string
		if err := tx.QueryRowContext(ctx, `SELECT topic_id FROM signals WHERE id = ?`, p.SignalID).Scan(&old); err != nil {
			return err
		}
		triaged := ev.TS
		if p.Result == event.SignalPending {
			triaged = 0
		}
		if err := exec(`UPDATE signals SET status = ?, topic_id = ?, kind = ?, urgency = ?, reason = ?, triaged_at = ?, updated_at = ?,
			project_id = CASE WHEN ? != '' THEN ? ELSE project_id END WHERE id = ?`,
			p.Result, p.TopicID, p.Kind, p.Urgency, p.Reason, triaged, ev.TS, p.ProjectID, p.ProjectID, p.SignalID); err != nil {
			return err
		}
		if err := refreshHeat(w, old); err != nil {
			return err
		}
		if p.TopicID == "" || p.TopicID == old {
			return nil
		}
		// New material brings an ended topic back into discussion.
		if err := exec(`UPDATE topics SET status = 'open', stage = CASE WHEN status = 'closed' THEN 'discussing' ELSE stage END,
			close_reason = CASE WHEN status = 'closed' THEN '' ELSE close_reason END, updated_at = ? WHERE id = ? AND project_id != ''`, ev.TS, p.TopicID); err != nil {
			return err
		}
		return refreshHeat(w, p.TopicID)

	case event.TopicOpened:
		var p event.TopicOpenedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return exec(`INSERT INTO topics(id, thread_id, title, status, first_seq, created_at, updated_at, project_id, kind, stage, discussion_thread_id, origin, board)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.TopicID, p.ThreadID, TopicTitle(p.Title, ""), event.TopicOpen, ev.Seq, ev.TS, ev.TS, p.ProjectID, p.Kind, event.StageDiscussing, p.ThreadID, p.Origin, boardJSON(event.Board{}))

	case event.TopicBoard:
		var p event.TopicBoardPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		sets, args := []string{"updated_at = ?"}, []any{ev.TS}
		if p.Title != nil {
			sets, args = append(sets, "title = ?"), append(args, TopicTitle(*p.Title, ""))
		}
		if p.Board != nil {
			sets, args = append(sets, "board = ?", "summary = ?"), append(args, boardJSON(*p.Board), strings.TrimSpace(p.Board.Conclusion))
		}
		return exec(`UPDATE topics SET `+strings.Join(sets, ", ")+` WHERE id = ? AND project_id != ''`, append(args, p.TopicID)...)

	case event.TopicLinked:
		var p event.TopicLinkPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return exec(`INSERT INTO topic_links(from_id, to_id, kind, created_at) VALUES (?,?,?,?)
			ON CONFLICT(from_id, to_id) DO UPDATE SET kind = excluded.kind`, p.From, p.To, p.Kind, ev.TS)

	case event.TopicMerged:
		var p event.TopicMergedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		if err := exec(`UPDATE signals SET topic_id = ?, updated_at = ? WHERE topic_id = ?`, p.Into, ev.TS, p.From); err != nil {
			return err
		}
		if err := exec(`INSERT INTO topic_links(from_id, to_id, kind, created_at) VALUES (?,?,'duplicate',?)
			ON CONFLICT(from_id, to_id) DO UPDATE SET kind = 'duplicate'`, p.From, p.Into, ev.TS); err != nil {
			return err
		}
		if err := exec(`UPDATE topics SET status = 'closed', stage = ?, close_reason = 'merged', updated_at = ? WHERE id = ?`, event.StageEnded, ev.TS, p.From); err != nil {
			return err
		}
		if err := refreshHeat(w, p.From); err != nil {
			return err
		}
		return refreshHeat(w, p.Into)

	case event.TopicEnd:
		var p event.TopicClosedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		stage := event.StageEnded
		if p.Reason == "resolved" || p.Reason == "direct" {
			stage = event.StageResolved
		}
		return exec(`UPDATE topics SET status = 'closed', stage = ?, close_reason = ?, summary = CASE WHEN ? != '' THEN ? ELSE summary END, updated_at = ? WHERE id = ?`,
			stage, p.Reason, p.Summary, p.Summary, ev.TS, p.TopicID)

	case event.PlanDrafted, event.PlanRevised:
		var p event.PlanPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		body, err := json.Marshal(p.Body)
		if err != nil {
			return err
		}
		if err := exec(`INSERT INTO plans(id, project_id, topic_id, previous_id, predecessor_id, version, title, status, body, note, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.PlanID, p.ProjectID, p.TopicID, p.PreviousID, p.PredecessorID, p.Version, p.Title, event.PlanDraft, string(body), p.Note, ev.TS, ev.TS); err != nil {
			return err
		}
		topics := append([]string{p.TopicID}, p.TopicIDs...)
		for _, t := range topics {
			if err := exec(`INSERT OR IGNORE INTO plan_topics(plan_id, topic_id) VALUES (?,?)`, p.PlanID, t); err != nil {
				return err
			}
		}
		if p.PreviousID != "" {
			return exec(`UPDATE plans SET status = ?, updated_at = ? WHERE id = ?`, event.PlanSuperseded, ev.TS, p.PreviousID)
		}
		return nil

	case event.PlanSubmitted, event.PlanApproved, event.PlanRejected, event.PlanStarted, event.PlanCompleted:
		var p event.PlanActionPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		var topic string
		if err := tx.QueryRowContext(ctx, `SELECT topic_id FROM plans WHERE id = ?`, p.PlanID).Scan(&topic); err != nil {
			return err
		}
		switch ev.Type {
		case event.PlanSubmitted:
			if err := exec(`UPDATE plans SET status = ?, submitted_at = ?, updated_at = ? WHERE id = ?`, event.PlanPending, ev.TS, ev.TS, p.PlanID); err != nil {
				return err
			}
			return exec(`UPDATE topics SET stage = ?, status = 'open', updated_at = ? WHERE id = ?`, event.StagePlanned, ev.TS, topic)
		case event.PlanApproved:
			return exec(`UPDATE plans SET status = ?, approved_by = ?, approved_via = ?, approved_seq = ?, approved_at = ?, updated_at = ? WHERE id = ?`,
				event.PlanApprovedSt, ev.Actor, p.Via, ev.Seq, ev.TS, ev.TS, p.PlanID)
		case event.PlanRejected:
			if err := exec(`UPDATE plans SET status = ?, reject_reason = ?, updated_at = ? WHERE id = ?`, event.PlanRejectedSt, p.Reason, ev.TS, p.PlanID); err != nil {
				return err
			}
			if p.CloseTopic {
				return exec(`UPDATE topics SET status = 'closed', stage = ?, close_reason = 'rejected', updated_at = ? WHERE id = ?`, event.StageEnded, ev.TS, topic)
			}
			return exec(`UPDATE topics SET stage = ?, status = 'open', updated_at = ? WHERE id = ?`, event.StageDiscussing, ev.TS, topic)
		case event.PlanStarted:
			tasks, _ := json.Marshal(nonNilStrings(p.TaskIDs))
			if err := exec(`UPDATE plans SET status = ?, task_ids = ?, updated_at = ? WHERE id = ?`, event.PlanExecuting, string(tasks), ev.TS, p.PlanID); err != nil {
				return err
			}
			return exec(`UPDATE topics SET stage = ?, status = 'open', updated_at = ? WHERE id IN (SELECT topic_id FROM plan_topics WHERE plan_id = ?)`, event.StageExecuting, ev.TS, p.PlanID)
		case event.PlanCompleted:
			if err := exec(`UPDATE plans SET status = ?, updated_at = ? WHERE id = ?`, event.PlanDone, ev.TS, p.PlanID); err != nil {
				return err
			}
			return exec(`UPDATE topics SET status = 'closed', stage = ?, close_reason = 'resolved', updated_at = ? WHERE id = ?`, event.StageResolved, ev.TS, topic)
		}

	case event.PlanCommented:
		var p event.PlanCommentPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return exec(`INSERT INTO plan_comments(id, plan_id, section, idx, text, created_at) VALUES (?,?,?,?,?,?)`,
			p.CommentID, p.PlanID, p.Section, p.Index, p.Text, ev.TS)
	}
	return nil
}

// refreshHeat recounts the signals of a project topic.
func refreshHeat(w *Writer, topic string) error {
	if topic == "" {
		return nil
	}
	_, err := w.tx.ExecContext(w.ctx, `UPDATE topics SET heat = (SELECT COUNT(*) FROM signals WHERE topic_id = ?) WHERE id = ?`, topic, topic)
	return err
}

func boardJSON(b event.Board) string {
	if b.OpenQuestions == nil {
		b.OpenQuestions = []string{}
	}
	if b.Rejected == nil {
		b.Rejected = []event.RejectedIdea{}
	}
	raw, _ := json.Marshal(b)
	return string(raw)
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

const signalCols = `id, project_id, source, external_id, author, url, content, attachments, fingerprint, urgent, status, kind, urgency, reason, topic_id, received_seq, created_at, triaged_at, updated_at`

func scanSignals(rows *sql.Rows) ([]Signal, error) {
	defer rows.Close()
	out := []Signal{}
	for rows.Next() {
		var s Signal
		var atts string
		if err := rows.Scan(&s.ID, &s.ProjectID, &s.Source, &s.ExternalID, &s.Author, &s.URL, &s.Content, &atts, &s.Fingerprint, &s.Urgent, &s.Status, &s.Kind, &s.Urgency, &s.Reason, &s.TopicID, &s.ReceivedSeq, &s.CreatedAt, &s.TriagedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(atts), &s.Attachments)
		if s.Attachments == nil {
			s.Attachments = []string{}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SignalFilter selects signals; empty fields match all.
type SignalFilter struct {
	ProjectID string
	// AnyProject lists signals of every project (ProjectID is ignored).
	AnyProject bool
	Status     string
	TopicID    string
	// Since keeps signals updated at or after it (ms).
	Since int64
	Limit int
}

// Signals lists signals, newest first.
func (s *Store) Signals(ctx context.Context, f SignalFilter) ([]Signal, error) {
	where, args := []string{"1=1"}, []any{}
	if !f.AnyProject {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.Status != "" {
		where, args = append(where, "status = ?"), append(args, f.Status)
	}
	if f.TopicID != "" {
		where, args = append(where, "topic_id = ?"), append(args, f.TopicID)
	}
	if f.Since > 0 {
		where, args = append(where, "updated_at >= ?"), append(args, f.Since)
	}
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+signalCols+` FROM signals WHERE `+strings.Join(where, " AND ")+` ORDER BY received_seq DESC LIMIT ?`, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	return scanSignals(rows)
}

// Signal returns one signal.
func (s *Store) Signal(ctx context.Context, id string) (Signal, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+signalCols+` FROM signals WHERE id = ?`, id)
	if err != nil {
		return Signal{}, err
	}
	out, err := scanSignals(rows)
	if err != nil {
		return Signal{}, err
	}
	if len(out) == 0 {
		return Signal{}, ErrNotFound
	}
	return out[0], nil
}

// SignalByFingerprint finds a signal of a project with this fingerprint,
// inside a write (dedupe).
func (w *Writer) SignalByFingerprint(projectID, fingerprint string) (string, error) {
	var id string
	err := w.tx.QueryRowContext(w.ctx, `SELECT id FROM signals WHERE project_id = ? AND fingerprint = ?`, projectID, fingerprint).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

const projectTopicCols = `id, project_id, thread_id, title, kind, status, stage, close_reason, summary, heat, board, origin, first_seq, created_at, updated_at`

func scanProjectTopics(rows *sql.Rows) ([]ProjectTopic, error) {
	defer rows.Close()
	out := []ProjectTopic{}
	for rows.Next() {
		var t ProjectTopic
		var board string
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.ThreadID, &t.Title, &t.Kind, &t.Status, &t.Stage, &t.CloseReason, &t.Summary, &t.Heat, &board, &t.Origin, &t.FirstSeq, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(board), &t.Board)
		if t.Board.OpenQuestions == nil {
			t.Board.OpenQuestions = []string{}
		}
		if t.Board.Rejected == nil {
			t.Board.Rejected = []event.RejectedIdea{}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ProjectTopics lists a project's topics, most recently active first.
func (s *Store) ProjectTopics(ctx context.Context, projectID string) ([]ProjectTopic, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectTopicCols+` FROM topics WHERE project_id = ? ORDER BY updated_at DESC LIMIT 500`, projectID)
	if err != nil {
		return nil, err
	}
	return scanProjectTopics(rows)
}

// OpenProjectTopics lists the open topics of every project (triage).
func (s *Store) OpenProjectTopics(ctx context.Context) ([]ProjectTopic, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectTopicCols+` FROM topics WHERE project_id != '' AND status = 'open' ORDER BY updated_at DESC LIMIT 300`)
	if err != nil {
		return nil, err
	}
	return scanProjectTopics(rows)
}

// ProjectTopic returns one project topic.
func (s *Store) ProjectTopic(ctx context.Context, id string) (ProjectTopic, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectTopicCols+` FROM topics WHERE id = ? AND project_id != ''`, id)
	if err != nil {
		return ProjectTopic{}, err
	}
	out, err := scanProjectTopics(rows)
	if err != nil {
		return ProjectTopic{}, err
	}
	if len(out) == 0 {
		return ProjectTopic{}, ErrNotFound
	}
	return out[0], nil
}

// TopicOfThread is the project topic a discussion thread belongs to.
func (s *Store) TopicOfThread(ctx context.Context, threadID string) (ProjectTopic, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectTopicCols+` FROM topics WHERE discussion_thread_id = ? AND project_id != ''`, threadID)
	if err != nil {
		return ProjectTopic{}, err
	}
	out, err := scanProjectTopics(rows)
	if err != nil {
		return ProjectTopic{}, err
	}
	if len(out) == 0 {
		return ProjectTopic{}, ErrNotFound
	}
	return out[0], nil
}

// TopicLinks lists the links from or to a topic.
func (s *Store) TopicLinks(ctx context.Context, topicID string) ([]TopicLink, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT from_id, to_id, kind, created_at FROM topic_links WHERE from_id = ? OR to_id = ? ORDER BY created_at`, topicID, topicID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TopicLink{}
	for rows.Next() {
		var l TopicLink
		if err := rows.Scan(&l.From, &l.To, &l.Kind, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ThreadHasSeq reports whether a message with this seq is in a thread.
func (s *Store) ThreadHasSeq(ctx context.Context, threadID string, seq int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE thread_id = ? AND event_seq = ?`, threadID, seq).Scan(&n)
	return n > 0, err
}

const planCols = `id, project_id, topic_id, previous_id, predecessor_id, version, title, status, body, note, approved_by, approved_via, approved_seq, approved_at, reject_reason, task_ids, submitted_at, created_at, updated_at`

func (s *Store) scanPlans(ctx context.Context, rows *sql.Rows) ([]Plan, error) {
	out := []Plan{}
	for rows.Next() {
		var p Plan
		var body, tasks string
		if err := rows.Scan(&p.ID, &p.ProjectID, &p.TopicID, &p.PreviousID, &p.PredecessorID, &p.Version, &p.Title, &p.Status, &body, &p.Note, &p.ApprovedBy, &p.ApprovedVia, &p.ApprovedSeq, &p.ApprovedAt, &p.RejectReason, &tasks, &p.SubmittedAt, &p.CreatedAt, &p.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		_ = json.Unmarshal([]byte(body), &p.Body)
		_ = json.Unmarshal([]byte(tasks), &p.TaskIDs)
		if p.TaskIDs == nil {
			p.TaskIDs = []string{}
		}
		out = append(out, p)
	}
	err := rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range out {
		ts, err := s.db.QueryContext(ctx, `SELECT topic_id FROM plan_topics WHERE plan_id = ? ORDER BY topic_id`, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].TopicIDs = []string{}
		for ts.Next() {
			var t string
			if err := ts.Scan(&t); err != nil {
				ts.Close()
				return nil, err
			}
			out[i].TopicIDs = append(out[i].TopicIDs, t)
		}
		ts.Close()
	}
	return out, nil
}

// PlanFilter selects plans.
type PlanFilter struct {
	ProjectID string
	TopicID   string // plans linked to this topic
	Status    string
	Limit     int
}

// Plans lists plans, most recently changed first.
func (s *Store) Plans(ctx context.Context, f PlanFilter) ([]Plan, error) {
	where, args := []string{"1=1"}, []any{}
	if f.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.TopicID != "" {
		where, args = append(where, "id IN (SELECT plan_id FROM plan_topics WHERE topic_id = ?)"), append(args, f.TopicID)
	}
	if f.Status != "" {
		where, args = append(where, "status = ?"), append(args, f.Status)
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+planCols+` FROM plans WHERE `+strings.Join(where, " AND ")+` ORDER BY updated_at DESC, version DESC LIMIT ?`, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	return s.scanPlans(ctx, rows)
}

// Plan returns one plan version.
func (s *Store) Plan(ctx context.Context, id string) (Plan, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+planCols+` FROM plans WHERE id = ?`, id)
	if err != nil {
		return Plan{}, err
	}
	out, err := s.scanPlans(ctx, rows)
	if err != nil {
		return Plan{}, err
	}
	if len(out) == 0 {
		return Plan{}, ErrNotFound
	}
	return out[0], nil
}

// PlanComments lists the comments on a plan version, oldest first.
func (s *Store) PlanComments(ctx context.Context, planID string) ([]PlanComment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, plan_id, section, idx, text, created_at FROM plan_comments WHERE plan_id = ? ORDER BY created_at`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlanComment{}
	for rows.Next() {
		var c PlanComment
		if err := rows.Scan(&c.ID, &c.PlanID, &c.Section, &c.Index, &c.Text, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ThreadOfKind returns the first thread of a kind (the triage thread).
func (s *Store) ThreadOfKind(ctx context.Context, kind string) (Thread, error) {
	return scanThread(s.db.QueryRowContext(ctx, `SELECT `+threadCols+` FROM threads WHERE kind = ? ORDER BY created_at LIMIT 1`, kind))
}
