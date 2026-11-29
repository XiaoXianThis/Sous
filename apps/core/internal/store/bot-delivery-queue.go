package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

const maxMergeQueueCandidates = 2048

// MergeQueueSnapshot is the current candidate per task and its project CAS
// version. NextTaskID is empty while no candidate is safe to claim.
type MergeQueueSnapshot struct {
	Version    int64
	Entries    []MergeCandidate
	NextTaskID string
}

// MergeOrderStep binds an authorized lead tool call to its committed result.
// StepKey comes from the durable tool turn, never from model arguments.
type MergeOrderStep struct {
	ProjectID, BotID, StepKey, ArgsHash, TaskID string
}

type MergeOrderResult struct {
	QueueVersion int64
	MergeState   string
}

type mergeOrderRecord struct {
	MergeOrderStep
	MergeOrderResult
}

// MergeQueueChange applies per-entry CAS (Entries[i].Version) under one
// project CAS. The evidence is written before the transition that consumes
// it; notifications and the user todo share the same savepoint.
type MergeQueueChange struct {
	Entries      []MergeCandidate
	Evidence     *PublishEvidence
	Order        *MergeOrderStep
	Todo         *MergeTodo
	NoticeAgents []string
}

// ManualMergeIntent is an authenticated owner's request to enqueue one
// immutable candidate. It does not authorize write-back or waive review.
type ManualMergeIntent struct {
	ID, ProjectID, TaskID           string
	Revision, RuntimeEpoch, Version int64
}

func readAgentSnapshot[T any](ctx context.Context, db *sql.DB, read func(context.Context, botQuerier) (T, error)) (T, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		var zero T
		return zero, err
	}
	defer tx.Rollback()
	return read(ctx, tx)
}

func mergeQueueVersion(ctx context.Context, q botQuerier, projectID string) (int64, error) {
	var version int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(json_extract(m.record,'$.Version')),0)
 FROM projects p LEFT JOIN bot_merge_entries m ON m.project_id=p.id WHERE p.id=? GROUP BY p.id`, projectID).Scan(&version)
	return version, botNotFound(err)
}

func readMergeQueue(ctx context.Context, q botQuerier, projectID string) (MergeQueueSnapshot, error) {
	if !agentKey(projectID) || projectID == "misc" {
		return MergeQueueSnapshot{}, ErrBotConflict
	}
	version, err := mergeQueueVersion(ctx, q, projectID)
	if err != nil {
		return MergeQueueSnapshot{}, err
	}
	entries, err := agentRecords[MergeCandidate](ctx, q, `SELECT record FROM bot_merge_entries m WHERE project_id=?
 AND candidate_rev=(SELECT MAX(candidate_rev) FROM bot_merge_entries WHERE task_id=m.task_id)
 ORDER BY rank=0,rank,ready_seq=0,ready_seq,task_id LIMIT ?`, projectID, maxMergeQueueCandidates+1)
	if err != nil {
		return MergeQueueSnapshot{}, err
	}
	if len(entries) > maxMergeQueueCandidates {
		return MergeQueueSnapshot{}, ErrBotConflict // Never schedule from a partial dependency graph.
	}
	s := MergeQueueSnapshot{Version: version, Entries: entries}
	for _, c := range entries {
		if agentOneOf(c.State, "reviewing", "apply_intended", "uncertain") {
			return s, nil
		}
	}
	for _, c := range entries {
		if c.ReadySeq == 0 || c.State != "queued" {
			continue
		}
		ready := true
		for _, d := range c.Dependencies {
			ready, err = mergeDependencyReady(ctx, q, d)
			if err != nil {
				return MergeQueueSnapshot{}, err
			}
			if !ready {
				break
			}
		}
		if ready {
			s.NextTaskID = c.TaskID
			break
		}
	}
	return s, nil
}

func (s *Store) MergeQueue(ctx context.Context, projectID string) (MergeQueueSnapshot, error) {
	return readAgentSnapshot(ctx, s.db, func(ctx context.Context, q botQuerier) (MergeQueueSnapshot, error) {
		return readMergeQueue(ctx, q, projectID)
	})
}

func (w *Writer) MergeQueue(projectID string) (MergeQueueSnapshot, error) {
	return readMergeQueue(w.ctx, w.tx, projectID)
}

func (w *Writer) ApplyMergeQueueChange(projectID string, expectedVersion int64, change MergeQueueChange) (int64, error) {
	if !w.botAgents {
		return 0, ErrBotAgentsDisabled
	}
	if len(change.Entries) == 0 || len(change.Entries) > maxMergeQueueCandidates || len(change.NoticeAgents) > 10 ||
		change.Order != nil && (change.Evidence != nil || change.Todo != nil || len(change.NoticeAgents) != 0) {
		return 0, ErrBotConflict
	}
	if step := change.Order; step != nil {
		if step.ProjectID != projectID || change.Entries[0].TaskID != step.TaskID {
			return 0, ErrBotConflict
		}
		if result, found, err := replayMergeOrder(w.ctx, w.tx, *step); found || err != nil {
			return result.QueueVersion, err
		}
	}
	var committedVersion int64
	err := w.botAgentSavepoint(func() error {
		version, err := mergeQueueVersion(w.ctx, w.tx, projectID)
		if err != nil || version != expectedVersion {
			return errOrConflict(err)
		}
		seen := make(map[string]bool, len(change.Entries))
		for _, c := range change.Entries {
			if c.ProjectID != projectID || seen[c.TaskID] || c.RuntimeEpoch == 0 && (c.Version == 0 || c.State == "apply_intended") {
				return ErrBotConflict
			}
			seen[c.TaskID] = true
			if c.State == "reviewing" {
				snapshot, err := w.MergeQueue(projectID)
				if err != nil || len(change.Entries) != 1 || snapshot.NextTaskID != c.TaskID {
					return errOrConflict(err)
				}
			}
			if change.Order != nil {
				old, err := w.MergeCandidate(c.TaskID, c.Revision)
				if err != nil {
					return err
				}
				old.Rank, old.Dependencies = c.Rank, c.Dependencies
				if c.State != "queued" || !reflect.DeepEqual(old, c) {
					return ErrBotConflict
				}
			}
		}
		first := change.Entries[0]
		if p := change.Evidence; p != nil {
			if p.TaskID != first.TaskID || p.CandidateRev != first.Revision {
				return ErrBotConflict
			}
			if err := w.RecordPublishEvidence(*p); err != nil {
				return err
			}
		}
		for _, c := range change.Entries {
			if t := change.Todo; t != nil && c.RuntimeEpoch > 0 && c.State == "blocked" && t.TaskID == c.TaskID && t.Revision == c.Revision {
				c.BlockedCode = t.Code
			}
			if err := w.PutMergeCandidate(c, c.Version); err != nil {
				return err
			}
			if c.State == "merged" {
				if err := w.supersedeResolvedConflicts(c); err != nil {
					return err
				}
				if err := w.appendMergeCompletion(c); err != nil {
					return err
				}
			}
		}
		if t := change.Todo; t != nil {
			if t.TaskID != first.TaskID || t.Revision != first.Revision {
				return ErrBotConflict
			}
			if _, err := w.PutMergeTodo(*t); err != nil {
				return err
			}
		}
		for _, agentID := range change.NoticeAgents {
			if _, _, err := w.PutMergeAgentNotice(first.TaskID, first.Revision, agentID); err != nil {
				return err
			}
		}
		committedVersion, err = mergeQueueVersion(w.ctx, w.tx, projectID)
		if err != nil || change.Order == nil {
			return err
		}
		_, err = w.appendAgentFact(event.BotAgentMergeOrder, first.TaskID, 0, mergeOrderRecord{
			MergeOrderStep: *change.Order, MergeOrderResult: MergeOrderResult{QueueVersion: committedVersion, MergeState: first.State},
		})
		return err
	})
	if err != nil {
		return 0, err
	}
	return committedVersion, nil
}

func replayMergeOrder(ctx context.Context, q botQuerier, step MergeOrderStep) (MergeOrderResult, bool, error) {
	r, err := agentRecord[mergeOrderRecord](ctx, q, `SELECT record FROM bot_merge_order_steps WHERE project_id=? AND bot_id=? AND step_key=?`,
		step.ProjectID, step.BotID, step.StepKey)
	if errors.Is(err, ErrNotFound) {
		return MergeOrderResult{}, false, nil
	}
	if err != nil {
		return MergeOrderResult{}, false, err
	}
	if r.MergeOrderStep != step {
		return MergeOrderResult{}, false, ErrBotConflict
	}
	return r.MergeOrderResult, true, nil
}

func (s *Store) ReplayMergeOrder(ctx context.Context, step MergeOrderStep) (MergeOrderResult, bool, error) {
	return replayMergeOrder(ctx, s.db, step)
}

func (w *Writer) ReplayMergeOrder(step MergeOrderStep) (MergeOrderResult, bool, error) {
	return replayMergeOrder(w.ctx, w.tx, step)
}

func projectMergeOrder(w *Writer, ev event.Event, r mergeOrderRecord) error {
	if !agentKey(r.StepKey) || !agentKey(r.ArgsHash) || r.TaskID != ev.TaskID || r.MergeState != "queued" {
		return ErrBotConflict
	}
	b, err := w.Bot(r.BotID)
	if err != nil {
		return err
	}
	a, err := w.agentWorkOwner(r.TaskID)
	if err != nil {
		return err
	}
	version, err := mergeQueueVersion(w.ctx, w.tx, r.ProjectID)
	if err != nil || !a.p3() || !a.Active || a.BotID != b.ID || b.Kind != "lead" || b.ArchivedAt != 0 || b.ProjectID != r.ProjectID ||
		version == 0 || version != r.QueueVersion || version >= ev.Seq {
		return errOrConflict(err)
	}
	return w.agentExec(`INSERT INTO bot_merge_order_steps(project_id,bot_id,step_key,record) VALUES(?,?,?,?)`, r.ProjectID, r.BotID, r.StepKey, agentRecordJSON(r))
}

// EnqueueManualMerge must only be called by the authenticated owner path.
// It persists the owner's intent and puts the exact revision on the same
// queue, without approving a review or accepting a target/ref from the UI.
func (w *Writer) EnqueueManualMerge(intent ManualMergeIntent, expectedQueueVersion int64) (int64, error) {
	if !w.botAgents {
		return 0, ErrBotAgentsDisabled
	}
	if err := w.CheckDeliveryUnfrozen(intent.TaskID, intent.Revision); err != nil {
		return 0, err
	}
	intent.Version = 0
	old, err := agentRecord[ManualMergeIntent](w.ctx, w.tx, `SELECT record FROM bot_merge_manual_intents WHERE id=?`, intent.ID)
	if err == nil {
		version := old.Version
		old.Version = 0
		if old != intent {
			return 0, ErrBotConflict
		}
		return version, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	ev := event.New(event.BotAgentManualMerge, event.ActorUser, "", agentChange[ManualMergeIntent]{intent, expectedQueueVersion})
	ev.TaskID = intent.TaskID
	written, err := w.Append(ev)
	if err != nil {
		return 0, err
	}
	return written.Seq, nil
}

func projectManualMerge(w *Writer, ev event.Event, p agentChange[ManualMergeIntent]) error {
	m := p.Value
	if !agentKey(m.ID) || m.TaskID != ev.TaskID || m.RuntimeEpoch <= 0 || m.Version != 0 {
		return ErrBotConflict
	}
	if err := w.CheckDeliveryUnfrozen(m.TaskID, m.Revision); err != nil {
		return err
	}
	version, err := mergeQueueVersion(w.ctx, w.tx, m.ProjectID)
	if err != nil || version != p.ExpectedVersion {
		return errOrConflict(err)
	}
	c, err := w.MergeCandidate(m.TaskID, m.Revision)
	if err != nil {
		return err
	}
	if c.ProjectID != m.ProjectID || c.RuntimeEpoch != m.RuntimeEpoch || c.ReadySeq == 0 || !agentOneOf(c.State, "queued", "blocked", "conflict") ||
		!validManualMergeCandidate(c) {
		return ErrBotConflict
	}
	owner, err := w.agentWorkOwner(c.TaskID)
	if err != nil {
		return err
	}
	if !owner.p3() || !owner.Active {
		return ErrBotConflict
	}
	copy, err := readCopyLease(w.ctx, w.tx, c.CopyID)
	if err != nil {
		return err
	}
	if copy.RuntimeEpoch != m.RuntimeEpoch || copy.DirectoryEpoch != owner.DirectoryEpoch {
		return ErrBotConflict
	}
	if err := w.checkAgentDelegation(owner.DelegationID, owner.BotID, owner.ProjectID, ev.TS); err != nil {
		return err
	}
	if i, rework, err := w.BotReworkDelivery(c.TaskID, c.Revision); err != nil {
		return err
	} else if rework {
		a, err := w.ManualMergeApproval(m.ID)
		if err != nil || i.State != BotReworkAwaitingApproval || c.State != "blocked" || c.BlockedCode != mergeReviewRequired ||
			a.ConsumedBy != "" || a.ReviewSeq != c.ReviewSeq || !matchesReworkApproval(c, a) {
			return errOrConflict(err)
		}
	}
	tree := ""
	if c.State == "blocked" && c.BlockedCode == mergeReviewRequired && c.ExpectedTargetOID != "" && c.ExpectedResultOID == "" {
		a, err := w.ManualMergeApproval(m.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		// Keep the displayed tree only for the matching approval. The approved
		// target lives in that event, not in requeued apply metadata.
		if err == nil && a.TaskID == c.TaskID && a.Revision == c.Revision && a.ProjectID == c.ProjectID && a.ConsumedBy == "" &&
			a.TargetRef == c.TargetRef && a.TargetOID == c.ExpectedTargetOID && a.CandidateOID == c.CandidateOID && a.CandidateTreeOID == c.CandidateTreeOID {
			tree = c.CandidateTreeOID
		}
	}
	c.State, c.BlockedCode = "queued", ""
	c.ExpectedTargetOID, c.ExpectedResultOID, c.CandidateTreeOID, c.ReviewSeq, c.PolicyVersion = "", "", tree, 0, 0
	if err := projectMergeCandidate(w, ev, agentChange[MergeCandidate]{c, c.Version}); err != nil {
		return err
	}
	m.Version = ev.Seq
	return w.agentExec(`INSERT INTO bot_merge_manual_intents(id,task_id,candidate_rev,record) VALUES(?,?,?,?)`, m.ID, m.TaskID, m.Revision, agentRecordJSON(m))
}

// Manual enqueue accepts a manifest-only candidate or a complete displayed
// Git pin. ExpectedResultOID is not part of approval; apply pins it later.
func validManualMergeCandidate(c MergeCandidate) bool {
	if !agentKey(c.ManifestDigest) {
		return false
	}
	if c.TargetRef == "" {
		return c.SourceBaseOID == "" && c.CandidateOID == "" && c.SourceTreeOID == "" && c.BranchRef == "" &&
			c.ExpectedTargetOID == "" && c.CandidateTreeOID == "" && c.ExpectedResultOID == ""
	}
	branch, ok := strings.CutPrefix(c.TargetRef, "refs/heads/")
	return ok && branch != "" && agentKey(c.TargetRef) && agentKey(c.SourceBaseOID) && agentKey(c.SourceTreeOID) &&
		mergeBranchRef.MatchString(c.BranchRef) && c.BranchRef != c.TargetRef && agentKey(c.CandidateOID) &&
		agentKey(c.ExpectedTargetOID) && agentKey(c.CandidateTreeOID)
}

func (s *Store) LatestManualMergeIntent(ctx context.Context, taskID string, revision int64) (ManualMergeIntent, error) {
	return readManualMergeIntent(ctx, s.db, taskID, revision)
}

func (w *Writer) LatestManualMergeIntent(taskID string, revision int64) (ManualMergeIntent, error) {
	return readManualMergeIntent(w.ctx, w.tx, taskID, revision)
}

func readManualMergeIntent(ctx context.Context, q botQuerier, taskID string, revision int64) (ManualMergeIntent, error) {
	return agentRecord[ManualMergeIntent](ctx, q, `SELECT record FROM bot_merge_manual_intents WHERE task_id=? AND candidate_rev=?
 ORDER BY json_extract(record,'$.Version') DESC LIMIT 1`, taskID, revision)
}
