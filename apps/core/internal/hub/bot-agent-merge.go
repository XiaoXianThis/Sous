package hub

import (
	"context"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentMergeStore struct{ log *eventlog.Log }

func (d agentMergeStore) ReadMergeQueue(ctx context.Context, project string) (out autowork.DeliveryQueueView, err error) {
	// Use the same trusted snapshot for the queue, copy and approval pins.
	_, err = d.log.Write(ctx, func(w *store.Writer) error {
		q, err := w.MergeQueue(project)
		if err != nil {
			return err
		}
		view, err := autowork.DeliveryQueueFromStore(q, w.CopyLease)
		if err != nil {
			return err
		}
		for n := range view.Entries {
			e := &view.Entries[n]
			intent, err := w.LatestManualMergeIntent(e.TaskID, e.Revision)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if intent.ProjectID != e.ProjectID || intent.TaskID != e.TaskID || intent.RuntimeEpoch != e.RuntimeEpoch || intent.Revision != e.Revision {
				return store.ErrBotConflict
			}
			if intent.Version <= e.ManualReviewAfter {
				continue
			}
			// A manual intent uses the approval ID, but an intent is not an
			// approval. Never reinterpret a missing approval as automatic.
			e.ManualApprovalID = intent.ID
			approval, err := w.ManualMergeApproval(intent.ID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			e.ManualApprovalTargetOID = approval.TargetOID
			e.ManualApprovalTreeOID, e.ManualApprovalManifestDigest = approval.CandidateTreeOID, approval.ManifestDigest
		}
		out = view
		return nil
	})
	return out, err
}

func (d agentMergeStore) ReplayDeliveryOrder(ctx context.Context, s autowork.DeliveryOrderStep) (autowork.OrderDeliveryResult, bool, error) {
	out, found, err := d.log.Store.ReplayMergeOrder(ctx, autowork.StoreMergeOrderStep(s))
	return autowork.OrderDeliveryResult{QueueVersion: out.QueueVersion, MergeState: out.MergeState}, found, err
}

func (d agentMergeStore) WriteMergeQueue(ctx context.Context, project string, expected int64, change autowork.DeliveryQueueChange) (version int64, err error) {
	_, err = d.log.Write(ctx, func(w *store.Writer) error {
		var recipients []store.AgentRef
		if change.Notice != nil && change.Notice.Kind == "merged" {
			var err error
			recipients, err = projectMergeRecipients(ctx, w, project)
			if err != nil {
				return err
			}
		}
		var err error
		version, err = autowork.WriteDeliveryProjection(w, project, expected, change, recipients)
		return err
	})
	return version, err
}

func projectMergeRecipients(ctx context.Context, w *store.Writer, project string) ([]store.AgentRef, error) {
	rows, err := w.Tx().QueryContext(ctx, `SELECT a.id FROM bot_agent_sessions a JOIN auto_work x ON x.id=a.task_id
	 WHERE x.project_id=? AND x.execution_protocol=? AND json_extract(a.record,'$.State') IN ('ready','running','idle','waiting_quota','waiting_answer')
	 ORDER BY a.id`, project, store.BotAgentWorkProtocol)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var refs []store.AgentRef
	for _, id := range ids {
		a, err := w.Agent(id)
		if err != nil {
			return nil, err
		}
		if a.ProjectID == project && a.ACPSessionID != "" {
			refs = append(refs, a)
		}
	}
	return refs, nil
}
