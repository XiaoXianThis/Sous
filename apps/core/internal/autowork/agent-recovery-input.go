package autowork

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// SealRecoveryPrompt writes the actual prompt binding, not the ordinary
// messages prompt. The caller holds the event log writer. A non-fresh result
// is never permission to send, even when the stored turn is still intended.
func SealRecoveryPrompt(w *store.Writer, opened store.AgentRef, in store.ResumeIntent, p RecoveryPrompt) (intent store.PromptIntent, fresh bool, err error) {
	if opened.ID == "" || opened.ID != in.AgentID || opened.ACPSessionID == "" || opened.RuntimeEpoch != in.CreatedEpoch ||
		in.InterruptionSeq <= 0 || in.Version <= 0 || in.IntentHash == "" || p.Text == "" ||
		p.Key != recoveryPromptKey(opened.ID, in.InterruptionSeq) || p.Through != in.SummarySeq || !slices.Equal(p.Inputs, in.InputIDs) {
		return intent, false, store.ErrBotConflict
	}
	switch p.Mode {
	case RecoveryLoad, RecoveryReattach:
		if in.Strategy != string(RecoveryLoad) || opened.SessionIncarnation <= 0 || opened.SessionIncarnation != in.SessionIncarnation {
			return intent, false, store.ErrBotConflict
		}
	case RecoveryBrief:
		if opened.SessionIncarnation <= 0 || opened.SessionIncarnation-1 != in.SessionIncarnation {
			return intent, false, store.ErrBotConflict
		}
	default:
		return intent, false, store.ErrBotConflict
	}
	live, err := w.Agent(opened.ID)
	if err != nil {
		return intent, false, err
	}
	// Versions/state may change as the runtime records ready or progress; the
	// ACP binding, logical owner, and copy must still be the same.
	opened.Version, opened.State = live.Version, live.State
	if live != opened {
		return intent, false, store.ErrBotConflict
	}
	_, err = w.AgentPromptByKey(opened.ID, p.Key)
	fresh = errors.Is(err, store.ErrNotFound)
	if err != nil && !fresh {
		return intent, false, err
	}
	// Compare with the durable claim, not only the caller's copy of it. The
	// immutable fields must still match on replay, but progress may have
	// advanced the claim version since the original prompt was sealed.
	var record string
	if err := w.Tx().QueryRow(`SELECT record FROM bot_agent_recoveries WHERE agent_id=? AND interruption_seq=?`,
		opened.ID, in.InterruptionSeq).Scan(&record); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = store.ErrBotConflict
		}
		return intent, false, err
	}
	var saved store.ResumeIntent
	if err := json.Unmarshal([]byte(record), &saved); err != nil {
		return intent, false, err
	}
	if saved.CreatedEpoch == 0 {
		saved.CreatedEpoch = saved.RuntimeEpoch
	}
	if !slices.Equal(saved.InputIDs, in.InputIDs) {
		return intent, false, store.ErrBotConflict
	}
	if fresh && (saved.State != "intended" || saved.Version != in.Version) {
		return intent, false, store.ErrBotConflict
	}
	if saved.AgentID != in.AgentID || saved.InterruptionSeq != in.InterruptionSeq || saved.CreatedEpoch != in.CreatedEpoch ||
		saved.RuntimeEpoch != in.RuntimeEpoch || saved.SessionIncarnation != in.SessionIncarnation || saved.Strategy != in.Strategy ||
		saved.IntentHash != in.IntentHash || saved.SummarySeq != in.SummarySeq {
		return intent, false, store.ErrBotConflict
	}
	if len(p.Inputs) == 0 {
		p.Inputs = nil
	}
	raw, _ := json.Marshal(struct {
		ResumeHash string
		Prompt     RecoveryPrompt
	}{in.IntentHash, p}) // only JSON primitives
	h := sha256.Sum256(raw)
	intent, err = w.BeginAgentPrompt(store.PromptIntent{
		AgentID: opened.ID, RuntimeEpoch: opened.RuntimeEpoch, SessionIncarnation: opened.SessionIncarnation,
		Key: p.Key, Kind: "recovery", IntentHash: hex.EncodeToString(h[:]),
		InputIDs: slices.Clone(p.Inputs), SummarySeq: p.Through, InterruptionSeq: in.InterruptionSeq,
	})
	return intent, fresh && err == nil, err
}

// RecoveryInbox keeps candidate deliveries and historical read receipts
// separate. History does not authorize replay; a replacement may include only
// necessary, still-authorized items, using their original message IDs.
// MoreRead means the old read history was truncated to limit entries.
// MorePending means the caller must account for more pending inputs rather
// than silently treating the first page as the complete recovery snapshot.
type RecoveryInbox struct {
	Pending               []store.AgentDelivery
	PreviouslyRead        []RecoveryReadReceipt
	MorePending, MoreRead bool
}

type RecoveryReadReceipt struct {
	MessageID      string
	MessageSeq     int64
	State          string
	DeliveredAt    int64
	ReadAt         int64
	RepliedAt      int64
	ReplyMessageID string
	SessionLost    bool
}

// ReadRecoveryInbox reads metadata for the original incarnation before Open.
// The parent holds the writer after effect reconciliation and reperforms
// authority checks before resolving bodies in this same conversation. Pending
// excludes unresolved claims; an ambiguous effect must block before this call,
// not be treated as an empty inbox. A committed ask answer is pending only if
// eligible under the normal delivery rules (no live blocking call owns it).
func ReadRecoveryInbox(ctx context.Context, w *store.Writer, i AgentInterruption, limit int) (out RecoveryInbox, err error) {
	if limit <= 0 || limit > 64 || i.Seq <= 0 || i.Ref.ID == "" {
		return out, store.ErrBotConflict
	}
	live, err := w.Agent(i.Ref.ID)
	if err != nil {
		return out, err
	}
	ref := i.Ref
	ref.Version, ref.State = live.Version, live.State
	if live != ref || (live.State != "recovering" && live.State != "interrupted") {
		return out, store.ErrBotConflict
	}
	out.Pending, err = w.PendingAgentDeliveries(ref.ID, "", limit+1)
	if err != nil {
		return RecoveryInbox{}, err
	}
	if len(out.Pending) > limit {
		out.MorePending, out.Pending = true, out.Pending[:limit]
	}
	if ref.SessionIncarnation == 0 {
		return out, nil
	}
	rows, err := w.Tx().QueryContext(ctx, `SELECT i.message_id,i.message_seq,i.state,COALESCE(i.delivered_at,0),i.read_at,
 COALESCE(i.replied_at,0),COALESCE(i.reply_message_id,''),i.session_lost
 FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
 JOIN bot_agent_deliveries d ON d.message_id=i.message_id AND d.recipient=i.recipient
 WHERE i.recipient=? AND b.conversation_id=? AND i.copy=0 AND i.read_at IS NOT NULL AND i.state IN ('read','replied')
 AND d.agent_id=? AND d.incarnation=? ORDER BY i.message_seq,i.message_id LIMIT ?`,
		"agent:"+ref.ID, ref.ConversationID, ref.ID, ref.SessionIncarnation, limit+1)
	if err != nil {
		return RecoveryInbox{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var r RecoveryReadReceipt
		if err := rows.Scan(&r.MessageID, &r.MessageSeq, &r.State, &r.DeliveredAt, &r.ReadAt, &r.RepliedAt, &r.ReplyMessageID, &r.SessionLost); err != nil {
			return RecoveryInbox{}, err
		}
		out.PreviouslyRead = append(out.PreviouslyRead, r)
	}
	if err := rows.Err(); err != nil {
		return RecoveryInbox{}, err
	}
	if len(out.PreviouslyRead) > limit {
		out.MoreRead, out.PreviouslyRead = true, out.PreviouslyRead[:limit]
	}
	return out, nil
}
