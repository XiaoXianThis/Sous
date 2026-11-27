package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
)

var errReworkPromptUnknown = errors.New("rework prompt disposition is unknown; reconcile without sending")

// agentReworkClaim is an internal adapter shape, not the A1 storage record.
// The scheduler must claim it in a writer before entering this executor.
type agentReworkClaim struct {
	IntentSeq, NextRev, PreviousEpoch, Epoch, Incarnation          int64
	Pin                                                            autowork.ReworkSourcePin
	AgentID, SessionID, LeaseID, DirectoryIdentity, DirectoryEpoch string
	ScopeDigest, Instruction                                       string
	Deadline                                                       time.Time
	Combination                                                    autowork.ReworkCombination
}

type agentReworkPreparation struct {
	IntentSeq, NextRev, Epoch, Seq                                  int64
	CopyID, LeaseID, DirectoryIdentity, DirectoryEpoch, ScopeDigest string
	BaseOID, BaseManifest, RetainedOID, RetainedManifest            string
}

func (p agentReworkPreparation) matches(c agentReworkClaim) bool {
	return p.Seq > 0 && p.IntentSeq == c.IntentSeq && p.NextRev == c.NextRev && p.Epoch == c.Epoch && p.CopyID == c.Pin.CopyID &&
		p.LeaseID == c.LeaseID && p.DirectoryIdentity == c.DirectoryIdentity && p.DirectoryEpoch == c.DirectoryEpoch && p.ScopeDigest == c.ScopeDigest &&
		p.BaseOID == c.Pin.TargetOID && p.BaseManifest != "" && p.RetainedOID == c.Pin.CandidateOID && p.RetainedManifest == c.Pin.ManifestDigest
}

type agentReworkStage string

const (
	reworkPrepare  agentReworkStage = "prepare"
	reworkLoad     agentReworkStage = "mount_load"
	reworkSend     agentReworkStage = "reserve_prompt"
	reworkDispatch agentReworkStage = "dispatch_prompt"
	reworkCollect  agentReworkStage = "collect"
)

type agentReworkDrain struct {
	IntentSeq, Epoch, Incarnation, DrainSeq int64
	AgentID, SessionID, LeaseID             string
}

type agentReworkPromptState uint8

const (
	reworkPromptAbsent agentReworkPromptState = iota + 1
	reworkPromptReserved
	reworkPromptDrained
)

// agentReworkLedger methods must use durable writer transactions. Check checks
// the actual task, current lead, original grant, deadline, directory, source
// pin and live lease/generation for the stage. PromptState is observation
// only; ReservePrompt CASes once against the checked stage and pin. A reserved
// result requiring recovery must never be treated as a fresh send permission.
type agentReworkLedger interface {
	Check(context.Context, agentReworkClaim, agentReworkStage) error
	PromptState(context.Context, agentReworkClaim, string) (agentReworkPromptState, error)
	ReservePrompt(context.Context, agentReworkClaim, agentReworkLoadProof) (fresh bool, err error)
	RecordDrain(context.Context, agentReworkClaim, agentReworkDrain) error
}

type agentReworkSession interface {
	LoadProof() agentReworkLoadProof
	Prompt(context.Context, string, string) (agentReworkDrain, error)
	Close() error
}

type agentReworkRunner interface {
	// Prepare proves the prior artifacts/checkpoint were retained and the new
	// baseline was staged. It reconciles interrupted preparation under the
	// host lock; it must not mount from an unproven preparation.
	Prepare(context.Context, agentReworkClaim) (agentReworkPreparation, error)
	// Load mounts only the matching sealed preparation with the live lease and
	// attaches to the original ACP session. No session/new fallback exists.
	Load(context.Context, agentReworkClaim, agentReworkPreparation) (agentReworkSession, error)
}

// runAgentRework is unregistered until the product provides the exact
// qualified combination, A1 ledger adapter and A3 preparation adapter.
func runAgentRework(ctx context.Context, c agentReworkClaim, ledger agentReworkLedger, runner agentReworkRunner, qualified func(autowork.ReworkCombination) bool) error {
	if ledger == nil || runner == nil || qualified == nil || !c.Combination.Complete() || !qualified(c.Combination) ||
		c.IntentSeq <= 0 || c.Pin.Revision <= 0 || c.NextRev <= c.Pin.Revision || c.NextRev != c.Pin.Revision+1 ||
		c.PreviousEpoch <= 0 || c.Epoch <= c.PreviousEpoch || c.Incarnation <= 0 || c.AgentID == "" || c.SessionID == "" || c.LeaseID == "" ||
		c.DirectoryIdentity == "" || c.DirectoryEpoch == "" || c.ScopeDigest == "" || c.Pin.CopyID == "" || c.Pin.TargetOID == "" ||
		c.Pin.CandidateOID == "" || c.Pin.ManifestDigest == "" || !c.Deadline.After(time.Now()) || strings.TrimSpace(c.Instruction) == "" {
		return botchat.ErrDenied
	}
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	check := func(stage agentReworkStage) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return ledger.Check(ctx, c, stage)
	}
	key := fmt.Sprintf("rework:%d", c.IntentSeq)
	state, err := ledger.PromptState(ctx, c, key)
	if err != nil {
		return err
	}
	switch state {
	case reworkPromptDrained:
		return nil
	case reworkPromptAbsent:
		// Only an absent prompt can proceed to preparation and reservation.
	default:
		return errReworkPromptUnknown
	}
	if err := check(reworkPrepare); err != nil {
		return err
	}
	prep, err := runner.Prepare(ctx, c)
	if err != nil {
		return err
	}
	if !prep.matches(c) {
		return botchat.ErrStaleVersion
	}
	if err := check(reworkLoad); err != nil {
		return err
	}
	session, err := runner.Load(ctx, c, prep)
	if err != nil {
		return err
	}
	if session == nil {
		return botchat.ErrDenied
	}
	defer session.Close()
	proof := session.LoadProof()
	if proof.Preparation != prep || !proof.matches(c) {
		return botchat.ErrStaleVersion
	}
	if err := check(reworkSend); err != nil {
		return err
	}
	fresh, err := ledger.ReservePrompt(ctx, c, proof)
	if err != nil {
		return err
	}
	if !fresh {
		return errReworkPromptUnknown
	}
	if err := check(reworkDispatch); err != nil {
		return errors.Join(errReworkPromptUnknown, err)
	}
	drain, err := session.Prompt(ctx, key, c.Instruction)
	if err != nil {
		return errors.Join(errReworkPromptUnknown, err)
	}
	if drain.IntentSeq != c.IntentSeq || drain.Epoch != c.Epoch || drain.Incarnation != c.Incarnation || drain.DrainSeq <= 0 ||
		drain.AgentID != c.AgentID || drain.SessionID != c.SessionID || drain.LeaseID != c.LeaseID {
		return errors.Join(errReworkPromptUnknown, botchat.ErrStaleVersion)
	}
	if err := check(reworkCollect); err != nil {
		return err
	}
	return ledger.RecordDrain(ctx, c, drain)
}
