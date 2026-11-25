package store

import (
	"context"
	"errors"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type agentCopyRecord struct {
	CopyLease
	PhysicalKey    string `json:"physical_key"`
	DirectoryEpoch string `json:"directory_epoch"`
}

func readCopyLease(ctx context.Context, q botQuerier, copyID string) (CopyLease, error) {
	r, err := agentRecord[agentCopyRecord](ctx, q, `SELECT record FROM bot_agent_copies WHERE id=?`, copyID)
	r.CopyLease.PhysicalKey, r.CopyLease.DirectoryEpoch = r.PhysicalKey, r.DirectoryEpoch
	return r.CopyLease, err
}

func (s *Store) CopyLease(ctx context.Context, copyID string) (CopyLease, error) {
	return readCopyLease(ctx, s.db, copyID)
}

func (w *Writer) CopyLease(copyID string) (CopyLease, error) {
	return readCopyLease(w.ctx, w.tx, copyID)
}

func (w *Writer) PutCopyLease(copy CopyLease, expectedVersion int64) error {
	_, err := w.appendAgentFact(event.BotAgentCopyPut, copy.TaskID, 0, agentChange[agentCopyRecord]{
		agentCopyRecord{copy, copy.PhysicalKey, copy.DirectoryEpoch}, expectedVersion,
	})
	return err
}

func projectCopyLease(w *Writer, ev event.Event, p agentChange[agentCopyRecord]) error {
	c := p.Value.CopyLease
	c.PhysicalKey, c.DirectoryEpoch = p.Value.PhysicalKey, p.Value.DirectoryEpoch
	if !agentKey(c.ID) || !agentKey(c.PhysicalKey) || c.TaskID != ev.TaskID || c.RuntimeEpoch <= 0 || c.CandidateRev < 0 || c.RetainUntil < 0 ||
		!agentOneOf(string(c.Mode), string(CopyIsolatedRW), string(CopySharedRO), string(CopySerialRW)) ||
		!agentOneOf(c.State, "preparing", "reserved", "ready", "active", "draining", "retained", "released", "deleted") ||
		c.State != "preparing" && c.State != "reserved" && !agentKey(c.BaseManifestDigest) ||
		(c.TargetRef == "") != (c.SourceBaseOID == "") || c.Mode == CopyIsolatedRW && c.TargetRef == "" || c.Mode == CopySerialRW && c.TargetRef != "" {
		return ErrBotConflict
	}
	own, err := w.agentWorkOwner(c.TaskID)
	if err != nil {
		return err
	}
	if !own.p3() || c.ProjectID != own.ProjectID || c.DirectoryEpoch != own.DirectoryEpoch {
		return ErrBotConflict
	}
	old, err := readCopyLease(w.ctx, w.tx, c.ID)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	parked := agentOneOf(c.State, "retained", "released", "deleted")
	if old.Version == 0 && parked || old.Version > 0 && (old.TaskID != c.TaskID || old.PhysicalKey != c.PhysicalKey || old.Mode != c.Mode ||
		old.TargetRef != c.TargetRef || old.DirectoryEpoch != c.DirectoryEpoch || old.AgentID != "" && old.AgentID != c.AgentID ||
		c.RuntimeEpoch < old.RuntimeEpoch || c.CandidateRev < old.CandidateRev || c.CandidateRev-old.CandidateRev > 1 || old.State == "deleted" ||
		c.CandidateRev == old.CandidateRev && (old.BaseManifestDigest != "" && old.BaseManifestDigest != c.BaseManifestDigest || old.SourceBaseOID != c.SourceBaseOID)) {
		return ErrBotConflict
	}
	if parked {
		if err := w.agentNoExecutionLease(c.TaskID); err != nil {
			return err
		}
		if c.State == "deleted" {
			if err := w.checkCopyDeletion(ev, own, old); err != nil {
				return err
			}
		} else if c.RetainUntil == 0 {
			c.RetainUntil = old.RetainUntil
			if c.RetainUntil == 0 {
				c.RetainUntil = ev.TS + 7*24*60*60*1000
			}
		}
	} else {
		if !own.Active {
			return ErrBotConflict
		}
		if err := w.agentExecutionLease(c.TaskID, c.RuntimeEpoch); err != nil {
			return err
		}
		if c.Mode != CopySharedRO {
			var clash bool
			err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_copies WHERE physical_key=? AND id<>?
 AND state NOT IN ('retained','released','deleted') AND mode<>'shared_ro' AND (mode='serial_rw' OR ?='serial_rw'))`,
				c.PhysicalKey, c.ID, c.Mode).Scan(&clash)
			if err != nil || clash {
				return errOrConflict(err)
			}
		}
	}
	c.CheckpointSeq = old.CheckpointSeq
	if c.CandidateRev != old.CandidateRev {
		c.CheckpointSeq = 0
	}
	c.Version = ev.Seq
	return w.agentExec(`INSERT INTO bot_agent_copies(id,task_id,physical_key,record) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET record=excluded.record`,
		c.ID, c.TaskID, c.PhysicalKey, agentRecordJSON(agentCopyRecord{c, c.PhysicalKey, c.DirectoryEpoch}))
}

func (w *Writer) checkCopyDeletion(ev event.Event, owner agentWorkOwner, copy CopyLease) error {
	if !agentOneOf(copy.State, "retained", "released") || !agentOneOf(owner.State, "done", "failed", "blocked", "cancelled", "merged", "discarded") ||
		copy.RetainUntil <= 0 || ev.TS < copy.RetainUntil {
		return ErrBotConflict
	}
	grants, err := copyRetentionDelegations(w.ctx, w.tx, copy, ev.TS)
	if err != nil || len(grants) != 0 {
		return errOrConflict(err)
	}
	// No observation is not proof of a consumed checkpoint. This also
	// distinguishes a never-checkpointed copy from a fully consumed one.
	var checkpointed bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_checkpoints WHERE copy_id=?)`, copy.ID).
		Scan(&checkpointed); err != nil || !checkpointed {
		return errOrConflict(err)
	}
	evidence, err := copyRetentionEvidence(w.ctx, w.tx, copy, 1)
	if err != nil || len(evidence) != 0 {
		return errOrConflict(err)
	}
	return nil
}

func (w *Writer) agentExecutionLease(taskID string, epoch int64) error {
	var ok bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_work_leases WHERE task_id=? AND state='active'
 AND json_extract(record,'$.RuntimeEpoch')=?)`, taskID, epoch).Scan(&ok)
	if err != nil || !ok {
		return errOrConflict(err)
	}
	return nil
}

func (w *Writer) agentNoExecutionLease(taskID string) error {
	var busy bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_work_leases WHERE task_id=? AND state<>'released')`, taskID).Scan(&busy)
	if err != nil || busy {
		return errOrConflict(err)
	}
	return nil
}

func readCheckpoint(ctx context.Context, q botQuerier, copyID string) (Checkpoint, error) {
	return agentRecord[Checkpoint](ctx, q, `SELECT p.record FROM bot_agent_copies c JOIN bot_agent_checkpoints p
 ON p.seq=json_extract(c.record,'$.CheckpointSeq') WHERE c.id=?`, copyID)
}

func (s *Store) LatestCheckpoint(ctx context.Context, copyID string) (Checkpoint, error) {
	return readCheckpoint(ctx, s.db, copyID)
}

func (w *Writer) RecordCheckpoint(point Checkpoint) (int64, error) {
	return w.RecordCheckpointAfter(point, 0)
}

// RecordCheckpointAfter journals a trusted host observation strictly after the
// given event sequence, e.g. a reacquired lease. Only an identical checkpoint
// already newer than afterSeq can be reused. The caller must observe the host
// again under the new lease, not pass its old sample as new evidence.
func (w *Writer) RecordCheckpointAfter(point Checkpoint, afterSeq int64) (int64, error) {
	if !w.botAgents {
		return 0, ErrBotAgentsDisabled
	}
	if afterSeq < 0 {
		return 0, ErrBotConflict
	}
	old, err := readCheckpoint(w.ctx, w.tx, point.CopyID)
	if err == nil && old.Seq > afterSeq && old.RuntimeEpoch == point.RuntimeEpoch && old.CandidateRev == point.CandidateRev &&
		old.ManifestDigest == point.ManifestDigest && slices.Equal(old.Paths, point.Paths) {
		return old.Seq, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	if afterSeq > 0 {
		var reached bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq>=?)`, afterSeq).Scan(&reached); err != nil || !reached {
			return 0, errOrConflict(err)
		}
	}
	point.Seq = 0
	return w.appendAgentFact(event.BotAgentCheckpoint, "", point.ObservedAt, point)
}

func projectAgentCheckpoint(w *Writer, ev event.Event, p Checkpoint) error {
	c, err := readCopyLease(w.ctx, w.tx, p.CopyID)
	if err != nil {
		return err
	}
	if c.RuntimeEpoch != p.RuntimeEpoch || c.CandidateRev != p.CandidateRev || p.ObservedAt <= 0 || !agentKey(p.ManifestDigest) ||
		!agentPaths(p.Paths, 2048) || !agentOneOf(c.State, "ready", "active", "draining") || c.Mode == CopySharedRO && len(p.Paths) > 0 {
		return ErrBotConflict
	}
	old, err := readCheckpoint(w.ctx, w.tx, p.CopyID)
	if err == nil && old.ObservedAt > p.ObservedAt {
		return ErrBotConflict
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	p.Seq = ev.Seq
	if err := w.agentExec(`INSERT INTO bot_agent_checkpoints(seq,copy_id,record) VALUES(?,?,?)`, ev.Seq, p.CopyID, agentRecordJSON(p)); err != nil {
		return err
	}
	c.CheckpointSeq, c.Version = ev.Seq, ev.Seq
	return w.agentExec(`UPDATE bot_agent_copies SET record=? WHERE id=?`, agentRecordJSON(agentCopyRecord{c, c.PhysicalKey, c.DirectoryEpoch}), c.ID)
}
