package botchat

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/attach"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

var (
	ErrArchived            = errors.New("archived")
	ErrIdempotencyConflict = errors.New("idempotency_conflict")
	ErrAmbiguousMention    = errors.New("ambiguous_mention")
)

const maxMessageRunes = 20000

// Router is shared by HTTP, the bot loop and trusted domain adapters. Its
// methods take server-resolved actors; PostUser is for the authenticated owner.
type Router struct {
	Log                      *eventlog.Log
	Files                    *attach.Store
	Now                      func() time.Time
	ResolveControl           ControlResolver
	Agents                   *AgentMessaging
	CollaborationQuestions   bool
	CollaborationHourlyLimit int
}

func (r *Router) agentMessagingEnabled() bool {
	return r.Agents != nil && (r.Agents.Enabled == nil || r.Agents.Enabled())
}

func (r *Router) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// UserMessage is the wire input, not a routing envelope. There is no caller
// control over sender, authority, receipts, or handoff metadata.
type UserMessage struct {
	ClientMessageID string            `json:"client_message_id"`
	Kind            MessageKind       `json:"kind,omitempty"`
	Body            string            `json:"body"`
	AttachmentIDs   []string          `json:"attachment_ids,omitempty"`
	Refs            []string          `json:"refs,omitempty"`
	ReplyToID       string            `json:"reply_to_id,omitempty"`
	To              string            `json:"to,omitempty"`
	About           []event.BotObject `json:"about,omitempty"`
	Urgent          bool              `json:"urgent,omitempty"`
	Wait            bool              `json:"wait,omitempty"`
	Deadline        int64             `json:"deadline,omitempty"`
	OnExpire        string            `json:"on_expire,omitempty"`
	Delivery        string            `json:"delivery,omitempty"`
	DelegationID    string            `json:"delegation_id,omitempty"`
	ExpectedTurnNo  int64             `json:"expected_turn_no,omitempty"`
	NoteIDs         []string          `json:"note_ids,omitempty"`
}

type PostedMessage struct {
	MessageID      string `json:"message_id"`
	ConversationID string `json:"conversation_id"`
	Seq            int64  `json:"seq"`
	TopicID        string `json:"topic_id,omitempty"`
	ReceiptState   string `json:"receipt_state,omitempty"`
	Replayed       bool   `json:"replayed"`
	MarkerID       string `json:"marker_id,omitempty"`
	NoteID         string `json:"note_id,omitempty"`
}

type MentionCandidate struct {
	ProjectID      string `json:"project_id"`
	BotID          string `json:"bot_id"`
	ConversationID string `json:"conversation_id"`
	Name           string `json:"name"`
}

type AmbiguousMentionError struct{ Candidates []MentionCandidate }

func (*AmbiguousMentionError) Error() string { return ErrAmbiguousMention.Error() }
func (*AmbiguousMentionError) Unwrap() error { return ErrAmbiguousMention }

// MessageFlags carry presentation and navigation only. Never use them as
// evidence of authorship, routing, or a grant.
type MessageFlags struct {
	Presentation          string       `json:"presentation,omitempty"`
	Summary               string       `json:"summary,omitempty"`
	RunLog                string       `json:"run_log,omitempty"`
	Handoff               *HandoffLink `json:"handoff,omitempty"`
	Control               *ControlLink `json:"control,omitempty"`
	MarkerID              string       `json:"marker_id,omitempty"`
	NoteID                string       `json:"note_id,omitempty"`
	AgentAskID            string       `json:"agent_ask_id,omitempty"`
	AgentAskNotice        bool         `json:"agent_ask_notice,omitempty"`
	CollaborationWake     string       `json:"collaboration_wake,omitempty"`
	CollaborationQuestion string       `json:"collaboration_question,omitempty"`
	AgentAskRemind        bool         `json:"agent_ask_remind,omitempty"`
}

type ControlLink struct {
	DelegationID string `json:"delegation_id"`
	Revision     int64  `json:"revision"`
}

type HandoffLink struct {
	By                   string `json:"by,omitempty"`
	OriginalMessageID    string `json:"original_message_id,omitempty"`
	TargetConversationID string `json:"target_conversation_id,omitempty"`
	TargetMessageID      string `json:"target_message_id,omitempty"`
}

func (r *Router) PostUser(ctx context.Context, conversationID string, req UserMessage) (PostedMessage, error) {
	if !r.Log.Store.BotChatEnabled() {
		return PostedMessage{}, store.ErrBotChatDisabled
	}
	if req.Kind == "" {
		req.Kind = KindChat
	}
	req.Refs = distinct(req.Refs)
	req.NoteIDs = distinct(req.NoteIDs)
	if !validID(conversationID) || !validID(req.ClientMessageID) || len(req.NoteIDs) > 20 || len(req.AttachmentIDs) > attach.MaxPerMessage ||
		!validRefs(req.Refs, req.ReplyToID) || !utf8.ValidString(req.Body) || utf8.RuneCountInString(req.Body) > maxMessageRunes ||
		(strings.TrimSpace(req.Body) == "" && len(req.AttachmentIDs) == 0) || !validDestination(req.To) {
		return PostedMessage{}, ErrInvalid
	}
	switch req.Kind {
	case KindChat, KindInfo, KindAsk, KindSteer, KindStop:
	default:
		return PostedMessage{}, ErrInvalid
	}
	directControl := req.ExpectedTurnNo > 0
	if req.ExpectedTurnNo < 0 || directControl && (req.Kind != KindSteer && req.Kind != KindStop || req.DelegationID != "" || req.ReplyToID != "" ||
		req.Delivery != "" || len(req.AttachmentIDs) != 0 || len(req.NoteIDs) != 0) ||
		req.Kind != KindAsk && (req.Wait || req.OnExpire != "" || req.Deadline != 0) ||
		req.Kind != KindSteer && req.Kind != KindStop && req.DelegationID != "" ||
		req.Delivery != "" && req.Delivery != "queue" && req.Delivery != "piggyback" && req.Delivery != "interrupt" {
		return PostedMessage{}, ErrInvalid
	}
	req.AttachmentIDs = distinct(req.AttachmentIDs)
	raw, err := json.Marshal(struct {
		ConversationID string
		UserMessage
	}{conversationID, req})
	if err != nil {
		return PostedMessage{}, err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	var result PostedMessage
	_, err = r.Log.Write(ctx, func(w *store.Writer) error {
		// Compare the request before resolving a mutable destination, attachment,
		// deadline or delegation. A retry refers to the original commit.
		prior, priorHash, err := w.BotMessageByClientKey("user", req.ClientMessageID)
		if err == nil {
			if priorHash != hash {
				return ErrIdempotencyConflict
			}
			result, err = replayPost(ctx, w, prior)
			return err
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		from, err := w.Conversation(conversationID)
		if err != nil {
			return err
		}
		if from.Kind == "agent" || strings.HasPrefix(req.To, "agent:") {
			if directControl {
				return ErrInvalid
			}
			result, err = r.postAgentUser(ctx, w, from, req, hash)
			return err
		}
		if err := activeConversation(w, from); err != nil {
			return err
		}
		if req.Delivery != "" || strings.HasPrefix(req.To, "agent:") || strings.HasPrefix(req.To, "helper:") {
			return ErrUnsupportedPhase
		}
		to, route, err := resolveDestination(ctx, w, from, req.To, req.Body)
		if err != nil {
			return err
		}
		now := r.now()
		if req.Kind == KindAsk && (!validText(req.Body, 500) || !validExpiry(req.Deadline, req.OnExpire, now.UnixMilli())) {
			return ErrInvalid
		}
		var atts []event.Attachment
		if len(req.AttachmentIDs) > 0 {
			if r.Files == nil {
				return ErrInvalid
			}
			atts, err = r.Files.Resolve(req.AttachmentIDs)
			if err != nil {
				return fmt.Errorf("%w: invalid attachment", ErrInvalid)
			}
		}
		for _, noteID := range req.NoteIDs {
			if err := requireRow(ctx, w, `SELECT EXISTS(SELECT 1 FROM notes WHERE id=?)`, noteID); err != nil {
				return err
			}
		}
		actor := Actor{Kind: ActorUser, ID: "user"}
		recipient := Actor{Kind: ActorBot, ID: to.BotID}
		p := event.BotMessageRoutedPayload{MessageID: ids.New(), Kind: string(req.Kind), Refs: req.Refs,
			ReplyToID: req.ReplyToID, About: req.About, Urgent: req.Urgent, Wait: req.Wait, Deadline: req.Deadline,
			ExpiresAction: req.OnExpire, ClientKey: req.ClientMessageID, RequestHash: hash}
		p.Routes = []event.BotRoute{inboxRoute(actor, recipient, route, req.Kind, req.Urgent, now, Actor{})}
		if req.ReplyToID != "" {
			// A user can explicitly answer a question even if it originated in
			// a child conversation, but must send from its own timeline.
			if _, err := w.ResolveMessage(to.ID, req.ReplyToID); err != nil {
				return err
			}
		}
		if directControl {
			if route != RouteDirect || to.ID != from.ID || (to.Kind != "main" && to.Kind != "topic") || !validText(req.Body, maxMessageRunes) {
				return ErrInvalid
			}
			turn, err := w.ActiveBotTurn(to.BotID)
			if errors.Is(err, store.ErrNotFound) || err == nil && (turn.ConversationID != to.ID || turn.TurnNo != req.ExpectedTurnNo) {
				return ErrStaleVersion
			}
			if err != nil {
				return err
			}
			p.Urgent = true
			if req.Kind == KindStop {
				// A stop is a Hub control receipt, not another model instruction.
				p.Routes = nil
			}
			result, err = appendMessage(ctx, w, now, to, actor, event.MessagePayload{Content: req.Body}, p)
			if err != nil {
				return err
			}
			if req.Kind == KindStop {
				if err := w.StopBotCollaborations(to.BotID, now); err != nil {
					return err
				}
			}
			return appendAt(w, now, event.BotTurnFinished, event.ActorSystem, to.ThreadID, event.BotTurnStatePayload{
				BotID: turn.BotID, ConversationID: turn.ConversationID, TurnNo: turn.TurnNo, State: "stopped", ReasonCode: "user_control",
			})
		}

		var control *controlUpdate
		if req.Kind == KindSteer || req.Kind == KindStop {
			if req.ReplyToID != "" || !validID(req.DelegationID) || !validText(req.Body, maxMessageRunes) {
				return ErrInvalid
			}
			control, err = r.prepareControl(ctx, w, now, ControlRequest{Actor: actor, Kind: req.Kind, DelegationID: req.DelegationID}, to.BotID)
			if err != nil {
				return err
			}
			p.Urgent = true
			p.Routes[0].ReadyAt = now.UnixMilli()
		}
		var marker *store.Conversation
		var flags MessageFlags
		if control != nil {
			flags.Control = control.link()
		}
		if to.BotID != SupervisorID {
			sup, err := w.BotMainConversation(SupervisorID)
			if err != nil {
				return err
			}
			marker = &sup
			flags.MarkerID = ids.New()
		}
		p.Flags = encodeFlags(flags)
		m := event.MessagePayload{Content: req.Body, Attachments: atts}
		if len(req.NoteIDs) > 0 {
			m.Context = &event.MessageContext{NoteIDs: req.NoteIDs}
		}
		result, err = appendMessage(ctx, w, now, to, actor, m, p)
		if err != nil {
			return err
		}
		if req.ReplyToID != "" {
			q, err := w.CollaborationQuestionByUserMessage(req.ReplyToID)
			if err == nil && q.CollaborationID != "" {
				if q.Holder != "user" || q.State != "open" {
					return ErrStaleVersion
				}
				if err := w.FinishCollaborationQuestion(q.SourceID, "user", "answered", now); err != nil {
					return err
				}
				if err := closeTodo(ctx, w, now, TodoAsk, req.ReplyToID); err != nil {
					return err
				}
				if err := appendCollaborationNotice(ctx, w, q.Sender, req.Body, nil, MessageFlags{Presentation: "event"}, false, now); err != nil {
					return err
				}
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}

		if len(req.NoteIDs) > 0 {
			if err := appendAt(w, now, event.NoteSent, event.ActorUser, to.ThreadID, event.NoteSentPayload{NoteIDs: req.NoteIDs, ThreadID: to.ThreadID, TopicID: result.TopicID, MessageID: result.MessageID}); err != nil {
				return err
			}
		}
		if control != nil {
			if req.Kind == KindStop {
				if err := w.StopBotCollaborations(to.BotID, now); err != nil {
					return err
				}
			}
			if err := control.apply(w, now, to); err != nil {
				return err
			}
		}
		if marker != nil {
			return appendJump(ctx, w, now, *marker, to, result.MarkerID, p.MessageID, "", MessageSummary(req.Body), route == RouteMention)
		}
		return nil
	})
	if err != nil {
		return PostedMessage{}, err
	}
	return result, nil
}

func validDestination(to string) bool {
	if to == "" {
		return true
	}
	prefix, id, ok := strings.Cut(to, ":")
	return ok && (prefix == "bot" || prefix == "agent" || prefix == "helper") && validID(id) && !strings.Contains(id, ":")
}

func resolveDestination(ctx context.Context, w *store.Writer, c store.Conversation, to, body string) (store.Conversation, Route, error) {
	if to == "bot:"+c.BotID || to == "" && (c.BotID != SupervisorID || c.Kind != "main" || !strings.HasPrefix(body, "@")) {
		return c, RouteDirect, nil
	}
	if c.BotID != SupervisorID || c.Kind != "main" {
		return c, "", store.ErrNotFound
	}
	if to != "" {
		dest, err := w.BotMainConversation(strings.TrimPrefix(to, "bot:"))
		if err != nil {
			return dest, "", err
		}
		return dest, RouteMention, activeConversation(w, dest)
	}
	rows, err := w.Tx().QueryContext(ctx, `SELECT p.id,b.id,c.id,p.name FROM projects p JOIN bots b ON b.project_id=p.id
		JOIN conversations c ON c.bot_id=b.id AND c.kind='main' WHERE p.archived_at=0 AND b.archived_at=0 AND c.archived_at=0 AND b.kind='lead'
		ORDER BY length(p.name) DESC,p.id`)
	if err != nil {
		return c, "", err
	}
	var matches []MentionCandidate
	for rows.Next() {
		var m MentionCandidate
		if err := rows.Scan(&m.ProjectID, &m.BotID, &m.ConversationID, &m.Name); err != nil {
			rows.Close()
			return c, "", err
		}
		// Names may have spaces. Match the longest complete name followed
		// by whitespace or end of text, without rewriting the body.
		if m.Name == "" || !strings.HasPrefix(body[1:], m.Name) {
			continue
		}
		tail := body[1+len(m.Name):]
		if next, _ := utf8.DecodeRuneInString(tail); tail != "" && !unicode.IsSpace(next) {
			continue
		}
		if len(matches) == 0 || m.Name == matches[0].Name {
			matches = append(matches, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return c, "", err
	}
	switch len(matches) {
	case 0:
		return c, "", store.ErrNotFound
	case 1:
		dest, err := w.Conversation(matches[0].ConversationID)
		return dest, RouteMention, err
	default:
		return c, "", &AmbiguousMentionError{Candidates: matches}
	}
}

func activeConversation(w *store.Writer, c store.Conversation) error {
	b, err := w.Bot(c.BotID)
	if err != nil {
		return err
	}
	if c.ArchivedAt != 0 || b.ArchivedAt != 0 {
		return ErrArchived
	}
	return nil
}

// Output is trusted server input, after tool authorization. Use AppendOutput
// inside the tool step, turn completion or domain transition transaction.
type Output struct {
	MessageID, ConversationID string
	Actor                     Actor  // the owning bot, or system; never a wire field
	To                        string // user, bot:<owner>, or empty for a visible event without an inbox
	Kind                      MessageKind
	Body                      string
	Refs                      []string
	ReplyToID                 string
	About                     []event.BotObject
	Urgent, Wait, Notify      bool
	Deadline                  int64
	OnExpire                  string
	Options                   []string
	Presentation              string
}

func (r *Router) AppendOutput(ctx context.Context, w *store.Writer, out Output) (PostedMessage, error) {
	return r.appendOutput(ctx, w, r.now(), out)
}

func (r *Router) appendOutput(ctx context.Context, w *store.Writer, now time.Time, out Output) (PostedMessage, error) {
	c, err := w.Conversation(out.ConversationID)
	if err != nil {
		return PostedMessage{}, err
	}
	if err := activeConversation(w, c); err != nil {
		return PostedMessage{}, err
	}
	if out.Kind != KindChat && out.Kind != KindInfo && out.Kind != KindReport && out.Kind != KindAsk ||
		!validText(out.Body, maxMessageRunes) || !validRefs(out.Refs, out.ReplyToID) ||
		out.Presentation != "" && out.Presentation != "event" && out.Presentation != "bubble" {
		return PostedMessage{}, ErrInvalid
	}
	if out.Actor.Kind != ActorSystem || out.Actor.ID != "system" {
		if out.Actor.Kind != ActorBot || !out.Actor.participant() {
			return PostedMessage{}, ErrDenied
		}
		if out.Actor.ID != c.BotID {
			if out.To != "bot:"+c.BotID || out.Actor.ID != SupervisorID && c.BotID != SupervisorID {
				return PostedMessage{}, ErrDenied
			}
			sender, err := w.Bot(out.Actor.ID)
			if err != nil || sender.ArchivedAt != 0 {
				return PostedMessage{}, ErrDenied
			}
			// A reply will be verified against its actual inbound route. A new
			// downlink needs a live relationship; an uplink is data only.
			if out.ReplyToID == "" && out.Actor.ID == SupervisorID {
				if err := requireRow(ctx, w, `SELECT EXISTS(SELECT 1 FROM bot_delegations WHERE bot_id=? AND issuer=? AND assignee=? AND state='active' AND expires_at>?)`,
					c.BotID, participant(out.Actor), out.To, now.UnixMilli()); err != nil {
					return PostedMessage{}, err
				}
			}
		}
	}
	var routes []event.BotRoute
	switch out.To {
	case "":
		if out.ReplyToID != "" || out.Kind == KindAsk {
			return PostedMessage{}, ErrInvalid
		}
	case "user":
		routes = []event.BotRoute{inboxRoute(out.Actor, Actor{Kind: ActorUser, ID: "user"}, RouteDirect, out.Kind, out.Urgent, now, Actor{})}
	case "bot:" + c.BotID:
		if out.Actor.Kind == ActorBot && out.Actor.ID == c.BotID {
			return PostedMessage{}, ErrInvalid
		}
		routes = []event.BotRoute{inboxRoute(out.Actor, Actor{Kind: ActorBot, ID: c.BotID}, RouteDirect, out.Kind, out.Urgent, now, Actor{})}
	default:
		return PostedMessage{}, ErrInvalid
	}
	flags := MessageFlags{Presentation: out.Presentation}
	if out.Kind == KindAsk {
		if out.Actor.Kind != ActorBot || out.To != "user" || !validText(out.Body, 500) || !validOptions(out.Options) || !validExpiry(out.Deadline, out.OnExpire, now.UnixMilli()) {
			return PostedMessage{}, ErrInvalid
		}
		flags.Presentation = "todo"
	} else if len(out.Options) > 0 || out.Wait || out.Deadline != 0 || out.OnExpire != "" {
		return PostedMessage{}, ErrInvalid
	}
	if out.MessageID == "" {
		out.MessageID = ids.New()
	}
	return appendMessage(ctx, w, now, c, out.Actor, event.MessagePayload{Content: out.Body, Options: out.Options, Notify: out.Notify},
		event.BotMessageRoutedPayload{MessageID: out.MessageID, Kind: string(out.Kind), Routes: routes, Refs: out.Refs, ReplyToID: out.ReplyToID,
			About: out.About, Urgent: out.Urgent, Wait: out.Wait, Deadline: out.Deadline, ExpiresAction: out.OnExpire, Flags: encodeFlags(flags)})
}

func appendMessage(ctx context.Context, w *store.Writer, now time.Time, c store.Conversation, actor Actor, base event.MessagePayload, p event.BotMessageRoutedPayload) (PostedMessage, error) {
	p.ConversationID = c.ID
	p.From, p.Origin = participant(actor), string(actor.Kind)
	typ, by := event.MessageAssistant, event.ActorSystem
	if actor.Kind == ActorUser && p.OriginalMessageID == "" {
		typ, by = event.MessageUser, event.ActorUser
	} else if actor.Kind == ActorBot || p.OriginalMessageID != "" {
		by = event.ActorSupervisor
	}
	if c.Kind == "topic" {
		base.TopicID = c.SubjectID
	}
	if p.Kind == string(KindAsk) {
		base.Kind = "ask"
		if len(base.Options) > 0 {
			base.Source = &event.MessageSource{Options: base.Options}
		}
	}
	if err := checkAbout(ctx, w, c, p.About, base.Attachments); err != nil {
		return PostedMessage{}, err
	}
	base.MessageID = p.MessageID
	ev := event.New(typ, by, c.ThreadID, base)
	ev.TS = now.UnixMilli()
	_, seq, err := w.AppendBotMessage(ev, p)
	if err != nil {
		return PostedMessage{}, err
	}
	// The P3 report path records its own proof-backed receipt in this writer.
	if p.ReplyToID != "" && !(actor.Kind == ActorAgent && p.Kind == string(KindReport)) {
		if err := recordReply(ctx, w, p.ReplyToID, p.From, p.MessageID, ev.TS); err != nil {
			return PostedMessage{}, err
		}
	}
	if p.Kind == string(KindAsk) && slices.ContainsFunc(p.Routes, func(r event.BotRoute) bool { return !r.Copy && r.Recipient == "user" }) {
		if err := changeTodo(w, now, c.ThreadID, TodoAsk, p.MessageID, c.ID, p.MessageID, "upsert"); err != nil {
			return PostedMessage{}, err
		}
	}
	return replayFields(ctx, w, p.MessageID, c.ID, seq, p.Flags, false)
}

func replayPost(ctx context.Context, w *store.Writer, prior store.ConversationMessage) (PostedMessage, error) {
	var seq int64
	if err := w.Tx().QueryRowContext(ctx, `SELECT seq FROM events WHERE type=? AND thread_id=? AND seq>? AND json_extract(payload,'$.message_id')=? ORDER BY seq LIMIT 1`, event.BotMessageCreated, prior.ThreadID, prior.Seq, prior.ID).Scan(&seq); err != nil {
		return PostedMessage{}, err
	}
	return replayFields(ctx, w, prior.ID, prior.ConversationID, seq, prior.Flags, true)
}

func replayFields(ctx context.Context, w *store.Writer, id, conversationID string, seq int64, flags json.RawMessage, replayed bool) (PostedMessage, error) {
	var f MessageFlags
	if len(flags) != 0 {
		if err := json.Unmarshal(flags, &f); err != nil {
			return PostedMessage{}, err
		}
	}
	p := PostedMessage{MessageID: id, ConversationID: conversationID, Seq: seq, Replayed: replayed, MarkerID: f.MarkerID, NoteID: f.NoteID}
	var routed bool
	err := w.Tx().QueryRowContext(ctx, `SELECT topic_id,EXISTS(SELECT 1 FROM bot_inbox WHERE message_id=m.id AND copy=0) FROM messages m WHERE id=?`, id).Scan(&p.TopicID, &routed)
	if routed {
		p.ReceiptState = "sending"
	}
	return p, err
}

func checkAbout(ctx context.Context, w *store.Writer, c store.Conversation, about []event.BotObject, atts []event.Attachment) error {
	if len(about) > 16 || !unique(about) {
		return ErrInvalid
	}
	if len(about) == 0 {
		return nil
	}
	bot, err := w.Bot(c.BotID)
	if err != nil {
		return err
	}
	for _, ref := range about {
		if !validID(ref.ID) {
			return ErrInvalid
		}
		var query string
		switch ObjectType(ref.Type) {
		case ObjectTopic:
			query = `SELECT EXISTS(SELECT 1 FROM topics WHERE id=? AND (project_id=? OR thread_id=?))`
		case ObjectPlan:
			query = `SELECT EXISTS(SELECT 1 FROM plans WHERE id=? AND project_id=? AND ?<>'')`
		case ObjectTask:
			query = `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND project_id=? AND ?<>'')`
		case ObjectFile:
			if !slices.ContainsFunc(atts, func(a event.Attachment) bool { return a.ID == ref.ID }) {
				return store.ErrNotFound
			}
			continue
		default:
			return ErrInvalid
		}
		if err := requireRow(ctx, w, query, ref.ID, bot.ProjectID, c.ThreadID); err != nil {
			return err
		}
	}
	return nil
}

func requireRow(ctx context.Context, w *store.Writer, query string, args ...any) error {
	var ok bool
	if err := w.Tx().QueryRowContext(ctx, query, args...).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return store.ErrNotFound
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	return err
}

func appendAt(w *store.Writer, now time.Time, typ event.Type, actor, thread string, payload any) error {
	ev := event.New(typ, actor, thread, payload)
	ev.TS = now.UnixMilli()
	_, err := w.Append(ev)
	return err
}

func encodeFlags(f MessageFlags) json.RawMessage {
	b, _ := json.Marshal(f)
	return b
}

func participant(a Actor) string {
	switch a.Kind {
	case ActorBot, ActorAgent:
		return string(a.Kind) + ":" + a.ID
	default:
		return string(a.Kind)
	}
}

func distinct[T comparable](values []T) []T {
	var out []T
	seen := map[T]bool{}
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func validRefs(refs []string, reply string) bool {
	return len(refs) <= 16 && unique(refs) && (reply == "" || validID(reply)) && !slices.ContainsFunc(refs, func(id string) bool { return !validID(id) })
}

func validExpiry(deadline int64, action string, now int64) bool {
	return deadline > now && (action == "close" || action == "remind_once")
}

func validOptions(options []string) bool {
	return len(options) == 0 || len(options) >= 2 && len(options) <= 4 && unique(options) &&
		!slices.ContainsFunc(options, func(option string) bool { return !validText(option, 40) })
}
