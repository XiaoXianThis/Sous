package autowork

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

var ErrReviewInputUnavailable = errors.New("review input is unavailable")

type ReviewInput struct {
	TaskID, ProjectID            string
	Candidate                    store.MergeCandidate
	legacyResult, conflictTask   string
	conflictTarget               string
	base, title, Epoch, physical string
}

type reviewInputReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ReadReviewInput binds the latest retained result, never a path supplied by
// a model. An in-flight or already consumed delivery cannot be reviewed here.
func ReadReviewInput(ctx context.Context, db reviewInputReader, project, taskID string) (ReviewInput, error) {
	in := ReviewInput{TaskID: taskID, ProjectID: project}
	var protocol string
	var result, candidate []byte
	if err := db.QueryRowContext(ctx, `SELECT a.execution_protocol,a.base,a.title,a.result,a.epoch,
	 COALESCE((SELECT physical_key FROM bot_merge_entries m WHERE m.task_id=a.id AND m.project_id=a.project_id ORDER BY candidate_rev DESC LIMIT 1),''),
	 (SELECT record FROM bot_merge_entries m WHERE m.task_id=a.id AND m.project_id=a.project_id ORDER BY candidate_rev DESC LIMIT 1)
	 FROM auto_work a WHERE a.id=? AND a.project_id=? AND a.state='done'`, taskID, project).
		Scan(&protocol, &in.base, &in.title, &result, &in.Epoch, &in.physical, &candidate); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ReviewInput{}, ErrReviewInputUnavailable
		}
		return ReviewInput{}, err
	}
	if protocol == store.BotAgentWorkProtocol {
		if json.Unmarshal(candidate, &in.Candidate) != nil || in.Candidate.TargetRef == "" || in.Candidate.ReadySeq <= 0 {
			return ReviewInput{}, ErrReviewInputUnavailable
		}
		switch in.Candidate.State {
		case MergeQueued, MergeBlocked, MergeConflict:
		default:
			return ReviewInput{}, ErrReviewInputUnavailable
		}
	} else {
		var r guestwork.Result
		if protocol != "" || (in.base != "" && !validCommit.MatchString(in.base)) || json.Unmarshal(result, &r) != nil || !validResult(&r) || r.VerifyExit != 0 || r.Changes == 0 {
			return ReviewInput{}, ErrReviewInputUnavailable
		}
		in.legacyResult = string(result)
	}
	return in, nil
}

func (in ReviewInput) Check(ctx context.Context, w *store.Writer) error {
	live, err := ReadReviewInput(ctx, w.Tx(), in.ProjectID, in.TaskID)
	if in.conflictTask != "" {
		live, err = ReadConflictInput(ctx, w.Tx(), in.conflictTask)
	}
	if err != nil {
		return err
	}
	if live.Candidate.Version != in.Candidate.Version || live.Candidate.Revision != in.Candidate.Revision || live.legacyResult != in.legacyResult || live.base != in.base || live.Epoch != in.Epoch || live.physical != in.physical || live.conflictTarget != in.conflictTarget {
		return ErrReviewInputUnavailable
	}
	return nil
}

// PrepareReviewInput pins the exact prospective merge, without moving a ref or
// writing the worktree. Legacy results are rebuilt from their verified bytes.
func (s *Service) PrepareReviewInput(ctx context.Context, in ReviewInput, pin localrun.AgentCopySpec) (localrun.AgentCopySpec, error) {
	if pin.Mode != localrun.AgentCopyGitWrite {
		return pin, ErrReviewInputUnavailable
	}
	var p PreparedDelivery
	var err error
	if in.legacyResult != "" {
		var result guestwork.Result
		if err := json.Unmarshal([]byte(in.legacyResult), &result); err != nil {
			return pin, ErrReviewInputUnavailable
		}
		base := in.base
		if base == "" {
			// An old plain result did not save a Git base. BuildGitCandidate
			// verifies every before hash and addition against this exact tip.
			base = pin.BaseOID
		}
		e := DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: in.TaskID, ProjectID: in.ProjectID, TargetRef: pin.TargetRef, SourceBaseOID: base, Revision: 1, RuntimeEpoch: 1}}
		e, err = s.BuildGitCandidate(ctx, pin.Source, in.title, e, result)
		if err == nil {
			p, err = prepareGitDelivery(ctx, pin.Source, e, false)
		}
	} else {
		if in.Candidate.TargetRef != pin.TargetRef || in.physical != pin.PhysicalKey {
			return pin, ErrReviewInputUnavailable
		}
		p, err = PrepareGitDelivery(ctx, pin.Source, DeliveryEntry{MergeCandidate: in.Candidate})
	}
	if ctx.Err() != nil {
		return pin, ctx.Err()
	}
	if err != nil || p.TargetOID != pin.BaseOID || p.ResultOID == "" || len(p.Paths) == 0 {
		return pin, ErrReviewInputUnavailable
	}
	pin.ReviewTargetOID, pin.BaseOID = p.TargetOID, p.ResultOID
	return pin, nil
}
