package botchat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// AppendHandoff is called inside the authorized supervisor's tool step. The
// alias resolves the original body and attachments; the note is separate data.
func (r *Router) AppendHandoff(ctx context.Context, w *store.Writer, sourceConversationID string, actor Actor, args HandoffArgs) (PostedMessage, error) {
	sup := Actor{Kind: ActorBot, ID: SupervisorID}
	if actor != sup {
		return PostedMessage{}, ErrDenied
	}
	if !validID(args.MessageID) || !validDestination(args.To) || !strings.HasPrefix(args.To, "bot:") || args.To == "bot:"+SupervisorID ||
		args.Note != "" && !validText(args.Note, maxMessageRunes) {
		return PostedMessage{}, ErrInvalid
	}
	from, err := w.Conversation(sourceConversationID)
	if err != nil {
		return PostedMessage{}, err
	}
	if from.BotID != SupervisorID {
		return PostedMessage{}, store.ErrNotFound
	}
	if err := activeConversation(w, from); err != nil {
		return PostedMessage{}, err
	}
	root, err := w.ResolveMessage(from.ID, args.MessageID)
	if err != nil {
		return PostedMessage{}, err
	}
	if root.Legacy || root.Origin != string(ActorUser) || root.From != "user" || root.OriginalMessageID != "" ||
		root.BotKind == string(KindSteer) || root.BotKind == string(KindStop) {
		return PostedMessage{}, ErrDenied
	}
	if err := requireRow(ctx, w, `SELECT EXISTS(SELECT 1 FROM bot_inbox i JOIN events e ON e.seq=i.message_seq
		WHERE i.message_id=? AND i.recipient=? AND i.copy=0 AND i.authority='instruction' AND e.actor=? AND e.type=?)`, root.ID, participant(sup), event.ActorUser, event.MessageUser); err != nil {
		return PostedMessage{}, err
	}
	to, err := w.BotMainConversation(strings.TrimPrefix(args.To, "bot:"))
	if err != nil {
		return PostedMessage{}, err
	}
	var existing string
	err = w.Tx().QueryRowContext(ctx, `SELECT id FROM messages WHERE thread_id=? AND original_message_id=?`, to.ThreadID, root.ID).Scan(&existing)
	if err == nil {
		prior, err := w.ResolveMessage(to.ID, existing)
		if err != nil {
			return PostedMessage{}, err
		}
		return replayPost(ctx, w, prior)
	}
	if err := notFound(err); !errors.Is(err, store.ErrNotFound) {
		return PostedMessage{}, err
	}
	if err := activeConversation(w, to); err != nil {
		return PostedMessage{}, err
	}
	now := r.now()
	kind := MessageKind(root.BotKind)
	// An old/expired ask remains immutable history. Moving it as a new ask
	// would advertise an already expired deadline as an actionable question.
	if kind == KindAsk && !validExpiry(root.Deadline, root.ExpiresAction, now.UnixMilli()) {
		return PostedMessage{}, ErrStaleVersion
	}
	f := MessageFlags{MarkerID: ids.New(), Handoff: &HandoffLink{By: SupervisorID, OriginalMessageID: root.ID}}
	if args.Note != "" {
		f.NoteID = ids.New()
		f.Summary = MessageSummary(args.Note)
	}
	if f.Summary == "" {
		f.Summary = MessageSummary(root.Content)
	}
	user := Actor{Kind: ActorUser, ID: "user"}
	lead := Actor{Kind: ActorBot, ID: to.BotID}
	route := inboxRoute(sup, lead, RouteHandoff, kind, root.Urgent, now, Actor{})
	route.Authority = string(ClassifyAuthority(Delivery{Actor: sup, Recipient: lead, Kind: kind, Route: RouteHandoff,
		Handoff: &Handoff{RootMessageID: root.ID, RootActor: user, RootRecipient: sup}}))
	result, err := appendMessage(ctx, w, now, to, user, event.MessagePayload{}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(kind), Routes: []event.BotRoute{route}, OriginalMessageID: root.ID, HandoffBy: SupervisorID,
		Urgent: root.Urgent, Wait: root.Wait, Deadline: root.Deadline, ExpiresAction: root.ExpiresAction, Flags: encodeFlags(f),
	})
	if err != nil {
		return PostedMessage{}, err
	}
	if err := appendJump(ctx, w, now, from, to, result.MarkerID, result.MessageID, root.ID, f.Summary, true); err != nil {
		return PostedMessage{}, err
	}
	if f.NoteID != "" {
		_, err = appendMessage(ctx, w, now, to, sup, event.MessagePayload{Content: args.Note}, event.BotMessageRoutedPayload{
			MessageID: f.NoteID, Kind: string(KindInfo),
			Routes: []event.BotRoute{inboxRoute(sup, lead, RouteDirect, KindInfo, true, now, sup)},
		})
		if err != nil {
			return PostedMessage{}, err
		}
	}
	return result, nil
}

func appendJump(ctx context.Context, w *store.Writer, now time.Time, from, to store.Conversation, markerID, targetID, rootID, summary string, transfer bool) error {
	var name string
	if err := w.Tx().QueryRowContext(ctx, `SELECT p.name FROM bots b JOIN projects p ON p.id=b.project_id WHERE b.id=?`, to.BotID).Scan(&name); err != nil {
		return notFound(err)
	}
	prefix := "↪ 已发给 "
	if transfer {
		prefix = "↪ 已移交 "
	}
	link := HandoffLink{OriginalMessageID: rootID, TargetConversationID: to.ID, TargetMessageID: targetID}
	if rootID != "" {
		link.By = SupervisorID
	}
	_, err := appendMessage(ctx, w, now, from, Actor{Kind: ActorSystem, ID: "system"}, event.MessagePayload{Content: prefix + name},
		event.BotMessageRoutedPayload{MessageID: markerID, Kind: string(KindInfo), Flags: encodeFlags(MessageFlags{Presentation: "event", Handoff: &link, Summary: summary})})
	return err
}

// ControlResolver may supply a stricter, live policy ceiling and checked object
// scope for a control action. It runs under the writer; do not open another
// transaction in it. The router still verifies the persisted leaf and revision.
type ControlResolver func(context.Context, *store.Writer, store.BotDelegation, Actor, MessageKind) (Control, error)

type ControlRequest struct {
	Actor              Actor
	Kind               MessageKind
	DelegationID, Body string
	Refs               []string
	Scope              *Scope
	Deadline           time.Time
	ExpectedRevision   int64 // zero means resolve the current revision under the writer
	ExpectedGeneration int64 // zero means resolve the current target turn under the writer
}

type controlUpdate struct {
	delegation event.BotDelegationPayload
	turn       *store.BotTurn
}

// AppendControl writes a checked bot steer/stop and invalidates the superseded
// target turn in the same transaction. It never sends to a P2 helper.
func (r *Router) AppendControl(ctx context.Context, w *store.Writer, req ControlRequest) (PostedMessage, error) {
	if !validID(req.DelegationID) || !validText(req.Body, maxMessageRunes) || !validRefs(req.Refs, "") || req.Actor.Kind != ActorBot {
		return PostedMessage{}, ErrInvalid
	}
	if result, handled, err := r.appendAgentBotControl(ctx, w, req); handled {
		return result, err
	}
	now := r.now()
	u, err := r.prepareControl(ctx, w, now, req, "")
	if err != nil {
		return PostedMessage{}, err
	}
	c, err := w.BotMainConversation(u.delegation.BotID)
	if err != nil {
		return PostedMessage{}, err
	}
	if err := activeConversation(w, c); err != nil {
		return PostedMessage{}, err
	}
	to := Actor{Kind: ActorBot, ID: c.BotID}
	p := event.BotMessageRoutedPayload{MessageID: ids.New(), Kind: string(req.Kind), Urgent: true, Refs: req.Refs,
		Flags:  encodeFlags(MessageFlags{Control: u.link()}),
		Routes: []event.BotRoute{inboxRoute(req.Actor, to, RouteDirect, req.Kind, true, now, Actor{Kind: ActorBot, ID: SupervisorID})}}
	result, err := appendMessage(ctx, w, now, c, req.Actor, event.MessagePayload{Content: req.Body}, p)
	if err == nil {
		err = u.apply(w, now, c)
	}
	return result, err
}

func (r *Router) prepareControl(ctx context.Context, w *store.Writer, now time.Time, req ControlRequest, targetBot string) (*controlUpdate, error) {
	d, err := w.BotDelegation(req.DelegationID)
	if err != nil {
		return nil, err
	}
	if targetBot != "" && d.BotID != targetBot {
		return nil, store.ErrNotFound
	}
	if req.Actor != (Actor{Kind: ActorUser, ID: "user"}) && participant(req.Actor) != d.Issuer {
		return nil, ErrDenied
	}
	if strings.HasPrefix(d.Assignee, "helper:") || strings.HasPrefix(d.Assignee, "agent:") {
		return nil, ErrUnsupportedPhase
	}
	if d.Issuer != "bot:"+SupervisorID || d.Assignee != "bot:"+d.BotID || d.State != string(DelegationActive) || d.ExpiresAt <= now.UnixMilli() {
		return nil, ErrStaleVersion
	}
	if req.ExpectedRevision != 0 && req.ExpectedRevision != d.Revision {
		return nil, ErrStaleVersion
	}
	u := &controlUpdate{delegation: d.BotDelegationPayload}
	generation := int64(1) // idle; active turns always have a real, positive input sequence
	if t, err := w.ActiveBotTurn(d.BotID); err == nil {
		u.turn, generation = &t, t.InputSeq
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if req.ExpectedGeneration != 0 && req.ExpectedGeneration != generation {
		return nil, ErrStaleVersion
	}
	var c Control
	if r.ResolveControl != nil {
		c, err = r.ResolveControl(ctx, w, d, req.Actor, req.Kind)
	} else {
		c, err = storedControl(ctx, w, d)
	}
	if err != nil {
		return nil, err
	}
	leaf, ok := leaf(c.Chain)
	var stored Scope
	if err := json.Unmarshal(d.Scope, &stored); err != nil {
		return nil, err
	}
	if !ok || leaf.ID != d.DelegationID || leaf.Revision != d.Revision || leaf.Assignee.BotID != d.BotID ||
		leaf.IssuerBotID != SupervisorID || leaf.Scope.ProjectID != d.ProjectID || !scopeWithin(leaf.Scope.Scope, stored) ||
		!scopeWithin(stored, leaf.Scope.Scope) || leaf.ExpiresAt.UnixMilli() != d.ExpiresAt {
		return nil, ErrStaleVersion
	}
	c.Now, c.Actor, c.Kind, c.Scope, c.Deadline = now, req.Actor, req.Kind, req.Scope, req.Deadline
	c.ExpectedRevision, c.Generation, c.ExpectedGeneration = d.Revision, generation, generation
	if err := CheckControl(c); err != nil {
		return nil, err
	}
	u.delegation.Revision++
	if req.Kind == KindStop {
		u.delegation.State = string(DelegationStopped)
	} else {
		if req.Scope != nil {
			u.delegation.Scope, _ = json.Marshal(req.Scope)
		}
		if !req.Deadline.IsZero() {
			u.delegation.ExpiresAt = req.Deadline.UnixMilli()
		}
	}
	return u, nil
}

// P2 supervisor→lead grants have a persisted authenticated user root. Resolve
// it here, along with live object ownership; never widen the stored leaf scope.
func storedControl(ctx context.Context, w *store.Writer, d store.BotDelegation) (Control, error) {
	var c Control
	if d.SourceKind != string(GrantUserMessage) || d.ParentID != "" {
		return c, ErrDenied
	}
	var scope Scope
	if err := json.Unmarshal(d.Scope, &scope); err != nil {
		return c, err
	}
	var root, kind string
	if err := w.Tx().QueryRowContext(ctx, `SELECT b.id,b.kind FROM bot_messages b JOIN messages m ON m.id=b.id JOIN bot_inbox i ON i.message_id=b.id
		JOIN events e ON e.seq=b.message_seq WHERE b.message_seq=? AND m.original_message_id IS NULL AND b.origin='user' AND b.sender='user'
		AND i.recipient=? AND i.copy=0 AND i.authority='instruction' AND e.actor=? AND e.type=?`, d.SourceSeq, d.Issuer, event.ActorUser, event.MessageUser).Scan(&root, &kind); err != nil {
		return c, notFound(err)
	}
	c.Objects = map[ObjectRef]string{}
	for _, ref := range scope.Objects {
		var q string
		switch ref.Type {
		case ObjectProject:
			q = `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND id=? AND archived_at=0)`
		case ObjectTopic:
			q = `SELECT EXISTS(SELECT 1 FROM topics WHERE id=? AND project_id=?)`
		case ObjectPlan:
			q = `SELECT EXISTS(SELECT 1 FROM plans WHERE id=? AND project_id=?)`
		case ObjectTask:
			q = `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND project_id=?)`
		default:
			return c, ErrScopeConflict
		}
		if err := requireRow(ctx, w, q, ref.ID, d.ProjectID); err != nil {
			return c, err
		}
		c.Objects[ref] = d.ProjectID
	}
	expires := time.UnixMilli(d.ExpiresAt)
	rootScope := scope
	rootScope.Operations = distinct(append(append([]Operation(nil), scope.Operations...), OpDelegate))
	c.Grant = Grant{ID: root, BotID: SupervisorID, Kind: GrantUserMessage, SourceSeq: d.SourceSeq, ExpiresAt: expires,
		Scope: ProjectScope{ProjectID: d.ProjectID, Scope: rootScope}, User: &UserMessageGrant{RootID: root, DeliveryID: root,
			Delivery: Delivery{Actor: Actor{Kind: ActorUser, ID: "user"}, Recipient: Actor{Kind: ActorBot, ID: SupervisorID}, Route: RouteDirect, Kind: MessageKind(kind)}}}
	c.Chain = []Delegation{{ID: d.DelegationID, MessageID: d.MessageID, GrantID: root, IssuerBotID: SupervisorID, Assignee: Assignee{BotID: d.BotID},
		Scope: ProjectScope{ProjectID: d.ProjectID, Scope: scope}, ExpiresAt: expires, Revision: d.Revision, State: DelegationActive}}
	return c, nil
}

func (u *controlUpdate) link() *ControlLink {
	return &ControlLink{DelegationID: u.delegation.DelegationID, Revision: u.delegation.Revision}
}

func (u *controlUpdate) apply(w *store.Writer, now time.Time, c store.Conversation) error {
	if err := appendAt(w, now, event.BotDelegationPut, u.delegation.Issuer, c.ThreadID, u.delegation); err != nil {
		return err
	}
	if u.turn == nil {
		return nil
	}
	t := *u.turn
	thread, err := w.Conversation(t.ConversationID)
	if err != nil {
		return err
	}
	return appendAt(w, now, event.BotTurnFinished, event.ActorSystem, thread.ThreadID, event.BotTurnStatePayload{
		BotID: t.BotID, ConversationID: t.ConversationID, TurnNo: t.TurnNo, State: "stopped", ReasonCode: "delegation_changed",
	})
}
