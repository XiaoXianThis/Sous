package hub

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// agentReworkLoadProof is the Hub adapter's verified result, not the Guest's
// self-attestation. The adapter matches mount evidence to the exact prepared
// tree/work identity and independently checks the original ACP load response.
type agentReworkLoadProof struct {
	Preparation                    agentReworkPreparation
	Ready                          guestwork.ReadySession
	BaseManifestDigest, EvidenceID string
}

func (p agentReworkLoadProof) matches(c agentReworkClaim) bool {
	return p.Preparation.matches(c) && p.EvidenceID != "" && p.BaseManifestDigest == p.Preparation.BaseManifest &&
		autowork.CheckRecoveryLoadReady(c.SessionID, p.Ready) == nil
}

func readAgentReworkClaim(w *store.Writer, c agentReworkClaim) (store.BotReworkIntent, store.ResourceLease, error) {
	i, err := w.BotRework(c.Pin.TaskID, c.IntentSeq)
	if err != nil {
		return i, store.ResourceLease{}, err
	}
	pin := autowork.ReworkSourcePin{TaskID: i.TaskID, ProjectID: i.ProjectID, CopyID: i.CopyID, BranchRef: i.BranchRef, TargetRef: i.TargetRef,
		CandidateOID: i.SourceOID, ManifestDigest: i.SourceManifest, TargetOID: i.TargetOID, Revision: i.SourceRev, Version: i.SourceVersion, CheckpointSeq: i.SourceCheckpointSeq}
	if pin != c.Pin || i.RuntimeEpoch != c.Epoch || i.SourceEpoch != c.PreviousEpoch || i.AgentID != c.AgentID || i.NextRev != c.NextRev ||
		i.SessionIncarnation != c.Incarnation || i.Instruction != c.Instruction || i.DirectoryEpoch != c.DirectoryEpoch || i.LeaseID != c.LeaseID {
		return i, store.ResourceLease{}, botchat.ErrStaleVersion
	}
	l, err := w.ResourceLease(c.LeaseID)
	if err != nil {
		return i, l, err
	}
	if l.Kind != store.WorkExecution || l.State != "active" || l.TaskID != i.TaskID || l.AgentID != i.AgentID || l.ProjectID != i.ProjectID ||
		l.BotID != i.LeadBotID || l.RuntimeEpoch != c.Epoch || l.AcquiredSeq <= c.IntentSeq {
		return i, l, botchat.ErrStaleVersion
	}
	return i, l, nil
}

// storeAgentReworkLedger connects the runner contract to the real event writer.
// It does not select a runner, register product eligibility or publish a branch.
type storeAgentReworkLedger struct {
	log       *eventlog.Log
	authorize func(context.Context, *store.Writer, store.BotReworkIntent, botchat.Stage) (autowork.ReworkJobAuthority, error) // BotBridge.ReworkAuthority in the Hub
}

func reworkPrompt(w *store.Writer, c agentReworkClaim, key string) (store.PromptIntent, error) {
	if key != fmt.Sprintf("rework:%d", c.IntentSeq) {
		return store.PromptIntent{}, botchat.ErrStaleVersion
	}
	p, err := w.AgentPromptByKey(c.AgentID, key)
	if err != nil {
		return p, err
	}
	if p.Kind != "rework" || p.RuntimeEpoch != c.Epoch || p.CreatedEpoch != c.Epoch || p.SessionIncarnation != c.Incarnation ||
		p.IntentHash != fmt.Sprintf("%x", sha256.Sum256([]byte(c.Instruction))) || p.Version <= c.IntentSeq {
		return store.PromptIntent{}, botchat.ErrStaleVersion
	}
	return p, nil
}

func reworkPromptProcessed(ctx context.Context, w *store.Writer, p store.PromptIntent) (bool, error) {
	if p.State != "done" {
		return false, nil
	}
	var processed bool
	err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq=? AND type=?
	 AND json_extract(payload,'$.Processed')=1 AND json_extract(payload,'$.AgentID')=?
	 AND json_extract(payload,'$.TurnNo')=? AND json_extract(payload,'$.RuntimeEpoch')=?)`,
		p.Version, event.BotAgentPromptState, p.AgentID, p.TurnNo, p.RuntimeEpoch).Scan(&processed)
	return processed, err
}

func (l storeAgentReworkLedger) PromptState(ctx context.Context, c agentReworkClaim, key string) (out agentReworkPromptState, err error) {
	_, err = l.log.Write(ctx, func(w *store.Writer) error {
		p, err := reworkPrompt(w, c, key)
		if errors.Is(err, store.ErrNotFound) {
			out = reworkPromptAbsent
			return nil
		}
		if err != nil {
			return err
		}
		out = reworkPromptReserved
		if done, err := reworkPromptProcessed(ctx, w, p); err != nil {
			return err
		} else if done {
			out = reworkPromptDrained
		}
		return nil
	})
	return out, err
}

func (l storeAgentReworkLedger) Check(ctx context.Context, c agentReworkClaim, stage agentReworkStage) error {
	_, err := l.log.Write(ctx, func(w *store.Writer) error { return l.check(ctx, w, c, stage) })
	return err
}

func (l storeAgentReworkLedger) check(ctx context.Context, w *store.Writer, c agentReworkClaim, stage agentReworkStage) error {
	i, lease, err := readAgentReworkClaim(w, c)
	if err != nil {
		return err
	}
	want, epoch, agentState, copyState, rev, policy := store.BotReworkPreparing, c.PreviousEpoch, "ended", "retained", c.Pin.Revision, botchat.StageStart
	switch stage {
	case reworkPrepare, reworkLoad, reworkSend:
	case reworkDispatch, reworkCollect:
		want, epoch, agentState, copyState, rev = store.BotReworkRunning, c.Epoch, "running", "active", c.NextRev
	default:
		return botchat.ErrDenied
	}
	if stage == reworkCollect {
		policy = botchat.StageDelivery
	}
	if l.authorize == nil {
		return botchat.ErrDenied
	}
	auth, err := l.authorize(ctx, w, i, policy)
	if err != nil {
		return err
	}
	a := auth.Agent
	cp, err := w.CopyLease(i.CopyID)
	if err != nil {
		return err
	}
	if i.State != want || a.State != agentState || a.RuntimeEpoch != epoch || !matchReworkAuthority(auth, i, c, lease, time.Now()) ||
		cp.State != copyState || cp.RuntimeEpoch != epoch || cp.CandidateRev != rev || cp.Mode != store.CopyIsolatedRW || cp.DirectoryEpoch != c.DirectoryEpoch || cp.AgentID != a.ID ||
		cp.TaskID != i.TaskID || cp.ProjectID != i.ProjectID || cp.TargetRef != i.TargetRef || (want == store.BotReworkRunning && cp.SourceBaseOID != i.TargetOID) {
		return botchat.ErrStaleVersion
	}
	src, err := w.MergeCandidate(i.TaskID, i.SourceRev)
	if err != nil {
		return err
	}
	if src.Version != c.Pin.Version || src.CandidateOID != c.Pin.CandidateOID || src.ManifestDigest != c.Pin.ManifestDigest || src.SourceCheckpointSeq != c.Pin.CheckpointSeq ||
		src.ProjectID != i.ProjectID || src.CopyID != i.CopyID || src.RuntimeEpoch != i.SourceEpoch || src.BranchRef != i.BranchRef || src.TargetRef != i.TargetRef {
		return botchat.ErrStaleVersion
	}
	if want == store.BotReworkPreparing && (a.Version != i.ExpectedAgentVersion || cp.Version != i.ExpectedCopyVersion || cp.CheckpointSeq != i.SourceCheckpointSeq) {
		return botchat.ErrStaleVersion
	}
	if stage == reworkDispatch {
		p, err := reworkPrompt(w, c, fmt.Sprintf("rework:%d", c.IntentSeq))
		if err != nil {
			return err
		}
		if p.State != "intended" || p.Version <= i.Version {
			return botchat.ErrStaleVersion
		}
	}
	return nil
}

func matchReworkAuthority(auth autowork.ReworkJobAuthority, i store.BotReworkIntent, c agentReworkClaim, lease store.ResourceLease, now time.Time) bool {
	a := auth.Agent
	return auth.Identity == c.DirectoryIdentity && auth.Epoch == c.DirectoryEpoch && auth.ScopeDigest == c.ScopeDigest &&
		auth.ExpiresAt.Equal(c.Deadline) && c.Deadline.After(now) && a.Pool == lease.Pool &&
		a.ID == i.AgentID && a.TaskID == i.TaskID && a.CopyID == i.CopyID && a.ProjectID == i.ProjectID && a.BotID == i.LeadBotID && a.DelegationID == i.DelegationID &&
		a.ACPSessionID == c.SessionID && a.SessionIncarnation == c.Incarnation && a.HelperID == c.Combination.Helper && a.AdapterVersion == c.Combination.Adapter
}

func (l storeAgentReworkLedger) ReservePrompt(ctx context.Context, c agentReworkClaim, proof agentReworkLoadProof) (bool, error) {
	var fresh bool
	_, err := l.log.Write(ctx, func(w *store.Writer) error {
		_, ok, err := l.activateAgentReworkPrompt(ctx, w, c, proof)
		fresh = ok
		return err // Never commit part of an activation without its prompt.
	})
	return err == nil && fresh, err
}

// RecordDrain reads the committed, correlated ACP end. It does not declare
// host/lease release or publish eligibility from an ACP turn ending.
func (l storeAgentReworkLedger) RecordDrain(ctx context.Context, c agentReworkClaim, d agentReworkDrain) error {
	_, err := l.log.Write(ctx, func(w *store.Writer) error {
		if err := l.check(ctx, w, c, reworkCollect); err != nil {
			return err
		}
		p, err := reworkPrompt(w, c, fmt.Sprintf("rework:%d", c.IntentSeq))
		if err != nil {
			return err
		}
		if d.IntentSeq != c.IntentSeq || d.Epoch != c.Epoch || d.Incarnation != c.Incarnation || d.AgentID != c.AgentID ||
			d.SessionID != c.SessionID || d.LeaseID != c.LeaseID || d.DrainSeq != p.Version {
			return botchat.ErrStaleVersion
		}
		done, err := reworkPromptProcessed(ctx, w, p)
		if err != nil {
			return err
		}
		if !done {
			return errReworkPromptUnknown
		}
		return nil
	})
	return err
}

// activateAgentReworkPrompt is called from the ReservePrompt writer AFTER a
// verified original session/load. The writer must roll back on any error. An
// already reserved prompt must be observed rather than dispatched by a retry.
func (l storeAgentReworkLedger) activateAgentReworkPrompt(ctx context.Context, w *store.Writer, c agentReworkClaim, proof agentReworkLoadProof) (store.PromptIntent, bool, error) {
	if !proof.matches(c) {
		return store.PromptIntent{}, false, botchat.ErrStaleVersion
	}
	i, lease, err := readAgentReworkClaim(w, c)
	if err != nil {
		return store.PromptIntent{}, false, err
	}
	key := fmt.Sprintf("rework:%d", i.IntentSeq)
	if prior, err := reworkPrompt(w, c, key); err == nil {
		return prior, false, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.PromptIntent{}, false, err
	}
	if i.State != store.BotReworkPreparing {
		return store.PromptIntent{}, false, botchat.ErrStaleVersion
	}
	if l.authorize == nil {
		return store.PromptIntent{}, false, botchat.ErrDenied
	}
	auth, err := l.authorize(ctx, w, i, botchat.StageStart)
	if err != nil {
		return store.PromptIntent{}, false, err
	}
	a := auth.Agent
	now := time.Now()
	if !matchReworkAuthority(auth, i, c, lease, now) || a.State != "ended" || a.RuntimeEpoch != c.PreviousEpoch || a.Version != i.ExpectedAgentVersion {
		return store.PromptIntent{}, false, botchat.ErrStaleVersion
	}
	cp, err := w.CopyLease(i.CopyID)
	if err != nil {
		return store.PromptIntent{}, false, err
	}
	if cp.State != "retained" || cp.Mode != store.CopyIsolatedRW || cp.Version != i.ExpectedCopyVersion || cp.RuntimeEpoch != i.SourceEpoch ||
		cp.CandidateRev != i.SourceRev || cp.CheckpointSeq != i.SourceCheckpointSeq || cp.DirectoryEpoch != i.DirectoryEpoch || cp.AgentID != i.AgentID {
		return store.PromptIntent{}, false, botchat.ErrStaleVersion
	}
	cp.State, cp.RuntimeEpoch, cp.CandidateRev, cp.SourceBaseOID, cp.BaseManifestDigest = "active", i.RuntimeEpoch, i.NextRev, i.TargetOID, proof.BaseManifestDigest
	if err := w.PutCopyLease(cp, cp.Version); err != nil {
		return store.PromptIntent{}, false, err
	}
	a.State, a.RuntimeEpoch = "running", i.RuntimeEpoch
	if err := w.PutAgent(a, a.Version); err != nil {
		return store.PromptIntent{}, false, err
	}
	liveCopy, err := w.CopyLease(cp.ID)
	if err != nil {
		return store.PromptIntent{}, false, err
	}
	if liveCopy.CheckpointSeq != 0 {
		return store.PromptIntent{}, false, botchat.ErrStaleVersion
	}
	if _, err := w.AdvanceBotRework(i.TaskID, i.IntentSeq, i.Version, store.BotReworkRunning, proof.EvidenceID, now.UnixMilli()); err != nil {
		return store.PromptIntent{}, false, err
	}
	p, err := w.BeginAgentPrompt(store.PromptIntent{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation, Key: key, Kind: "rework",
		IntentHash: fmt.Sprintf("%x", sha256.Sum256([]byte(i.Instruction)))})
	return p, err == nil, err
}
