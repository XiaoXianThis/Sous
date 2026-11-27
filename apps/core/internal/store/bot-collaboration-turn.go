package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

const (
	CollaborationPairLimit     = 12
	CollaborationStallLimit    = 3
	CollaborationHourlyDefault = 30
)

func CollaborationTurnKey(conversation string, turn int64) string {
	return fmt.Sprintf("%s/%d", conversation, turn)
}

func (s *Store) CollaborationBudgetReady(ctx context.Context, bot string, now time.Time, limit int) (time.Time, error) {
	if limit <= 0 {
		limit = CollaborationHourlyDefault
	}
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT started_at FROM bot_auto_hourly_turns WHERE bot_id=? AND started_at>? ORDER BY started_at DESC LIMIT 1 OFFSET ?`, bot, now.Add(-time.Hour).UnixMilli(), limit-1).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(at).Add(time.Hour), nil
}

// ClaimCollaborationTurn atomically builds the recipient's next summary and
// charges exactly one automatic turn. turnID must come from the Hub, not the
// driver. Shared-state/tool evidence is evaluated when the turn finishes.
func (w *Writer) ClaimCollaborationTurn(id, actor, turnID string, now time.Time, hourlyLimit int) (CollaborationInbox, error) {
	c, err := readCollaboration(w.ctx, w.tx, id)
	if err != nil {
		return CollaborationInbox{}, err
	}
	if err := w.checkCollaborationActor(c, actor); err != nil {
		return CollaborationInbox{}, err
	}
	if c.ReadOnly {
		return CollaborationInbox{}, ErrCollaborationClosed
	}
	if c.Rounds >= CollaborationPairLimit {
		return CollaborationInbox{}, ErrCollaborationBudget
	}
	if turnID == "" {
		return CollaborationInbox{}, ErrCollaborationInvalid
	}
	if hourlyLimit <= 0 {
		hourlyLimit = CollaborationHourlyDefault
	}
	var busy bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_collaboration_turns WHERE collaboration_id=? AND finished_at IS NULL)`, id).Scan(&busy); err != nil {
		return CollaborationInbox{}, err
	}
	if busy {
		return CollaborationInbox{}, ErrCollaborationBudget
	}
	var n int
	if err := w.tx.QueryRowContext(w.ctx, `SELECT count(*) FROM bot_auto_hourly_turns WHERE bot_id=? AND started_at>?`, actor, now.Add(-time.Hour).UnixMilli()).Scan(&n); err != nil {
		return CollaborationInbox{}, err
	}
	if n >= hourlyLimit {
		return CollaborationInbox{}, ErrCollaborationBudget
	}
	if err := w.ExpireCollaborationQueue(now); err != nil {
		return CollaborationInbox{}, err
	}
	inbox, err := readCollaborationQueue(w.ctx, w.tx, actor, id, now)
	if err != nil {
		return inbox, err
	}
	if inbox.Total == 0 {
		return inbox, ErrNotFound
	}
	if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_collaboration_turns(id,collaboration_id,bot_id,started_at) VALUES(?,?,?,?)`, turnID, id, actor, now.UnixMilli()); err != nil {
		return inbox, err
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaborations SET rounds=rounds+1 WHERE id=?`, id); err != nil {
		return inbox, err
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_messages SET reported=1,state=CASE WHEN state='pending' THEN 'claimed' ELSE state END WHERE collaboration_id=? AND recipient=? AND state IN ('pending','expired','superseded','dropped')`, id, actor); err != nil {
		return inbox, err
	}
	_, err = w.collaborationEvent(event.BotCollaborationQueueChanged, CollaborationChange{CollaborationID: id, BotID: actor, Reason: "claimed"})
	return inbox, err
}

// FinishCollaborationTurn accepts only Hub-derived effect and state evidence.
// Repeated finishes cannot update the evidence or reopen a closed session.
func (w *Writer) FinishCollaborationTurn(turnID, content string, changedState, toolEffect bool, now time.Time) error {
	var id, actor string
	var finished sql.NullInt64
	err := w.tx.QueryRowContext(w.ctx, `SELECT collaboration_id,bot_id,finished_at FROM bot_collaboration_turns WHERE id=?`, turnID).Scan(&id, &actor, &finished)
	if err != nil {
		return botNotFound(err)
	}
	if finished.Valid {
		return nil
	}
	c, err := readCollaboration(w.ctx, w.tx, id)
	if err != nil {
		return err
	}
	if c.ReadOnly {
		return ErrCollaborationClosed
	}
	digest := collaborationDigest(content)
	repeated := digest == collaborationDigest("")
	if !repeated {
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_collaboration_turns WHERE collaboration_id=? AND bot_id=? AND digest=? AND finished_at IS NOT NULL)`, id, actor, digest).Scan(&repeated); err != nil {
			return err
		}
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_turns SET finished_at=?,digest=? WHERE id=?`, now.UnixMilli(), digest, turnID); err != nil {
		return err
	}
	streak := 0
	if repeated && !changedState && !toolEffect {
		streak = c.NoProgress + 1
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaborations SET no_progress=? WHERE id=?`, streak, id); err != nil {
		return err
	}
	if streak >= CollaborationStallLimit {
		return w.endCollaboration(c, "no_progress", now)
	}
	if c.Rounds >= CollaborationPairLimit {
		return w.endCollaboration(c, "pair_turn_limit", now)
	}
	return nil
}

func (w *Writer) CloseCollaboration(id, actor string, now time.Time) error {
	c, err := readCollaboration(w.ctx, w.tx, id)
	if err != nil {
		return err
	}
	if err := w.checkCollaborationActor(c, actor); err != nil {
		return err
	}
	if c.ReadOnly {
		return nil
	}
	return w.endCollaboration(c, "closed", now)
}

func (w *Writer) endCollaboration(c Collaboration, reason string, now time.Time) error {
	if c.ReadOnly {
		return nil
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaborations SET ended_at=?,stop_reason=?,pause_until=NULL WHERE id=?`, now.UnixMilli(), reason, c.ID); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_messages SET state='closed',reported=1 WHERE collaboration_id=? AND state='pending'`, c.ID); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_questions SET state='closed',deadline=NULL,updated_at=? WHERE collaboration_id=? AND state='open' AND holder!='user'`, now.UnixMilli(), c.ID); err != nil {
		return err
	}

	if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaboration_turns SET finished_at=? WHERE collaboration_id=? AND finished_at IS NULL`, now.UnixMilli(), c.ID); err != nil {
		return err
	}
	if _, err := w.collaborationEvent(event.BotCollaborationChanged, CollaborationChange{CollaborationID: c.ID, BotIDs: c.Participants, Reason: reason}); err != nil {
		return err
	}
	for _, bot := range c.Participants {
		if _, err := w.collaborationEvent(event.BotCollaborationQueueChanged, CollaborationChange{CollaborationID: c.ID, BotID: bot, Reason: reason}); err != nil {
			return err
		}
	}
	if reason == "no_progress" || reason == "pair_turn_limit" {
		sup, err := w.BotMainConversation(event.BotSupervisorID)
		if err != nil {
			return err
		}
		id := ids.New()
		body := "平级协作已达到 12 轮上限，已结束。"
		if reason == "no_progress" {
			body = "平级协作连续 3 轮无进展，已结束。"
		}
		base := event.New(event.MessageAssistant, event.ActorSystem, sup.ThreadID, event.MessagePayload{MessageID: id, Content: body + " 会话：" + c.ID})
		base.TS = now.UnixMilli()
		_, _, err = w.AppendBotMessage(base, event.BotMessageRoutedPayload{MessageID: id, ConversationID: sup.ID, From: "system", Origin: "system", Kind: "info",
			Routes: []event.BotRoute{{Recipient: "bot:" + event.BotSupervisorID, Authority: "data", ReadyAt: now.UnixMilli()}},
			Flags:  []byte(fmt.Sprintf(`{"presentation":"event","collaboration_closed":%q}`, c.ID))})
		return err
	}

	return nil
}

// CollaborationMessageForParticipant is a scoped lookup for a Hub tool. It
// does not allow the supervisor or a nonmember to read peer message bodies.
func (w *Writer) CollaborationMessageForParticipant(actor, id string) (CollaborationMessage, error) {
	m, err := scanCollaborationMessage(w.tx.QueryRowContext(w.ctx, collaborationMessageSelect+` WHERE id=? AND (sender=? OR recipient=?)`, id, actor, actor))
	if errors.Is(err, ErrNotFound) {
		return m, ErrCollaborationDenied
	}
	if err != nil {
		return m, err
	}
	c, err := readCollaboration(w.ctx, w.tx, m.CollaborationID)
	if err != nil {
		return m, err
	}
	return m, w.checkCollaborationActor(c, actor)
}

// Finish the Hub collaboration claim even when a control path rather than
// the driver terminates the corresponding bot generation.
func (w *Writer) syncCollaborationTurn(ev event.Event) error {
	var p event.BotTurnStatePayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	key := CollaborationTurnKey(p.ConversationID, p.TurnNo)
	var session string
	err := w.tx.QueryRowContext(w.ctx, `SELECT collaboration_id FROM bot_collaboration_turns WHERE id=? AND finished_at IS NULL`, key).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var material string
	var effect, changed bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE((SELECT group_concat(m.digest) FROM (SELECT effect_ref FROM bot_turn_steps WHERE conversation_id=? AND turn_no=? AND state='committed' AND tool='collaboration_send' ORDER BY ordinal) s JOIN bot_collaboration_messages m ON m.id=s.effect_ref),''),
 EXISTS(SELECT 1 FROM bot_turn_steps WHERE conversation_id=? AND turn_no=? AND state='committed' AND COALESCE(effect_ref,'')!='' AND tool NOT LIKE 'collaboration_%'),
  EXISTS(SELECT 1 FROM events e JOIN bot_collaboration_turns t ON t.id=? AND e.ts>=t.started_at AND e.seq<?
   WHERE e.type=? AND json_extract(e.payload,'$.bot_id')=t.bot_id)`, p.ConversationID, p.TurnNo, p.ConversationID, p.TurnNo, key, ev.Seq, event.BotTeamChanged).Scan(&material, &effect, &changed); err != nil {
		return err
	}
	return w.FinishCollaborationTurn(key, material, changed, effect, time.UnixMilli(ev.TS))
}

// StopBotCollaborations is part of the authenticated user stop transaction.
// It touches only live sessions, preserving any earlier terminal reason.
func (w *Writer) StopBotCollaborations(bot string, now time.Time) error {
	rows, err := w.tx.QueryContext(w.ctx, `SELECT c.id FROM bot_collaborations c JOIN bot_collaboration_members m ON m.collaboration_id=c.id WHERE m.bot_id=? AND c.ended_at IS NULL ORDER BY c.id`, bot)
	if err != nil {
		return err
	}
	ids, err := w.readCollaborationIDs(rows)
	if err != nil {
		return err
	}
	for _, id := range ids {
		c, err := readCollaboration(w.ctx, w.tx, id)
		if err != nil {
			return err
		}
		if err := w.stopCollaboration(c, bot, now); err != nil {
			return err
		}
	}
	return nil
}

// StopCollaboration is scoped to the collaboration selected by the authenticated
// workspace user. A terminal session is returned without changing its history.
func (w *Writer) StopCollaboration(id string, now time.Time) (Collaboration, error) {
	c, err := readCollaboration(w.ctx, w.tx, id)
	if err != nil || c.ReadOnly {
		return c, err
	}
	if err := w.stopCollaboration(c, "", now); err != nil {
		return Collaboration{}, err
	}
	return readCollaboration(w.ctx, w.tx, id)
}

func (w *Writer) stopCollaboration(c Collaboration, directStopBot string, now time.Time) error {
	if err := w.endCollaboration(c, "user_stopped", now); err != nil {
		return err
	}
	for _, bot := range c.Participants {
		if bot == directStopBot {
			continue // the bot-wide control already finishes this bot's turn
		}
		turn, err := w.ActiveBotTurn(bot)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if !turn.IsAuto {
			continue
		}
		var same bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_collaboration_turns WHERE id=? AND collaboration_id=? AND bot_id=?)`, CollaborationTurnKey(turn.ConversationID, turn.TurnNo), c.ID, bot).Scan(&same); err != nil {
			return err
		}
		if !same {
			continue
		}
		conv, err := w.Conversation(turn.ConversationID)
		if err != nil {
			return err
		}
		ev := event.New(event.BotTurnFinished, event.ActorSystem, conv.ThreadID, event.BotTurnStatePayload{BotID: bot, ConversationID: turn.ConversationID, TurnNo: turn.TurnNo, State: "stopped", ReasonCode: "collaboration_user_stopped"})
		ev.TS = now.UnixMilli()
		if _, err := w.Append(ev); err != nil {
			return err
		}
	}
	return nil
}

// ReconcileCollaborationPauses records only quota-blocked waiting work. A
// read-only session can never be paused; a released quota wakes via changed.
func (w *Writer) ReconcileCollaborationPauses(now time.Time, limit int) error {
	if limit <= 0 {
		limit = CollaborationHourlyDefault
	}
	rows, err := w.tx.QueryContext(w.ctx, `SELECT c.id,c.pause_until,(SELECT min(resume_at) FROM (
  SELECT (SELECT t.started_at+3600000 FROM bot_auto_hourly_turns t WHERE t.bot_id=m.recipient AND t.started_at>? ORDER BY t.started_at DESC LIMIT 1 OFFSET ?) resume_at
  FROM bot_collaboration_messages m WHERE m.collaboration_id=c.id AND m.state='pending' GROUP BY m.recipient))
  FROM bot_collaborations c WHERE c.ended_at IS NULL ORDER BY c.id`, now.Add(-time.Hour).UnixMilli(), limit-1)
	if err != nil {
		return err
	}
	defer rows.Close()
	type pause struct {
		id        string
		was, next sql.NullInt64
	}
	var updates []pause
	for rows.Next() {
		var p pause
		if err := rows.Scan(&p.id, &p.was, &p.next); err != nil {
			return err
		}
		if p.was != p.next {
			updates = append(updates, p)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, p := range updates {
		if _, err := w.tx.ExecContext(w.ctx, `UPDATE bot_collaborations SET pause_until=? WHERE id=?`, p.next, p.id); err != nil {
			return err
		}
		members, err := collaborationMembers(w.ctx, w.tx, p.id)
		if err != nil {
			return err
		}
		reason := "resumed"
		if p.next.Valid {
			reason = "hourly_quota"
		}
		if _, err := w.collaborationEvent(event.BotCollaborationChanged, CollaborationChange{CollaborationID: p.id, BotIDs: members, Reason: reason}); err != nil {
			return err
		}
	}
	return nil
}
