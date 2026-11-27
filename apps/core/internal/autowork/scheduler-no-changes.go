package autowork

import (
	"context"
	"encoding/json"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// AgentNoChangesEvidence identifies the host's exact drain and, for writable
// copies, the final checkpoint captured after writes ceased. Both belong to
// the same owner and execution lease. A Guest result alone proves neither.
type AgentNoChangesEvidence struct {
	CheckpointSeq int64
	Drain         AgentDrainEvidence
}

// FinishAgentWorkNoChanges completes verified no-change work without creating
// a merge candidate. A divergent writable copy is blocked for human review,
// not discarded. In both cases release only after matching host drain proof.
func (s *Service) FinishAgentWorkNoChanges(ctx context.Context, w *store.Writer, lease store.ResourceLease, result *guestwork.Result, evidence AgentNoChangesEvidence) error {
	l, err := checkedQuotaLease(w, AgentClaim{Lease: lease})
	if err != nil {
		return err
	}
	j, err := p3WorkInWriter(ctx, w, l.TaskID)
	if err != nil {
		return err
	}
	if j.Protocol != store.BotAgentWorkProtocol || j.State != StateRunning || result == nil || result.Changes != 0 || result.VerifyExit != 0 {
		return store.ErrBotConflict
	}
	a, err := s.bot.AuthorizeAgentJob(ctx, w, j.ID, botchat.AgentPrompt)
	if err != nil {
		return err
	}
	ref := a.Agent
	if ref.RuntimeEpoch != l.RuntimeEpoch || ref.Pool != l.Pool || (l.AgentID != "" && l.AgentID != ref.ID) ||
		!evidence.Drain.matches(AgentStopTarget{Agent: ref, Lease: l}) {
		return store.ErrBotConflict
	}
	if err := requireClosedQuotaTurn(w, ref.ID); err != nil {
		return err
	}
	copy, err := w.CopyLease(ref.CopyID)
	if err != nil {
		return err
	}
	if copy.AgentID != ref.ID || copy.TaskID != j.ID || copy.ProjectID != j.Project || copy.RuntimeEpoch != ref.RuntimeEpoch || copy.DirectoryEpoch != a.Epoch ||
		(copy.State != "ready" && copy.State != "active" && copy.State != "draining") {
		return store.ErrBotConflict
	}
	var candidate bool
	if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_merge_entries WHERE task_id=? AND
 json_extract(record,'$.RuntimeEpoch')=? AND json_extract(record,'$.SourceCheckpointSeq')>?)`, j.ID, l.RuntimeEpoch, l.AcquiredSeq).Scan(&candidate); err != nil {
		return err
	}
	if candidate {
		return store.ErrBotConflict
	}
	unchanged := copy.Mode == store.CopySharedRO
	if !unchanged {
		if evidence.CheckpointSeq != copy.CheckpointSeq || evidence.CheckpointSeq <= l.AcquiredSeq || copy.BaseManifestDigest == "" {
			return store.ErrBotConflict
		}
		var raw []byte
		if err := w.Tx().QueryRowContext(ctx, `SELECT record FROM bot_agent_checkpoints WHERE seq=? AND copy_id=?`, evidence.CheckpointSeq, copy.ID).Scan(&raw); err != nil {
			return err
		}
		var checkpoint store.Checkpoint
		if err := json.Unmarshal(raw, &checkpoint); err != nil {
			return err
		}
		if checkpoint.CopyID != copy.ID || checkpoint.RuntimeEpoch != l.RuntimeEpoch || checkpoint.CandidateRev != copy.CandidateRev {
			return store.ErrBotConflict
		}
		unchanged = checkpoint.ManifestDigest == copy.BaseManifestDigest && len(checkpoint.Paths) == 0
	}
	if unchanged {
		r := *result
		r.Directory, r.Summary = "", ""
		if j.Kind == "review" {
			if err := s.persistWorkState(ctx, w, j, StateBlocked, store.BlockedWorkReviewDecision, &r, false); err != nil {
				return err
			}
			if _, err := w.PutBlockedWorkTodo(j.ID, store.BlockedWorkReviewDecision); err != nil {
				return err
			}
		} else {
			reason := "执行结束，未改动文件。"
			if j.Verify != "" {
				reason = "验收命令通过，未改动文件。"
			}
			if err := s.persistWorkState(ctx, w, j, StateDone, reason, &r, false); err != nil {
				return err
			}
		}
	} else if err := s.blockAgentWork(ctx, w, j, "unreported_changes"); err != nil {
		return err
	}
	ref.State = "ended"
	if err := w.PutAgent(ref, ref.Version); err != nil {
		return err
	}
	return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: l.ID, RuntimeEpoch: l.RuntimeEpoch, Kind: "exited", EvidenceID: evidence.Drain.ID})
}
