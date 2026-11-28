package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// BotAgentSources is installed before serving. Nil sources do not enable a
// capability. Read adapters must query through the supplied read transaction;
// write adapters must use the supplied writer, without starting another one.
type BotAgentSources struct {
	Messages      AgentMessageSource
	Team          TeamSource
	Quota         QuotaPoolSource
	Warnings      WorkWarningSource
	Conversations AgentConversationSource
	Merge         ManualMergeSource
	Conflict      ConflictResolutionSource
}

type ConflictResolutionSource interface {
	ResolveConflict(context.Context, *store.Writer, string, int64) (int64, string, error)
}

type AgentMessageSource interface {
	PostUser(context.Context, string, botchat.UserMessage) (botchat.PostedMessage, error)
}

type TeamSource interface {
	Team(ctx context.Context, tx *sql.Tx, botID string, includeFinished bool) (AgentTeamView, error)
}

type QuotaPoolSource interface {
	// QuotaPools returns only visible pools and may be called with a writer's
	// transaction to verify visibility before an edit.
	QuotaPools(ctx context.Context, tx *sql.Tx) ([]QuotaPoolView, error)
	SetQuotaLimit(ctx context.Context, w *store.Writer, poolID string, configVersion int64, configuredLimit int) error
}

type WorkWarningSource interface {
	// Rows must already be scoped to the visible bot/project, strictly ordered
	// by (updated_at DESC, id ASC), and exclusive of the cursor.
	WorkWarnings(ctx context.Context, tx *sql.Tx, botID, projectID string, activeOnly bool, after WarningPosition, limit int) ([]WorkWarningView, error)
}

type AgentConversationSource interface {
	// A nil view means this is a historical thread without a P3 agent.
	AgentConversation(ctx context.Context, tx *sql.Tx, conversation store.Conversation) (*AgentConversationView, error)
}

type ManualMergeSource interface {
	// A nil view means there is no merge projection for the visible task.
	TaskMerge(ctx context.Context, tx *sql.Tx, taskID string) (*TaskMergeView, error)
	// ManualMerge checks current owner authority and loads the candidate,
	// prepared tree and target commit (or non-Git manifest), current policy,
	// and project queue version. It does not append or apply anything.
	// Return botchat.ErrManualMergeNeedsReview for a visible task without
	// a current approvable candidate, and store.ErrNotFound if invisible.
	ManualMerge(ctx context.Context, w *store.Writer, taskID string) (ManualMergeCandidate, error)
}

type AgentTeamView struct {
	MaxParallel   int             `json:"max_parallel"`
	RunningCount  int             `json:"running_count"`
	QueuedCount   int             `json:"queued_count"`
	Items         []AgentTeamItem `json:"items"`
	Pools         []QuotaPoolView `json:"pools"`
	Machine       *MachineView    `json:"machine,omitempty"`
	WaitingCounts map[string]int  `json:"waiting_counts,omitempty"`
}

type MachineView struct {
	ConfiguredSlots int `json:"configured_slots"`
	ActiveLeases    int `json:"active_leases"`
}

type AgentTeamItem struct {
	ID              string   `json:"id"`
	TaskID          string   `json:"task_id"`
	Follows         string   `json:"follows,omitempty"`
	AgentID         string   `json:"agent_id,omitempty"`
	ConversationID  string   `json:"conversation_id,omitempty"`
	HelperID        string   `json:"helper_id"`
	Title           string   `json:"title"`
	State           string   `json:"state"`
	Phase           string   `json:"phase,omitempty"`
	HasTodo         bool     `json:"has_todo,omitempty"`
	ReasonCode      string   `json:"reason_code,omitempty"`
	PoolID          string   `json:"pool_id,omitempty"`
	RetryAt         int64    `json:"retry_at,omitempty"`
	StartedAt       int64    `json:"started_at,omitempty"`
	UpdatedAt       int64    `json:"updated_at"`
	IdleSince       int64    `json:"idle_since,omitempty"`
	MachineQueuePos int      `json:"machine_queue_pos,omitempty"`
	MergeQueuePos   int      `json:"merge_queue_pos,omitempty"`
	DelegationID    string   `json:"delegation_id,omitempty"`
	DeliveryModes   []string `json:"delivery_modes"`
	FileCount       *int     `json:"file_count,omitempty"`
	LinesAdded      *int     `json:"lines_added,omitempty"`
	LinesRemoved    *int     `json:"lines_removed,omitempty"`
}

type QuotaPoolView struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	Source          string `json:"source"`
	ConfiguredLimit int    `json:"configured_limit"`
	EffectiveLimit  int    `json:"effective_limit"`
	ActiveLeases    int    `json:"active_leases"`
	WaitingCount    int    `json:"waiting_count"`
	State           string `json:"state"`
	RetryAt         int64  `json:"retry_at,omitempty"`
	ConfigVersion   int64  `json:"config_version"`
}

type WarningPosition struct {
	UpdatedAt int64  `json:"updated_at"`
	ID        string `json:"id"`
}

type WorkWarningView struct {
	ID              string            `json:"id"`
	ProjectID       string            `json:"project_id"`
	Kind            string            `json:"kind"`
	Tasks           []WorkWarningTask `json:"tasks"`
	Paths           []string          `json:"paths"`
	PathCount       int               `json:"path_count"`
	State           string            `json:"state"`
	Revision        int64             `json:"revision"`
	AnchorMessageID string            `json:"anchor_message_id,omitempty"`
	UpdatedAt       int64             `json:"updated_at"`
}

type WorkWarningTask struct {
	TaskID         string `json:"task_id"`
	AgentID        string `json:"agent_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	Title          string `json:"title"`
}

type AgentConversationView struct {
	ID              string   `json:"id"`
	TaskID          string   `json:"task_id"`
	State           string   `json:"state"`
	Phase           string   `json:"phase,omitempty"`
	HasTodo         bool     `json:"has_todo,omitempty"`
	IdleSince       int64    `json:"idle_since,omitempty"`
	DeliveryModes   []string `json:"delivery_modes"`
	DefaultDelivery string   `json:"default_delivery,omitempty"`
	CanStop         bool     `json:"can_stop"`
	DelegationID    string   `json:"delegation_id,omitempty"`
	ResultTaskID    string   `json:"result_task_id,omitempty"`
}

type TaskMergeView struct {
	State                string                    `json:"state"`
	CandidateRev         int64                     `json:"candidate_rev"`
	TargetBranch         string                    `json:"target_branch,omitempty"`
	BranchRef            string                    `json:"branch_ref,omitempty"`
	ContinuationTaskID   string                    `json:"continuation_task_id,omitempty"`
	BlockedCode          string                    `json:"blocked_code,omitempty"`
	WarningID            string                    `json:"warning_id,omitempty"`
	ReviewReason         string                    `json:"review_reason,omitempty"`
	ReviewRefreshPending string                    `json:"review_refresh_pending,omitempty"`
	ReviewRefresh        *store.PlainReviewRefresh `json:"review_refresh,omitempty"`
	Approval             *MergeSelection           `json:"approval,omitempty"`
}

// MergeSelection binds the displayed candidate and, for Git, its merge
// tree and target commit. The target ref and policy are resolved server-side.
type MergeSelection struct {
	ApprovalVersion  string `json:"approval_version"`
	CandidateRev     int64  `json:"candidate_rev"`
	CandidateOID     string `json:"candidate_oid,omitempty"`
	CandidateTreeOID string `json:"candidate_tree_oid,omitempty"`
	TargetOID        string `json:"target_oid,omitempty"`
	ManifestDigest   string `json:"manifest_digest,omitempty"`
}

// MergeApprovalVersion identifies the exact owner-visible decision, not a
// capability. Owner reauthentication and the Writer still authorize the POST.
// Keep queue-wide order/version out: unrelated candidates can move independently.
func MergeApprovalVersion(c store.MergeCandidate, policy int64) string {
	body, _ := json.Marshal(struct {
		Project, Task, Copy, Ref, Target, Candidate, Tree, Manifest  string
		Revision, Epoch, Version, Review, ReviewedPolicy, LivePolicy int64
	}{c.ProjectID, c.TaskID, c.CopyID, c.TargetRef, c.ExpectedTargetOID, c.CandidateOID,
		c.CandidateTreeOID, c.ManifestDigest, c.Revision, c.RuntimeEpoch, c.Version, c.ReviewSeq, c.PolicyVersion, policy})
	sum := sha256.Sum256(append([]byte("sous.merge-approval.v1\x00"), body...))
	return hex.EncodeToString(sum[:])
}

type ManualMergeCandidate struct {
	Approval     store.ManualMergeApproval
	RuntimeEpoch int64
	QueueVersion int64
}
