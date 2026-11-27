package autowork

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

const agentJobRework botchat.AgentAction = "same_task_rework"

type ReworkJobAuthority struct {
	AgentJobAuthority
	ScopeDigest string
}

// ReworkAuthority rechecks the original job's full live authority, using the
// same start/delivery policy as other P3 operations but not their lifecycle
// or launch paths. Callers must also assert the exact rework journal state,
// source pin, phase-specific generation and active lease in this writer.
func (b *BotBridge) ReworkAuthority(ctx context.Context, w *store.Writer, i store.BotReworkIntent, stage botchat.Stage) (ReworkJobAuthority, error) {
	if w == nil || !b.enabled() || !b.s.log.Store.BotAgentsEnabled() ||
		(stage != botchat.StageStart && stage != botchat.StageDelivery) || i.IntentSeq <= 0 {
		return ReworkJobAuthority{}, botchat.ErrDenied
	}
	j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, i.TaskID))
	if err != nil || j.Protocol != store.BotAgentWorkProtocol || j.Kind != "dev" || j.Bot != i.LeadBotID ||
		j.Project != i.ProjectID || j.Delegation != i.DelegationID || j.Epoch != i.DirectoryEpoch {
		return ReworkJobAuthority{}, botchat.ErrDenied
	}
	var out AgentJobAuthority
	if err := b.authorizeJob(ctx, w, j, stage, botchat.OpExecute, false, agentJobRework, &out); err != nil {
		return ReworkJobAuthority{}, err
	}
	if out.Agent.ID != i.AgentID || out.Agent.CopyID != i.CopyID || out.Agent.SessionIncarnation != i.SessionIncarnation {
		return ReworkJobAuthority{}, botchat.ErrStaleVersion
	}
	// Bind the live leaf, including scope and absolute expiry, to the claim
	// in addition to revalidating the policy chain above.
	leaf, err := w.BotDelegation(j.Delegation)
	if err != nil {
		return ReworkJobAuthority{}, err
	}
	raw, err := json.Marshal(leaf)
	if err != nil {
		return ReworkJobAuthority{}, err
	}
	return ReworkJobAuthority{AgentJobAuthority: out, ScopeDigest: fmt.Sprintf("%x", sha256.Sum256(raw))}, nil
}

// ReworkSourcePin identifies one immutable candidate and one host-observed
// target. None of the observed fields are derived from a model reply.
type ReworkSourcePin struct {
	TaskID, ProjectID, CopyID, BranchRef, TargetRef string
	CandidateOID, ManifestDigest, TargetOID         string
	Revision, Version, CheckpointSeq                int64
}

// ReworkInstruction is resolved from a trusted review or owner instruction in
// the admitting writer. A message citation alone is not this evidence.
type ReworkInstruction struct {
	SourceSeq int64
	Kind      string // review_changes or owner_instruction
	Pin       ReworkSourcePin
	Text      string
}

// ReworkCombination is the exact independently qualified session-load path.
// In particular, ordinary P3 recovery's Load qualification is insufficient.
type ReworkCombination struct {
	HostRunner, GuestRunner, Helper, Adapter, CLI, Source, Binding string
}

func (c ReworkCombination) Complete() bool {
	return c.HostRunner != "" && c.GuestRunner != "" && c.Helper != "" && c.Adapter != "" && c.CLI != "" && c.Source != "" && c.Binding != ""
}

// ReworkAdmissionFacts are trusted projections from one writer transaction,
// not a request DTO. The caller must check live turn authority (tool.BotTool)
// and revalidate the original policy chain, directory and execution evidence.
// This component neither grants that authority nor persists any intent.
type ReworkAdmissionFacts struct {
	Turn                                                    tool.BotTurn
	CurrentLead                                             store.Bot
	Candidate                                               store.MergeCandidate
	Copy                                                    store.CopyLease
	Agent                                                   store.AgentRef
	Pin                                                     ReworkSourcePin
	Instruction                                             ReworkInstruction
	Combination                                             ReworkCombination
	JobKind, JobState                                       string
	DelegationID                                            string
	Deadline                                                time.Time // minimum original absolute task/authorization deadline
	OriginalScope                                           botchat.Scope
	RequestedScope                                          botchat.Scope
	DrainSeq, ReleaseSeq                                    int64
	OpenTodo, PendingEffect, PendingControl, AssetsVerified bool
}

// CheckReworkAdmission validates the same-task rework boundary. A nil
// qualification predicate keeps the entry point closed. Identity in a
// model-supplied request must not be passed as Turn or CurrentLead.
func CheckReworkAdmission(now time.Time, expected ReworkSourcePin, f ReworkAdmissionFacts, qualified func(ReworkCombination) bool) error {
	p, c, a, cp := f.Turn.Policy, f.Candidate, f.Agent, f.Copy
	if f.Turn.TurnNo <= 0 || p.Generation <= 0 || p.PermVersion <= 0 || f.Turn.ConversationID == "" ||
		f.CurrentLead.ArchivedAt != 0 || f.CurrentLead.Kind != string(botchat.RoleLead) || p.BotID == "" ||
		p.BotID != f.CurrentLead.ID || p.BotID != a.BotID || p.ProjectID == "" ||
		p.ProjectID != f.CurrentLead.ProjectID || p.ProjectID != c.ProjectID || p.PermVersion != f.CurrentLead.PermVersion ||
		f.JobKind != "dev" || f.JobState != StateDone || a.State != "ended" || cp.State != "retained" || cp.Mode != store.CopyIsolatedRW ||
		f.DelegationID == "" || a.DelegationID != f.DelegationID || !f.Deadline.After(now) ||
		!slices.Contains(f.RequestedScope.Operations, botchat.OpExecute) || !botchat.ScopeWithin(f.RequestedScope, f.OriginalScope) ||
		!f.OpenTodo || f.PendingEffect || f.PendingControl || !f.AssetsVerified || f.DrainSeq <= 0 || f.ReleaseSeq <= 0 ||
		!f.Combination.Complete() || f.Combination.Helper != a.HelperID || f.Combination.Adapter != a.AdapterVersion || qualified == nil || !qualified(f.Combination) {
		return botchat.ErrDenied
	}
	pin := ReworkSourcePin{TaskID: c.TaskID, ProjectID: c.ProjectID, CopyID: c.CopyID, BranchRef: c.BranchRef, TargetRef: c.TargetRef,
		CandidateOID: c.CandidateOID, ManifestDigest: c.ManifestDigest, TargetOID: f.Pin.TargetOID,
		Revision: c.Revision, Version: c.Version, CheckpointSeq: c.SourceCheckpointSeq}
	if pin != expected || pin != f.Pin || pin != f.Instruction.Pin || pin.TaskID == "" || pin.CopyID == "" ||
		pin.Revision <= 0 || pin.Version <= 0 || pin.CheckpointSeq <= 0 || !validGitDeliveryTarget(DeliveryEntry{MergeCandidate: c}) ||
		pin.BranchRef == pin.TargetRef || !validCommit.MatchString(pin.TargetOID) || len(pin.TargetOID) != len(pin.CandidateOID) ||
		len(pin.ManifestDigest) != 64 || !validCommit.MatchString(pin.ManifestDigest) || a.ID == "" || a.ACPSessionID == "" || a.SessionIncarnation <= 0 ||
		a.RuntimeEpoch <= 0 || a.RuntimeEpoch != c.RuntimeEpoch || a.RuntimeEpoch != cp.RuntimeEpoch ||
		a.TaskID != pin.TaskID || a.CopyID != pin.CopyID || a.ProjectID != pin.ProjectID || cp.ID != pin.CopyID ||
		cp.TaskID != pin.TaskID || cp.ProjectID != pin.ProjectID || cp.AgentID != a.ID || cp.CandidateRev != pin.Revision ||
		cp.CheckpointSeq != pin.CheckpointSeq || cp.PhysicalKey == "" || cp.DirectoryEpoch == "" {
		return botchat.ErrStaleVersion
	}
	if f.Instruction.SourceSeq <= 0 || strings.TrimSpace(f.Instruction.Text) == "" {
		return botchat.ErrDenied
	}
	switch f.Instruction.Kind {
	case "review_changes":
		if c.State != MergeBlocked || c.ReviewSeq != f.Instruction.SourceSeq {
			return botchat.ErrDenied
		}
	case "owner_instruction":
		// A1 only journals blocked source candidates with an open change todo.
		if c.State != MergeBlocked {
			return botchat.ErrDenied
		}
	default:
		return botchat.ErrDenied
	}
	return nil
}
