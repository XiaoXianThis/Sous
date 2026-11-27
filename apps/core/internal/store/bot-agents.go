package store

import "errors"

const BotAgentWorkProtocol = "p3"

var ErrBotAgentsDisabled = errors.New("bot agents are not enabled")

// P3 records are internal. Times are Unix milliseconds. Version is the
// event sequence of the last update; an expected version of zero creates a
// row. RuntimeEpoch fences worker generations, independently of ACP session
// incarnation. Callers authorize domain actions before writing; the store
// still verifies ownership, evidence identity and valid state transitions.

type CopyMode string

const (
	CopyIsolatedRW CopyMode = "isolated_rw"
	CopySharedRO   CopyMode = "shared_ro"
	CopySerialRW   CopyMode = "serial_rw"
)

// CopyLease identifies retained assets, not permission to start a process.
// PhysicalKey identifies a verified directory or Git common-dir, never a
// caller-supplied path. Copies and manifests are located by trusted IDs.
type CopyLease struct {
	ID                 string
	TaskID             string
	AgentID            string
	ProjectID          string
	PhysicalKey        string `json:"-"`
	DirectoryEpoch     string `json:"-"`
	Mode               CopyMode
	State              string
	TargetRef          string
	SourceBaseOID      string
	BaseManifestDigest string
	RuntimeEpoch       int64
	CandidateRev       int64
	CheckpointSeq      int64
	RetainUntil        int64
	Version            int64
}

// Checkpoint is a host-verified manifest observation, not an agent report.
// Paths are canonical project-relative file paths from that observation.
type Checkpoint struct {
	CopyID         string
	RuntimeEpoch   int64
	CandidateRev   int64
	ManifestDigest string
	Paths          []string
	ObservedAt     int64
	Seq            int64
}

type PoolSource string

const (
	PoolProvider PoolSource = "provider"
	PoolAccount  PoolSource = "account"
)

// PoolBinding pins a task/session to a verified credential slot and binding
// revision. SourceRef is an opaque internal ID, not a credential or hash.
type PoolBinding struct {
	PoolID          string
	Source          PoolSource
	SourceRef       string `json:"-"`
	BindingRevision int64
}

type PoolState struct {
	Binding       PoolBinding
	Label         string
	Configured    int
	Effective     int
	CooldownUntil int64
	ThrottleEpoch int64
	BackoffStep   int
	SuccessStreak int
	ConfigVersion int64
	Version       int64
}

type WorkPriority int

const (
	WorkNormal WorkPriority = iota
	WorkUrgent
	WorkUser
)

type WorkLeaseKind string

const (
	WorkExecution WorkLeaseKind = "execution"
	WorkInference WorkLeaseKind = "inference"
)

// ResourceLease is the durable reservation of pool capacity and, for an
// execution lease, machine and bot capacity. A draining lease still counts.
// Background inference uses only pool capacity and does not invent a task.
type ResourceLease struct {
	ID           string
	Kind         WorkLeaseKind
	TaskID       string
	AgentID      string
	BotID        string
	ProjectID    string
	Pool         PoolBinding
	RuntimeEpoch int64
	Priority     WorkPriority
	State        string
	AcquiredSeq  int64
	ReleasedSeq  int64
	Version      int64
}

type ResourceLimits struct {
	MachineSlots     int
	OtherMachineUsed int // P2/legacy occupancy; sample under the scheduler lock.
	BotMaxParallel   int // 0–10
	OtherBotUsed     int // P2 occupancy for this bot, under the same lock.
	PoolVersion      int64
	Now              int64
}

type LeaseRelease struct {
	LeaseID      string
	RuntimeEpoch int64
	Kind         string // paused (fenced until reacquire) or exited (drained).
	EvidenceID   string // Stable host observation; not agent-supplied text.
}

// ThrottleObservation is a deduplicated outcome from the bound model relay
// or a validated adapter classification. It carries no upstream error text.
type ThrottleObservation struct {
	ID            string
	LeaseID       string
	PoolID        string
	RuntimeEpoch  int64
	ThrottleEpoch int64
	Kind          string // limited or success
	ObservedAt    int64
	RetryAfterMS  int64
	ResetAt       int64
}

// AgentRef.ID is Sous's stable agent:<id> participant. Before the first ACP
// ready, the private ACPSessionID is empty and SessionIncarnation is zero.
// Once bound, the ID can change only with a new incarnation.
type AgentRef struct {
	ID                 string
	TaskID             string
	BotID              string
	ProjectID          string
	ConversationID     string
	DelegationID       string
	HelperID           string
	AdapterVersion     string
	Pool               PoolBinding
	CopyID             string
	ACPSessionID       string `json:"-"`
	RuntimeEpoch       int64
	SessionIncarnation int64
	State              string
	Version            int64
}

type DeliveryMode string

const (
	DeliveryQueue     DeliveryMode = "queue"
	DeliveryPiggyback DeliveryMode = "piggyback"
	DeliveryInterrupt DeliveryMode = "interrupt"
)

// PromptIntent seals the ordered inputs of a logical turn. Key identifies
// a launch, continuation, interrupt or recovery across a process restart.
// The store allocates TurnNo and does not store a second copy of the prompt.
type PromptIntent struct {
	AgentID            string
	TurnNo             int64
	RuntimeEpoch       int64
	CreatedEpoch       int64 // Immutable; RuntimeEpoch retains the original turn binding.
	SessionIncarnation int64
	Key                string
	Kind               string
	State              string
	InputIDs           []string
	SummarySeq         int64
	InterruptionSeq    int64
	ResultSummary      string `json:",omitempty"` // sealed by a matching processed turn
	IntentHash         string
	Version            int64
}

// DeliveryClaim claims existing actual inbox rows for either a prompt or an
// MCP result. A message cannot have both claims at the same time.
type DeliveryClaim struct {
	AgentID            string
	TurnNo             int64
	RuntimeEpoch       int64
	SessionIncarnation int64
	RequestID          string // MCP business key; empty for a prompt.
	MessageIDs         []string
}

// DeliveryEvidence identifies an actual handoff or processing observation.
// RequestID is empty for ACP prompt observations. Neither a write to a pipe
// nor an ACP cancel notification is delivery evidence.
type DeliveryEvidence struct {
	AgentID            string
	MessageID          string
	TurnNo             int64
	RuntimeEpoch       int64
	SessionIncarnation int64
	RequestID          string
	EvidenceID         string
	Kind               string // prompt_accepted, inbox_returned, turn_processed, or inbox_ack.
	ObservedAt         int64
}

// AgentCall is the MCP business step keyed by (AgentID, RequestID), rather
// than the transport JSON-RPC ID. Result IDs refer to already-stored facts.
type AgentCall struct {
	AgentID          string
	RequestID        string
	TurnNo           int64
	RuntimeEpoch     int64
	Tool             string
	ArgsHash         string
	State            string
	ResultRef        string
	ReportSummary    string `json:",omitempty"`
	ReportReceipt    string `json:",omitempty"`
	ResultMessageIDs []string
	ResultHasMore    bool // Stored with the exact committed MCP page, even if empty.
	Version          int64
}

type AskState struct {
	AgentID         string
	MessageID       string
	Wait            bool
	Deadline        int64
	OnExpire        string // close or remind_once
	State           string // open, answered, expired, or closed
	AnswerMessageID string
	AnswerSender    string `json:",omitempty"` // Read-only: actual sender of the accepted answer.
	TerminalSeq     int64
	Version         int64
}

type ResumeIntent struct {
	AgentID            string
	InterruptionSeq    int64
	RuntimeEpoch       int64
	CreatedEpoch       int64 // Immutable; RuntimeEpoch retains the original recovery binding.
	SessionIncarnation int64
	Strategy           string // load or brief
	State              string // intended, accepted, done, or blocked
	SummarySeq         int64
	InputIDs           []string
	IntentHash         string
	Version            int64
}

type MergeDependency struct {
	TaskID string
	Needs  string // artifact_ready or merged_base
}

// MergeCandidate is keyed by (TaskID, Revision). A review is bound to the
// expected target and candidate tree, not just the task or branch name.
type MergeCandidate struct {
	TaskID              string
	ProjectID           string
	CopyID              string
	Revision            int64
	TargetRef           string
	SourceBaseOID       string
	CandidateOID        string
	CandidateTreeOID    string // Exact expected merge result tree; set with the review.
	SourceTreeOID       string // Immutable tree of CandidateOID, before merging.
	BranchRef           string // Full candidate ref reserved before publication.
	RuntimeEpoch        int64  // Generation that produced the immutable candidate.
	SourceCheckpointSeq int64  // Committed copy checkpoint used to build this candidate.
	ManifestDigest      string
	TextLines           *DeliveryLineCounts `json:",omitempty"` // Host-counted exact text changes, not authority.
	ExpectedTargetOID   string
	ExpectedResultOID   string
	PolicyVersion       int64
	ReviewSeq           int64
	ReadySeq            int64
	Rank                int64
	Dependencies        []MergeDependency
	State               string
	BlockedCode         string `json:",omitempty"` // Trusted queue code, only while blocked.
	RetryReviewAfter    int64  `json:",omitempty"` // Require independent sign-off and fresh acceptance after owner retry.
	ManualReviewAfter   int64  `json:",omitempty"` // Owner requeue invalidates earlier intents and requires manual approval.
	Version             int64
}

type DeliveryLineCounts struct {
	Added, Removed int
}

// PublishEvidence records the host's observation for a previously persisted
// branch/apply intent. Unknown outcomes must not be retried as new effects.
type PublishEvidence struct {
	TaskID                string
	CandidateRev          int64
	IntentSeq             int64
	Kind                  string // branch, merge or plain_apply
	Outcome               string // applied, unchanged, conflict, or uncertain
	ExpectedTargetOID     string
	ObservedResultOID     string
	ObservedResultTreeOID string
	RuntimeEpoch          int64
	ManifestDigest        string
	EvidenceID            string
	ObservedAt            int64
}

type ScopeWarning struct {
	ID            string
	ProjectID     string
	TaskLo        string
	TaskHi        string
	Kind          string // declared_overlap, observed_overlap, or merge_conflict
	CheckpointLo  int64
	CheckpointHi  int64
	Paths         []string // Display prefix, at most 100 paths.
	PathTotal     int      // Count of the full normalized path set.
	PathCount     int      // Legacy spelling for PathTotal.
	PathDigest    string   `json:"-"` // Optional SHA-256 of the full normalized path set.
	Active        bool
	AnchorMessage string
	Version       int64
}

type AgentSummary struct {
	ConversationID string
	ThroughSeq     int64 // Durable message or scoped P3 fact in this child conversation.
	PreviousSeq    int64
	SourceHash     string
	Structured     string
	Summary        string
	Version        int64
}
