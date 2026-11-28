package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type messageExcerpt struct {
	ID   string `json:"id"`
	Seq  int64  `json:"seq"`
	Kind string `json:"kind"`
	Body string `json:"body_excerpt"`
	At   int64  `json:"at"`
}

type conversationView struct {
	store.Conversation
	ProjectID  string                 `json:"project_id,omitempty"`
	Title      string                 `json:"title"`
	Archived   bool                   `json:"archived"`
	ReadOnly   bool                   `json:"read_only"`
	Unread     int                    `json:"unread_count"`
	NeedsUser  int                    `json:"needs_user_count"`
	Running    int                    `json:"running_count"`
	Last       *messageExcerpt        `json:"last_message,omitempty"`
	Agent      *AgentConversationView `json:"agent,omitempty"`
	TaskStates []store.TaskStatus     `json:"task_states,omitempty"`
}

func excerpt(body string) string {
	r := []rune(strings.Join(strings.Fields(body), " "))
	if len(r) > 160 {
		return string(r[:160]) + "…"
	}
	return string(r)
}

func reportExcerpt(body string) string {
	clean, _ := botchat.SplitHelperOutput(body)
	return botchat.MessageSummary(clean)
}

func (s *Server) conversationView(ctx context.Context, c store.Conversation, b store.Bot) (conversationView, error) {
	st := s.log.Store
	v := conversationView{Conversation: c, ProjectID: b.ProjectID, Title: b.Name, Archived: c.ArchivedAt != 0 || b.ArchivedAt != 0}
	v.ReadOnly = v.Archived || c.Kind == "agent"
	_, unread, err := st.BotReadCursor(ctx, c.ID, "user")
	if err != nil {
		return v, err
	}
	v.Unread = unread
	if c.Kind != "main" {
		thread, err := st.Thread(ctx, c.ThreadID)
		if err != nil {
			return v, err
		}
		v.Title = thread.Title
	}
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_todos WHERE conversation_id=? AND closed_at=0`, c.ID).Scan(&v.NeedsUser); err != nil {
		return v, err
	}
	if b.Kind == "lead" {
		if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM auto_work WHERE bot_id=? AND project_id=? AND state='running'
			AND (?='main' OR (?='topic' AND topic_id=?) OR (?='agent' AND id=?))`, b.ID, b.ProjectID,
			c.Kind, c.Kind, c.SubjectID, c.Kind, c.SubjectID).Scan(&v.Running); err != nil {
			return v, err
		}
	}
	msgs, err := st.ConversationMessages(ctx, c.ID, nil, "", 1)
	if err != nil {
		return v, err
	}
	if len(msgs) > 0 {
		m := msgs[0]
		body, err := browserMessageExcerpt(ctx, st.DB(), m)
		if err != nil {
			return v, err
		}
		v.Last = &messageExcerpt{ID: m.ID, Seq: m.Seq, Kind: m.BotKind, Body: body, At: m.CreatedAt}
		if v.LastSeq == 0 {
			v.LastSeq, v.UpdatedAt = m.Seq, m.CreatedAt
		}
	}
	return v, nil
}

type conversationCursor struct {
	Sup bool   `json:"sup"`
	Seq int64  `json:"seq"`
	ID  string `json:"id"`
}

func (a conversationCursor) before(b conversationCursor) bool {
	if a.Sup != b.Sup {
		return a.Sup
	}
	if a.Seq != b.Seq {
		return a.Seq > b.Seq
	}
	return a.ID < b.ID
}

func (s *Server) listConversations(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	limit, err := botLimit(r)
	var cursor conversationCursor
	if raw := q.Get("cursor"); err != nil || raw != "" && (parseBotCursor(raw, &cursor) != nil || cursor.ID == "" || cursor.Seq < 0) {
		botError(w, botchat.ErrInvalid)
		return
	}
	tx, err := s.log.Store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		botError(w, err)
		return
	}
	defer tx.Rollback()
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(seq),0) FROM events`).Scan(&seq); err != nil {
		botError(w, err)
		return
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id,c.kind,c.bot_id,c.created_at,c.updated_at,MAX(c.archived_at,b.archived_at),
		COALESCE(b.project_id,''),b.name,COALESCE(p.name,''),COALESCE(m.id,''),COALESCE(m.event_seq,0),
		COALESCE(bm.kind,'chat'),COALESCE(root.content,m.content,''),COALESCE(m.created_at,0),
		COALESCE(bm.sender,''),COALESCE(bm.origin,''),COALESCE(bm.about,'[]'),COALESCE(bm.flags,'{}'),
		(SELECT count(*) FROM bot_inbox i JOIN bot_messages x ON x.id=i.message_id
		 WHERE x.conversation_id=c.id AND i.recipient='user' AND i.copy=0 AND i.state IN ('sending','delivered')),
		(SELECT count(*) FROM bot_todos t WHERE t.conversation_id=c.id AND t.closed_at=0),
		(SELECT count(*) FROM auto_work a WHERE a.bot_id=b.id AND a.project_id=b.project_id AND a.state='running')
		FROM conversations c JOIN bots b ON b.id=c.bot_id
		JOIN conversation_members cm ON cm.conversation_id=c.id AND cm.participant='user'
		LEFT JOIN projects p ON p.id=b.project_id
		LEFT JOIN messages m ON m.id=COALESCE(
		 (SELECT x.id FROM messages x WHERE x.thread_id=c.thread_id ORDER BY x.event_seq DESC LIMIT 1),
		 (SELECT x.id FROM conversation_legacy_parts l JOIN messages x ON x.thread_id=l.thread_id AND x.event_seq<=l.cutoff_seq
		  WHERE l.conversation_id=c.id ORDER BY l.position DESC,x.event_seq DESC LIMIT 1))
		LEFT JOIN messages root ON root.id=m.original_message_id LEFT JOIN bot_messages bm ON bm.id=m.id
		WHERE c.kind='main' AND (? OR c.archived_at=0 AND b.archived_at=0)
		ORDER BY c.bot_id='sup' DESC,COALESCE(m.event_seq,0) DESC,c.id`, q.Get("include_archived") == "1")
	if err != nil {
		botError(w, err)
		return
	}
	defer rows.Close()
	find := strings.ToLower(strings.TrimSpace(q.Get("q")))
	out := []conversationView{}
	for rows.Next() {
		var v conversationView
		var projectName string
		var last messageExcerpt
		var message store.ConversationMessage
		var about, flags string
		if err := rows.Scan(&v.ID, &v.Kind, &v.BotID, &v.CreatedAt, &v.UpdatedAt, &v.ArchivedAt,
			&v.ProjectID, &v.Title, &projectName, &last.ID, &last.Seq, &last.Kind, &last.Body, &last.At,
			&message.From, &message.Origin, &about, &flags, &v.Unread, &v.NeedsUser, &v.Running); err != nil {
			botError(w, err)
			return
		}
		if find != "" && !strings.Contains(strings.ToLower(v.Title), find) && !strings.Contains(strings.ToLower(projectName), find) {
			continue
		}
		v.Archived, v.ReadOnly = v.ArchivedAt != 0, v.ArchivedAt != 0
		if last.ID != "" {
			v.Last, v.LastSeq, v.UpdatedAt = &last, last.Seq, last.At
		}
		if cursor.ID == "" || cursor.before(cursorOf(v)) {
			if v.Last != nil {
				message.ConversationID, message.ID, message.Seq = v.ID, last.ID, last.Seq
				message.BotKind, message.Content, message.Flags = last.Kind, last.Body, json.RawMessage(flags)
				if err := json.Unmarshal([]byte(about), &message.About); err != nil {
					botError(w, err)
					return
				}
				last.Body, err = browserMessageExcerpt(ctx, tx, message)
				if err != nil {
					botError(w, err)
					return
				}
			}
			out = append(out, v)
			if len(out) > limit {
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		botError(w, err)
		return
	}
	rows.Close()
	res := map[string]any{"last_seq": seq}
	if len(out) > limit {
		res["next_cursor"] = botCursor(cursorOf(out[limit-1]))
		out = out[:limit]
	}
	for i := range out {
		v := &out[i]
		if v.ProjectID == "" {
			continue
		}
		v.TaskStates, err = leadTaskStates(ctx, tx, v.BotID, v.ProjectID)
		if err != nil {
			botError(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		botError(w, err)
		return
	}
	res["conversations"] = out
	writeJSON(w, 200, res)
}

func leadTaskStates(ctx context.Context, tx *sql.Tx, botID, projectID string) ([]store.TaskStatus, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT a.state,COALESCE(json_extract(s.record,'$.State'),''),`+store.TaskStatusFacts+`
	 FROM auto_work a LEFT JOIN bot_agent_sessions s ON s.task_id=a.id AND s.bot_id=a.bot_id
	 WHERE a.bot_id=? AND a.project_id=?`, botID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TaskStatus
	seen := map[store.TaskStatus]bool{}
	for rows.Next() {
		var work, session, delivery, lease string
		var prompt, ask, todo bool
		if err := rows.Scan(&work, &session, &delivery, &lease, &prompt, &ask, &todo); err != nil {
			return nil, err
		}
		status := store.PublicTaskStatus(work, delivery, session, lease, prompt, ask, todo)
		if !seen[status] {
			out = append(out, status)
			seen[status] = true
		}
	}
	return out, rows.Err()
}

func cursorOf(c conversationView) conversationCursor {
	return conversationCursor{Sup: c.BotID == event.BotSupervisorID, Seq: c.LastSeq, ID: c.ID}
}

func (s *Server) getConversation(w http.ResponseWriter, r *http.Request) {
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	c, err := s.userConversation(ctx, r.PathValue("id"))
	if err != nil {
		botError(w, err)
		return
	}
	if c.Kind == "agent" && s.browserBotAgents(ctx) && s.BotAgents.Conversations != nil && s.getAgentConversation(w, r, c) {
		return
	}
	b, err := s.log.Store.Bot(ctx, c.BotID)
	if err != nil {
		botError(w, err)
		return
	}
	v, err := s.conversationView(ctx, c, b)
	if err != nil {
		botError(w, err)
		return
	}
	cs, err := s.log.Store.Conversations(ctx, c.ID, true)
	if err != nil {
		botError(w, err)
		return
	}
	children := []conversationView{}
	for _, child := range cs {
		if child.BotID != c.BotID {
			continue
		}
		item, err := s.conversationView(ctx, child, b)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			botError(w, err)
			return
		}
		children = append(children, item)
	}
	writeJSON(w, 200, map[string]any{"conversation": v, "bot": botProfile(b), "children": children, "last_seq": seq})
}

type botQuote struct {
	MessageID   string             `json:"message_id"`
	Body        string             `json:"body"`
	Attachments []event.Attachment `json:"attachments"`
}

type botMessageView struct {
	ID             string               `json:"id"`
	Seq            int64                `json:"seq"`
	ConversationID string               `json:"conversation_id"`
	From           string               `json:"from"`
	To             []string             `json:"to"`
	Copies         []string             `json:"copies"`
	Kind           string               `json:"kind"`
	Authority      string               `json:"authority"`
	Body           string               `json:"body"`
	Attachments    []event.Attachment   `json:"attachments"`
	Refs           []string             `json:"refs"`
	ReplyToID      string               `json:"reply_to_id,omitempty"`
	Quote          *botQuote            `json:"quote,omitempty"`
	About          []event.BotObject    `json:"about"`
	Urgent         bool                 `json:"urgent"`
	Wait           bool                 `json:"wait"`
	Deadline       int64                `json:"deadline,omitempty"`
	OnExpire       string               `json:"on_expire,omitempty"`
	ExpiryOutcome  string               `json:"expired_outcome,omitempty"`
	ClosedReason   string               `json:"closed_reason,omitempty"`
	Delivery       string               `json:"delivery,omitempty"`
	Handoff        *botchat.HandoffLink `json:"handoff,omitempty"`
	Summary        string               `json:"summary,omitempty"`
	store.TaskReportInfo
	ResultSummary string                 `json:"result_summary,omitempty"`
	RunLog        string                 `json:"run_log,omitempty"`
	NoteID        string                 `json:"note_id,omitempty"`
	Options       []string               `json:"options,omitempty"`
	Presentation  string                 `json:"presentation"`
	Legacy        bool                   `json:"legacy"`
	Receipts      []event.BotReceipt     `json:"receipts"`
	ModelFailure  *store.BotModelFailure `json:"model_failure,omitempty"`
	Relay         *store.BotHandoffRelay `json:"relay,omitempty"` // the lead side of a moved user message
	CreatedAt     int64                  `json:"created_at"`
	DelegationID  string                 `json:"delegation_id,omitempty"`
	ClientKey     string                 `json:"client_message_id,omitempty"`
}

func browserBotMessageBody(ctx context.Context, q reportQuerier, m store.ConversationMessage) (string, error) {
	if !m.Legacy && m.From == "system" && m.Origin == "system" {
		if title := store.MergeReviewTitle(string(m.Flags)); title != "" {
			if todo := store.MergeTodoFromNotice(string(m.Flags)); todo.Approval {
				verdict, err := store.MergeReviewAtNotice(ctx, q, todo.TaskID, m.Seq)
				if err != nil {
					return "", err
				}
				if verdict.Rejected {
					return "审查未通过", nil
				}
				if !verdict.Passed {
					return "等待审查或确认", nil
				}
			}
			return title, nil
		}
	}
	return m.Content, nil
}

type reportView struct {
	store.TaskReportInfo
	Summary       string `json:"summary"`
	ResultSummary string `json:"result_summary"`
	Version       int    `json:"report_version"`
	body          string
}

type reportQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func browserTaskReport(ctx context.Context, q reportQuerier, m store.ConversationMessage, taskID string) (reportView, error) {
	r := reportView{body: m.Content}
	if len(m.Flags) != 0 {
		if err := json.Unmarshal(m.Flags, &r); err != nil {
			return r, err
		}
	}
	switch r.Kind {
	case store.TaskReportResult:
		r.Summary = ""
		if r.Version != store.TaskReportACPSeparated {
			r.body, r.ResultSummary = "", "" // Earlier typed ACP text is not an explicit result.
		}
		return r, nil
	case store.TaskReportApproval:
		r.Summary, r.ResultSummary = "", ""
		verdict, err := store.MergeReviewAtNotice(ctx, q, taskID, m.Seq)
		if !verdict.Passed {
			r.TaskReportInfo, r.body = store.TaskReportInfo{}, ""
			if verdict.Rejected {
				r.body = "审查未通过"
			}
		}
		return r, err
	case store.TaskReportStatus, store.TaskReportDelivery:
		r.Summary, r.ResultSummary = "", ""
		return r, nil
	}
	r.TaskReportInfo, r.ResultSummary = store.TaskReportInfo{}, ""
	// The old producers share a report state/key. The predecessor of an
	// approval report, if present, is the merge todo upsert written with it.
	// Use that typed event, never the body or summary, to recognize approvals.
	previousSeq := int64(0)
	if m.TaskReportStateKey(taskID, store.TaskReportReviewRequired) {
		previousSeq = m.Seq - 1
	}
	var protocol, todo string
	err := q.QueryRowContext(ctx, `SELECT
	 COALESCE((SELECT x.execution_protocol FROM auto_work x JOIN conversations c ON c.bot_id=x.bot_id
	  WHERE x.id=? AND c.id=?),''),
	 COALESCE((SELECT b.flags FROM events e JOIN bot_messages b ON b.id=json_extract(e.payload,'$.message_id')
	  WHERE e.seq=? AND e.type=? AND e.actor=? AND b.conversation_id=? AND b.sender='system' AND b.origin='system' AND b.kind='info'
	  AND json_extract(e.payload,'$.kind')='blocked_change' AND json_extract(e.payload,'$.action')='upsert'
	  AND json_extract(e.payload,'$.source_id')=? AND json_extract(e.payload,'$.conversation_id')=b.conversation_id),'')`,
		taskID, m.ConversationID, previousSeq, event.BotTodoChanged, event.ActorSystem, m.ConversationID, taskID).Scan(&protocol, &todo)
	if err != nil {
		return r, err
	}
	if protocol == store.BotAgentWorkProtocol {
		// Historical P3 cards may embed unsegmented ACP commentary in both
		// fields. Keep the immutable events, not these browser fields.
		r.Summary, r.body = "", ""
		if t := store.MergeTodoFromNotice(todo); t != nil && t.TaskID == taskID && t.Reason == "needs_review" && t.Approval {
			verdict, err := store.MergeReviewAtNotice(ctx, q, taskID, previousSeq)
			if err != nil {
				return r, err
			}
			if verdict.Passed {
				r.TaskReportInfo = store.TaskReportInfo{Kind: store.TaskReportApproval, State: store.TaskReportReviewRequired}
				r.body = store.MergeReviewTitle(todo)
			} else if verdict.Rejected {
				r.body = "审查未通过"
			}
		}
	}
	return r, nil
}

func browserMessageExcerpt(ctx context.Context, q reportQuerier, m store.ConversationMessage) (string, error) {
	body, err := browserBotMessageBody(ctx, q, m)
	if err != nil {
		return "", err
	}
	if m.BotKind != string(botchat.KindReport) {
		return excerpt(body), nil
	}
	if taskID := m.TaskReportTask(); taskID != "" {
		r, err := browserTaskReport(ctx, q, m, taskID)
		if err != nil {
			return "", err
		}
		switch r.Kind {
		case store.TaskReportApproval, store.TaskReportStatus, store.TaskReportDelivery:
			body = r.body
		case store.TaskReportResult:
			body = r.ResultSummary
		default:
			body = r.Summary
		}
	}
	return reportExcerpt(body), nil
}

func (s *Server) botMessageView(ctx context.Context, c store.Conversation, m store.ConversationMessage) (botMessageView, error) {
	body, err := browserBotMessageBody(ctx, s.log.Store.DB(), m)
	if err != nil {
		return botMessageView{}, err
	}
	v := botMessageView{ID: m.ID, Seq: m.Seq, ConversationID: c.ID, From: m.From,
		Kind: m.BotKind, Authority: "data", Body: body, Attachments: botArray(m.Attachments), Refs: botArray(m.Refs), ReplyToID: m.ReplyToID,
		About: botArray(m.About), Urgent: m.Urgent, Wait: m.Wait, Deadline: m.Deadline, OnExpire: m.ExpiresAction, Delivery: m.Delivery,
		Options: m.Options, Legacy: m.Legacy, Presentation: "bubble", CreatedAt: m.CreatedAt, DelegationID: m.DelegationID, ClientKey: m.ClientKey,
		To: []string{}, Copies: []string{}, Receipts: []event.BotReceipt{}}
	if m.Legacy {
		return v, nil
	}
	if v.Kind == string(botchat.KindAsk) {
		if at, linked, err := s.log.Store.CollaborationQuestionDeadline(ctx, m.ID); err != nil {
			return v, err
		} else if linked {
			v.Deadline, v.OnExpire = at, ""
		}
	}

	var flags botchat.MessageFlags
	if err := decodeFlags(m.Flags, &flags); err != nil {
		return v, err
	}
	if c.Kind == "agent" && flags.Presentation == botchat.RunLogPresentation && m.Origin == "system" && m.From == "system" && s.browserBotAgents(ctx) {
		v.Presentation, v.RunLog = botchat.RunLogPresentation, flags.RunLog
		return v, nil
	}
	if flags.Presentation == "event" || flags.Presentation == "todo" {
		v.Presentation = flags.Presentation
	}
	v.Handoff, v.Summary = flags.Handoff, flags.Summary
	if v.Kind == string(botchat.KindReport) {
		if taskID := m.TaskReportTask(); taskID != "" {
			r, err := browserTaskReport(ctx, s.log.Store.DB(), m, taskID)
			if err != nil {
				return v, err
			}
			v.TaskReportInfo, v.Summary, v.Body = r.TaskReportInfo, r.Summary, r.body
			v.ResultSummary = r.ResultSummary
		}
		v.Summary, _ = botchat.SplitHelperOutput(v.Summary)
		v.Body, _ = botchat.SplitHelperOutput(v.Body)
	}
	if flags.Handoff != nil {
		v.NoteID = flags.NoteID // The handoff row shows this note's summary.
	}
	if c.Kind == "agent" && s.browserBotAgents(ctx) && flags.Control != nil && (v.Kind == "steer" || v.Kind == "stop") {
		v.DelegationID = flags.Control.DelegationID
	}
	if m.QuoteID != "" {
		quote, err := s.log.Store.ResolveBotQuote(ctx, c.ID, m.ID)
		if err != nil {
			return v, err
		}
		v.Quote = &botQuote{MessageID: quote.ID, Body: quote.Content, Attachments: botArray(quote.Attachments)}
	}
	router := botchat.Router{Log: s.log}
	receipts, copies, err := router.MessageRoutes(ctx, m.ID)
	if err != nil {
		return v, err
	}
	v.Receipts, v.Copies = receipts, copies
	if m.Origin == "user" && (c.Kind == "main" || c.Kind == "topic") {
		v.ModelFailure, err = s.log.Store.BotModelFailure(ctx, c.ID, m.ID)
		if err != nil {
			return v, err
		}
		if c.BotID == event.BotSupervisorID && m.OriginalMessageID == "" {
			if v.Relay, err = s.log.Store.BotHandoffRelay(ctx, m.ID); err != nil {
				return v, err
			}
		}
	}
	v.ExpiryOutcome, v.ClosedReason, err = s.agentAskOutcome(ctx, c, m)
	if err != nil {
		return v, err
	}
	if !s.browserBotAgents(ctx) {
		v.Delivery = ""
		for i := range v.Receipts {
			v.Receipts[i].SessionLost = false
		}
	}
	for _, receipt := range receipts {
		if len(v.To) == 0 || receipt.Recipient == "bot:"+c.BotID {
			v.Authority = receipt.Authority
		}
		v.To = append(v.To, receipt.Recipient)
	}
	return v, nil
}
