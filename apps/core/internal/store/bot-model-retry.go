package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// BotModelFailure describes the last failed attempt to answer this original
// input. The inbox delivery receipt is independent of model execution.
type BotModelFailure struct {
	TurnNo    int64  `json:"turn_no"`
	Retryable bool   `json:"retryable"`
	Reason    string `json:"reason,omitempty"`
	// Cause is one of the provider.Cause* codes for a model_failed turn.
	// Turns finished before causes were recorded have none.
	Cause          string `json:"cause,omitempty"`
	HTTPStatus     int    `json:"http_status,omitempty"`
	RetryAttempt   int    `json:"retry_attempt,omitempty"`
	RetryExhausted bool   `json:"retry_exhausted,omitempty"`
	requested      bool
}

func (s *Store) BotModelFailure(ctx context.Context, conversationID, messageID string) (*BotModelFailure, error) {
	f, err := botModelFailure(ctx, s.db, conversationID, messageID)
	if f != nil && f.requested && f.Retryable {
		return nil, err // requested and eligible; a successor is queued
	}
	return f, err
}

func botModelFailure(ctx context.Context, q botQuerier, conversationID, messageID string) (*BotModelFailure, error) {
	var f BotModelFailure
	var state, reason, finished string
	var retryAttempt int
	var waiting, lastRetryConfirmed bool
	// Look at the latest claim, not the latest failure: an active or completed
	// successor must hide the older failure, even though its event is retained.
	err := q.QueryRowContext(ctx, `SELECT t.turn_no,t.state,t.reason,
		m.kind='chat' AND (original.original_message_id IS NULL OR m.handoff_by='sup' AND c.kind='main') AND c.archived_at=0 AND b.archived_at=0
		AND t.perm_version=b.perm_version AND COALESCE(json_extract(t.snapshot,'$.profile_version'),0)=b.profile_version
		AND CASE WHEN t.reason='tool_arguments' THEN (`+toolArgumentRetrySafe+`)
		ELSE NOT EXISTS(SELECT 1 FROM bot_turn_steps s WHERE s.conversation_id=t.conversation_id AND s.turn_no=t.turn_no AND NOT (`+botModelStep+`)) END,
		`+modelRetryExists+`,
		COALESCE((SELECT e.payload FROM events e WHERE e.thread_id=c.thread_id AND e.type='bot.turn.finished'
		 AND json_extract(e.payload,'$.conversation_id')=c.id AND json_extract(e.payload,'$.turn_no')=t.turn_no
		 ORDER BY e.seq DESC LIMIT 1),'{}'),
		COALESCE((SELECT json_extract(e.payload,'$.attempt') FROM events e WHERE `+botModelAutoRetryEvent+`
		 ORDER BY e.seq DESC LIMIT 1),0),
		COALESCE((SELECT NOT EXISTS(SELECT 1 FROM bot_turn_steps s WHERE s.conversation_id=c.id AND s.turn_no=t.turn_no
		 AND s.ordinal=?+json_extract(e.payload,'$.after_request')) FROM events e WHERE `+botModelAutoRetryEvent+`
		 ORDER BY e.seq DESC LIMIT 1),0),
		EXISTS(SELECT 1 FROM events u WHERE u.thread_id=c.thread_id AND u.type='usage.recorded'
		 AND json_extract(u.payload,'$.conversation_id')=c.id AND json_extract(u.payload,'$.turn_no')=t.turn_no
		 AND json_extract(u.payload,'$.outcome_confirmed')=1 AND json_extract(u.payload,'$.request_no')=(
		  SELECT 1+json_extract(e.payload,'$.after_request') FROM events e WHERE `+botModelAutoRetryEvent+`
		  ORDER BY e.seq DESC LIMIT 1))
	 FROM conversations c JOIN bots b ON b.id=c.bot_id
	 JOIN bot_messages m ON m.id=? AND m.conversation_id=c.id AND m.origin='user' AND m.sender='user'
	 JOIN messages original ON original.id=m.id
	 JOIN bot_inbox i ON i.message_id=m.id AND i.recipient='bot:'||c.bot_id AND i.copy=0 AND i.authority='instruction'
	 JOIN bot_turns t ON t.conversation_id=c.id AND t.mode='chat' AND t.is_auto=0 AND t.input_seq>=i.message_seq
	 WHERE c.id=? AND c.kind IN ('main','topic') AND i.processed_at IS NULL AND i.state IN ('delivered','read')
	 AND EXISTS(SELECT 1 FROM json_each(t.inputs) j WHERE j.type='object' AND json_extract(j.value,'$.id')=m.id
		AND json_extract(j.value,'$.seq')=i.message_seq AND json_extract(j.value,'$.authority')='instruction'
		AND COALESCE(json_extract(j.value,'$.signal'),0)=0 AND COALESCE(json_extract(j.value,'$.copy'),0)=0)
	 ORDER BY t.turn_no DESC LIMIT 1`, BotModelOrdinal, messageID, conversationID).Scan(&f.TurnNo, &state, &reason, &f.Retryable, &f.requested, &finished, &retryAttempt, &waiting, &lastRetryConfirmed)
	if err == nil && state == "started" && waiting && retryAttempt > 0 {
		return &BotModelFailure{TurnNo: f.TurnNo, RetryAttempt: retryAttempt}, nil
	}
	if err = botNotFound(err); errors.Is(err, ErrNotFound) || err == nil && (state != "blocked" || reason != "model_failed" && reason != "model_limit" && reason != "tool_arguments" && reason != "model_unconfirmed") {
		return nil, nil
	}
	if reason != "model_failed" {
		f.Reason = reason
	}
	var p event.BotTurnStatePayload
	if reason == "model_failed" && json.Unmarshal([]byte(finished), &p) == nil && slices.Contains(botModelCauses, p.Cause) {
		f.Cause = p.Cause
		if p.HTTPStatus >= 100 && p.HTTPStatus <= 599 {
			f.HTTPStatus = p.HTTPStatus
		}
	}
	if reason == "model_unconfirmed" || reason == "model_limit" || f.HTTPStatus == 408 || f.Cause == provider.CauseAuth || f.Cause == provider.CauseQuota || f.Cause == provider.CauseBadRequest ||
		f.Cause == provider.CauseModelUnavailable || f.Cause == provider.CauseContextLength {
		f.Retryable = false
	}
	f.RetryExhausted = reason == "model_failed" && f.Retryable && retryAttempt == 3 && lastRetryConfirmed
	return &f, err
}

const botModelAutoRetryEvent = `e.thread_id=c.thread_id AND e.type='bot.turn.model_retry'
 AND json_extract(e.payload,'$.conversation_id')=c.id AND json_extract(e.payload,'$.turn_no')=t.turn_no`

func (w *Writer) LatestBotModelAutoRetry(conversationID string, turnNo int64) (event.BotTurnModelRetryPayload, error) {
	var p event.BotTurnModelRetryPayload
	var body string
	err := w.tx.QueryRowContext(w.ctx, `SELECT e.payload FROM events e JOIN conversations c ON c.id=?
	 JOIN bot_turns t ON t.conversation_id=c.id AND t.turn_no=? WHERE `+botModelAutoRetryEvent+` ORDER BY e.seq DESC LIMIT 1`,
		conversationID, turnNo).Scan(&body)
	if err = botNotFound(err); errors.Is(err, ErrNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	err = json.Unmarshal([]byte(body), &p)
	return p, err
}

// BotModelAdmissionUnconfirmed detects the write-ahead window between a model
// admission and its outcome. Require usage plus either an affirmative outcome
// or a durable retry schedule proving this admission reached a known failure.
func (w *Writer) BotModelAdmissionUnconfirmed(conversationID string, turnNo int64) (bool, error) {
	var unknown bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_turn_steps s
	 JOIN conversations c ON c.id=s.conversation_id
	 WHERE c.id=? AND s.turn_no=? AND (`+botModelStep+`) AND NOT EXISTS(SELECT 1 FROM events e
	 WHERE e.thread_id=c.thread_id AND e.type='usage.recorded' AND json_extract(e.payload,'$.conversation_id')=c.id
	 AND json_extract(e.payload,'$.turn_no')=s.turn_no AND json_extract(e.payload,'$.request_no')=s.ordinal-?+1
	 AND (json_extract(e.payload,'$.outcome_confirmed')=1 OR EXISTS(SELECT 1 FROM events r
	 WHERE r.thread_id=c.thread_id AND r.type='bot.turn.model_retry' AND json_extract(r.payload,'$.conversation_id')=c.id
	 AND json_extract(r.payload,'$.turn_no')=s.turn_no AND json_extract(r.payload,'$.after_request')=json_extract(e.payload,'$.request_no')))))`, conversationID, turnNo, BotModelOrdinal).Scan(&unknown)
	return unknown, err
}

// BotTurnModelOnly is conservative: even a rejected or intended non-model
// step means an automatic retry cannot establish that nothing happened.
func (w *Writer) BotTurnModelOnly(conversationID string, turnNo int64) (bool, error) {
	var safe bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT NOT EXISTS(SELECT 1 FROM bot_turn_steps s
	 WHERE s.conversation_id=? AND s.turn_no=? AND NOT (`+botModelStep+`))`, conversationID, turnNo).Scan(&safe)
	return safe, err
}

// botModelCauses is the closed set a client may show; anything else stored in
// an event (an older build, a hand edit) is dropped.
var botModelCauses = []string{provider.CauseRateLimited, provider.CauseQuota, provider.CauseAuth, provider.CauseModelUnavailable,
	provider.CauseBadRequest, provider.CauseContextLength, provider.CauseUpstream, provider.CauseTimeout, provider.CauseNetwork, provider.CauseStream}

// BotModelOrdinal separates host metering steps from model-supplied tool names.
const BotModelOrdinal = 1 << 30

var botModelStep = `s.tool='@model' AND s.ordinal>=` + strconv.Itoa(BotModelOrdinal) + ` AND s.state='committed' AND COALESCE(s.effect_ref,'')=''`

// A versioned marker is emitted only by the host's two pre-effect argument
// checks. A bare invalid_arguments or adapter refusal is not proof. Also
// rule out historical intent: an intended step can change projection state.
var toolArgumentRetrySafe = `
 (SELECT count(*) FROM bot_turn_steps s WHERE s.conversation_id=t.conversation_id AND s.turn_no=t.turn_no AND NOT (` + botModelStep + `)) >= 3
 AND NOT EXISTS(SELECT 1 FROM bot_turn_steps s
 WHERE s.conversation_id=t.conversation_id AND s.turn_no=t.turn_no AND NOT (` + botModelStep + `)
 AND NOT CASE WHEN s.state='rejected' AND COALESCE(s.effect_ref,'')='' AND substr(s.tool,1,1)<>'@'
                   AND s.ordinal<` + strconv.Itoa(BotModelOrdinal) + ` AND json_valid(s.result)
 THEN COALESCE(json_type(s.result,'$.error')='true'
     AND json_extract(s.result,'$.content') GLOB 'invalid_arguments[: ]*'
     AND json_type(s.result,'$.argument_rejection.version')='integer'
     AND json_extract(s.result,'$.argument_rejection.version')=1
     AND CASE json_extract(s.result,'$.argument_rejection.source')
        WHEN 'responses_schema' THEN json_extract(s.result,'$.argument_rejection.rule') IN ('json','schema','type','required',
          'uniqueItems','enum','pattern','minLength','maxLength','minItems','maxItems','additionalProperties')
        WHEN 'bot_parser' THEN json_extract(s.result,'$.argument_rejection.rule') IN ('parser','json','type','properties',
          'duplicate_key','required','maxItems','minItems','enum','string','integer','uniqueItems',
          'future_deadline','scope_shape','review_kind','max_bytes')
        ELSE 0 END
     AND json_type(s.result,'$.argument_rejection.bytes')='integer'
     AND json_extract(s.result,'$.argument_rejection.bytes')>=0
     AND json_type(s.result,'$.argument_rejection.pointer')='text'
     AND length(json_extract(s.result,'$.argument_rejection.pointer'))<=128
     AND length(json_extract(s.result,'$.argument_rejection.rule')) BETWEEN 1 AND 32
     AND length(json_extract(s.result,'$.argument_rejection.expectation')) BETWEEN 1 AND 180,0)
 ELSE 0 END)
 AND NOT EXISTS(SELECT 1 FROM events e WHERE e.thread_id=c.thread_id AND e.type='bot.turn.step'
 AND json_extract(e.payload,'$.conversation_id')=c.id AND json_extract(e.payload,'$.turn_no')=t.turn_no
 AND json_extract(e.payload,'$.ordinal')<` + strconv.Itoa(BotModelOrdinal) + ` AND json_extract(e.payload,'$.state')<>'rejected')`

const modelRetryExists = `EXISTS(SELECT 1 FROM events e WHERE e.thread_id=c.thread_id AND e.type='bot.turn.retry_requested' AND e.actor='user'
 AND json_extract(e.payload,'$.conversation_id')=c.id AND json_extract(e.payload,'$.message_id')=m.id
 AND json_extract(e.payload,'$.turn_no')=t.turn_no)`

// PendingBotModelRetry is checked during candidate selection and again under
// the writer when starting the successor. It never releases other held inputs.
func (w *Writer) PendingBotModelRetry(conversationID, messageID string) (int64, error) {
	f, err := botModelFailure(w.ctx, w.tx, conversationID, messageID)
	if err != nil || f == nil || !f.Retryable || !f.requested {
		return 0, err
	}
	return f.TurnNo, nil
}

// RequestBotModelRetry records one explicit retry per original input and
// failed turn. The caller has authenticated the workspace owner.
func (w *Writer) RequestBotModelRetry(conversationID, messageID string, turnNo int64) error {
	var requested bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT `+modelRetryExists+`
	 FROM conversations c JOIN conversation_members u ON u.conversation_id=c.id AND u.participant='user'
	 JOIN bot_messages m ON m.id=? AND m.conversation_id=c.id AND m.origin='user' AND m.sender='user'
	 JOIN bot_turns t ON t.conversation_id=c.id AND t.turn_no=? WHERE c.id=?`, messageID, turnNo, conversationID).Scan(&requested)
	if err != nil {
		return botNotFound(err)
	}
	if requested {
		return nil
	}
	f, err := botModelFailure(w.ctx, w.tx, conversationID, messageID)
	if err != nil {
		return err
	}
	if f == nil || !f.Retryable || f.TurnNo != turnNo {
		return ErrBotConflict
	}
	c, err := w.Conversation(conversationID)
	if err != nil {
		return err
	}
	_, err = w.Append(event.New(event.BotTurnRetryRequested, event.ActorUser, c.ThreadID, event.BotTurnRetryPayload{
		ConversationID: conversationID, MessageID: messageID, TurnNo: turnNo,
	}))
	return err
}
