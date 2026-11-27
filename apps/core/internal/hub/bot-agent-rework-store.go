package hub

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// agentReworkLoadProof is the Hub adapter's verified result, not the Guest's
// self-attestation. The adapter matches mount evidence to the exact prepared
// tree/work identity and independently checks the original ACP load response.
type agentReworkLoadProof struct {
	Preparation                               agentReworkPreparation
	SessionID, BaseManifestDigest, EvidenceID string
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

// activateAgentReworkPrompt is called from the ReservePrompt writer AFTER a
// verified original session/load. The writer must roll back on any error. An
// already reserved prompt must be observed rather than dispatched by a retry.
func activateAgentReworkPrompt(ctx context.Context, w *store.Writer, bridge *autowork.BotBridge, c agentReworkClaim, proof agentReworkLoadProof) (store.PromptIntent, bool, error) {
	if !proof.Preparation.matches(c) || proof.SessionID != c.SessionID || proof.EvidenceID == "" || proof.BaseManifestDigest != proof.Preparation.BaseManifest {
		return store.PromptIntent{}, false, botchat.ErrStaleVersion
	}
	i, l, err := readAgentReworkClaim(w, c)
	if err != nil {
		return store.PromptIntent{}, false, err
	}
	key := fmt.Sprintf("rework:%d", i.IntentSeq)
	if prior, err := w.AgentPromptByKey(i.AgentID, key); err == nil {
		if prior.RuntimeEpoch != i.RuntimeEpoch || prior.SessionIncarnation != i.SessionIncarnation || prior.Kind != "rework" {
			return store.PromptIntent{}, false, botchat.ErrStaleVersion
		}
		return prior, false, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.PromptIntent{}, false, err
	}
	if i.State != store.BotReworkPreparing {
		return store.PromptIntent{}, false, botchat.ErrStaleVersion
	}
	auth, err := bridge.ReworkAuthority(ctx, w, i, botchat.StageStart)
	if err != nil {
		return store.PromptIntent{}, false, err
	}
	a := auth.Agent
	now := time.Now()
	if auth.Identity != c.DirectoryIdentity || auth.Epoch != c.DirectoryEpoch || !auth.ExpiresAt.Equal(c.Deadline) || !c.Deadline.After(now) ||
		a.State != "ended" || a.ACPSessionID != c.SessionID || a.RuntimeEpoch != c.PreviousEpoch || a.Version != i.ExpectedAgentVersion || a.Pool != l.Pool {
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
