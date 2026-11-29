package autowork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// StoreMergeHostOptions supply host resources, not review or authority facts.
// Artifacts returns the trusted receipt for this exact immutable candidate.
// BackupDir is only required for plain folders. It must return the same unused
// path (with an existing host-owned parent) for a task/revision on every run.
type StoreMergeHostOptions struct {
	RuntimeHome  string
	LockDelivery func(ctx context.Context, runtimeHome, physicalKey string, plain bool) (func(), error)
	Artifacts    func(context.Context, DeliveryEntry) (guestwork.Result, error)
	BackupDir    func(context.Context, DeliveryEntry) (string, error)
	RunVerify    func(context.Context, AgentVerifyRequest) (localrun.AgentVerifyReceipt, error)
}

func NewStoreMergeHost(bridge *BotBridge, opts StoreMergeHostOptions) DeliveryBackend {
	return &storeMergeHost{bridge: bridge, opts: opts}
}

type storeMergeHost struct {
	bridge *BotBridge
	opts   StoreMergeHostOptions
}

// PublishAgentGitCandidate is for a fresh, committed branch intent after
// FinishAgentWork. On recovery or error, observe the ref; do not replay this
// effect. The caller records publication evidence separately.
func (b *BotBridge) PublishAgentGitCandidate(ctx context.Context, e DeliveryEntry, opts StoreMergeHostOptions) error {
	if e.Revision != 1 {
		return botchat.ErrDenied // Revisions require a committed rework admission.
	}
	return b.publishAgentGitCandidate(ctx, e, opts, store.BotReworkIntent{}, nil)
}

// ReworkGitPublishAdmission checks the host's artifact/drain pins against the
// live intent. It runs both before reserving the attempt and immediately
// before CAS, under the same physical lock; it must have no side effects.
// Startup uses ObserveGitBranchIntent, not this admission or the CAS path.
type ReworkGitPublishAdmission func(*store.Writer, store.BotReworkIntent, store.MergeCandidate) (ReworkGitSource, error)

// ReworkGitSource is the host-resolved predecessor pin from the rework ledger.
// IntentSeq is the predecessor's immutable branch-intent sequence.
type ReworkGitSource struct {
	Revision, IntentSeq, Epoch, CheckpointSeq int64
	OID, ManifestDigest, TargetOID            string
}

func readAppliedReworkSource(w *store.Writer, taskID string, pin ReworkGitSource) (store.MergeCandidate, error) {
	c, err := w.MergeBranchIntent(taskID, pin.Revision)
	if err != nil || c.Version != pin.IntentSeq || c.RuntimeEpoch != pin.Epoch || c.SourceCheckpointSeq != pin.CheckpointSeq ||
		c.CandidateOID != pin.OID || c.ManifestDigest != pin.ManifestDigest {
		return c, botchat.ErrDenied
	}
	p, err := w.MergePublishEvidence(taskID, pin.Revision, c.Version)
	if err != nil || p.Kind != "branch" || p.Outcome != "applied" || p.ObservedResultOID != c.CandidateOID ||
		p.ObservedResultTreeOID != c.SourceTreeOID || p.RuntimeEpoch != c.RuntimeEpoch || p.ManifestDigest != c.ManifestDigest || p.ExpectedTargetOID != c.ExpectedTargetOID {
		return c, botchat.ErrDenied
	}
	return c, nil
}

func (b *BotBridge) PublishAgentGitRework(ctx context.Context, e DeliveryEntry, opts StoreMergeHostOptions, intent store.BotReworkIntent, admit ReworkGitPublishAdmission) error {
	if e.Revision <= 1 || admit == nil || intent.State != store.BotReworkPublishPending || intent.BranchAttemptSeq != 0 ||
		e.TaskID != intent.TaskID || e.Revision != intent.NextRev || e.RuntimeEpoch != intent.RuntimeEpoch {
		return botchat.ErrDenied
	}
	return b.publishAgentGitCandidate(ctx, e, opts, intent, admit)
}

func (b *BotBridge) publishAgentGitCandidate(ctx context.Context, e DeliveryEntry, opts StoreMergeHostOptions, intent store.BotReworkIntent, admit ReworkGitPublishAdmission) error {
	if !b.enabled() || !b.s.log.Store.BotAgentsEnabled() || e.State != "branch_intended" ||
		e.Revision <= 0 || e.Version <= 0 || e.SourceCheckpointSeq <= 0 || e.TargetRef == "" {
		return botchat.ErrDenied
	}
	h := storeMergeHost{bridge: b, opts: opts}
	unlock, err := h.LockDelivery(ctx, e)
	if err != nil {
		return err
	}
	defer unlock()
	var reserved store.BotReworkIntent
	check := func(w *store.Writer, reserve bool) error {
		c, err := w.MergeCandidate(e.TaskID, e.Revision)
		if err != nil || c.State != "branch_intended" || c.Version != e.Version || c.ProjectID != e.ProjectID ||
			c.CopyID != e.CopyID || c.RuntimeEpoch != e.RuntimeEpoch || c.SourceCheckpointSeq != e.SourceCheckpointSeq ||
			c.TargetRef != e.TargetRef || c.SourceBaseOID != e.SourceBaseOID || c.BranchRef != e.BranchRef ||
			c.CandidateOID != e.CandidateOID || c.SourceTreeOID != e.SourceTreeOID || c.ManifestDigest != e.ManifestDigest {
			return botchat.ErrDenied
		}
		if _, err = w.MergePublishEvidence(c.TaskID, c.Revision, c.Version); !errors.Is(err, store.ErrNotFound) {
			return errors.Join(botchat.ErrDenied, err)
		}
		l, err := w.CopyLease(c.CopyID)
		if err != nil || l.TaskID != c.TaskID || l.ProjectID != c.ProjectID || l.Mode != store.CopyIsolatedRW ||
			l.State != "retained" || l.PhysicalKey != e.PhysicalKey || l.DirectoryEpoch != e.DirectoryEpoch ||
			l.RuntimeEpoch != c.RuntimeEpoch || l.CandidateRev != c.Revision || l.TargetRef != c.TargetRef || l.SourceBaseOID != c.SourceBaseOID {
			return botchat.ErrDenied
		}
		j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, c.TaskID))
		if err != nil || j.Project != c.ProjectID || j.Epoch != l.DirectoryEpoch {
			return botchat.ErrDenied
		}
		var a AgentJobAuthority
		if err := b.authorizeJob(ctx, w, j, botchat.StageDelivery, botchat.OpExecute, false, agentJobPublish, &a); err != nil {
			return err
		}
		if a.Agent.ID != l.AgentID || a.Agent.CopyID != l.ID || a.Agent.RuntimeEpoch != c.RuntimeEpoch {
			return botchat.ErrDenied
		}
		if err := CheckAgentEffect(ctx, w, AgentWriteback, a.Agent, ""); err != nil {
			return err
		}
		limited, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		effect, cancel := context.WithDeadline(limited, a.ExpiresAt)
		defer cancel()
		if err := b.s.checkBranchRepository(effect, a, l.PhysicalKey); err != nil {
			return err
		}
		if err := verifyGitDeliveryTree(effect, a.Directory, c.CandidateOID, c.SourceTreeOID); err != nil {
			return err
		}
		if c.Revision == 1 {
			return PublishGitCandidate(effect, a.Directory, e, "")
		}
		if admit == nil {
			return botchat.ErrDenied
		}
		live := intent
		if !reserve {
			live = reserved // Only this call can reach here with its fresh reservation.
			if live.BranchAttemptSeq == 0 || live.BranchIntentSeq != c.Version {
				return botchat.ErrDenied
			}
		}
		if _, err := b.ReworkAuthority(effect, w, live, botchat.StageDelivery); err != nil {
			return err
		}
		pin, err := admit(w, live, c)
		if err != nil {
			return err
		}
		if pin.Revision != live.SourceRev || pin.Epoch != live.SourceEpoch || pin.CheckpointSeq != live.SourceCheckpointSeq ||
			pin.OID != live.SourceOID || pin.ManifestDigest != live.SourceManifest || pin.TargetOID != live.TargetOID || pin.TargetOID != c.SourceBaseOID {
			return botchat.ErrDenied
		}
		source, err := readAppliedReworkSource(w, c.TaskID, pin)
		if err != nil {
			return err
		}
		if reserve {
			reserved, err = w.ReserveBotReworkBranchAttempt(live, c.Version, time.Now().UnixMilli())
			return err
		}
		return publishReworkGitCandidate(effect, a.Directory, source, c, pin.TargetOID)
	}
	if e.Revision > 1 {
		if _, err := b.s.log.Write(ctx, func(w *store.Writer) error { return check(w, true) }); err != nil {
			return err
		}
	}
	_, err = b.s.log.Write(ctx, func(w *store.Writer) error { return check(w, false) })
	return err
}

// ObserveAgentGitRework is the read-only Git path after an attempted CAS.
// Settlement runs inside the same writer and physical lock as observation.
func (b *BotBridge) ObserveAgentGitRework(ctx context.Context, e DeliveryEntry, opts StoreMergeHostOptions, intent store.BotReworkIntent, settle func(*store.Writer, GitBranchObservation) error) error {
	if !b.enabled() || settle == nil || intent.State != store.BotReworkPublishPending || intent.BranchAttemptSeq <= intent.BranchIntentSeq ||
		e.TaskID != intent.TaskID || e.Revision != intent.NextRev || e.RuntimeEpoch != intent.RuntimeEpoch || e.Version != intent.BranchIntentSeq {
		return botchat.ErrDenied
	}
	h := storeMergeHost{bridge: b, opts: opts}
	unlock, err := h.LockDelivery(ctx, e)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = b.s.log.Write(ctx, func(w *store.Writer) error {
		c, err := w.MergeCandidate(intent.TaskID, intent.NextRev)
		if err != nil || c.State != "branch_intended" || c.Version != e.Version || c.ProjectID != intent.ProjectID ||
			c.CopyID != intent.CopyID || c.RuntimeEpoch != intent.RuntimeEpoch || c.TargetRef != intent.TargetRef || c.BranchRef != intent.BranchRef ||
			c.CandidateOID != e.CandidateOID || c.SourceTreeOID != e.SourceTreeOID || c.ManifestDigest != e.ManifestDigest ||
			c.SourceCheckpointSeq != e.SourceCheckpointSeq || c.SourceBaseOID != intent.TargetOID {
			return errors.Join(store.ErrBotConflict, err)
		}
		a, err := b.ReworkAuthority(ctx, w, intent, botchat.StageDelivery)
		if err != nil {
			return err
		}
		copy, err := w.CopyLease(c.CopyID)
		if err != nil || copy.ID != intent.CopyID || copy.AgentID != intent.AgentID || copy.ProjectID != intent.ProjectID || copy.TaskID != intent.TaskID ||
			copy.State != "retained" || copy.Mode != store.CopyIsolatedRW || copy.RuntimeEpoch != intent.RuntimeEpoch || copy.CandidateRev != intent.NextRev ||
			copy.SourceBaseOID != intent.TargetOID || copy.TargetRef != intent.TargetRef || copy.CheckpointSeq != c.SourceCheckpointSeq ||
			copy.PhysicalKey != e.PhysicalKey || copy.DirectoryEpoch != e.DirectoryEpoch || copy.DirectoryEpoch != a.Epoch {
			return errors.Join(store.ErrBotConflict, err)
		}
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		effect, cancel := context.WithDeadline(bounded, a.ExpiresAt)
		defer cancel()
		if err := b.s.checkBranchRepository(effect, a.AgentJobAuthority, copy.PhysicalKey); err != nil {
			return err
		}
		observed, err := ObserveGitBranchIntent(effect, a.Directory, c, intent.SourceOID)
		if err != nil {
			return err
		}
		return settle(w, observed)
	})
	return err
}

// ReworkGitPrepareAdmission revalidates the exact preparing ledger row and
// resolves live execution authority in the effect writer. No preparation is
// allowed merely because a source candidate was published.
type ReworkGitPrepareAdmission func(context.Context, *store.Writer, store.MergeCandidate, localrun.AgentReworkCopyPin) (AgentJobAuthority, error)

type StageReworkGitCopy func(context.Context, localrun.AgentCopySpec, localrun.AgentReworkCopyPin) (localrun.AgentReworkCopyReceipt, error)

// PrepareAgentGitRework preserves and stages the source while holding the
// physical lock. Its caller must first verify the source's historical
// artifact and drain receipts. This does not activate or mount the generation.
func (b *BotBridge) PrepareAgentGitRework(ctx context.Context, e DeliveryEntry, opts StoreMergeHostOptions, sourcePin ReworkGitSource, pin localrun.AgentReworkCopyPin, admit ReworkGitPrepareAdmission, stage StageReworkGitCopy) (out localrun.AgentReworkCopyReceipt, err error) {
	if !b.enabled() || !b.s.log.Store.BotAgentsEnabled() || admit == nil || stage == nil ||
		pin.IntentSeq <= sourcePin.IntentSeq || pin.RuntimeEpoch != sourcePin.Epoch+1 || pin.LeaseID == "" ||
		pin.TargetOID != sourcePin.TargetOID || pin.SourceCandidateOID != sourcePin.OID || pin.InputOID != "" || pin.InputTreeOID != "" {
		return out, botchat.ErrDenied
	}
	h := storeMergeHost{bridge: b, opts: opts}
	unlock, err := h.LockDelivery(ctx, e)
	if err != nil {
		return out, err
	}
	defer unlock()
	_, err = b.s.log.Write(ctx, func(w *store.Writer) error {
		c, err := readAppliedReworkSource(w, e.TaskID, sourcePin)
		if err != nil || c.CopyID != e.CopyID || c.ProjectID != e.ProjectID || c.TargetRef != e.TargetRef {
			return botchat.ErrDenied
		}
		l, err := w.CopyLease(c.CopyID)
		if err != nil || l.TaskID != c.TaskID || l.ProjectID != c.ProjectID || l.Mode != store.CopyIsolatedRW ||
			l.State != "retained" || l.RuntimeEpoch != c.RuntimeEpoch || l.CandidateRev != c.Revision || l.CheckpointSeq != c.SourceCheckpointSeq ||
			l.PhysicalKey != e.PhysicalKey || l.DirectoryEpoch != e.DirectoryEpoch || l.TargetRef != c.TargetRef || l.SourceBaseOID != c.SourceBaseOID ||
			pin.OldBaseline != (localrun.AgentCopyBaseline{PhysicalKey: l.PhysicalKey, TargetRef: l.TargetRef, BaseOID: l.SourceBaseOID, ManifestDigest: l.BaseManifestDigest}) {
			return botchat.ErrDenied
		}
		lease, err := w.ResourceLease(pin.LeaseID)
		if err != nil || lease.Kind != store.WorkExecution || lease.State != "active" || lease.RuntimeEpoch != pin.RuntimeEpoch ||
			lease.TaskID != c.TaskID || lease.ProjectID != c.ProjectID || lease.AgentID != l.AgentID || lease.AcquiredSeq <= pin.IntentSeq {
			return botchat.ErrDenied
		}
		a, err := admit(ctx, w, c, pin)
		if err != nil {
			return err
		}
		if a.Epoch != l.DirectoryEpoch || a.Agent.ID != l.AgentID || a.Agent.CopyID != l.ID || a.Agent.TaskID != c.TaskID || a.Agent.BotID != lease.BotID {
			return botchat.ErrDenied
		}
		effect, cancel := context.WithDeadline(ctx, a.ExpiresAt)
		defer cancel()
		if err := b.s.checkBranchRepository(effect, a, l.PhysicalKey); err != nil {
			return err
		}
		if err := preserveReworkGitCandidate(effect, a.Directory, c, pin.TargetOID); err != nil {
			return err
		}
		input, err := prepareGitDeliveryInput(effect, a.Directory, DeliveryEntry{MergeCandidate: c}, true, false)
		if err != nil {
			return err
		}
		if input.TargetOID != pin.TargetOID {
			return ErrDeliveryMoved
		}
		pin.InputOID, pin.InputTreeOID = input.ResultOID, input.ResultTreeOID
		spec := localrun.AgentCopySpec{Home: opts.RuntimeHome, Project: c.ProjectID, Agent: l.AgentID, Source: a.Directory, SourceIdentity: a.Identity,
			PhysicalKey: l.PhysicalKey, TargetRef: c.TargetRef, BaseOID: c.SourceBaseOID, Mode: localrun.AgentCopyGitWrite}
		out, err = stage(effect, spec, pin)
		if err == nil && out.Pin != pin {
			return botchat.ErrDenied
		}
		if err != nil {
			return err
		}
		return checkReworkGitSource(effect, a.Directory, c, pin.TargetOID)
	})
	if err != nil {
		return localrun.AgentReworkCopyReceipt{}, err
	}
	return out, nil
}

func (s *Service) checkBranchRepository(ctx context.Context, a AgentJobAuthority, physicalKey string) error {
	if err := s.checkHostDirectory(ctx, grant{Directory: a.Directory, Identity: a.Identity}); err != nil {
		return err
	}
	top, err := deliveryValue(ctx, a.Directory, "rev-parse", "--show-toplevel")
	if err != nil {
		return botchat.ErrDenied
	}
	if top, err = filepath.EvalSymlinks(top); err != nil || top != a.Directory {
		return botchat.ErrDenied
	}
	common, err := deliveryValue(ctx, a.Directory, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || !filepath.IsAbs(common) {
		return botchat.ErrDenied
	}
	common, err = filepath.EvalSymlinks(common)
	if err != nil {
		return botchat.ErrDenied
	}
	// Match the Git common-directory identity used to lock the copy.
	id, err := s.identify(ctx, common)
	if err != nil || digestHex([]byte("git:"+id)) != physicalKey {
		return botchat.ErrDenied
	}
	return nil
}

type storeMergePreparation struct {
	owner        *storeMergeHost
	grant        grant
	pin          botchat.MergeCandidatePin
	resultOID    string
	plain        PlainDeliveryPlan
	backupDir    string
	verification mergeVerification
}

type mergeReviewRecord struct {
	event.TaskReviewedPayload
	Candidate          botchat.MergeCandidatePin `json:"candidate"`
	ResultOID          string                    `json:"result_oid,omitempty"`
	PolicyVersion      int64                     `json:"policy_version"`
	VerificationSeq    int64                     `json:"verification_seq,omitempty"`
	HardGateOK         bool                      `json:"hard_gate_ok"`
	Verified           bool                      `json:"verified"`
	IndependentOK      bool                      `json:"independent_ok"`
	RequireIndependent bool                      `json:"require_independent,omitempty"`
}

func deliveryCopyModeMatches(e DeliveryEntry, l store.CopyLease) bool {
	if e.TargetRef == "" {
		return l.Mode == store.CopySerialRW
	}
	return l.Mode == store.CopyIsolatedRW
}

func (h *storeMergeHost) directory(ctx context.Context, e DeliveryEntry) (grant, error) {
	if !h.bridge.enabled() || !validDeliveryTarget(e) || e.PhysicalKey == "" || e.DirectoryEpoch == "" || e.RuntimeEpoch <= 0 {
		return grant{}, botchat.ErrDenied
	}
	s := h.bridge.s
	l, err := s.log.Store.CopyLease(ctx, e.CopyID)
	if err != nil || l.ProjectID != e.ProjectID || l.TaskID != e.TaskID || l.PhysicalKey != e.PhysicalKey ||
		l.DirectoryEpoch != e.DirectoryEpoch || l.RuntimeEpoch != e.RuntimeEpoch || l.CandidateRev != e.Revision ||
		l.TargetRef != e.TargetRef || l.SourceBaseOID != e.SourceBaseOID || l.State == "deleted" || !deliveryCopyModeMatches(e, l) {
		return grant{}, botchat.ErrDenied
	}
	var g grant
	_, err = s.log.Write(ctx, func(w *store.Writer) error {
		var err error
		g, err = directoryGrant(ctx, w, e.ProjectID)
		return err
	})
	if err != nil || g.Epoch != e.DirectoryEpoch || !filepath.IsAbs(g.Directory) {
		return grant{}, botchat.ErrDenied
	}
	return g, s.checkHostDirectory(ctx, g)
}

func (h *storeMergeHost) LockDelivery(ctx context.Context, e DeliveryEntry) (func(), error) {
	if h.opts.LockDelivery == nil || h.opts.RuntimeHome == "" || e.PhysicalKey == "" {
		return nil, botchat.ErrDenied
	}
	unlock, err := h.opts.LockDelivery(ctx, h.opts.RuntimeHome, e.PhysicalKey, e.TargetRef == "")
	if err == nil && unlock == nil {
		return nil, botchat.ErrDenied
	}
	return unlock, err
}

func (h *storeMergeHost) artifact(ctx context.Context, e DeliveryEntry) (guestwork.Result, error) {
	if h.opts.Artifacts == nil {
		return guestwork.Result{}, errors.New("delivery has no host artifact resolver")
	}
	r, err := h.opts.Artifacts(ctx, e)
	if err != nil || r.VerifyExit != 0 || r.Changes <= 0 {
		return r, errors.Join(ErrDeliveryTreeMismatch, err)
	}
	return r, nil
}

func (h *storeMergeHost) plainPlan(ctx context.Context, e DeliveryEntry, g grant) (PlainDeliveryPlan, string, error) {
	r, err := h.artifact(ctx, e)
	if err != nil {
		return PlainDeliveryPlan{}, "", err
	}
	p, err := h.bridge.s.PreparePlainDelivery(r)
	if err != nil || p.ManifestDigest() != e.ManifestDigest {
		return p, "", errors.Join(ErrDeliveryTreeMismatch, err)
	}
	if h.opts.BackupDir == nil {
		return p, "", errors.New("delivery has no host backup directory resolver")
	}
	backup, err := h.opts.BackupDir(ctx, e)
	if err != nil || !filepath.IsAbs(backup) || filepath.Clean(backup) != backup || filepath.Dir(backup) == backup {
		return p, "", errors.New("delivery backup path is not an absolute child path")
	}
	parent, parentErr := filepath.EvalSymlinks(filepath.Dir(backup))
	source, sourceErr := filepath.EvalSymlinks(g.Directory)
	if err := errors.Join(parentErr, sourceErr); err != nil {
		return p, "", err
	}
	backup = filepath.Join(parent, filepath.Base(backup))
	rel, err := filepath.Rel(source, backup)
	if err != nil || filepath.IsLocal(rel) {
		return p, "", errors.New("delivery backup must be outside the source directory")
	}
	return p, backup, nil
}

func (h *storeMergeHost) PreflightDelivery(ctx context.Context, e DeliveryEntry) (PreparedDelivery, error) {
	g, err := h.directory(ctx, e)
	if err != nil {
		return PreparedDelivery{}, err
	}
	var p PreparedDelivery
	prep := &storeMergePreparation{owner: h, grant: g}
	if e.TargetRef != "" {
		p, err = PrepareGitDelivery(ctx, g.Directory, e)
	} else {
		prep.plain, prep.backupDir, err = h.plainPlan(ctx, e, g)
		p.Paths = prep.plain.Paths()
	}
	if err != nil {
		return p, err
	}
	prep.pin, prep.resultOID = deliveryCandidatePin(e, p), p.ResultOID
	p.host = prep
	return p, nil
}

func (h *storeMergeHost) prepared(e DeliveryEntry, p PreparedDelivery) bool {
	return p.host != nil && p.host.owner == h && p.host.grant.Epoch == e.DirectoryEpoch &&
		p.host.pin == deliveryCandidatePin(e, p) && p.host.resultOID == p.ResultOID
}

func sameMergeDirectory(expected, live grant) bool {
	return expected.Directory == live.Directory && expected.Identity == live.Identity && expected.Epoch == live.Epoch
}

func (h *storeMergeHost) reviewJob(ctx context.Context, w *store.Writer, e DeliveryEntry, expected grant) (job, int64, error) {
	g, err := directoryGrant(ctx, w, e.ProjectID)
	if err != nil || !sameMergeDirectory(expected, g) {
		if plainReviewRefreshed(e) {
			return job{}, 0, botchat.ErrDenied
		}
		return job{}, 0, ErrDeliveryTreeMismatch
	}
	c, err := w.MergeCandidate(e.TaskID, e.Revision)
	if err != nil || c.State != MergeReviewing || c.Version != e.Version || c.CopyID != e.CopyID || c.SourceCheckpointSeq != e.SourceCheckpointSeq ||
		c.RuntimeEpoch != e.RuntimeEpoch || c.SourceBaseOID != e.SourceBaseOID || c.SourceTreeOID != e.SourceTreeOID || c.BranchRef != e.BranchRef ||
		c.ManualReviewAfter != e.ManualReviewAfter || c.RetryReviewAfter != e.RetryReviewAfter || deliveryCandidatePin(DeliveryEntry{MergeCandidate: c}, PreparedDelivery{}) != deliveryCandidatePin(e, PreparedDelivery{}) {
		return job{}, 0, ErrQueueChanged
	}
	j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, e.TaskID))
	if err != nil || j.Project != e.ProjectID || j.Epoch != e.DirectoryEpoch || j.State != StateDone || j.Protocol != store.BotAgentWorkProtocol {
		return j, 0, botchat.ErrDenied
	}
	bot, err := w.Bot(j.Bot)
	if err != nil || bot.Kind != "lead" || bot.ProjectID != e.ProjectID || bot.ArchivedAt != 0 || bot.PermVersion <= 0 {
		return j, 0, botchat.ErrDenied
	}
	return j, bot.PermVersion, nil
}

func (h *storeMergeHost) automaticMergeAllowed(ctx context.Context, e DeliveryEntry, _ DeliveryReview) (bool, error) {
	var gateErr error
	_, err := h.bridge.s.log.Write(ctx, func(w *store.Writer) error {
		if _, rework, err := w.BotReworkDelivery(e.TaskID, e.Revision); err != nil {
			return err
		} else if rework {
			gateErr = botchat.ErrDenied
			return nil
		}
		j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, e.TaskID))
		if err != nil {
			return err
		}
		gateErr = h.bridge.checkJob(ctx, w, j, botchat.StageMerge, botchat.OpAutoMerge, true)
		return nil
	})
	if err != nil {
		return false, err
	}
	if errors.Is(gateErr, botchat.ErrDenied) {
		return false, nil
	}
	return gateErr == nil, gateErr
}

// Only plain refresh can set ManualReviewAfter on a manifest-only candidate.
func plainReviewRefreshed(e DeliveryEntry) bool {
	return e.TargetRef == "" && e.ManualReviewAfter > 0
}

func checkPlainRefreshAuthority(ctx context.Context, w *store.Writer, e DeliveryEntry, command string) error {
	if strings.TrimSpace(command) != "" {
		return localrun.ErrAgentVerifyUnproven
	}
	copy, err := w.CopyLease(e.CopyID)
	if err != nil || copy.State != "retained" || copy.Mode != store.CopySerialRW || copy.BaseManifestDigest == "" || copy.DirectoryEpoch != e.DirectoryEpoch ||
		copy.RuntimeEpoch != e.RuntimeEpoch || copy.CandidateRev != e.Revision || copy.PhysicalKey != e.PhysicalKey {
		return errors.Join(botchat.ErrDenied, err)
	}
	a, err := w.AgentForTask(e.TaskID)
	if err != nil || a.CopyID != copy.ID || a.ID != copy.AgentID || a.RuntimeEpoch != e.RuntimeEpoch || a.State != "ended" {
		return errors.Join(botchat.ErrDenied, err)
	}
	return CheckAgentEffect(ctx, w, AgentWriteback, a, "")
}

func (h *storeMergeHost) checkPlainRefreshBaseline(ctx context.Context, p PreparedDelivery) error {
	if err := h.bridge.s.checkHostDirectory(ctx, p.host.grant); err != nil {
		return errors.Join(botchat.ErrDenied, err)
	}
	root, err := os.OpenRoot(p.host.grant.Directory)
	if err != nil {
		return errors.Join(botchat.ErrDenied, err)
	}
	defer root.Close()
	return p.host.plain.checkOriginals(root)
}

func (h *storeMergeHost) ReviewDelivery(ctx context.Context, e DeliveryEntry, p PreparedDelivery) (DeliveryReview, error) {
	if !h.prepared(e, p) {
		return DeliveryReview{}, ErrDeliveryTreeMismatch
	}
	s := h.bridge.s
	var j job
	var conflict *conflictDeliveryReview
	var rework bool
	review := DeliveryReview{Candidate: p.host.pin, RequireIndependent: e.RetryReviewAfter > 0 || plainReviewRefreshed(e)}
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		var err error
		j, review.PolicyVersion, err = h.reviewJob(ctx, w, e, p.host.grant)
		if err != nil {
			return err
		}
		_, rework, err = w.BotReworkDelivery(e.TaskID, e.Revision)
		if err != nil {
			return err
		}
		review.RequireIndependent = review.RequireIndependent || rework
		if plainReviewRefreshed(e) {
			return checkPlainRefreshAuthority(ctx, w, e, j.Verify)
		}
		link, err := store.ReadConflictFollowup(ctx, w.Tx(), j.ID, false)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		conflict = &conflictDeliveryReview{HandoffAvailable: link.TargetOID != "" && link.TargetOID == e.SourceBaseOID}
		review.RequireIndependent = true
		return nil
	})
	if err != nil {
		return review, err
	}
	if !plainReviewRefreshed(e) {
		if err := s.checkHostDirectory(ctx, p.host.grant); err != nil {
			return review, errors.Join(ErrDeliveryTreeMismatch, err)
		}
	}
	if e.TargetRef == "" {
		if plainReviewRefreshed(e) {
			if err := h.checkPlainRefreshBaseline(ctx, p); err != nil {
				return review, err
			}
		}
		review.Verified = p.host.plain.ManifestDigest() == e.ManifestDigest
	} else {
		if target, err := exactTarget(ctx, p.host.grant.Directory, e.TargetRef); err != nil || target != p.TargetOID {
			return review, errors.Join(ErrDeliveryMoved, err)
		}
		// The source artifact still proves provenance. Its acceptance result
		// cannot satisfy a required command on a different tree.
		if err := checkProspectiveVerification(e, p, verificationPolicy(j.Verify, review.PolicyVersion)); err != nil {
			return review, err
		}
		if r, err := h.artifact(ctx, e); err == nil {
			if report, err := s.manifest(r); err == nil {
				body, err := json.Marshal(report)
				review.Verified = err == nil && digestHex(body) == e.ManifestDigest
			}
		}
	}
	var m Model
	if review.Verified && s.Model != nil {
		if current, ok := s.Model(); ok {
			m = current
		}
	}
	var reason string
	if e.TargetRef != "" {
		var verifiedCommand string
		if review.Verified {
			// Either the retained artifact covers this same source tree, or
			// checkProspectiveVerification proved a rerun on the result tree.
			verifiedCommand = strings.TrimSpace(j.Verify)
		}
		// Only relax the delivery question when the pinned authorization
		// cannot auto-merge, even if the live settings change during review.
		var snap botPolicy
		ownerGated := rework || e.ManualReviewAfter > 0 || (json.Unmarshal([]byte(j.Policy), &snap) == nil && !snap.AutoMerge)
		review.HardGateOK, review.IndependentOK, reason = reviewProspectiveGitDelivery(ctx, p.host.grant.Directory, j.ID, j.Goal, j.Acceptance, m, p, verifiedCommand, ownerGated, conflict)
	} else {
		review.HardGateOK, review.IndependentOK, reason = ReviewPlainDelivery(ctx, j.ID, j.Goal, j.Acceptance, m, p.host.plain)
	}
	if review.HardGateOK && !review.Verified {
		reason = "缺少对本次实际写回结果的验收证据，需复核"
	}
	_, err = s.log.Write(ctx, func(w *store.Writer) error {
		live, policy, err := h.reviewJob(ctx, w, e, p.host.grant)
		if err != nil {
			return err
		}
		if err := checkProspectiveVerification(e, p, verificationPolicy(live.Verify, policy)); err != nil {
			return err
		}
		if plainReviewRefreshed(e) {
			if err := checkPlainRefreshAuthority(ctx, w, e, live.Verify); err != nil {
				return err
			}
			if err := h.checkPlainRefreshBaseline(ctx, p); err != nil {
				return err
			}
			if policy != review.PolicyVersion {
				return botchat.ErrStaleVersion
			}
		}
		if policy != review.PolicyVersion {
			return errors.Join(ErrDeliveryTreeMismatch, botchat.ErrStaleVersion)
		}
		payload := mergeReviewRecord{
			TaskReviewedPayload: event.TaskReviewedPayload{Pass: review.HardGateOK && review.Verified && review.IndependentOK, Reason: reason},
			Candidate:           review.Candidate, ResultOID: p.ResultOID, PolicyVersion: review.PolicyVersion, VerificationSeq: p.host.verification.resultSeq,
			HardGateOK: review.HardGateOK, Verified: review.Verified, IndependentOK: review.IndependentOK, RequireIndependent: review.RequireIndependent,
		}
		ev := event.New(event.TaskReviewed, event.ActorSupervisor, j.Thread, payload)
		ev.TaskID = j.ID
		ev, err = w.Append(ev)
		review.Seq = ev.Seq
		return err
	})
	return review, err
}

// checkStoreMergePreparation runs inside the final authority writer. Re-read
// the review that B actually produced rather than accepting supplied booleans.
func checkStoreMergePreparation(ctx context.Context, w *store.Writer, e DeliveryEntry, p PreparedDelivery, review DeliveryReview, g grant) error {
	l, err := w.CopyLease(e.CopyID)
	if err != nil || l.TaskID != e.TaskID || l.ProjectID != e.ProjectID || l.PhysicalKey != e.PhysicalKey || l.DirectoryEpoch != e.DirectoryEpoch ||
		l.RuntimeEpoch != e.RuntimeEpoch || l.CandidateRev != e.Revision || l.TargetRef != e.TargetRef || l.SourceBaseOID != e.SourceBaseOID ||
		l.State == "deleted" || !deliveryCopyModeMatches(e, l) {
		return errors.Join(ErrDeliveryTreeMismatch, err)
	}
	if p.host == nil {
		return nil // callers of the lower-level bridge provide their own trusted review
	}
	if !sameMergeDirectory(p.host.grant, g) {
		return ErrDeliveryTreeMismatch
	}
	a, err := w.AgentForTask(e.TaskID)
	if err != nil || a.ID != l.AgentID || a.CopyID != l.ID || a.RuntimeEpoch != e.RuntimeEpoch {
		return errors.Join(botchat.ErrDenied, err)
	}
	if err := CheckAgentEffect(ctx, w, AgentWriteback, a, ""); err != nil {
		return err
	}
	var raw []byte
	if err := w.Tx().QueryRowContext(ctx, `SELECT payload FROM events WHERE seq=? AND task_id=? AND type=? AND actor=?`,
		review.Seq, e.TaskID, event.TaskReviewed, event.ActorSupervisor).Scan(&raw); err != nil {
		return errors.Join(ErrDeliveryTreeMismatch, err)
	}
	var r mergeReviewRecord
	if err := json.Unmarshal(raw, &r); err != nil || r.Candidate != review.Candidate || r.ResultOID != p.ResultOID ||
		r.PolicyVersion != review.PolicyVersion || r.HardGateOK != review.HardGateOK || r.Verified != review.Verified || r.IndependentOK != review.IndependentOK ||
		r.VerificationSeq != p.host.verification.resultSeq || r.RequireIndependent != review.RequireIndependent {
		return errors.Join(ErrDeliveryTreeMismatch, err)
	}
	_, linkErr := store.ReadConflictFollowup(ctx, w.Tx(), e.TaskID, false)
	if linkErr != nil && !errors.Is(linkErr, store.ErrNotFound) {
		return linkErr
	}
	if plainReviewRefreshed(e) {
		var command string
		if err := w.Tx().QueryRowContext(ctx, `SELECT verify FROM auto_work WHERE id=?`, e.TaskID).Scan(&command); err != nil {
			return err
		}
		if err := checkPlainRefreshAuthority(ctx, w, e, command); err != nil {
			return err
		}
	}
	_, rework, err := w.BotReworkDelivery(e.TaskID, e.Revision)
	if err != nil {
		return err
	}
	requireIndependent := rework || linkErr == nil || e.RetryReviewAfter > 0 || plainReviewRefreshed(e)
	if requireIndependent != r.RequireIndependent || !r.Pass || !r.IndependentOK {
		return botchat.ErrManualMergeNeedsReview
	}
	verdict, err := store.ReadMergeReview(ctx, w.Tx(), e.MergeCandidate, 0)
	if err != nil {
		return err
	}
	if !verdict.Passed {
		return botchat.ErrManualMergeNeedsReview
	}
	if needsProspectiveVerification(e.MergeCandidate, p.ResultTreeOID) {
		var command string
		if err := w.Tx().QueryRowContext(ctx, `SELECT verify FROM auto_work WHERE id=?`, e.TaskID).Scan(&command); err != nil {
			return errors.Join(localrun.ErrAgentVerifyUnproven, err)
		}
		if err := checkProspectiveVerification(e, p, verificationPolicy(command, review.PolicyVersion)); err != nil {
			return err
		}
		if r.VerificationSeq != 0 {
			v, err := latestMergeVerification(ctx, w.Tx(), e.TaskID, e.Revision)
			if err != nil || v != p.host.verification || v.resultSeq >= review.Seq {
				return errors.Join(localrun.ErrAgentVerifyUnproven, err)
			}
		}
	}
	return nil
}

func (h *storeMergeHost) WithApplyAuthority(ctx context.Context, e DeliveryEntry, p PreparedDelivery, review DeliveryReview, apply func() error) error {
	if !h.prepared(e, p) || review.Candidate != p.host.pin {
		return ErrDeliveryTreeMismatch
	}
	if e.ManualApprovalID != "" {
		if plainReviewRefreshed(e) {
			// Queue already holds the physical lock; check before spending approval.
			if err := h.checkPlainRefreshBaseline(ctx, p); err != nil {
				return err
			}
		}
		return h.bridge.WithManualMergeAuthority(ctx, e, p, review, fmt.Sprintf("%s:%d", e.TaskID, e.Revision), apply)
	}
	return h.bridge.WithBotMergeAuthority(ctx, e, p, review, apply)
}

// ApplyDelivery runs inside the authority writer. The host inputs were read
// before that writer; do not call the journal or a host resolver here.
func (h *storeMergeHost) ApplyDelivery(ctx context.Context, e DeliveryEntry, p PreparedDelivery) error {
	if !h.prepared(e, p) {
		return ErrDeliveryTreeMismatch
	}
	if e.TargetRef != "" {
		return ApplyGitDelivery(ctx, p.host.grant.Directory, e, p)
	}
	return ApplyPlainDelivery(ctx, p.host.grant.Directory, p.host.backupDir, e, p.host.plain)
}

func (h *storeMergeHost) ObserveDelivery(ctx context.Context, e DeliveryEntry) (DeliveryObservation, error) {
	g, err := h.directory(ctx, e)
	if err != nil {
		return DeliveryObservation{}, err
	}
	if e.TargetRef != "" {
		return ObserveGitDelivery(ctx, g.Directory, e)
	}
	p, backup, err := h.plainPlan(ctx, e, g)
	if err != nil {
		return DeliveryObservation{Paths: p.Paths()}, err
	}
	if st, err := os.Lstat(backup); err != nil || !st.IsDir() {
		return DeliveryObservation{Paths: p.Paths()}, ErrDeliveryUncertain
	}
	return ObservePlainDelivery(g.Directory, backup, e, p)
}
