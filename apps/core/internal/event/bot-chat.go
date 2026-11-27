package event

import (
	"encoding/json"
	"slices"
	"strings"
)

const (
	BotCollaborationQuestionChanged Type = "bot.collaboration.question.changed"
	BotCollaborationChanged         Type = "bot.collaboration.changed"
	BotCollaborationQueueChanged    Type = "bot.collaboration.queue.changed"
	BotBackfilled                   Type = "bot.backfilled"
	BotPut                          Type = "bot.put"
	BotConversationPut              Type = "bot.conversation.put"
	BotMessageRouted                Type = "bot.message.routed"
	BotDelegationPut                Type = "bot.delegation.put"
	BotTurnModelRetry               Type = "bot.turn.model_retry"
	BotTurnStarted                  Type = "bot.turn.started"
	BotTurnRetryRequested           Type = "bot.turn.retry_requested"
	BotTurnFinished                 Type = "bot.turn.finished"
	BotTrailingTextDropped          Type = "bot.turn.trailing_text_dropped"
	BotTurnStep                     Type = "bot.turn.step"
	BotInboxProcessed               Type = "bot.inbox.processed"
	BotAutoWorkAssigned             Type = "bot.autowork.assigned"
	BotChanged                      Type = "bot.changed"
	BotConversationChanged          Type = "bot.conversation.changed"
	BotMessageCreated               Type = "bot.message.created"
	BotMessageReceipt               Type = "bot.message.receipt"
	BotConversationRead             Type = "bot.conversation.read"
	BotMessageDelta                 Type = "bot.message.delta"
	BotTeamChanged                  Type = "bot.team.changed"
	BotTodoChanged                  Type = "bot.todo.changed"
	BotTurnState                    Type = "bot.turn.state"
)

const (
	BotSupervisorID = "sup"
	KindBotMain     = "bot-main"
	KindBotAgent    = "bot-agent"
)

// BotPutPayload is an internal configuration event. Omitted fields preserve
// the previous value. Permissions and profile revisions are independent.
type BotPutPayload struct {
	BotID               string          `json:"bot_id"`
	ProjectID           string          `json:"project_id,omitempty"`
	Name                *string         `json:"name,omitempty"`
	Avatar              json.RawMessage `json:"avatar,omitempty"`
	Persona             *string         `json:"persona,omitempty"`
	Perms               json.RawMessage `json:"perms,omitempty"`
	ExpectedPermVersion *int64          `json:"expected_perm_version,omitempty"`
	ExpectedProfile     *int64          `json:"expected_profile_version,omitempty"`
	ArchivedAt          *int64          `json:"archived_at,omitempty"`
}

type BotConversationPutPayload struct {
	ConversationID string   `json:"conversation_id"`
	BotID          string   `json:"bot_id"`
	Kind           string   `json:"kind"`
	ParentID       string   `json:"parent_id,omitempty"`
	SubjectID      string   `json:"subject_id,omitempty"`
	Members        []string `json:"members,omitempty"`
}

type BotObject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type BotRoute struct {
	Recipient string `json:"recipient"`
	Authority string `json:"authority"`
	Copy      bool   `json:"copy,omitempty"`
	ReadyAt   int64  `json:"ready_at,omitempty"`
}

// BotMessageRoutedPayload is appended with its base message, in one writer
// transaction. Routes come from server authorization, never the wire input.
type BotMessageRoutedPayload struct {
	ConversationID    string          `json:"conversation_id"`
	MessageID         string          `json:"message_id"`
	From              string          `json:"from"`
	Origin            string          `json:"origin"`
	Kind              string          `json:"kind"`
	Routes            []BotRoute      `json:"routes"`
	Refs              []string        `json:"refs,omitempty"`
	ReplyToID         string          `json:"reply_to_id,omitempty"`
	OriginalMessageID string          `json:"original_message_id,omitempty"`
	QuoteID           string          `json:"quote_id,omitempty"`
	About             []BotObject     `json:"about,omitempty"`
	Flags             json.RawMessage `json:"flags,omitempty"`
	Urgent            bool            `json:"urgent,omitempty"`
	Wait              bool            `json:"wait,omitempty"`
	Deadline          int64           `json:"deadline,omitempty"`
	ExpiresAction     string          `json:"expires_action,omitempty"`
	Delivery          string          `json:"delivery,omitempty"`
	HandoffBy         string          `json:"handoff_by,omitempty"`
	ClientKey         string          `json:"client_key,omitempty"`
	RequestHash       string          `json:"request_hash,omitempty"`
}

type BotMessageCreatedPayload struct {
	ConversationID  string      `json:"conversation_id"`
	BotID           string      `json:"bot_id"`
	MessageID       string      `json:"message_id"`
	MessageSeq      int64       `json:"message_seq"`
	Kind            string      `json:"kind"`
	From            string      `json:"from"`
	To              []string    `json:"to"`
	ClientMessageID string      `json:"client_message_id,omitempty"`
	Presentation    string      `json:"presentation"`
	About           []BotObject `json:"about"`
}

type BotReceipt struct {
	Recipient      string `json:"recipient"`
	Authority      string `json:"authority"`
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	DeliveredAt    int64  `json:"delivered_at,omitempty"`
	ReadAt         int64  `json:"read_at,omitempty"`
	RepliedAt      int64  `json:"replied_at,omitempty"`
	ReplyMessageID string `json:"reply_message_id,omitempty"`
	SessionLost    bool   `json:"session_lost,omitempty"`
}

type BotMessageReceiptPayload struct {
	ConversationID string     `json:"conversation_id"`
	MessageID      string     `json:"message_id"`
	MessageSeq     int64      `json:"message_seq"`
	Receipt        BotReceipt `json:"receipt"`
}

type BotConversationReadPayload struct {
	ConversationID string `json:"conversation_id"`
	Recipient      string `json:"recipient"`
	ReadSeq        int64  `json:"read_seq"`
	UnreadCount    int    `json:"unread_count"`
}

type BotChangedPayload struct {
	BotID          string `json:"bot_id"`
	ProjectID      string `json:"project_id,omitempty"`
	ProfileVersion int64  `json:"profile_version"`
	PermVersion    int64  `json:"perm_version"`
	Archived       bool   `json:"archived"`
	Reason         string `json:"reason"`
}

type BotConversationChangedPayload struct {
	ConversationID string `json:"conversation_id"`
	BotID          string `json:"bot_id"`
	ParentID       string `json:"parent_id,omitempty"`
	LastMessageSeq int64  `json:"last_message_seq"`
	Reason         string `json:"reason"`
}

type BotMessageDeltaPayload struct {
	ConversationID string `json:"conversation_id"`
	BotID          string `json:"bot_id"`
	MessageID      string `json:"message_id"`
	TurnNo         int64  `json:"turn_no"`
	DeltaIndex     int    `json:"delta_index"`
	Text           string `json:"text"`
}

type BotTeamChangedPayload struct {
	BotID          string `json:"bot_id"`
	TaskID         string `json:"task_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	Reason         string `json:"reason"`
}

const BotTodoReasonStopped = "stopped"

type BotTodoChangedPayload struct {
	TodoID         string `json:"todo_id"`
	Kind           string `json:"kind"`
	SourceID       string `json:"source_id"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Action         string `json:"action"`
	ReasonCode     string `json:"reason_code,omitempty"` // Controlled code, never display text.
	Revision       int64  `json:"revision,omitempty"`    // blocked_work only.
}

// BotDelegationPayload stores an already validated grant or revision. For a
// user_grant, SourceSeq is the base message event as delivered to the bot;
// for plan_approved it is the actual owner's approval event.
type BotDelegationPayload struct {
	DelegationID string          `json:"delegation_id"`
	MessageID    string          `json:"message_id"`
	Issuer       string          `json:"issuer"`
	Assignee     string          `json:"assignee"`
	BotID        string          `json:"bot_id"`
	ProjectID    string          `json:"project_id"`
	ParentID     string          `json:"parent_id,omitempty"`
	SourceKind   string          `json:"source_kind"`
	SourceSeq    int64           `json:"source_seq"`
	TaskIndex    *int            `json:"task_index,omitempty"`
	Scope        json.RawMessage `json:"scope"`
	ExpiresAt    int64           `json:"expires_at"`
	Revision     int64           `json:"revision"`
	State        string          `json:"state"`
}

type BotAutoWorkAssignedPayload struct {
	TaskID       string          `json:"task_id"`
	BotID        string          `json:"bot_id"`
	DelegationID string          `json:"delegation_id"`
	Policy       json.RawMessage `json:"policy"`
}

type BotTurnStartedPayload struct {
	ConversationID string          `json:"conversation_id"`
	BotID          string          `json:"bot_id"`
	TurnNo         int64           `json:"turn_no"`
	Mode           string          `json:"mode"`
	Inputs         json.RawMessage `json:"inputs"`
	Snapshot       json.RawMessage `json:"snapshot"`
	InputSeq       int64           `json:"input_seq"`
	PermVersion    int64           `json:"perm_version"`
	BindingVersion string          `json:"binding_version"`
	IsAuto         bool            `json:"is_auto"`
	AutoStreak     int             `json:"auto_streak"`
}

type BotTurnRetryPayload struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	TurnNo         int64  `json:"turn_no"`
}

// BotTurnModelRetryPayload is a Hub-owned retry schedule, not a new turn claim.
type BotTurnModelRetryPayload struct {
	BotID          string `json:"bot_id"`
	ConversationID string `json:"conversation_id"`
	TurnNo         int64  `json:"turn_no"`
	Attempt        int    `json:"attempt"`
	AfterRequest   int    `json:"after_request"`
	At             int64  `json:"at"`
	Cause          string `json:"cause"`
	HTTPStatus     int    `json:"http_status,omitempty"`
}

type BotTurnStatePayload struct {
	BotID          string `json:"bot_id"`
	ConversationID string `json:"conversation_id"`
	TurnNo         int64  `json:"turn_no"`
	State          string `json:"state"`
	ReasonCode     string `json:"reason_code,omitempty"`
	// Cause and HTTPStatus refine model_failed with provider.FailureCause.
	Cause      string `json:"cause,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type BotTrailingTextDroppedPayload struct {
	Bytes int    `json:"bytes"`
	Hash  string `json:"hash"`
}

type BotTurnStepPayload struct {
	ConversationID string `json:"conversation_id"`
	TurnNo         int64  `json:"turn_no"`
	Ordinal        int    `json:"ordinal"`
	Tool           string `json:"tool"`
	ArgsHash       string `json:"args_hash"`
	State          string `json:"state"`
	Result         string `json:"result,omitempty"`
	EffectRef      string `json:"effect_ref,omitempty"`
}

type BotInboxProcessedPayload struct {
	Recipient  string   `json:"recipient"`
	MessageIDs []string `json:"message_ids"`
}

var publicBotTypes = []Type{
	BotCollaborationChanged, BotCollaborationQueueChanged, BotCollaborationQuestionChanged,
	BotChanged, BotConversationChanged, BotMessageCreated, BotMessageReceipt,
	BotConversationRead, BotMessageDelta, BotTeamChanged, BotTodoChanged, BotTurnState,
	BotQuotaChanged, BotWorkWarningChanged,
}

// PublicBotTypes is the allowlist for the live bus and stored event replay.
func PublicBotTypes() []Type { return slices.Clone(publicBotTypes) }

func (t Type) IsBot() bool { return strings.HasPrefix(string(t), "bot.") }

// BotPublic reports which bot events may be considered for a browser stream.
// The stream must still enforce workspace and object visibility.
func (t Type) BotPublic() bool { return slices.Contains(publicBotTypes, t) }
