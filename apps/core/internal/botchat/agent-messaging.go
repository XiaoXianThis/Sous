package botchat

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

var (
	ErrUnsupportedDelivery = errors.New("unsupported_delivery")
	ErrAgentBusy           = errors.New("agent_busy")
	ErrAskPending          = errors.New("blocking_ask_pending")
)

const MaxAgentAskWait = 20 * time.Minute

// AgentMessaging is attached only after the P3 runtime and store are enabled.
// Ledger must bind to the given eventlog writer, never open another write.
// Authorize intersects the current task/copy, directory grant, bot policy and
// delegation chain. For a prompt it also checks the scheduler's reservation.
// Modes returns the verified adapter capabilities, not a user preference.
type AgentMessaging struct {
	// Enabled gates a prewired runtime until its activation commits.
	// A nil predicate means the wired runtime is already available.
	Enabled   func() bool
	Ledger    func(*store.Writer) AgentLedger
	Authorize func(context.Context, *store.Writer, store.AgentRef, AgentAction) (time.Time, error)
	Modes     func(store.AgentRef, store.DeliveryMode) bool
	// StopBlocked admits only a user's stop of blocked P3 work with no live
	// lease. It bypasses expiry and the session gate because stopping only
	// revokes; the scheduler must still fence the copy before settling.
	StopBlocked func(context.Context, *store.Writer, store.AgentRef) error

	// ToolProfiles is for trusted test fixtures only. Production leaves it nil
	// and uses guestwork.SessionProfile for both publication and dispatch.
	ToolProfiles func(helper, version, source string) (guestwork.SessionCapabilities, bool)
}

// DeliveryModes returns the same verified modes used for routing. The HTTP
// projection still checks ownership and whether the conversation is writable.
func (m *AgentMessaging) DeliveryModes(a store.AgentRef) []string {
	out := []string{}
	if m != nil && m.Modes != nil {
		for _, mode := range []store.DeliveryMode{store.DeliveryQueue, store.DeliveryPiggyback, store.DeliveryInterrupt} {
			if m.Modes(a, mode) {
				out = append(out, string(mode))
			}
		}
	}
	return out
}

// DefaultAgentDelivery prefers piggyback, then queue; interrupt is never
// implicit. The empty result means there is no supported default to publish.
func DefaultAgentDelivery(modes []string) string {
	for _, mode := range []store.DeliveryMode{store.DeliveryPiggyback, store.DeliveryQueue} {
		if slices.Contains(modes, string(mode)) {
			return string(mode)
		}
	}
	return ""
}

func (m *AgentMessaging) defaultDelivery(a store.AgentRef) store.DeliveryMode {
	return store.DeliveryMode(DefaultAgentDelivery(m.DeliveryModes(a)))
}

type AgentAction string

const (
	AgentSend      AgentAction = "send"
	AgentPrompt    AgentAction = "prompt"
	AgentMCP       AgentAction = "mcp"
	AgentInterrupt AgentAction = "interrupt"
	AgentSteer     AgentAction = "steer"
	AgentStop      AgentAction = "stop"
)

// AgentLedger is E's writer-side port. Existing Writer methods keep their A
// signatures. Selection and control methods must participate in the same
// transaction as claims, call results and the user-visible events.
type AgentLedger interface {
	Agent(string) (store.AgentRef, error)
	AgentForTask(string) (store.AgentRef, error)
	AgentForDelegation(string) (store.AgentRef, error)
	ActiveAgentPrompt(string) (store.PromptIntent, error)
	AgentPromptByKey(string, string) (store.PromptIntent, error)
	BeginAgentPrompt(store.PromptIntent) (store.PromptIntent, error)
	SetAgentPromptState(agentID string, turnNo, runtimeEpoch, expectedVersion int64, state string) error
	CompleteProcessedAgentPrompt(store.PromptIntent) error
	ClaimAgentDeliveries(store.DeliveryClaim) error
	RecordAgentDelivery(store.DeliveryEvidence) error
	// RecordAgentReplyReference rechecks ownership, prior delivery and the
	// persisted report's explicit reply_to_id before advancing the receipt.
	RecordAgentReplyReference(store.AgentReplyReference) error
	// PendingAgentDeliveries returns unclaimed, unread candidates in seq
	// order for this recipient. A nonempty mode filters before the limit.
	// An answer reserved to a live blocking ask is excluded from piggyback
	// selection; only that ask's own request can claim its answer.
	PendingAgentDeliveries(agentID string, mode store.DeliveryMode, limit int) ([]AgentDelivery, error)
	PendingAgentPromptDeliveries(agentID string, limit int) ([]AgentDelivery, error)
	ReturnedAgentDelivery(agentID, messageID string) (store.DeliveryEvidence, error)
	// AgentTurnDeliveries returns actual claims in this turn, both prompt and MCP.
	AgentTurnDeliveries(store.PromptIntent) ([]AgentDelivery, error)
	// EndAgentDeliveries releases only definitively unsent claims; unknown
	// handoffs remain fenced for recovery, not eligible for a normal prompt.
	EndAgentDeliveries(store.PromptIntent, string) error
	// PutInterrupt reserves one cancel for this turn. It returns false on
	// replay. An uncertain/failed cancel fences the next prompt until drain.
	PutInterrupt(AgentInterruptIntent) (bool, error)
	// With turnNo=0, look up the agent's unresolved cancel fence only.
	AgentInterrupt(agentID string, turnNo int64) (AgentInterruptIntent, error)
	SetAgentInterrupt(AgentInterruptIntent, string) error
	AgentCall(agentID, requestID string) (store.AgentCall, error)
	// AgentCallHasMore and PutAgentCall preserve the exact committed result
	// across a retry, including an empty page or a byte-limited page.
	AgentCallHasMore(agentID, requestID string) (bool, error)
	PutAgentCall(call store.AgentCall, expectedVersion int64, hasMore bool) error
	AgentAsk(string) (store.AskState, error)
	PutAgentAsk(store.AskState, int64) error
}

type AgentDelivery struct {
	MessageID string
	RequestID string // nonempty for an MCP claim
	Accepted  bool   // proven prompt acceptance or shim return
	Replayed  bool
	Passive   bool // merge status notice, never a standalone trigger
}

// AgentBinding comes from the trusted parent connection, never a Guest frame.
// The transport must also bind the connection to the current running task.
type AgentBinding struct {
	AgentID            string
	RuntimeEpoch       int64
	SessionIncarnation int64
}

func bindingOf(a store.AgentRef) AgentBinding {
	return AgentBinding{a.ID, a.RuntimeEpoch, a.SessionIncarnation}
}

func (r *Router) agentLedger(w *store.Writer) (AgentLedger, error) {
	if r.Agents == nil || r.Agents.Ledger == nil || r.Agents.Authorize == nil || r.Agents.Modes == nil {
		return nil, ErrUnsupportedPhase
	}
	if db := r.Agents.Ledger(w); db != nil {
		return db, nil
	}
	return nil, ErrUnsupportedPhase
}

func (r *Router) agentConversation(w *store.Writer, a store.AgentRef) (store.Conversation, error) {
	c, err := w.Conversation(a.ConversationID)
	if err != nil {
		return c, err
	}
	if c.Kind != "agent" || c.SubjectID != a.TaskID || c.BotID != a.BotID || a.BotID == SupervisorID || a.ProjectID == "" || a.ProjectID == "misc" {
		return c, store.ErrNotFound
	}
	b, err := w.Bot(c.BotID)
	if err != nil {
		return c, err
	}
	if b.Kind != "lead" || b.ProjectID != a.ProjectID {
		return c, store.ErrNotFound
	}
	return c, activeConversation(w, c)
}

func (r *Router) authorizeAgent(ctx context.Context, w *store.Writer, a store.AgentRef, action AgentAction, now time.Time) (time.Time, error) {
	// Without a verified handshake, this task isn't a route destination.
	if a.ACPSessionID == "" || a.RuntimeEpoch <= 0 || a.SessionIncarnation <= 0 || a.DelegationID == "" {
		return time.Time{}, ErrUnsupportedPhase
	}
	deadline, err := r.Agents.Authorize(ctx, w, a, action)
	if err != nil {
		return time.Time{}, err
	}
	if !deadline.After(now) {
		return time.Time{}, ErrStaleVersion
	}
	return deadline, nil
}

func boundAgent(db AgentLedger, b AgentBinding) (store.AgentRef, error) {
	a, err := db.Agent(b.AgentID)
	if err != nil {
		return a, err
	}
	if bindingOf(a) != b {
		return a, ErrStaleVersion
	}
	return a, nil
}

func (r *Router) postAgentUser(ctx context.Context, w *store.Writer, from store.Conversation, req UserMessage, hash string) (PostedMessage, error) {
	var out PostedMessage
	db, err := r.agentLedger(w)
	if err != nil {
		return out, err
	}
	if err := activeConversation(w, from); err != nil {
		return out, err
	}
	var a store.AgentRef
	if from.Kind == "agent" && req.To == "" {
		a, err = db.AgentForTask(from.SubjectID)
	} else if id, ok := strings.CutPrefix(req.To, "agent:"); ok {
		a, err = db.Agent(id)
	} else {
		return out, store.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if a.BotID != from.BotID || (from.Kind == "agent" && a.ConversationID != from.ID) || (from.Kind != "main" && from.Kind != "agent") {
		return out, store.ErrNotFound
	}
	c, err := r.agentConversation(w, a)
	if err != nil {
		return out, err
	}
	if len(req.NoteIDs) != 0 || req.Kind == KindAsk {
		return out, ErrInvalid
	}
	if len(req.AttachmentIDs) != 0 {
		// The P3 prompt/inbox frame carries text. Do not acknowledge a send
		// whose files the adapter cannot receive.
		return out, ErrUnsupportedDelivery
	}
	if req.Kind == KindSteer || req.Kind == KindStop {
		return r.appendAgentControl(ctx, w, db, a, c, agentControl{Actor: Actor{Kind: ActorUser, ID: "user"},
			Kind: req.Kind, DelegationID: req.DelegationID, Body: req.Body, Refs: req.Refs, Mode: store.DeliveryMode(req.Delivery),
			ClientKey: req.ClientMessageID, RequestHash: hash, ReplyToID: req.ReplyToID, Attachments: req.AttachmentIDs})
	}
	now := r.now()
	if _, err := r.authorizeAgent(ctx, w, a, AgentSend, now); err != nil {
		return out, err
	}
	var answer *store.AskState
	if req.ReplyToID != "" {
		// Only the owner's answer from the child timeline can close its ask.
		if from.ID != c.ID {
			return out, store.ErrNotFound
		}
		if _, err := w.ResolveMessage(c.ID, req.ReplyToID); err != nil {
			return out, err
		}
		ask, err := db.AgentAsk(req.ReplyToID)
		if err == nil {
			if ask.AgentID != a.ID {
				return out, store.ErrNotFound
			}
			if err := checkAgentAskOpen(ask, now); err != nil {
				return out, err
			}
			answer = &ask
		} else if !errors.Is(err, store.ErrNotFound) {
			return out, err
		}
	}
	if req.ReplyToID != "" {
		var sender string
		if err := w.Tx().QueryRowContext(ctx, `SELECT b.sender FROM bot_messages b JOIN bot_inbox i ON i.message_id=b.id
			WHERE b.id=? AND b.conversation_id=? AND i.recipient='user' AND i.copy=0`, req.ReplyToID, c.ID).Scan(&sender); err != nil {
			return out, notFound(err)
		}
		if sender != "agent:"+a.ID {
			return out, store.ErrNotFound
		}
	}
	mode := store.DeliveryMode(req.Delivery)
	if mode == "" {
		mode = r.Agents.defaultDelivery(a)
	}
	// A blocking answer can satisfy its own tool call even when queued. It
	// must not interrupt the question or join an unrelated MCP return.
	if mode == "" || answer != nil && mode == store.DeliveryInterrupt || !r.Agents.Modes(a, mode) {
		return out, ErrUnsupportedDelivery
	}
	owner := Actor{Kind: ActorUser, ID: "user"}
	agent, bot := Actor{Kind: ActorAgent, ID: a.ID}, Actor{Kind: ActorBot, ID: a.BotID}
	out, err = appendMessage(ctx, w, now, c, owner, event.MessagePayload{Content: req.Body}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(req.Kind), Refs: req.Refs, ReplyToID: req.ReplyToID, About: req.About,
		ClientKey: req.ClientMessageID, RequestHash: hash, Delivery: string(mode), Urgent: req.Urgent,
		Routes: []event.BotRoute{inboxRoute(owner, agent, RouteDirect, req.Kind, req.Urgent, now, bot), inboxRoute(owner, bot, RouteCC, req.Kind, req.Urgent, now, Actor{})},
	})
	if err != nil || answer == nil {
		return out, err
	}
	return out, r.commitAgentAnswer(ctx, w, db, *answer, out.MessageID, now)
}
