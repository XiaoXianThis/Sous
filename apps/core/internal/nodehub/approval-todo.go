package nodehub

import (
	"context"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// appendApprovalEvent keeps the approval projection and the user's todo in
// the same commit. Run pauses and endings expire pending approvals in Store.
func (h *Hub) appendApprovalEvent(ctx context.Context, ev event.Event) error {
	switch ev.Type {
	case event.ApprovalRequested, event.ApprovalEscalated, event.RunPaused, event.RunEnded:
		_, err := h.log.Write(ctx, func(w *store.Writer) error { return h.writeApprovalEvent(ctx, w, ev) })
		return err
	default:
		_, err := h.log.Append(ctx, ev)
		return err
	}
}

func (h *Hub) writeApprovalEvent(ctx context.Context, w *store.Writer, ev event.Event) error {
	if _, err := w.Append(ev); err != nil {
		return err
	}
	if !h.log.Store.BotChatEnabled() {
		return nil
	}
	r := botchat.Router{}
	switch ev.Type {
	case event.ApprovalRequested:
		var p event.ApprovalRequestedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return r.SyncApprovalTodo(ctx, w, p.ApprovalID)
	case event.ApprovalDecided:
		var p event.ApprovalDecidedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return r.SyncApprovalTodo(ctx, w, p.ApprovalID)
	case event.ApprovalEscalated:
		var p event.ApprovalEscalatedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return r.SyncApprovalTodo(ctx, w, p.ApprovalID)
	case event.RunPaused, event.RunEnded:
		rows, err := w.Tx().QueryContext(ctx, `SELECT a.id FROM approvals a JOIN bot_todos b ON b.source_id=a.id
			WHERE a.run_id=? AND a.status='expired' AND b.kind='access' AND b.closed_at=0 ORDER BY a.id`, ev.RunID)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if err := r.SyncApprovalTodo(ctx, w, id); err != nil {
				return err
			}
		}
	}
	return nil
}
