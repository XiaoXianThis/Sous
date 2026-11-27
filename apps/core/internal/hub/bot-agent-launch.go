package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentLaunchPlan struct {
	TaskID, BotID, ProjectID, DelegationID string
	HelperID, Version, DirectoryEpoch      string
	Pool                                   store.PoolBinding
	Copy                                   localrun.AgentCopySpec
	ReviewInput                            autowork.ReviewInput
}

// Seal the initial identity after lease acquisition, before constructing any
// host runner. The scheduler verifies all three written facts after this hook.
func sealAgentLaunch(ctx context.Context, w *store.Writer, claim autowork.AgentClaim, p agentLaunchPlan) (out autowork.AgentInterruption, err error) {
	lease, err := w.ResourceLease(claim.Lease.ID)
	if err != nil {
		return out, err
	}
	if lease.AgentID != "" || lease.TaskID != p.TaskID || lease.BotID != p.BotID || lease.ProjectID != p.ProjectID || lease.Pool != p.Pool ||
		lease.Kind != store.WorkExecution || lease.State != "active" || p.Copy.PhysicalKey == "" || p.Copy.Agent == "" || p.DirectoryEpoch == "" {
		return out, store.ErrBotConflict
	}
	d, err := w.BotDelegation(p.DelegationID)
	if err != nil {
		return out, err
	}
	if d.BotID != p.BotID || d.ProjectID != p.ProjectID || d.Issuer != "bot:"+p.BotID || d.Assignee != "helper:"+p.HelperID ||
		d.State != string(botchat.DelegationActive) || d.ExpiresAt <= time.Now().UnixMilli() {
		return out, botchat.ErrDenied
	}
	main, err := w.BotMainConversation(p.BotID)
	if err != nil {
		return out, err
	}
	var title string
	if err := w.Tx().QueryRowContext(ctx, `SELECT title FROM auto_work WHERE id=? AND bot_id=? AND project_id=? AND helper=? AND execution_protocol=?`,
		p.TaskID, p.BotID, p.ProjectID, p.HelperID, store.BotAgentWorkProtocol).Scan(&title); err != nil {
		return out, err
	}
	threadID, conversationID := ids.New(), ids.New()
	if _, err := w.Append(event.New(event.ThreadCreated, event.ActorSystem, threadID, event.ThreadCreatedPayload{
		Title: title, Kind: event.KindBotAgent, ProjectID: p.ProjectID, ParentThreadID: main.ThreadID})); err != nil {
		return out, err
	}
	if _, err := w.Append(event.New(event.BotConversationPut, event.ActorSystem, threadID, event.BotConversationPutPayload{
		ConversationID: conversationID, BotID: p.BotID, Kind: "agent", ParentID: main.ID, SubjectID: p.TaskID,
		Members: []string{"user", "bot:" + p.BotID, "agent:" + p.Copy.Agent}})); err != nil {
		return out, err
	}
	copyID := ids.New()
	if err := w.PutCopyLease(store.CopyLease{ID: copyID, TaskID: p.TaskID, AgentID: p.Copy.Agent, ProjectID: p.ProjectID,
		PhysicalKey: p.Copy.PhysicalKey, DirectoryEpoch: p.DirectoryEpoch, Mode: store.CopyMode(p.Copy.Mode), State: "reserved",
		TargetRef: p.Copy.TargetRef, SourceBaseOID: p.Copy.BaseOID, RuntimeEpoch: lease.RuntimeEpoch, CandidateRev: 1}, 0); err != nil {
		return out, err
	}
	a := store.AgentRef{ID: p.Copy.Agent, TaskID: p.TaskID, BotID: p.BotID, ProjectID: p.ProjectID, ConversationID: conversationID,
		DelegationID: p.DelegationID, HelperID: p.HelperID, AdapterVersion: p.Version, Pool: p.Pool, CopyID: copyID,
		RuntimeEpoch: lease.RuntimeEpoch, State: "starting"}
	if err := w.PutAgent(a, 0); err != nil {
		return out, err
	}
	out.Seq, err = w.SealAgentLaunch(a.ID, a.RuntimeEpoch)
	if err == nil {
		out.Ref, err = w.Agent(a.ID)
	}
	return out, err
}

// checkInitialAgentLaunch is shared by the runner start, the session_start
// send, and the ready observation. A reservation alone is not authority.
func checkInitialAgentLaunch(ctx context.Context, w *store.Writer, bridge *autowork.BotBridge,
	claim autowork.AgentClaim, plan agentLaunchPlan) (store.CopyLease, error) {
	var copy store.CopyLease
	if claim.Launch == nil || claim.Continuation != nil || claim.ResumingQuota {
		return copy, store.ErrBotConflict
	}
	lease, err := w.ResourceLease(claim.Lease.ID)
	if err != nil {
		return copy, err
	}
	if lease != claim.Lease || lease.State != "active" || lease.Kind != store.WorkExecution || lease.Pool != plan.Pool {
		return copy, store.ErrBotConflict
	}
	pool, err := w.QuotaPool(lease.Pool.PoolID)
	if err != nil {
		return copy, err
	}
	if pool.Binding != lease.Pool {
		return copy, store.ErrBotConflict
	}
	if plan.ReviewInput.TaskID != "" {
		if err := plan.ReviewInput.Check(ctx, w); err != nil {
			return copy, err
		}
	}
	a, err := bridge.AuthorizeAgentJob(ctx, w, lease.TaskID, autowork.AgentJobLaunch)
	if err != nil {
		return copy, err
	}
	ref := claim.Launch.Ref
	if a.Agent != ref || a.Directory != plan.Copy.Source || a.Identity != plan.Copy.SourceIdentity || a.Epoch != plan.DirectoryEpoch || !a.ExpiresAt.After(time.Now()) {
		return copy, botchat.ErrDenied
	}
	copy, err = w.CopyLease(ref.CopyID)
	if err != nil {
		return copy, err
	}
	if copy.State != "reserved" || copy.AgentID != ref.ID || copy.TaskID != ref.TaskID || copy.ProjectID != ref.ProjectID ||
		copy.RuntimeEpoch != ref.RuntimeEpoch || copy.DirectoryEpoch != plan.DirectoryEpoch || copy.PhysicalKey != plan.Copy.PhysicalKey ||
		string(copy.Mode) != string(plan.Copy.Mode) || copy.TargetRef != plan.Copy.TargetRef || copy.SourceBaseOID != plan.Copy.BaseOID {
		return copy, store.ErrBotConflict
	}
	return copy, nil
}

// openInitialAgent starts only a committed launch, then binds the real ready
// and baseline receipts in one writer. On failure the caller still owns any
// returned process and must fence it before settling the lease.
func (r agentRunner) openInitialAgent(ctx context.Context, router *botchat.Router, a agentAuthority,
	claim autowork.AgentClaim, plan agentLaunchPlan, model DesktopAgentModel, verify string) (*agentRunnerProcess, *agentSession, error) {
	if claim.Launch == nil || model.Model.Provider == nil || !matchesDesktopPool(model, plan.Pool) {
		return nil, nil, store.ErrBotConflict
	}
	ref := claim.Launch.Ref
	if _, ok := qualifiedAgentProfile(a.profile, ref.HelperID, ref.AdapterVersion); !ok {
		return nil, nil, botchat.ErrDenied
	}
	admit := func(effect func() error) error {
		_, err := router.Log.Write(ctx, func(w *store.Writer) error {
			if _, err := checkInitialAgentLaunch(ctx, w, a.bridge, claim, plan); err != nil {
				return err
			}
			return effect()
		})
		return err
	}
	attempt := fmt.Sprintf("%s-%d-launch", ref.ID, ref.RuntimeEpoch)
	quota := agentQuotaBinding(ref, claim.Lease.ID)
	quota.SessionIncarnation = 1 // exact first-ready incarnation, checked below
	proc, err := r.start(ctx, plan.Copy, "", verify, attempt, admit, &quota)
	if err != nil {
		return proc, nil, err
	}
	ready, err := proc.open(ctx, ref.HelperID, ref.AdapterVersion, model.Model.ID, "", admit)
	if err != nil {
		return proc, nil, err
	}
	if ready.Code != "" || ready.SessionID == "" || ready.Loaded {
		return proc, nil, errors.New("agent session did not start")
	}
	var observed agentBaselineReceipt
	if err := proc.receipt("copy-ready.json", &observed); err != nil {
		return proc, nil, err
	}
	if observed.ManifestDigest == "" || observed.PhysicalKey != plan.Copy.PhysicalKey || observed.TargetRef != plan.Copy.TargetRef || observed.BaseOID != plan.Copy.BaseOID {
		return proc, nil, localrun.ErrAgentCopyPinDrift
	}
	seed := agentCheckpointReceipt{ManifestDigest: observed.ManifestDigest}
	if plan.Copy.ConflictInputOID != "" {
		if err := proc.receipt("copy-seeded.json", &seed); err != nil || seed.ManifestDigest == "" {
			return proc, nil, errors.Join(localrun.ErrAgentCopyPinDrift, err)
		}
	}
	var opened store.AgentRef
	_, err = router.Log.Write(ctx, func(w *store.Writer) error {
		copy, err := checkInitialAgentLaunch(ctx, w, a.bridge, claim, plan)
		if err != nil {
			return err
		}
		copy.State, copy.BaseManifestDigest = "ready", observed.ManifestDigest
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		if _, err := w.RecordCheckpoint(store.Checkpoint{CopyID: copy.ID, RuntimeEpoch: copy.RuntimeEpoch, CandidateRev: copy.CandidateRev,
			ManifestDigest: seed.ManifestDigest, Paths: seed.Paths, ObservedAt: time.Now().UnixMilli()}); err != nil {
			return err
		}
		ref.ACPSessionID, ref.SessionIncarnation, ref.State = ready.SessionID, 1, "ready"
		if err := w.PutAgent(ref, ref.Version); err != nil {
			return err
		}
		opened, err = w.Agent(ref.ID)
		return err
	})
	if err != nil {
		return proc, nil, err
	}
	return proc, newAgentSession(proc.peer, router, opened, claim.Lease.ID), nil
}

func matchesDesktopPool(model DesktopAgentModel, pin store.PoolBinding) bool {
	return pin.PoolID != "" && (store.PoolBinding{
		Source: pin.Source, SourceRef: pin.SourceRef, BindingRevision: pin.BindingRevision,
	}) == model.PoolBinding()
}

func leaseRows(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM bot_work_leases WHERE state<>'released' ORDER BY acquired_seq,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func activeAgentLeases(ctx context.Context, w *store.Writer) ([]store.ResourceLease, error) {
	ids, err := leaseRows(ctx, w.Tx())
	if err != nil {
		return nil, err
	}
	leases := make([]store.ResourceLease, 0, len(ids))
	for _, id := range ids {
		l, err := w.ResourceLease(id)
		if err != nil {
			return nil, err
		}
		leases = append(leases, l)
	}
	return leases, nil
}
