package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

const botReworkSchema = `CREATE TABLE bot_rework_intents (
 intent_seq INTEGER PRIMARY KEY REFERENCES events(seq),
 task_id TEXT NOT NULL REFERENCES auto_work(id),
 source_rev INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('accepted','preparing','running','publish_pending','review_pending','awaiting_approval','blocked')),
 record TEXT NOT NULL CHECK(json_valid(record)),
 UNIQUE(task_id,source_rev)
);
CREATE UNIQUE INDEX bot_rework_one_unsettled ON bot_rework_intents(task_id) WHERE state<>'awaiting_approval';`

const (
	botReworkAccepted event.Type = "bot.agent.rework.accepted"
	botReworkAdvanced event.Type = "bot.agent.rework.advanced"
)

type BotReworkState string

const (
	BotReworkAccepted         BotReworkState = "accepted"
	BotReworkPreparing        BotReworkState = "preparing"
	BotReworkRunning          BotReworkState = "running"
	BotReworkPublishPending   BotReworkState = "publish_pending"
	BotReworkReviewPending    BotReworkState = "review_pending"
	BotReworkAwaitingApproval BotReworkState = "awaiting_approval"
	BotReworkBlocked          BotReworkState = "blocked"
)

// BotReworkRequest is a trusted Hub request, not an HTTP or model DTO. The Hub
// must resolve the actor/step, source instruction, qualification and live Git
// pins before calling Store. SourceSeq refers to the trusted evidence event.
type BotReworkRequest struct {
	TaskID                                           string
	SourceRev, SourceVersion                         int64
	LeadBotID                                        string
	TurnNo                                           int64
	ToolStepKey, RequestHash, TargetOID, Instruction string
	SourceSeq                                        int64
	PriorLeaseID, DrainEvidenceID                    string
	ExpectedAgentVersion, ExpectedCopyVersion        int64
}

type BotReworkIntent struct {
	BotReworkRequest
	IntentSeq, Version, NextRev                              int64
	State, BlockedFrom                                       BotReworkState
	ProjectID, DelegationID, DirectoryEpoch, AgentID, CopyID string
	SourceOID, SourceManifest, BranchRef, TargetRef          string
	SourceEpoch, SessionIncarnation, SourceCheckpointSeq     int64
	LeaseID                                                  string
	RuntimeEpoch                                             int64
	BranchAttemptSeq, BranchIntentSeq                        int64
	EvidenceID                                               string
}

type botReworkRecord struct {
	BotReworkIntent
	AuthorityHash [sha256.Size]byte
	DrainSeq      int64
	TodoMessageID string
}

type botReworkChange struct {
	IntentSeq, ExpectedVersion int64
	Next                       BotReworkState
	LeaseID, EvidenceID        string
	BranchIntentSeq            int64 `json:",omitempty"`
}

func readBotRework(ctx context.Context, q botQuerier, taskID string, seq int64) (BotReworkIntent, error) {
	return agentRecord[BotReworkIntent](ctx, q, `SELECT record FROM bot_rework_intents WHERE task_id=? AND intent_seq=?`, taskID, seq)
}

func (s *Store) BotRework(ctx context.Context, taskID string, seq int64) (BotReworkIntent, error) {
	return readBotRework(ctx, s.db, taskID, seq)
}

func (w *Writer) BotRework(taskID string, seq int64) (BotReworkIntent, error) {
	return readBotRework(w.ctx, w.tx, taskID, seq)
}

// BotReworkFrozen means the source revision may never use ordinary delivery
// actions again. It stays true even if the replacement fails or is blocked.
// Delivery and approval callers must enforce this inside the effect writer.
func botReworkFrozen(ctx context.Context, q botQuerier, taskID string, rev int64) (bool, error) {
	var frozen bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_rework_intents WHERE task_id=? AND source_rev=?)`, taskID, rev).Scan(&frozen)
	return frozen, err
}

func (s *Store) BotReworkFrozen(ctx context.Context, taskID string, rev int64) (bool, error) {
	return botReworkFrozen(ctx, s.db, taskID, rev)
}

func (w *Writer) BotReworkFrozen(taskID string, rev int64) (bool, error) {
	return botReworkFrozen(w.ctx, w.tx, taskID, rev)
}

// CheckDeliveryUnfrozen guards ordinary effects for one exact revision.
// It must run in the writer that commits or performs the effect.
func (w *Writer) CheckDeliveryUnfrozen(taskID string, rev int64) error {
	frozen, err := w.BotReworkFrozen(taskID, rev)
	if err != nil {
		return err
	}
	if frozen {
		return ErrBotConflict
	}
	return nil
}

func (w *Writer) AcceptBotRework(req BotReworkRequest, nowMS int64) (BotReworkIntent, bool, error) {
	if !w.botAgents {
		return BotReworkIntent{}, false, ErrBotAgentsDisabled
	}
	old, err := agentRecord[BotReworkIntent](w.ctx, w.tx, `SELECT record FROM bot_rework_intents WHERE task_id=? AND source_rev=?`, req.TaskID, req.SourceRev)
	if err == nil {
		if old.BotReworkRequest != req {
			return BotReworkIntent{}, false, ErrBotConflict
		}
		return old, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return BotReworkIntent{}, false, err
	}
	if nowMS <= 0 || !utf8.ValidString(req.Instruction) {
		return BotReworkIntent{}, false, ErrBotConflict
	}
	seq, err := w.appendAgentFact(botReworkAccepted, req.TaskID, nowMS, req)
	if err != nil {
		return BotReworkIntent{}, false, err
	}
	out, err := w.BotRework(req.TaskID, seq)
	return out, err == nil, err
}

func projectBotReworkAccept(w *Writer, ev event.Event, r BotReworkRequest) error {
	if ev.TaskID != r.TaskID || !agentKey(r.TaskID) || !agentKey(r.LeadBotID) || !agentKey(r.ToolStepKey) || !agentKey(r.PriorLeaseID) ||
		!agentKey(r.DrainEvidenceID) || !agentKey(r.RequestHash) || !agentKey(r.TargetOID) || len(r.Instruction) > 10000 ||
		!utf8.ValidString(r.Instruction) || strings.ContainsRune(r.Instruction, 0) || strings.TrimSpace(r.Instruction) == "" ||
		r.SourceRev <= 0 || r.SourceRev == math.MaxInt64 || r.SourceSeq <= 0 || r.SourceSeq >= ev.Seq || r.SourceVersion <= 0 || r.TurnNo <= 0 {
		return ErrBotConflict
	}
	var competing, source bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_rework_intents WHERE task_id=? AND (source_rev=? OR state<>'awaiting_approval')),
 EXISTS(SELECT 1 FROM events WHERE seq=?)`, r.TaskID, r.SourceRev, r.SourceSeq).Scan(&competing, &source); err != nil {
		return err
	}
	if competing || !source {
		return ErrBotConflict
	}
	i := botReworkRecord{BotReworkIntent: BotReworkIntent{BotReworkRequest: r, IntentSeq: ev.Seq, Version: ev.Seq, NextRev: r.SourceRev + 1, State: BotReworkAccepted}}
	if err := w.pinBotReworkSource(&i, ev.TS); err != nil {
		return err
	}
	return w.agentExec(`INSERT INTO bot_rework_intents(intent_seq,task_id,source_rev,state,record) VALUES(?,?,?,?,?)`, i.IntentSeq, i.TaskID, i.SourceRev, i.State, agentRecordJSON(i))
}

func (w *Writer) botReworkRecord(taskID string, seq int64) (botReworkRecord, error) {
	return agentRecord[botReworkRecord](w.ctx, w.tx, `SELECT record FROM bot_rework_intents WHERE task_id=? AND intent_seq=?`, taskID, seq)
}

// Snapshot the complete authority chain, not just its leaf ID. Even narrowing
// an existing grant invalidates this intent instead of silently rebinding it.
func (w *Writer) botReworkAuthority(o agentWorkOwner, now int64) ([sha256.Size]byte, error) {
	var chain []BotDelegation
	for id := o.DelegationID; id != "" && len(chain) < 64; {
		d, err := w.BotDelegation(id)
		if err != nil || d.BotID != o.BotID || d.ProjectID != o.ProjectID || d.State != "active" || d.ExpiresAt <= now {
			return [sha256.Size]byte{}, errOrConflict(err)
		}
		chain = append(chain, d)
		if d.ParentID == "" {
			return sha256.Sum256([]byte(agentRecordJSON(chain))), nil
		}
		id = d.ParentID
	}
	return [sha256.Size]byte{}, ErrBotConflict
}

// CheckBotReworkAuthority compares the exact journal generation and its frozen
// delegation chain in the writer that owns a rework effect. It does not grant
// policy, directory, or phase authority; the effect owner must check those too.
func (w *Writer) CheckBotReworkAuthority(expected BotReworkIntent, nowMS int64) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	if nowMS <= 0 {
		return zero, ErrBotConflict
	}
	i, err := w.botReworkRecord(expected.TaskID, expected.IntentSeq)
	if err != nil || i.BotReworkIntent != expected || i.State == BotReworkBlocked {
		return zero, errOrConflict(err)
	}
	return w.checkBotReworkAuthority(i, nowMS)
}

func (w *Writer) checkBotReworkAuthority(i botReworkRecord, nowMS int64) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	o, err := w.agentWorkOwner(i.TaskID)
	if err != nil || !o.Active || !o.p3() || o.State != "done" || o.BotID != i.LeadBotID ||
		o.ProjectID != i.ProjectID || o.DelegationID != i.DelegationID || o.DirectoryEpoch != i.DirectoryEpoch {
		return zero, errOrConflict(err)
	}
	authority, err := w.botReworkAuthority(o, nowMS)
	if err != nil || authority != i.AuthorityHash {
		return zero, errOrConflict(err)
	}
	return authority, nil
}

// pinBotReworkSource builds a snapshot; claim compares it with the stored
// snapshot and never promotes any of the newly read values into the record.
func (w *Writer) pinBotReworkSource(i *botReworkRecord, now int64) error {
	o, err := w.agentWorkOwner(i.TaskID)
	if err != nil || !o.p3() || !o.Active || o.State != "done" || o.BotID != i.LeadBotID {
		return errOrConflict(err)
	}
	b, err := w.Bot(o.BotID)
	if err != nil || b.Kind != "lead" {
		return errOrConflict(err)
	}
	var kind string
	if err := w.tx.QueryRowContext(w.ctx, `SELECT kind FROM auto_work WHERE id=?`, i.TaskID).Scan(&kind); err != nil || kind != "dev" {
		return errOrConflict(err)
	}
	authority, err := w.botReworkAuthority(o, now)
	if err != nil {
		return err
	}
	c, err := agentRecord[MergeCandidate](w.ctx, w.tx, `SELECT record FROM bot_merge_entries WHERE task_id=? ORDER BY candidate_rev DESC LIMIT 1`, i.TaskID)
	if err != nil || c.Revision != i.SourceRev || c.Version != i.SourceVersion || c.State != "blocked" || c.ReadySeq <= 0 ||
		c.ProjectID != o.ProjectID || c.ExpectedResultOID != "" || !agentOneOf(c.BlockedCode, "review_failed", mergeReviewRequired) ||
		!strings.HasPrefix(c.TargetRef, "refs/heads/") || !mergeBranchRef.MatchString(c.BranchRef) || c.SourceCheckpointSeq <= 0 {
		return errOrConflict(err)
	}
	if err := w.checkBotReworkBranch(c); err != nil {
		return err
	}
	var newerApproval bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_merge_approvals WHERE task_id=? AND candidate_rev=? AND approval_seq>?)`,
		c.TaskID, c.Revision, c.Version).Scan(&newerApproval); err != nil || newerApproval {
		return errOrConflict(err)
	}
	var flags, todoMessageID string
	if err := w.tx.QueryRowContext(w.ctx, `SELECT m.flags,t.message_id FROM bot_todos t JOIN conversations v ON v.id=t.conversation_id
 JOIN bot_messages m ON m.id=t.message_id WHERE t.kind='blocked_change' AND t.source_id=? AND t.closed_at=0 AND v.bot_id=? AND v.archived_at=0`, i.TaskID, o.BotID).Scan(&flags, &todoMessageID); err != nil {
		return errOrConflict(botNotFound(err))
	}
	todo := MergeTodoFromNotice(flags)
	if todo == nil || todo.Revision != c.Revision || todo.Code != c.BlockedCode {
		return ErrBotConflict
	}
	a, err := w.AgentForTask(i.TaskID)
	if err != nil || a.State != "ended" || a.Version != i.ExpectedAgentVersion || a.RuntimeEpoch != c.RuntimeEpoch || a.CopyID != c.CopyID || a.ACPSessionID == "" || a.SessionIncarnation <= 0 || a.DelegationID != o.DelegationID {
		return errOrConflict(err)
	}
	copy, err := w.CopyLease(a.CopyID)
	if err != nil || copy.State != "retained" || copy.Mode != CopyIsolatedRW || copy.Version != i.ExpectedCopyVersion || copy.AgentID != a.ID ||
		copy.RuntimeEpoch != a.RuntimeEpoch || copy.CandidateRev != c.Revision || copy.CheckpointSeq != c.SourceCheckpointSeq || copy.DirectoryEpoch != o.DirectoryEpoch {
		return errOrConflict(err)
	}
	if err := w.agentNoExecutionLease(i.TaskID); err != nil {
		return err
	}
	if _, err := w.ActiveAgentPrompt(a.ID); !errors.Is(err, ErrNotFound) {
		return errOrConflict(err)
	}
	if _, err := w.AgentInterrupt(a.ID, 0); !errors.Is(err, ErrNotFound) {
		return errOrConflict(err)
	}
	l, err := agentRecord[resourceLeaseRecord](w.ctx, w.tx, `SELECT record FROM bot_work_leases WHERE task_id=? ORDER BY acquired_seq DESC LIMIT 1`, i.TaskID)
	if err != nil || l.ID != i.PriorLeaseID || l.Kind != WorkExecution || l.State != "released" || l.RuntimeEpoch != a.RuntimeEpoch || l.ReleasedSeq <= c.SourceCheckpointSeq || l.Release == nil ||
		l.Release.Kind != "exited" || l.Release.EvidenceID != i.DrainEvidenceID || l.AgentID != "" && l.AgentID != a.ID {
		return errOrConflict(err)
	}
	i.ProjectID, i.DelegationID, i.DirectoryEpoch = o.ProjectID, o.DelegationID, o.DirectoryEpoch
	i.AgentID, i.CopyID, i.SourceEpoch, i.SessionIncarnation = a.ID, a.CopyID, a.RuntimeEpoch, a.SessionIncarnation
	i.SourceOID, i.SourceManifest, i.BranchRef, i.TargetRef, i.SourceCheckpointSeq = c.CandidateOID, c.ManifestDigest, c.BranchRef, c.TargetRef, c.SourceCheckpointSeq
	i.AuthorityHash, i.DrainSeq, i.TodoMessageID = authority, l.ReleasedSeq, todoMessageID
	return nil
}

func (w *Writer) checkBotReworkBranch(c MergeCandidate) error {
	proof, err := w.MergePublishEvidence(c.TaskID, c.Revision, c.ReadySeq)
	if err != nil || proof.Kind != "branch" || proof.Outcome != "applied" || proof.RuntimeEpoch != c.RuntimeEpoch ||
		proof.ObservedResultOID != c.CandidateOID || proof.ObservedResultTreeOID != c.SourceTreeOID || proof.ManifestDigest != c.ManifestDigest {
		return errOrConflict(errOrConflictUnlessDB(err))
	}
	return nil
}

// ClaimBotRework and ordinary lease acquisition commit together. A stale or
// rejected intent cannot leave an orphan lease, even if the caller handles it.
func (w *Writer) ClaimBotRework(taskID string, seq, version int64, l ResourceLease, lim ResourceLimits) (out BotReworkIntent, err error) {
	err = w.botAgentSavepoint(func() error {
		i, err := w.botReworkRecord(taskID, seq)
		if err != nil || i.Version != version || i.State != BotReworkAccepted || i.SourceEpoch == math.MaxInt64 || l.RuntimeEpoch != i.SourceEpoch+1 ||
			l.TaskID != i.TaskID || l.AgentID != i.AgentID || l.ProjectID != i.ProjectID || l.BotID != i.LeadBotID || l.Kind != WorkExecution {
			return errOrConflict(err)
		}
		current := i
		if err := w.pinBotReworkSource(&current, lim.Now); err != nil {
			return err
		}
		if current != i {
			return ErrBotConflict
		}
		if err := w.AcquireResourceLease(l, lim); err != nil {
			return err
		}
		out, err = w.advanceBotRework(taskID, botReworkChange{IntentSeq: seq, ExpectedVersion: version, Next: BotReworkPreparing, LeaseID: l.ID}, lim.Now)
		return err
	})
	return out, err
}

// AdvanceBotRework checks journal evidence and the current generation. Host
// evidence IDs must be verified by the owning host before this writer call.
func (w *Writer) AdvanceBotRework(taskID string, seq, version int64, next BotReworkState, evidenceID string, nowMS int64) (BotReworkIntent, error) {
	if next == BotReworkPreparing {
		return BotReworkIntent{}, ErrBotConflict
	}
	return w.advanceBotRework(taskID, botReworkChange{IntentSeq: seq, ExpectedVersion: version, Next: next, EvidenceID: evidenceID}, nowMS)
}

// ReserveBotReworkBranchAttempt must commit before the branch CAS is tried.
// It never returns an existing reservation as permission for another attempt.
// Startup is observation-only, including when no reservation was committed.
func (w *Writer) ReserveBotReworkBranchAttempt(expected BotReworkIntent, branchIntentSeq, nowMS int64) (BotReworkIntent, error) {
	if expected.State != BotReworkPublishPending || expected.BranchAttemptSeq != 0 || branchIntentSeq <= 0 {
		return BotReworkIntent{}, ErrBotConflict
	}
	if _, err := w.CheckBotReworkAuthority(expected, nowMS); err != nil {
		return BotReworkIntent{}, err
	}
	return w.advanceBotRework(expected.TaskID, botReworkChange{
		IntentSeq: expected.IntentSeq, ExpectedVersion: expected.Version, Next: BotReworkPublishPending,
		EvidenceID: expected.EvidenceID, BranchIntentSeq: branchIntentSeq,
	}, nowMS)
}

func (w *Writer) advanceBotRework(taskID string, p botReworkChange, nowMS int64) (BotReworkIntent, error) {
	if nowMS <= 0 {
		return BotReworkIntent{}, ErrBotConflict
	}
	if _, err := w.appendAgentFact(botReworkAdvanced, taskID, nowMS, p); err != nil {
		return BotReworkIntent{}, err
	}
	return w.BotRework(taskID, p.IntentSeq)
}

func projectBotReworkAdvance(w *Writer, ev event.Event, p botReworkChange) error {
	i, err := w.botReworkRecord(ev.TaskID, p.IntentSeq)
	if err != nil || i.Version != p.ExpectedVersion || (p.Next != BotReworkPreparing && !agentKey(p.EvidenceID)) || (p.Next != BotReworkPreparing && p.LeaseID != "") {
		return errOrConflict(err)
	}
	reserving := i.State == BotReworkPublishPending && p.Next == BotReworkPublishPending && p.BranchIntentSeq > 0
	if p.BranchIntentSeq != 0 && !reserving {
		return ErrBotConflict
	}
	if p.Next == BotReworkBlocked && i.State != BotReworkBlocked && i.State != BotReworkAwaitingApproval {
		i.BlockedFrom = i.State // Keep the task exclusive, including unknown effects.
	} else {
		if _, err := w.checkBotReworkAuthority(i, ev.TS); err != nil {
			return err
		}
		source, err := w.MergeCandidate(i.TaskID, i.SourceRev)
		if err != nil || source.Version != i.SourceVersion {
			return errOrConflict(err)
		}
		if p.Next == BotReworkPreparing {
			i.LeaseID = p.LeaseID
			i.RuntimeEpoch = i.SourceEpoch + 1
		}
		l, err := w.leaseRecord(i.LeaseID)
		if err != nil || l.Kind != WorkExecution || l.TaskID != i.TaskID || l.AgentID != i.AgentID || l.RuntimeEpoch != i.RuntimeEpoch || l.AcquiredSeq <= i.IntentSeq {
			return errOrConflict(err)
		}
		switch {
		case i.State == BotReworkAccepted && p.Next == BotReworkPreparing:
			if l.State != "active" {
				return ErrBotConflict
			}
		case i.State == BotReworkPreparing && p.Next == BotReworkRunning:
			a, err := w.Agent(i.AgentID)
			if err != nil || l.State != "active" || a.RuntimeEpoch != i.RuntimeEpoch || a.CopyID != i.CopyID || a.SessionIncarnation != i.SessionIncarnation || a.State != "running" {
				return errOrConflict(err)
			}
			c, err := w.CopyLease(i.CopyID)
			if err != nil || c.RuntimeEpoch != i.RuntimeEpoch || c.CandidateRev != i.NextRev || c.SourceBaseOID != i.TargetOID || c.State != "active" {
				return errOrConflict(err)
			}
		case i.State == BotReworkRunning && p.Next == BotReworkPublishPending,
			i.State == BotReworkPublishPending && p.Next == BotReworkPublishPending && p.BranchIntentSeq > 0,
			i.State == BotReworkPublishPending && p.Next == BotReworkReviewPending,
			i.State == BotReworkReviewPending && p.Next == BotReworkAwaitingApproval:
			if l.State != "released" || l.Release == nil || l.Release.Kind != "exited" {
				return ErrBotConflict
			}
			c, err := w.MergeCandidate(i.TaskID, i.NextRev)
			if err != nil || c.CopyID != i.CopyID || c.RuntimeEpoch != i.RuntimeEpoch || c.SourceCheckpointSeq <= l.AcquiredSeq || c.SourceCheckpointSeq >= l.ReleasedSeq ||
				c.CandidateOID == i.SourceOID || c.SourceBaseOID != i.TargetOID || c.BranchRef != i.BranchRef || c.TargetRef != i.TargetRef {
				return errOrConflict(err)
			}
			if err := w.agentNoExecutionLease(i.TaskID); err != nil {
				return err
			}
			a, err := w.Agent(i.AgentID)
			if err != nil || a.RuntimeEpoch != i.RuntimeEpoch || a.CopyID != i.CopyID || a.SessionIncarnation != i.SessionIncarnation || a.State != "ended" {
				return errOrConflict(err)
			}
			copy, err := w.CopyLease(i.CopyID)
			if err != nil || copy.RuntimeEpoch != i.RuntimeEpoch || copy.CandidateRev != i.NextRev || copy.CheckpointSeq != c.SourceCheckpointSeq || copy.State != "retained" {
				return errOrConflict(err)
			}
			if p.Next != BotReworkPublishPending {
				if err := w.checkBotReworkBranch(c); err != nil {
					return err
				}
			}
			switch p.Next {
			case BotReworkPublishPending:
				if c.State != "branch_intended" {
					return ErrBotConflict
				}
				if reserving {
					if i.BranchAttemptSeq != 0 || c.Version != p.BranchIntentSeq || i.EvidenceID != p.EvidenceID {
						return ErrBotConflict
					}
					if _, err := w.MergePublishEvidence(c.TaskID, c.Revision, c.Version); !errors.Is(err, ErrNotFound) {
						return errOrConflict(err)
					}
					i.BranchAttemptSeq, i.BranchIntentSeq = ev.Seq, c.Version
				}
			case BotReworkReviewPending:
				if c.State != "queued" || c.ReadySeq <= l.AcquiredSeq || i.BranchAttemptSeq <= c.ReadySeq || i.BranchIntentSeq != c.ReadySeq {
					return ErrBotConflict
				}
			case BotReworkAwaitingApproval:
				if c.State != "blocked" || c.BlockedCode != mergeReviewRequired || c.ReviewSeq <= i.Version || c.ReviewSeq >= c.Version || c.PolicyVersion <= 0 || c.ExpectedTargetOID == "" || c.CandidateTreeOID == "" || c.ExpectedResultOID != "" {
					return ErrBotConflict
				}
				if err := w.checkBotReworkReview(c); err != nil {
					return err
				}
			}
		default:
			return ErrBotConflict
		}
	}
	i.State, i.Version, i.EvidenceID = p.Next, ev.Seq, p.EvidenceID
	return w.agentExec(`UPDATE bot_rework_intents SET state=?,record=? WHERE intent_seq=? AND json_extract(record,'$.Version')=?`, i.State, agentRecordJSON(i), i.IntentSeq, p.ExpectedVersion)
}

// BotReworkDelivery identifies the candidate produced by a rework, rather
// than inferring its delivery policy from the revision or retry markers.
func (w *Writer) BotReworkDelivery(taskID string, rev int64) (BotReworkIntent, bool, error) {
	if rev <= 1 {
		return BotReworkIntent{}, false, nil
	}
	i, err := agentRecord[BotReworkIntent](w.ctx, w.tx, `SELECT record FROM bot_rework_intents WHERE task_id=? AND source_rev=?`, taskID, rev-1)
	if errors.Is(err, ErrNotFound) {
		return BotReworkIntent{}, false, nil
	}
	if err == nil && i.NextRev != rev {
		err = ErrBotConflict
	}
	return i, err == nil, err
}

// CheckBotReworkWriteback is used inside both manual authority writers,
// including the last one before Git. Even a low-level caller needs a real
// post-enqueue independent review, not supplied review booleans.
func (w *Writer) CheckBotReworkWriteback(c MergeCandidate, approvalID string) error {
	i, rework, err := w.BotReworkDelivery(c.TaskID, c.Revision)
	if err != nil || !rework {
		return err
	}
	m, err := w.LatestManualMergeIntent(c.TaskID, c.Revision)
	if err != nil || approvalID == "" || m.ID != approvalID || c.ReviewSeq <= m.Version ||
		i.State != BotReworkAwaitingApproval || c.ReviewSeq <= i.Version || i.ProjectID != c.ProjectID ||
		i.CopyID != c.CopyID || i.RuntimeEpoch != c.RuntimeEpoch || m.ProjectID != c.ProjectID || m.RuntimeEpoch != c.RuntimeEpoch {
		return errOrConflict(err)
	}
	a, err := w.ManualMergeApproval(approvalID)
	if err != nil || a.ReviewSeq <= i.BranchAttemptSeq || a.ReviewSeq >= m.Version || !matchesReworkApproval(c, a) {
		return errOrConflict(err)
	}
	if err := w.checkBotReworkReview(c); err != nil {
		return err
	}
	c.ReviewSeq = a.ReviewSeq
	c.ExpectedResultOID = "" // approval binds the reviewed tree, not a generated commit ID
	return w.checkBotReworkReview(c)
}

// Only a trusted queue review for these exact pins can hand off a new rev.
// The candidate's ReviewSeq by itself is not evidence of a positive review.
func (w *Writer) checkBotReworkReview(c MergeCandidate) error {
	var valid bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq=? AND type=? AND actor=? AND task_id=?
 AND json_extract(payload,'$.candidate.ProjectID')=? AND json_extract(payload,'$.candidate.TaskID')=task_id
 AND json_extract(payload,'$.candidate.Revision')=? AND json_extract(payload,'$.candidate.TargetRef')=?
 AND json_extract(payload,'$.candidate.TargetOID')=? AND json_extract(payload,'$.candidate.CandidateOID')=?
 AND json_extract(payload,'$.candidate.CandidateTreeOID')=? AND json_extract(payload,'$.candidate.ManifestDigest')=?
 AND json_extract(payload,'$.policy_version')=? AND json_extract(payload,'$.verified')=1 AND json_extract(payload,'$.hard_gate_ok')=1
 AND json_extract(payload,'$.require_independent')=1 AND json_extract(payload,'$.independent_ok')=1
 AND (?='' OR json_extract(payload,'$.result_oid')=?))`,
		c.ReviewSeq, event.TaskReviewed, event.ActorSupervisor, c.TaskID, c.ProjectID, c.Revision, c.TargetRef,
		c.ExpectedTargetOID, c.CandidateOID, c.CandidateTreeOID, c.ManifestDigest, c.PolicyVersion, c.ExpectedResultOID, c.ExpectedResultOID).Scan(&valid)
	if err != nil || !valid {
		return errOrConflict(err)
	}
	return nil
}
