package store

import "context"

// CopyRetentionEvidence is an immutable reference, not the evidence body.
// A newer checkpoint supersedes earlier snapshots of the same copy.
type CopyRetentionEvidence struct {
	Kind, ID string
	Seq      int64
}

type CopyRetention struct {
	Copy         CopyLease
	Evidence     []CopyRetentionEvidence
	MoreEvidence bool
	Delegations  []BotDelegation
}

func copyLeases(ctx context.Context, q botQuerier, projectID, agentID string, limit int) ([]CopyLease, error) {
	if projectID == "" && agentID == "" || projectID != "" && !agentKey(projectID) || agentID != "" && !agentKey(agentID) {
		return nil, ErrBotConflict
	}
	rows, err := agentRecords[agentCopyRecord](ctx, q, `SELECT c.record FROM bot_agent_copies c JOIN auto_work w ON w.id=c.task_id
 WHERE (?='' OR w.project_id=?) AND (?='' OR json_extract(c.record,'$.AgentID')=? OR EXISTS(
 SELECT 1 FROM bot_agent_sessions a WHERE a.id=? AND a.copy_id=c.id)) ORDER BY c.id LIMIT ?`, projectID, projectID, agentID, agentID, agentID, agentLimit(limit))
	if err != nil {
		return nil, err
	}
	out := make([]CopyLease, 0, len(rows))
	for _, r := range rows {
		r.CopyLease.PhysicalKey, r.CopyLease.DirectoryEpoch = r.PhysicalKey, r.DirectoryEpoch
		out = append(out, r.CopyLease)
	}
	return out, nil
}

// CopyLeases uses an internal project and/or agent filter; if both are set
// they must match the same copy. It includes retained historical copies.
func (s *Store) CopyLeases(ctx context.Context, projectID, agentID string, limit int) ([]CopyLease, error) {
	return copyLeases(ctx, s.db, projectID, agentID, limit)
}

func (w *Writer) CopyLeases(projectID, agentID string, limit int) ([]CopyLease, error) {
	return copyLeases(w.ctx, w.tx, projectID, agentID, limit)
}

// CopyRetentions is a private snapshot. The caller still needs the writer
// checks for deletion, so a lease or delegation cannot race a stale read.
func (s *Store) CopyRetentions(ctx context.Context, projectID, agentID string, at int64, limit int) ([]CopyRetention, error) {
	return readAgentSnapshot(ctx, s.db, func(ctx context.Context, q botQuerier) ([]CopyRetention, error) {
		copies, err := copyLeases(ctx, q, projectID, agentID, limit)
		if err != nil {
			return nil, err
		}
		out := make([]CopyRetention, 0, len(copies))
		for _, copy := range copies {
			row, err := readCopyRetention(ctx, q, copy, at)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, nil
	})
}

func (s *Store) CopyRetention(ctx context.Context, copyID string, at int64) (CopyRetention, error) {
	return readAgentSnapshot(ctx, s.db, func(ctx context.Context, q botQuerier) (CopyRetention, error) {
		copy, err := readCopyLease(ctx, q, copyID)
		if err != nil {
			return CopyRetention{}, err
		}
		return readCopyRetention(ctx, q, copy, at)
	})
}

func (w *Writer) CopyRetention(copyID string, at int64) (CopyRetention, error) {
	copy, err := readCopyLease(w.ctx, w.tx, copyID)
	if err != nil {
		return CopyRetention{}, err
	}
	return readCopyRetention(w.ctx, w.tx, copy, at)
}

func readCopyRetention(ctx context.Context, q botQuerier, copy CopyLease, at int64) (CopyRetention, error) {
	if at <= 0 {
		return CopyRetention{}, ErrBotConflict
	}
	const evidenceLimit = 256
	evidence, err := copyRetentionEvidence(ctx, q, copy, evidenceLimit+1)
	if err != nil {
		return CopyRetention{}, err
	}
	grants, err := copyRetentionDelegations(ctx, q, copy, at)
	if err != nil {
		return CopyRetention{}, err
	}
	return CopyRetention{Copy: copy, Evidence: evidence[:min(len(evidence), evidenceLimit)], MoreEvidence: len(evidence) > evidenceLimit, Delegations: grants}, nil
}

func copyRetentionEvidence(ctx context.Context, q botQuerier, c CopyLease, limit int) ([]CopyRetentionEvidence, error) {
	// The copy's current-revision pointer resets on a revision bump. The
	// retention check must still see the last durable observation of the copy.
	rows, err := q.QueryContext(ctx, `WITH agent AS (SELECT id FROM bot_agent_sessions WHERE copy_id=?),
 latest_checkpoint AS (SELECT seq,copy_id,record FROM bot_agent_checkpoints WHERE copy_id=? ORDER BY seq DESC LIMIT 1)
 SELECT 'merge' AS kind,CAST(candidate_rev AS TEXT) AS id,json_extract(record,'$.Version') AS seq FROM bot_merge_entries
 WHERE copy_id=? AND state NOT IN ('merged','rejected','superseded')
 UNION ALL SELECT 'recovery',CAST(interruption_seq AS TEXT),json_extract(record,'$.Version') FROM bot_agent_recoveries
 WHERE agent_id=(SELECT id FROM agent) AND state IN ('intended','accepted','blocked')
 UNION ALL SELECT 'ask',message_id,json_extract(record,'$.Version') FROM bot_agent_asks
 WHERE agent_id=(SELECT id FROM agent) AND state='open'
 UNION ALL SELECT 'inbox',message_id,message_seq FROM bot_inbox
 WHERE recipient='agent:'||(SELECT id FROM agent) AND copy=0 AND processed_at IS NULL
 UNION ALL SELECT 'checkpoint',copy_id,seq FROM latest_checkpoint p WHERE NOT EXISTS(
 SELECT 1 FROM bot_merge_entries m WHERE m.copy_id=p.copy_id AND m.candidate_rev=json_extract(p.record,'$.CandidateRev')
 AND json_extract(m.record,'$.SourceCheckpointSeq')=p.seq AND m.state IN ('merged','rejected','superseded'))
 ORDER BY seq,kind,id LIMIT ?`, c.ID, c.ID, c.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CopyRetentionEvidence, 0)
	for rows.Next() {
		var e CopyRetentionEvidence
		if err := rows.Scan(&e.Kind, &e.ID, &e.Seq); err != nil {
			return nil, err
		}
		if e.Kind == "merge" {
			e.ID = c.TaskID + ":" + e.ID
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func copyRetentionDelegations(ctx context.Context, q botQuerier, c CopyLease, at int64) ([]BotDelegation, error) {
	var id, botID string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(delegation_id,''),COALESCE(bot_id,'') FROM auto_work WHERE id=? AND project_id=?`, c.TaskID, c.ProjectID).
		Scan(&id, &botID); err != nil {
		return nil, botNotFound(err)
	}
	out := make([]BotDelegation, 0)
	for n := 0; id != "" && n < 64; n++ {
		d, err := botDelegation(ctx, q, id)
		if err != nil {
			return nil, err
		}
		if d.BotID != botID || d.ProjectID != c.ProjectID {
			return nil, ErrBotConflict
		}
		if d.State != "active" || d.ClosedAt != 0 || d.ExpiresAt <= at {
			return out[:0], nil // An expired/revoked ancestor ends this copy's grant.
		}
		out = append(out, d)
		id = d.ParentID
	}
	if id != "" {
		return nil, ErrBotConflict
	}
	return out, nil
}
