package autowork

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const maxMergeQueueEntries = 2048

const (
	MergeQueued    = "queued"
	MergeReviewing = "reviewing"
	MergeApplying  = "apply_intended"
	MergeBlocked   = "blocked"
	MergeConflict  = "conflict"
	MergeUncertain = "uncertain"
	MergeApplied   = "merged"

	NeedsArtifact = "artifact_ready"
	NeedsMerged   = "merged_base"
)

var (
	ErrQueueChanged         = errors.New("delivery queue changed; read the current version")
	ErrDeliveryMoved        = errors.New("delivery target changed; review the new target")
	ErrDeliveryTreeMismatch = errors.New("delivery tree differs from the reviewed result")
	ErrDeliveryUncertain    = errors.New("write-back outcome is uncertain; check the original files and retained branch")
)

// DeliveryEntry combines A's candidate row with the trusted grant and UI
// metadata needed to run the queue. The physical key must come from the host,
// never from an order_delivery argument. ReadySeq means artifact validation
// has finished, independently of merge state.
type DeliveryEntry struct {
	store.MergeCandidate
	PhysicalKey, DirectoryEpoch string
	// Manual approval is read from the authenticated owner's durable decision,
	// not the request to enqueue or fields supplied by a bot or the UI.
	ManualApprovalID             string
	ManualApprovalTargetOID      string
	ManualApprovalTreeOID        string
	ManualApprovalManifestDigest string // plain-directory equivalent of the Git tree binding
}

type DeliveryQueueView struct {
	Version int64
	Entries []DeliveryEntry // exactly the current candidate per task, including any needed terminal dependency
	// Non-nil when storage computed readiness in the snapshot, including
	// artifact_ready for a legacy task without a P3 candidate row.
	NextTaskID *string
}

// DeliveryQueueFromStore hydrates host metadata for A's atomic queue
// snapshot. Read each copy through the caller's trusted grant reader.
func DeliveryQueueFromStore(s store.MergeQueueSnapshot, copyLease func(string) (store.CopyLease, error)) (DeliveryQueueView, error) {
	v := DeliveryQueueView{Version: s.Version, Entries: make([]DeliveryEntry, 0, len(s.Entries)), NextTaskID: &s.NextTaskID}
	for _, c := range s.Entries {
		l, err := copyLease(c.CopyID)
		if err != nil {
			return DeliveryQueueView{}, err
		}
		if l.TaskID != c.TaskID || l.ProjectID != c.ProjectID || l.TargetRef != c.TargetRef {
			return DeliveryQueueView{}, errors.New("candidate does not match its copy lease")
		}
		v.Entries = append(v.Entries, DeliveryEntry{MergeCandidate: c, PhysicalKey: l.PhysicalKey, DirectoryEpoch: l.DirectoryEpoch})
	}
	return v, nil
}

type OrderDeliveryArgs struct {
	TaskID       string                `json:"task_id"`
	QueueVersion int64                 `json:"queue_version"`
	AfterTaskID  *string               `json:"after_task_id,omitempty"`
	DependsOn    *[]DeliveryDependency `json:"depends_on,omitempty"` // omitted keeps existing; [] clears
}

type DeliveryDependency struct {
	TaskID string `json:"task_id"`
	Needs  string `json:"needs"`
}

func OrderDeliveryToolSpec() provider.ToolSpec {
	return provider.ToolSpec{Name: "order_delivery", Description: "Reorder or set prerequisites of unclaimed delivery candidates within your own project. This does not approve a merge.", Schema: json.RawMessage(`{
 "type":"object", "additionalProperties":false, "required":["task_id","queue_version"],
 "properties":{
  "task_id":{"type":"string","minLength":1},
  "queue_version":{"type":"integer","minimum":1},
  "after_task_id":{"type":"string","description":"Another queued task; empty means the head. Omit to keep current order."},
  "depends_on":{"type":"array","maxItems":128,"items":{"type":"object","additionalProperties":false,"required":["task_id","needs"],"properties":{
    "task_id":{"type":"string","minLength":1},"needs":{"enum":["artifact_ready","merged_base"]}
  }}}
 }
}`)}
}

// CallOrderDelivery is the tool adapter's bounded JSON entry point. It takes
// project, lead, and step key from the authoritative tool turn, not its JSON.
func (q *MergeQueue) CallOrderDelivery(ctx context.Context, auth DeliveryOrderAuthority, raw json.RawMessage) (OrderDeliveryResult, error) {
	a, err := DecodeOrderDeliveryArgs(raw)
	if err != nil {
		return OrderDeliveryResult{}, err
	}
	return q.OrderDelivery(ctx, auth, a)
}

func DecodeOrderDeliveryArgs(raw json.RawMessage) (OrderDeliveryArgs, error) {
	var a OrderDeliveryArgs
	if len(raw) > 32<<10 || guestwork.StrictObject(raw, &a) != nil || a.QueueVersion <= 0 {
		return a, botchat.ErrInvalid
	}
	return a, nil
}

type OrderDeliveryResult struct {
	QueueVersion int64  `json:"queue_version"`
	MergeState   string `json:"merge_state"`
}

// DeliveryOrderAuthority is supplied by the bot tool adapter only after
// checking the active turn, lead ownership, tool enablement and its durable
// tool step. The store rechecks these in the transaction applying the order.
type DeliveryOrderAuthority struct {
	BotID, ProjectID, StepKey string
}

type DeliveryOrderStep struct {
	Authority        DeliveryOrderAuthority
	TaskID, ArgsHash string
}

type DeliveryNotice struct {
	Kind, Code string // merged, conflict, or needs_user
	Reason     string // controlled overlap/uncertainty detail, never raw Git output
	TargetOID  string
	Paths      []string
	PathCount  int
}

type MergeAgentNotice struct {
	Key, AgentID, ConversationID, TargetOID string
	Mode                                    store.DeliveryMode
	Paths                                   []string
	PathCount                               int
}

// MergeNotifications creates only data notices to other still-live agents in
// the entry's own project. Commit using Key as a durable unique outbox key,
// in the same transaction as the final merge transition and publication fact.
func MergeNotifications(e DeliveryEntry, n DeliveryNotice, agents []store.AgentRef) []MergeAgentNotice {
	if n.Kind != "merged" || e.TargetRef == "" || e.Revision <= 0 || !validCommit.MatchString(n.TargetOID) {
		return nil
	}
	out := []MergeAgentNotice{}
	seen := map[string]bool{}
	for _, a := range agents {
		if a.ProjectID != e.ProjectID || a.TaskID == e.TaskID || a.ID == "" || a.ConversationID == "" || seen[a.ID] {
			continue
		}
		switch a.State {
		case "ready", "running", "idle", "waiting_quota", "waiting_answer":
		default:
			continue
		}
		seen[a.ID] = true
		h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", e.TaskID, e.Revision, a.ID)))
		out = append(out, MergeAgentNotice{Key: hex.EncodeToString(h[:]), AgentID: a.ID, ConversationID: a.ConversationID, TargetOID: n.TargetOID, Mode: store.DeliveryPiggyback, Paths: slices.Clone(n.Paths), PathCount: n.PathCount})
	}
	slices.SortFunc(out, func(a, b MergeAgentNotice) int { return strings.Compare(a.AgentID, b.AgentID) })
	return out
}

type DeliveryQueueChange struct {
	Entries  []DeliveryEntry
	Evidence *store.PublishEvidence
	Notice   *DeliveryNotice
	Order    *DeliveryOrderStep
}

// MergeQueueStore uses one writer transaction per transition, including any
// evidence, blocked todo or merged outbox. It must reject a stale queue or
// entry version, reuse the recorded result of an identical order step, and
// reject same-step different arguments. The merged outbox targets only other
// active agents in this project, using (task, revision, agent) as its unique key.
type MergeQueueStore interface {
	ReadMergeQueue(context.Context, string) (DeliveryQueueView, error)
	ReplayDeliveryOrder(context.Context, DeliveryOrderStep) (OrderDeliveryResult, bool, error)
	WriteMergeQueue(context.Context, string, int64, DeliveryQueueChange) (int64, error)
}

// StoreMergeOrderStep adapts a trusted tool step to A's journal DTO.
func StoreMergeOrderStep(s DeliveryOrderStep) store.MergeOrderStep {
	return store.MergeOrderStep{ProjectID: s.Authority.ProjectID, BotID: s.Authority.BotID, StepKey: s.Authority.StepKey, TaskID: s.TaskID, ArgsHash: s.ArgsHash}
}

// WriteDeliveryProjection uses the caller's existing writer. The authorized
// merge metadata and active recipients must come from that transaction. A
// manual request belongs to Writer.EnqueueManualMerge, not this helper.
func WriteDeliveryProjection(w *store.Writer, project string, expected int64, change DeliveryQueueChange, agents []store.AgentRef) (int64, error) {
	next := store.MergeQueueChange{Entries: make([]store.MergeCandidate, 0, len(change.Entries)), Evidence: change.Evidence}
	for _, e := range change.Entries {
		next.Entries = append(next.Entries, e.MergeCandidate)
	}
	if change.Order != nil {
		step := StoreMergeOrderStep(*change.Order)
		next.Order = &step
	}
	if change.Notice != nil && len(change.Entries) == 1 {
		e, n := change.Entries[0], *change.Notice
		switch n.Kind {
		case "merged":
			for _, notice := range MergeNotifications(e, n, agents) {
				next.NoticeAgents = append(next.NoticeAgents, notice.AgentID)
			}
		case "conflict", "needs_user":
			next.Todo = &store.MergeTodo{TaskID: e.TaskID, Revision: e.Revision, Code: n.Code,
				Reason: n.Reason, Paths: slices.Clone(n.Paths), PathCount: n.PathCount}
		}
	}
	v, err := w.ApplyMergeQueueChange(project, expected, next)
	if err == nil && next.Todo != nil && next.Todo.Code == "review_required" && len(next.Entries) == 1 {
		c := next.Entries[0]
		if c.State == MergeBlocked && c.ReviewSeq > 0 && c.ExpectedTargetOID != "" && c.CandidateTreeOID != "" {
			var i store.BotReworkIntent
			i, _, err = w.BotReworkDelivery(c.TaskID, c.Revision)
			if err == nil && i.State == store.BotReworkReviewPending {
				// The pending review and the owner-visible pin commit together.
				_, err = w.AdvanceBotRework(c.TaskID, i.IntentSeq, i.Version, store.BotReworkAwaitingApproval,
					fmt.Sprintf("git-rework-review:%d", c.ReviewSeq), time.Now().UnixMilli())
			}
		}
	}
	if errors.Is(err, store.ErrBotConflict) {
		return v, errors.Join(ErrQueueChanged, err)
	}
	return v, err
}

// PreparedDelivery is a host-only, exact result bound to the target, candidate
// and manifest. Review must see the prospective diff, not the original branch
// diff when the target has moved. No filesystem path comes from a model.
type PreparedDelivery struct {
	TargetOID, ResultOID, ResultTreeOID string
	Paths                               []string
	host                                *storeMergePreparation
}

// DeliveryReview.Candidate is the result bound by the review backend, not a
// pin reconstructed from the current candidate at write-back time.
type DeliveryReview = botchat.MergeReview

// DeliveryBackend revalidates authority at effect time. WithApplyAuthority
// must fence policy/directory/delegation changes around the callback; it may
// never rely on the previous review as authorization. Manual requests must
// use authenticated, candidate-bound decisions through this same pipeline.
type DeliveryBackend interface {
	LockDelivery(context.Context, DeliveryEntry) (unlock func(), err error)
	PreflightDelivery(context.Context, DeliveryEntry) (PreparedDelivery, error)
	ReviewDelivery(context.Context, DeliveryEntry, PreparedDelivery) (DeliveryReview, error)
	WithApplyAuthority(context.Context, DeliveryEntry, PreparedDelivery, DeliveryReview, func() error) error
	ApplyDelivery(context.Context, DeliveryEntry, PreparedDelivery) error
	ObserveDelivery(context.Context, DeliveryEntry) (DeliveryObservation, error)
}

// The Store host owns policy and receipt validation. Backends that do not
// support sandbox re-verification keep their existing review contract.
type deliveryVerifier interface {
	deliveryVerificationRequired(context.Context, DeliveryEntry, PreparedDelivery) (bool, error)
	verifyDelivery(context.Context, DeliveryEntry, PreparedDelivery) error
	recoverDeliveryVerification(context.Context, DeliveryEntry) (string, error)
}

// deliveryAutomaticGate lets the store-backed host distinguish a disabled
// automatic-merge permission from an independent review failure. A denied
// automatic gate must return to review_required with fresh approval pins.
type deliveryAutomaticGate interface {
	automaticMergeAllowed(context.Context, DeliveryEntry, DeliveryReview) (bool, error)
}

type DeliveryObservation struct {
	Applied bool     // proven from the persisted result OID AND the index/affected worktree paths
	Paths   []string // verified plan paths, only potentially affected if Applied is false
}

type MergeQueue struct {
	db       MergeQueueStore
	host     DeliveryBackend
	projects sync.Map
}

func NewMergeQueue(db MergeQueueStore, host DeliveryBackend) *MergeQueue {
	return &MergeQueue{db: db, host: host}
}

func (q *MergeQueue) snapshot(ctx context.Context, project string) (DeliveryQueueView, error) {
	v, err := q.db.ReadMergeQueue(ctx, project)
	if err != nil {
		return v, err
	}
	return v, validateDeliveryQueue(v, project)
}

func validateDeliveryQueue(v DeliveryQueueView, project string) error {
	if project == "" || project == "misc" || len(v.Entries) > maxMergeQueueEntries {
		return errors.New("invalid or truncated delivery queue")
	}
	seen := map[string]bool{}
	for _, e := range v.Entries {
		if e.ProjectID != project || e.TaskID == "" || e.Revision <= 0 || seen[e.TaskID] {
			return errors.New("invalid delivery queue entry")
		}
		seen[e.TaskID] = true
	}
	return nil
}

// OrderDelivery only changes queued nodes of the caller's own project; it
// neither authorizes Git merges nor accepts Git targets. Use the returned
// project version for the next edit.
func (q *MergeQueue) OrderDelivery(ctx context.Context, auth DeliveryOrderAuthority, a OrderDeliveryArgs) (OrderDeliveryResult, error) {
	if auth.BotID == "" || auth.BotID == botchat.SupervisorID || auth.ProjectID == "" || auth.ProjectID == "misc" || auth.StepKey == "" || a.TaskID == "" ||
		a.AfterTaskID == nil && a.DependsOn == nil || a.DependsOn != nil && len(*a.DependsOn) > maxScopePaths {
		return OrderDeliveryResult{}, botchat.ErrDenied
	}
	encoded, err := json.Marshal(a)
	if err != nil {
		return OrderDeliveryResult{}, err
	}
	hash := sha256.Sum256(encoded)
	step := DeliveryOrderStep{Authority: auth, TaskID: a.TaskID, ArgsHash: hex.EncodeToString(hash[:])}
	if out, found, err := q.db.ReplayDeliveryOrder(ctx, step); found || err != nil {
		return out, err
	}
	view, err := q.snapshot(ctx, auth.ProjectID)
	if err != nil {
		return OrderDeliveryResult{}, err
	}
	updates, err := PlanDeliveryOrder(view, auth.ProjectID, a)
	if err != nil {
		return OrderDeliveryResult{}, err
	}
	version, err := q.db.WriteMergeQueue(ctx, auth.ProjectID, view.Version, DeliveryQueueChange{Entries: updates, Order: &step})
	if err != nil {
		if out, found, replayErr := q.db.ReplayDeliveryOrder(ctx, step); found || replayErr != nil {
			return out, replayErr
		}
	}
	return OrderDeliveryResult{QueueVersion: version, MergeState: updates[0].State}, err
}

// PlanDeliveryOrder is the pure equivalent for the bot tool adapter that
// already owns a writer. Its caller owns authorization and step idempotency;
// commit all entries and the successful step in that same transaction.
func PlanDeliveryOrder(view DeliveryQueueView, project string, a OrderDeliveryArgs) ([]DeliveryEntry, error) {
	if err := validateDeliveryQueue(view, project); err != nil {
		return nil, err
	}
	if view.Version != a.QueueVersion {
		return nil, ErrQueueChanged
	}
	if a.AfterTaskID == nil && a.DependsOn == nil || a.DependsOn != nil && len(*a.DependsOn) > maxScopePaths {
		return nil, botchat.ErrInvalid
	}
	nodes := make(map[string]DeliveryEntry, len(view.Entries))
	for _, e := range view.Entries {
		nodes[e.TaskID] = e
	}
	target, ok := nodes[a.TaskID]
	if !ok || target.State != MergeQueued {
		return nil, botchat.ErrDenied
	}
	if a.DependsOn != nil {
		target.Dependencies = make([]store.MergeDependency, 0, len(*a.DependsOn))
		seen := map[string]bool{}
		for _, d := range *a.DependsOn {
			upstream, ok := nodes[d.TaskID]
			if !ok || upstream.TaskID == a.TaskID || (d.Needs != NeedsArtifact && d.Needs != NeedsMerged) || seen[d.TaskID] {
				return nil, botchat.ErrDenied
			}
			seen[d.TaskID] = true
			target.Dependencies = append(target.Dependencies, store.MergeDependency{TaskID: d.TaskID, Needs: d.Needs})
		}
		nodes[target.TaskID] = target
		if hasDeliveryCycle(nodes) {
			return nil, errors.New("delivery dependencies contain a cycle")
		}
	}
	updates := []DeliveryEntry{target}
	if a.AfterTaskID != nil {
		if *a.AfterTaskID == target.TaskID {
			return nil, botchat.ErrDenied
		}
		ordered := []DeliveryEntry{}
		for _, e := range view.Entries {
			if e.TaskID != target.TaskID && e.State == MergeQueued {
				ordered = append(ordered, e)
			}
		}
		slices.SortFunc(ordered, compareDelivery)
		at := 0 // explicit empty after_task_id is the head
		if *a.AfterTaskID != "" {
			at = slices.IndexFunc(ordered, func(e DeliveryEntry) bool { return e.TaskID == *a.AfterTaskID })
			if at < 0 {
				return nil, botchat.ErrDenied
			}
			at++
		}
		ordered = slices.Insert(ordered, at, target)
		// Rank the explicit prefix only; later arrivals are still FIFO when
		// no lead ordering constrains them.
		for i, e := range ordered {
			want := int64(0)
			if i <= at || e.Rank > 0 {
				want = int64(i + 1)
			}
			if e.TaskID == target.TaskID {
				updates[0].Rank = want
			} else if e.Rank != want {
				e.Rank = want
				updates = append(updates, e)
			}
		}
	}
	return updates, nil
}

func hasDeliveryCycle(nodes map[string]DeliveryEntry) bool {
	state := map[string]uint8{}
	var visit func(string) bool
	visit = func(id string) bool {
		if state[id] == 1 {
			return true
		}
		if state[id] == 2 {
			return false
		}
		state[id] = 1
		for _, d := range nodes[id].Dependencies {
			if visit(d.TaskID) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	for id := range nodes {
		if visit(id) {
			return true
		}
	}
	return false
}

func compareDelivery(a, b DeliveryEntry) int {
	if a.Rank != b.Rank {
		switch {
		case a.Rank == 0:
			return 1
		case b.Rank == 0:
			return -1
		default:
			return cmp.Compare(a.Rank, b.Rank)
		}
	}
	if n := cmp.Compare(a.ReadySeq, b.ReadySeq); n != 0 {
		return n
	}
	return strings.Compare(a.TaskID, b.TaskID)
}

func nextDelivery(view DeliveryQueueView) (DeliveryEntry, bool) {
	if view.NextTaskID != nil {
		for _, e := range view.Entries {
			if e.TaskID == *view.NextTaskID && e.ReadySeq > 0 && e.State == MergeQueued {
				return e, true
			}
		}
		return DeliveryEntry{}, false
	}
	nodes := map[string]DeliveryEntry{}
	for _, e := range view.Entries {
		nodes[e.TaskID] = e
	}
	var best DeliveryEntry
	for _, e := range view.Entries {
		if e.ReadySeq <= 0 || e.State != MergeQueued {
			continue
		}
		ready := true
		for _, d := range e.Dependencies {
			p, ok := nodes[d.TaskID]
			if !ok || !(d.Needs == NeedsArtifact && p.ReadySeq > 0 || d.Needs == NeedsMerged && p.State == MergeApplied) {
				ready = false
				break
			}
		}
		if ready && (best.TaskID == "" || compareDelivery(e, best) < 0) {
			best = e
		}
	}
	return best, best.TaskID != ""
}

// RunNext applies at most one candidate. Scheduling/wakeups belong to the
// owner service. RecoverProject must reconcile applying entries on startup
// before scheduling; apply_intended entries are never re-executed here.
func (q *MergeQueue) RunNext(ctx context.Context, project string) (bool, error) {
	guard, _ := q.projects.LoadOrStore(project, new(sync.Mutex))
	mu := guard.(*sync.Mutex)
	if !mu.TryLock() {
		return false, nil
	}
	defer mu.Unlock()
	view, err := q.snapshot(ctx, project)
	if err != nil {
		return false, err
	}
	for _, e := range view.Entries {
		if e.State == MergeApplying || e.State == MergeReviewing || e.State == MergeUncertain {
			return false, nil
		}
	}
	entry, ok := nextDelivery(view)
	if !ok {
		return false, nil
	}
	entry.State = MergeReviewing
	version, err := q.persist(ctx, view.Version, entry, nil, nil)
	if err != nil {
		return false, err
	}
	entry.Version = version
	return true, q.run(ctx, entry)
}

func (q *MergeQueue) persist(ctx context.Context, version int64, e DeliveryEntry, proof *store.PublishEvidence, note *DeliveryNotice) (int64, error) {
	return q.db.WriteMergeQueue(ctx, e.ProjectID, version, DeliveryQueueChange{Entries: []DeliveryEntry{e}, Evidence: proof, Notice: note})
}

// update tolerates unrelated ordering edits, but never changes a candidate
// whose revision or state was replaced while the queue did I/O.
func (q *MergeQueue) update(ctx context.Context, e DeliveryEntry, previous string, proof *store.PublishEvidence, note *DeliveryNotice) (int64, error) {
	for range 4 {
		v, err := q.snapshot(ctx, e.ProjectID)
		if err != nil {
			return 0, err
		}
		i := slices.IndexFunc(v.Entries, func(other DeliveryEntry) bool { return other.TaskID == e.TaskID })
		if i < 0 || v.Entries[i].Revision != e.Revision || v.Entries[i].Version != e.Version || v.Entries[i].State != previous {
			return 0, ErrQueueChanged
		}
		ver, err := q.persist(ctx, v.Version, e, proof, note)
		if !errors.Is(err, ErrQueueChanged) {
			return ver, err
		}
	}
	return 0, ErrQueueChanged
}

func (e DeliveryEntry) manualApprovalMatches(p PreparedDelivery) bool {
	if e.ManualApprovalID == "" || !validDeliveryTarget(e) {
		return false
	}
	if e.TargetRef != "" {
		return validCommit.MatchString(e.ManualApprovalTargetOID) && e.ManualApprovalTargetOID == p.TargetOID &&
			validCommit.MatchString(e.ManualApprovalTreeOID) && e.ManualApprovalTreeOID == p.ResultTreeOID && e.ManualApprovalManifestDigest == ""
	}
	return e.ManualApprovalTargetOID == "" && e.ManualApprovalTreeOID == "" && len(e.ManualApprovalManifestDigest) == 64 && e.ManualApprovalManifestDigest == e.ManifestDigest
}

// ManualMergeApprovalWriter only returns persisted user approvals. The
// adapter derives Actor from the event and never reads enqueue intents here.
type ManualMergeApprovalWriter interface {
	ManualMergeApproval(id string) (botchat.ManualMergeApproval, error)
	ConsumeManualMergeApproval(id, mergeEntryID string) error
}

func deliveryCandidatePin(e DeliveryEntry, p PreparedDelivery) botchat.MergeCandidatePin {
	return botchat.MergeCandidatePin{ProjectID: e.ProjectID, TaskID: e.TaskID, Revision: e.Revision,
		TargetRef: e.TargetRef, TargetOID: p.TargetOID, CandidateOID: e.CandidateOID,
		CandidateTreeOID: p.ResultTreeOID, ManifestDigest: e.ManifestDigest}
}

// withManualMergeApproval spends the approval before the external effect.
// Each writer revalidates the apply intent and directory under the caller's
// physical lock. A failed commit never permits apply; a crash after consumption
// leaves the already committed apply intent for observation, not replay.
func withManualMergeApproval(e DeliveryEntry, p PreparedDelivery, review DeliveryReview, mergeEntryID string, write func(func(ManualMergeApprovalWriter) error) error, apply func() error) error {
	if write == nil || apply == nil || mergeEntryID == "" || e.State != MergeApplying ||
		e.ReviewSeq != review.Seq || e.PolicyVersion != review.PolicyVersion || !e.manualApprovalMatches(p) ||
		e.TargetRef != "" && !validCommit.MatchString(e.CandidateOID) {
		return botchat.ErrManualMergeNeedsReview
	}
	var approved botchat.ManualMergeApproval
	if err := write(func(w ManualMergeApprovalWriter) error {
		if w == nil {
			return botchat.ErrManualMergeNeedsReview
		}
		a := botchat.MergeAuthorization{Candidate: deliveryCandidatePin(e, p), Review: review, ManualApprovalID: e.ManualApprovalID,
			LookupManualApproval: func(id string) (botchat.ManualMergeApproval, error) {
				var err error
				approved, err = w.ManualMergeApproval(id)
				return approved, err
			}}
		if err := botchat.AuthorizeMerge(a); err != nil {
			return err
		}
		if err := w.ConsumeManualMergeApproval(e.ManualApprovalID, mergeEntryID); err != nil {
			return errors.Join(botchat.ErrManualMergeNeedsReview, err)
		}
		return nil
	}); err != nil {
		return err
	}
	approved.ConsumedBy = mergeEntryID
	return write(func(w ManualMergeApprovalWriter) error {
		if w == nil {
			return botchat.ErrManualMergeNeedsReview
		}
		consumed, err := w.ManualMergeApproval(e.ManualApprovalID)
		if err != nil || consumed != approved {
			return errors.Join(botchat.ErrManualMergeNeedsReview, err)
		}
		return apply()
	})
}

func (q *MergeQueue) run(ctx context.Context, e DeliveryEntry) error {
	// A manual enqueue can keep the formerly displayed tree. Do not publish
	// it again unless this attempt verifies both the target and result.
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID, e.ReviewSeq, e.PolicyVersion = "", "", "", 0, 0
	if e.PhysicalKey == "" || e.DirectoryEpoch == "" || e.RuntimeEpoch <= 0 || !validCommit.MatchString(e.ManifestDigest) || len(e.ManifestDigest) != 64 {
		return q.block(ctx, e, MergeReviewing, MergeBlocked, "unverified_candidate")
	}
	if !validDeliveryTarget(e) {
		return q.block(ctx, e, MergeReviewing, MergeBlocked, "review_required")
	}
	prep, err := q.host.PreflightDelivery(ctx, e)
	switch {
	case plainReviewRefreshed(e) && errors.Is(err, botchat.ErrDenied):
		return q.block(ctx, e, MergeReviewing, MergeBlocked, "authorization_changed")
	case errors.Is(err, ErrConflict):
		return q.blockWithPaths(ctx, e, MergeReviewing, MergeConflict, "merge_conflict", prep.Paths)
	case errors.Is(err, ErrDeliveryMoved):
		return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "target_moved", prep.Paths)
	case err != nil:
		return errors.Join(err, q.block(ctx, e, MergeReviewing, MergeBlocked, "preflight_failed"))
	}
	if e.TargetRef != "" && (!validCommit.MatchString(prep.TargetOID) || !validCommit.MatchString(prep.ResultOID) || !validCommit.MatchString(prep.ResultTreeOID)) {
		return q.block(ctx, e, MergeReviewing, MergeBlocked, "unverified_preflight")
	}
	if v, ok := q.host.(deliveryVerifier); ok && needsProspectiveVerification(e.MergeCandidate, prep.ResultTreeOID) {
		required, err := v.deliveryVerificationRequired(ctx, e, prep)
		if err == nil && required {
			var unlock func()
			unlock, err = q.host.LockDelivery(ctx, e)
			if err == nil {
				err = func() error {
					defer unlock()
					return v.verifyDelivery(ctx, e, prep)
				}()
			}
		}
		if err != nil {
			return q.stopVerification(ctx, e, prep, err)
		}
	}
	review, err := q.host.ReviewDelivery(ctx, e, prep)
	if plainReviewRefreshed(e) {
		var overlap *DeliveryPathOverlap
		switch {
		case errors.As(err, &overlap):
			return q.blockWithReason(ctx, e, MergeReviewing, MergeBlocked, "user_changes_overlap", deliveryOverlapReason(overlap.Reason), overlap.Paths)
		case errors.Is(err, botchat.ErrDenied), errors.Is(err, botchat.ErrStaleVersion):
			return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "authorization_changed", prep.Paths)
		}
	}
	if errors.Is(err, localrun.ErrAgentVerifyUnproven) {
		return q.stopVerification(ctx, e, prep, err)
	}
	if errors.Is(err, ErrDeliveryMoved) {
		return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "target_moved", prep.Paths)
	}
	if errors.Is(err, ErrDeliveryTreeMismatch) {
		return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "review_required", prep.Paths)
	}
	if err != nil {
		return errors.Join(err, q.block(ctx, e, MergeReviewing, MergeBlocked, "review_failed"))
	}
	manual := e.ManualApprovalID != ""
	if !review.HardGateOK || !review.Verified || review.Seq <= 0 || review.PolicyVersion <= 0 || review.Candidate != deliveryCandidatePin(e, prep) {
		if plainReviewRefreshed(e) {
			return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "review_failed", prep.Paths)
		}
		return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "review_required", prep.Paths)
	}
	if !review.IndependentOK {
		// Keep the verdict for display and retry, but publish no approval pins.
		e.ReviewSeq, e.PolicyVersion = review.Seq, review.PolicyVersion
		return q.blockWithReason(ctx, e, MergeReviewing, MergeBlocked, "review_failed", "review_failed", prep.Paths)
	}
	if manual && e.TargetRef != "" && e.ManualApprovalTargetOID != "" && e.ManualApprovalTargetOID != prep.TargetOID {
		return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "target_moved", prep.Paths)
	}
	if !manual && e.ManualReviewAfter > 0 {
		e.ExpectedTargetOID, e.CandidateTreeOID = prep.TargetOID, prep.ResultTreeOID
		e.ReviewSeq, e.PolicyVersion = review.Seq, review.PolicyVersion
		err := q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "review_required", prep.Paths)
		if errors.Is(err, store.ErrPlainRefreshPolicyChanged) {
			e.ReviewSeq, e.PolicyVersion = 0, 0
			return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "authorization_changed", prep.Paths)
		}
		return err
	}
	if !manual {
		if gate, ok := q.host.(deliveryAutomaticGate); ok {
			allowed, gateErr := gate.automaticMergeAllowed(ctx, e, review)
			if gateErr != nil {
				return errors.Join(gateErr, q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "authorization_changed", prep.Paths))
			}
			if !allowed {
				e.ExpectedTargetOID, e.CandidateTreeOID = prep.TargetOID, prep.ResultTreeOID
				e.ReviewSeq, e.PolicyVersion = review.Seq, review.PolicyVersion
				return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "review_required", prep.Paths)
			}
		}
	}
	if manual && !e.manualApprovalMatches(prep) {
		// Save the exact, verified result the user can approve, not the
		// candidate's source tree. A conflict or stale preflight has no pin.
		e.ExpectedTargetOID, e.CandidateTreeOID = prep.TargetOID, prep.ResultTreeOID
		e.ReviewSeq, e.PolicyVersion = review.Seq, review.PolicyVersion
		return q.blockWithPaths(ctx, e, MergeReviewing, MergeBlocked, "review_required", prep.Paths)
	}
	unlock, err := q.host.LockDelivery(ctx, e)
	if err != nil {
		return errors.Join(err, q.requeueReview(ctx, e))
	}
	defer unlock()
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = prep.TargetOID, prep.ResultOID, prep.ResultTreeOID
	e.ReviewSeq, e.PolicyVersion = review.Seq, review.PolicyVersion
	e.State = MergeApplying
	intent, err := q.update(ctx, e, MergeReviewing, nil, nil)
	if err != nil {
		return err
	}
	e.Version = intent
	var called bool
	err = q.host.WithApplyAuthority(ctx, e, prep, review, func() error {
		if called {
			return ErrDeliveryUncertain
		}
		called = true
		return q.host.ApplyDelivery(ctx, e, prep)
	})
	switch {
	case errors.Is(err, ErrDeliveryUncertain):
		return errors.Join(err, q.blockWithReason(ctx, e, MergeApplying, MergeUncertain, "apply_uncertain", "writeback_not_confirmed", prep.Paths))
	case errors.Is(err, ErrDeliveryMoved):
		return q.blockWithPaths(ctx, e, MergeApplying, MergeBlocked, "target_moved", prep.Paths)
	case !called && errors.Is(err, localrun.ErrAgentVerifyUnproven):
		return q.blockWithPaths(ctx, e, MergeApplying, MergeBlocked, "verify_unproven", prep.Paths)
	case errors.Is(err, ErrDeliveryTreeMismatch), !called && errors.Is(err, botchat.ErrManualMergeNeedsReview):
		return q.blockWithPaths(ctx, e, MergeApplying, MergeBlocked, "review_required", prep.Paths)
	case errors.Is(err, ErrDeliveryOverlap):
		var overlap *DeliveryPathOverlap
		if errors.As(err, &overlap) {
			return q.blockWithReason(ctx, e, MergeApplying, MergeBlocked, "user_changes_overlap", deliveryOverlapReason(overlap.Reason), overlap.Paths)
		}
		return q.block(ctx, e, MergeApplying, MergeBlocked, "user_changes_overlap")
	case !called:
		return errors.Join(err, q.blockWithPaths(ctx, e, MergeApplying, MergeBlocked, "authorization_changed", prep.Paths))
	case err != nil:
		// May already have written. Keep the bound intent, show the todo,
		// and never try ApplyDelivery again.
		return errors.Join(ErrDeliveryUncertain, err, q.blockWithReason(ctx, e, MergeApplying, MergeUncertain, "apply_uncertain", "writeback_not_confirmed", prep.Paths))
	default:
		return q.finishApplied(ctx, e, MergeApplying, e.Version, prep.Paths)
	}
}

func (q *MergeQueue) stopVerification(ctx context.Context, e DeliveryEntry, p PreparedDelivery, cause error) error {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	code := "verify_unproven"
	switch {
	case errors.Is(cause, errDeliveryVerifyFailed):
		code = "verify_failed"
	case errors.Is(cause, ErrDeliveryMoved):
		code = "target_moved"
	}
	return q.blockWithPaths(settle, e, MergeReviewing, MergeBlocked, code, p.Paths)
}

func (q *MergeQueue) block(ctx context.Context, e DeliveryEntry, previous, state, code string) error {
	return q.blockWithPaths(ctx, e, previous, state, code, nil)
}

func (q *MergeQueue) blockWithPaths(ctx context.Context, e DeliveryEntry, previous, state, code string, paths []string) error {
	return q.blockWithReason(ctx, e, previous, state, code, deliveryTodoReason(code), paths)
}

func (q *MergeQueue) blockWithReason(ctx context.Context, e DeliveryEntry, previous, state, code, reason string, paths []string) error {
	e.State, e.BlockedCode = state, code
	kind := "needs_user"
	if state == MergeConflict {
		kind = "conflict"
	}
	var proof *store.PublishEvidence
	if previous == MergeApplying && state != MergeUncertain {
		outcome := "unchanged"
		if code == "user_changes_overlap" {
			outcome = "conflict"
		}
		proof = deliveryEvidence(e, e.Version, outcome, "")
	}
	if state == MergeConflict || code == "target_moved" || previous == MergeApplying && (code == "review_required" || code == "verify_unproven") {
		// Only a current, successfully prepared target/result pair can be
		// presented for approval. Evidence above still identifies the old intent.
		e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = "", "", ""
		e.ReviewSeq, e.PolicyVersion = 0, 0
	}
	paths = deliveryNoticePaths(paths)
	note := &DeliveryNotice{Kind: kind, Code: code, Reason: reason, Paths: paths[:min(len(paths), maxWarningPaths)], PathCount: len(paths)}
	_, err := q.update(ctx, e, previous, proof, note)
	return err
}

func deliveryTodoReason(code string) string {
	switch code {
	case "merge_conflict":
		return "conflict"
	case "target_moved":
		return "ref_moved"
	case "review_required", "authorization_changed":
		return "needs_review"
	case "verify_failed", "verify_unproven":
		return code
	default:
		return ""
	}
}

func deliveryOverlapReason(code string) string {
	switch code {
	case "tracked_local_changes", "untracked_local_path", "mixed_local_changes", "local_path_already_exists", "original_changed":
		return code
	default:
		return ""
	}
}

func deliveryNoticePaths(paths []string) []string {
	// Backends provide only host-verified candidate paths. Recheck the
	// relative path boundary before carrying any value into a user notice.
	relative := make([]string, 0, len(paths))
	for _, p := range paths {
		if safeRepoPath(p) {
			relative = append(relative, p)
		}
	}
	slices.Sort(relative)
	return slices.Compact(relative)
}

func (q *MergeQueue) requeueReview(ctx context.Context, e DeliveryEntry) error {
	e.State, e.BlockedCode = MergeQueued, ""
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID, e.ReviewSeq, e.PolicyVersion = "", "", "", 0, 0
	_, err := q.update(ctx, e, MergeReviewing, nil, nil)
	return err
}

func deliveryEvidence(e DeliveryEntry, intent int64, outcome, oid string) *store.PublishEvidence {
	kind := "merge"
	if e.TargetRef == "" {
		kind = "plain_apply"
	}
	var tree string
	if outcome == "applied" {
		tree = e.CandidateTreeOID
	}
	return &store.PublishEvidence{TaskID: e.TaskID, CandidateRev: e.Revision, IntentSeq: intent, Kind: kind, Outcome: outcome,
		ExpectedTargetOID: e.ExpectedTargetOID, ObservedResultOID: oid, ObservedResultTreeOID: tree, RuntimeEpoch: e.RuntimeEpoch, ManifestDigest: e.ManifestDigest,
		EvidenceID: fmt.Sprintf("%s:%d:%d:%s", e.TaskID, e.Revision, intent, outcome), ObservedAt: time.Now().UnixMilli()}
}

func (q *MergeQueue) finishApplied(ctx context.Context, e DeliveryEntry, previous string, intent int64, paths []string) error {
	e.State, e.BlockedCode = MergeApplied, ""
	proof := deliveryEvidence(e, intent, "applied", e.ExpectedResultOID)
	var note *DeliveryNotice
	if e.TargetRef != "" {
		note = &DeliveryNotice{Kind: "merged", TargetOID: e.ExpectedResultOID, Paths: paths[:min(len(paths), maxWarningPaths)], PathCount: len(paths)}
	}
	_, err := q.update(ctx, e, previous, proof, note)
	return err
}

// RecoverProject is called only after proving the previous runner stopped.
// It never applies files. Unknown outcomes become a durable user todo.
func (q *MergeQueue) RecoverProject(ctx context.Context, project string) error {
	guard, _ := q.projects.LoadOrStore(project, new(sync.Mutex))
	mu := guard.(*sync.Mutex)
	if !mu.TryLock() {
		return ErrQueueChanged
	}
	defer mu.Unlock()
	view, err := q.snapshot(ctx, project)
	if err != nil {
		return err
	}
	for _, e := range view.Entries {
		switch e.State {
		case MergeReviewing:
			if v, ok := q.host.(deliveryVerifier); ok && e.TargetRef != "" {
				code, err := v.recoverDeliveryVerification(ctx, e)
				if err != nil {
					return err
				}
				if code != "" {
					if err := q.block(ctx, e, MergeReviewing, MergeBlocked, code); err != nil {
						return err
					}
					continue
				}
			}
			if err := q.requeueReview(ctx, e); err != nil {
				return err
			}
		case MergeApplying:
			unlock, err := q.host.LockDelivery(ctx, e)
			if err != nil {
				return err
			}
			obs, observeErr := q.host.ObserveDelivery(ctx, e)
			if observeErr == nil && obs.Applied {
				err = q.finishApplied(ctx, e, MergeApplying, e.Version, obs.Paths)
			} else {
				err = q.blockWithReason(ctx, e, MergeApplying, MergeUncertain, "apply_uncertain", "recovery_evidence_incomplete", obs.Paths)
			}
			unlock()
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// RequestManualDelivery requeues a completed immutable candidate whose
// authenticated owner approval is already present in the trusted snapshot.
// Production enqueue admission is Writer.EnqueueManualMerge; the backend
// must revalidate and consume the bound decision at write time.
func (q *MergeQueue) RequestManualDelivery(ctx context.Context, project, taskID string, rev, queueVersion int64, approvalID string) error {
	if approvalID == "" || rev <= 0 {
		return botchat.ErrDenied
	}
	v, err := q.snapshot(ctx, project)
	if err != nil {
		return err
	}
	if v.Version != queueVersion {
		return ErrQueueChanged
	}
	for _, e := range v.Entries {
		if e.TaskID == taskID && e.Revision == rev {
			if !validDeliveryTarget(e) || e.ReadySeq <= 0 || e.BlockedCode == "apply_uncertain" || e.ManualApprovalID != approvalID ||
				(e.State != MergeQueued && e.State != MergeBlocked && e.State != MergeConflict) {
				return botchat.ErrDenied
			}
			e.State, e.BlockedCode = MergeQueued, ""
			e.ExpectedResultOID, e.ExpectedTargetOID, e.CandidateTreeOID, e.ReviewSeq, e.PolicyVersion = "", "", "", 0, 0
			_, err := q.persist(ctx, v.Version, e, nil, nil)
			return err
		}
	}
	return botchat.ErrDenied
}
