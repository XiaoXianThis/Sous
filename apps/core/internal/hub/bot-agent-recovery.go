package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentRecovery struct {
	runtime   *desktopAgentRuntime
	admission autowork.RecoveryAdmission
	work      agentQueuedWork
	model     DesktopAgentModel
	spec      localrun.AgentCopySpec
	worker    *agentWorker
	process   *agentRunnerProcess
}

func (h *agentRecovery) claim() autowork.AgentClaim {
	return autowork.AgentClaim{Lease: h.admission.Lease, ThrottleEpoch: h.admission.ThrottleEpoch}
}

func (h *agentRecovery) InspectRecovery(ctx context.Context, i autowork.AgentInterruption) (out autowork.RecoverySnapshot, err error) {
	r := h.runtime
	q := r.queue
	a := i.Ref
	copy := h.admission.Copy
	_, err = q.log.Write(ctx, func(w *store.Writer) error {
		if _, err := r.authorizeRecovery(ctx, w, h.admission); err != nil {
			return err
		}
		dir, err := q.authority.bridge.AuthorizeAgentJob(ctx, w, a.TaskID, autowork.AgentJobRecover)
		if err != nil {
			return err
		}
		h.spec = agentFenceSpec(copy)
		h.spec.Source, h.spec.SourceIdentity = dir.Directory, dir.Identity
		h.work, err = readAgentWorkBrief(ctx, w.Tx(), a.TaskID)
		return err
	})
	if err != nil {
		return out, err
	}
	profile, ok := qualifiedAgentProfile(q.authority.profile, a.HelperID, a.AdapterVersion)
	if !ok {
		return out, autowork.ErrRecoveryUncertain
	}
	h.model, ok = q.models(h.work.identity, a.HelperID)
	if !ok || h.model.Model.Provider == nil || !matchesDesktopPool(h.model, a.Pool) {
		return out, autowork.ErrRecoveryUncertain
	}
	fence, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = q.runner.fence(fence, agentFenceSpec(copy), copy.BaseManifestDigest)
	cancel()
	if err != nil {
		return out, err
	}
	out.Checkpoint, err = q.log.Store.LatestCheckpoint(ctx, copy.ID)
	if err != nil {
		return out, err
	}
	probe, stop := context.WithTimeout(ctx, 15*time.Second)
	observed, err := q.runner.checkpoint(probe, h.spec, copy.BaseManifestDigest)
	stop()
	if err != nil || observed.ManifestDigest != out.Checkpoint.ManifestDigest || !slices.Equal(observed.Paths, out.Checkpoint.Paths) ||
		out.Checkpoint.CopyID != copy.ID || out.Checkpoint.CandidateRev != copy.CandidateRev || out.Checkpoint.Seq != copy.CheckpointSeq {
		return out, errors.Join(autowork.ErrRecoveryUncertain, err)
	}
	out.Process, out.Load, out.Task = autowork.RecoveryDrained, autowork.RecoveryLoadUnavailable, h.work.brief
	if profile.Load {
		out.Load = autowork.RecoveryLoadVerified
	}
	out.Summary, err = q.log.Store.LatestAgentSummary(ctx, a.ConversationID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return out, err
	}
	_, err = q.log.Write(ctx, func(w *store.Writer) error {
		if _, err := r.authorizeRecovery(ctx, w, h.admission); err != nil {
			return err
		}
		if in, err := w.AgentInterrupt(a.ID, 0); err == nil {
			if err := w.ReconcileAgentInterrupt(in, a.RuntimeEpoch, fmt.Sprintf("recovery-vm-fence:%s:%d", a.ID, a.RuntimeEpoch)); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var uncertain bool
		if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_deliveries WHERE agent_id=? AND claim_state='uncertain')`, a.ID).Scan(&uncertain); err != nil {
			return err
		}
		if uncertain {
			return autowork.ErrRecoveryUncertain
		}
		child, err := w.Conversation(a.ConversationID)
		if err != nil || child.Kind != "agent" || child.BotID != a.BotID || child.SubjectID != a.TaskID || child.ArchivedAt != 0 {
			return errors.Join(autowork.ErrRecoveryUncertain, err)
		}
		inbox, err := autowork.ReadRecoveryInbox(ctx, w, i, 32)
		if err != nil || inbox.MorePending {
			return errors.Join(autowork.ErrRecoveryUncertain, err)
		}
		// Old read/replied receipts are not inputs, even on a complete page.
		// A ㉓ records the loss independently of this bounded history read.
		out.Messages, err = readRecoveryMessages(ctx, w, a, inbox.Pending)
		if err != nil {
			return err
		}
		out.OpenAsks, err = readRecoveryAsks(ctx, w.Tx(), a)
		return err
	})
	return out, err
}

func readRecoveryMessages(ctx context.Context, w *store.Writer, a store.AgentRef, pending []store.AgentDelivery) ([]autowork.RecoveryMessage, error) {
	recipient := "agent:" + a.ID
	var messages []autowork.RecoveryMessage
	for _, d := range pending {
		// Check the original route before resolving any body. Job authority and
		// pending eligibility were checked in this same writer.
		var seq int64
		var instruction bool
		err := w.Tx().QueryRowContext(ctx, `SELECT i.message_seq,i.authority='instruction' FROM bot_inbox i
		 JOIN bot_messages b ON b.id=i.message_id AND b.message_seq=i.message_seq
		 WHERE i.message_id=? AND i.recipient=? AND i.copy=0 AND b.conversation_id=? AND b.kind<>'stop'`,
			d.MessageID, recipient, a.ConversationID).Scan(&seq, &instruction)
		if err != nil {
			return nil, errors.Join(autowork.ErrRecoveryUncertain, err)
		}
		m, err := w.ResolveMessage(a.ConversationID, d.MessageID)
		if err != nil || m.Seq != seq {
			return nil, errors.Join(autowork.ErrRecoveryUncertain, err)
		}
		messages = append(messages, autowork.RecoveryMessage{ID: m.ID, Seq: m.Seq, ConversationID: a.ConversationID,
			ProjectID: a.ProjectID, Recipient: recipient, From: m.From, Kind: m.BotKind, Body: m.Content, ReplyToID: m.ReplyToID,
			Replayed: d.Replayed, LiveInstruction: instruction})
	}
	return messages, nil
}

func readRecoveryAsks(ctx context.Context, tx *sql.Tx, a store.AgentRef) ([]autowork.RecoveryAsk, error) {
	rows, err := tx.QueryContext(ctx, `SELECT q.message_id,q.deadline,m.content FROM bot_agent_asks q
	 JOIN bot_messages b ON b.id=q.message_id AND b.conversation_id=? AND b.origin='agent' AND b.sender=?
	 JOIN messages m ON m.id=b.id AND m.event_seq=b.message_seq
	 WHERE q.agent_id=? AND q.state='open' AND q.deadline>? ORDER BY q.deadline,q.message_id LIMIT 21`,
		a.ConversationID, "agent:"+a.ID, a.ID, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var asks []autowork.RecoveryAsk
	for rows.Next() {
		v := autowork.RecoveryAsk{AgentID: a.ID, ProjectID: a.ProjectID, ConversationID: a.ConversationID}
		if err := rows.Scan(&v.MessageID, &v.Deadline, &v.Question); err != nil {
			return nil, err
		}
		asks = append(asks, v)
	}
	return asks, rows.Err()
}

func (h *agentRecovery) ReconcileRecovery(ctx context.Context, i autowork.AgentInterruption, in store.ResumeIntent) (autowork.RecoveryProgress, error) {
	st := h.runtime.queue.log.Store
	key := fmt.Sprintf("recovery:%s:%d", i.Ref.ID, i.Seq)
	p, err := st.AgentPromptByKey(ctx, i.Ref.ID, key)
	if err != nil {
		return "", err
	}
	var done bool
	err = st.DB().QueryRowContext(ctx, `SELECT state='done' FROM auto_work WHERE id=? AND execution_protocol=?`, i.Ref.TaskID, store.BotAgentWorkProtocol).Scan(&done)
	if err != nil || !done || p.Kind != "recovery" || p.InterruptionSeq != in.InterruptionSeq || p.CreatedEpoch != in.CreatedEpoch || p.State != "done" {
		return "", errors.Join(autowork.ErrRecoveryUncertain, err)
	}
	return autowork.RecoveryDone, nil
}

func (h *agentRecovery) OpenRecoverySession(ctx context.Context, i autowork.AgentInterruption, in store.ResumeIntent,
	mode autowork.RecoverySessionMode) (out store.AgentRef, err error) {
	r := h.runtime
	q := r.queue
	a := i.Ref
	profile, ok := qualifiedAgentProfile(q.authority.profile, a.HelperID, a.AdapterVersion)
	if !ok || h.spec.Agent != a.ID {
		return out, autowork.ErrRecoveryUncertain
	}
	var load string
	switch mode {
	case autowork.RecoveryLoad:
		if !profile.Load || a.ACPSessionID == "" {
			return out, autowork.ErrRecoveryUncertain
		}
		load = a.ACPSessionID
	case autowork.RecoveryBrief:
		if !profile.FreshRecovery {
			return out, autowork.ErrRecoveryUncertain
		}
	default:
		return out, autowork.ErrRecoveryUncertain // No speculative reattach.
	}
	admit := func(effect func() error) error {
		_, err := q.log.Write(ctx, func(w *store.Writer) error {
			if err := h.checkOpen(ctx, w, a, in); err != nil {
				return err
			}
			return effect()
		})
		return err
	}
	attempt := fmt.Sprintf("%s-%d-%s", a.ID, a.RuntimeEpoch, mode)
	start, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	h.process, err = q.runner.start(start, h.spec, h.admission.Copy.BaseManifestDigest, h.work.verify, attempt, admit, nil)
	if err != nil {
		closeAgentProcess(ctx, h.process)
		return out, err
	}
	keep := false
	defer func() {
		if !keep {
			closeAgentProcess(ctx, h.process)
		}
	}()
	ready, err := h.process.open(start, a.HelperID, a.AdapterVersion, h.model.Model.ID, load, admit)
	if err != nil {
		return out, err
	}
	if mode == autowork.RecoveryLoad {
		if err := autowork.CheckRecoveryLoadReady(load, ready); err != nil {
			if errors.Is(err, autowork.ErrRecoveryLoadUnsupported) {
				closeAgentProcess(ctx, h.process)
				if drainErr := q.runner.fence(start, agentFenceSpec(h.admission.Copy), h.admission.Copy.BaseManifestDigest); drainErr != nil {
					return out, autowork.ErrRecoveryUncertain // Not safe to try a replacement.
				}
			}
			return out, err
		}
	} else if ready.Code != "" || ready.Loaded || ready.SessionID == "" || ready.SessionID == a.ACPSessionID {
		return out, autowork.ErrRecoveryUncertain
	}
	var baseline agentBaselineReceipt
	if err := h.process.receipt("copy-ready.json", &baseline); err != nil {
		return out, err
	}
	if baseline.PhysicalKey != h.spec.PhysicalKey || baseline.TargetRef != h.spec.TargetRef || baseline.BaseOID != h.spec.BaseOID ||
		baseline.ManifestDigest != h.admission.Copy.BaseManifestDigest {
		return out, localrun.ErrAgentCopyPinDrift
	}
	_, err = q.log.Write(ctx, func(w *store.Writer) error {
		if err := h.checkOpen(ctx, w, a, in); err != nil {
			return err
		}
		live, err := w.Agent(a.ID)
		if err != nil {
			return err
		}
		if mode == autowork.RecoveryBrief {
			live.ACPSessionID, live.SessionIncarnation = ready.SessionID, live.SessionIncarnation+1
		}
		if a.SessionIncarnation == 0 {
			live.State = "ready" // A's first-ready rule.
		}
		if err := w.PutAgent(live, live.Version); err != nil {
			return err
		}
		out, err = w.Agent(a.ID)
		return err
	})
	if err != nil {
		return out, err
	}
	actor := newAgentSession(h.process.peer, r.router, out, h.admission.Lease.ID)
	h.worker, err = r.register(ctx, h.process, actor, h.claim(), h.model, h.work)
	keep = err == nil
	return out, err
}

func (h *agentRecovery) checkOpen(ctx context.Context, w *store.Writer, a store.AgentRef, in store.ResumeIntent) error {
	if _, err := h.runtime.authorizeRecovery(ctx, w, h.admission); err != nil {
		return err
	}
	lease, err := w.ResourceLease(h.admission.Lease.ID)
	if err != nil {
		return err
	}
	pool, err := w.QuotaPool(a.Pool.PoolID)
	if err != nil {
		return err
	}
	if lease != h.admission.Lease || lease.State != "active" || lease.Pool != pool.Binding || !matchesDesktopPool(h.model, pool.Binding) {
		return store.ErrBotConflict
	}
	var version int64
	err = w.Tx().QueryRowContext(ctx, `SELECT json_extract(record,'$.Version') FROM bot_agent_recoveries WHERE agent_id=? AND interruption_seq=? AND state='intended'
	 AND json_extract(record,'$.RuntimeEpoch')=? AND json_extract(record,'$.SessionIncarnation')=? AND json_extract(record,'$.IntentHash')=?`,
		a.ID, h.admission.Interruption.Seq, a.RuntimeEpoch, a.SessionIncarnation, in.IntentHash).Scan(&version)
	if err != nil || version != in.Version {
		return errors.Join(store.ErrBotConflict, err)
	}
	return nil
}

func (h *agentRecovery) MarkRecoverySessionLost(ctx context.Context, i autowork.AgentInterruption, in store.ResumeIntent) error {
	return markRecoverySessionLost(ctx, h.runtime.queue.log, i, in)
}

func (h *agentRecovery) ContinueRecovery(ctx context.Context, ref store.AgentRef, in store.ResumeIntent, p autowork.RecoveryPrompt) (autowork.RecoveryProgress, error) {
	if h.worker == nil || h.worker.actor.ref != ref {
		return "", autowork.ErrRecoveryUncertain
	}
	defer h.runtime.unregister(h.worker)
	defer closeAgentProcess(ctx, h.process)
	var intent store.PromptIntent
	var fresh bool
	_, err := h.runtime.queue.log.Write(ctx, func(w *store.Writer) error {
		if _, err := h.runtime.queue.authority.authorize(ctx, w, ref, "prompt"); err != nil {
			return err
		}
		var err error
		intent, fresh, err = autowork.SealRecoveryPrompt(w, ref, in, p)
		return err
	})
	if err == nil {
		err = h.runtime.runPrepared(ctx, h.claim(), h.worker, h.work, intent, fresh, p.Text)
	}
	if err != nil {
		return "", err
	}
	return autowork.RecoveryDone, nil
}

func (h *agentRecovery) BlockRecovery(ctx context.Context, w *store.Writer, _ autowork.AgentInterruption, reason string) error {
	return h.runtime.queue.service.BlockAgentWork(ctx, w, h.admission.Lease, reason)
}
