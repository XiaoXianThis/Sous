package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

// BotAgentsEnabled reports the committed runtime opt-in. Hub owns the
// desktop/protocol capability check; the store must also require bot chat.
func (s *Store) BotAgentsEnabled() bool { return s.botAgents.Load() }

func (w *Writer) EnableBotAgents() error {
	if !w.botChat {
		return ErrBotChatDisabled
	}
	w.botAgents = true
	return nil
}

func (w *Writer) botAgentSavepoint(fn func() error) error {
	if _, err := w.tx.ExecContext(w.ctx, `SAVEPOINT bot_agent_fact`); err != nil {
		return err
	}
	n, effects := len(w.events), w.effects
	public := slices.Clone(w.botPublic)
	err := fn()
	if err != nil {
		w.events, w.effects, w.botPublic = w.events[:n], effects, public
		if _, rollbackErr := w.tx.ExecContext(w.ctx, `ROLLBACK TO bot_agent_fact`); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
	}
	_, releaseErr := w.tx.ExecContext(w.ctx, `RELEASE bot_agent_fact`)
	return errors.Join(err, releaseErr)
}

type agentChange[T any] struct {
	Value           T     `json:"value"`
	ExpectedVersion int64 `json:"expected_version"`
}

type agentWorkMark struct {
	TaskID string `json:"task_id"`
}

func (w *Writer) appendAgentFact(typ event.Type, taskID string, at int64, payload any) (int64, error) {
	ev := event.New(typ, event.ActorSystem, "", payload)
	ev.TaskID = taskID
	if at > 0 {
		ev.TS = at
	}
	stored, err := w.Append(ev)
	if err != nil {
		return 0, err
	}
	return stored.Seq, nil
}

func applyAgentFact[T any](w *Writer, ev event.Event, apply func(*Writer, event.Event, T) error) error {
	var p T
	if err := ev.Decode(&p); err != nil {
		return err
	}
	return apply(w, ev, p)
}

func projectBotAgents(w *Writer, ev event.Event) error {
	if !w.botAgents || !w.botChat {
		return ErrBotAgentsDisabled
	}
	if ev.Type == event.BotAgentDeliveryAction {
		if ev.Actor != event.ActorUser {
			return ErrBotConflict
		}
		return applyAgentFact(w, ev, projectDeliveryAction)
	}
	if ev.Type == event.BotAgentManualMerge || ev.Type == event.BotAgentMergeApproved {
		if ev.Actor != event.ActorUser {
			return ErrBotConflict
		}
		if ev.Type == event.BotAgentMergeApproved {
			return applyAgentFact(w, ev, projectManualMergeApproval)
		}
		return applyAgentFact(w, ev, projectManualMerge)
	}
	if ev.Actor != event.ActorSystem {
		return ErrBotConflict
	}
	switch ev.Type {
	case botReworkAccepted:
		return applyAgentFact(w, ev, projectBotReworkAccept)
	case botReworkAdvanced:
		return applyAgentFact(w, ev, projectBotReworkAdvance)
	case event.BotAgentWorkMarked:
		return applyAgentFact(w, ev, projectAgentWorkMark)
	case event.BotAgentCopyPut:
		return applyAgentFact(w, ev, projectCopyLease)
	case event.BotAgentCheckpoint:
		return applyAgentFact(w, ev, projectAgentCheckpoint)
	case event.BotAgentPoolPut:
		return applyAgentFact(w, ev, projectQuotaPool)
	case event.BotAgentThrottle:
		return applyAgentFact(w, ev, projectThrottleObservation)
	case event.BotAgentLeaseAcquired:
		return applyAgentFact(w, ev, projectResourceAcquire)
	case event.BotAgentLeaseDraining, event.BotAgentLeaseReleased:
		return applyAgentFact(w, ev, projectResourceRelease)
	case event.BotAgentSessionPut:
		return applyAgentFact(w, ev, projectAgentSession)
	case event.BotAgentSessionLost:
		return applyAgentFact(w, ev, projectAgentSessionLoss)
	case event.BotAgentPromptBegun:
		return applyAgentFact(w, ev, projectAgentPromptBegin)
	case event.BotAgentProgress:
		return applyAgentFact(w, ev, projectAgentProgress)
	case event.BotAgentPromptState:
		return applyAgentFact(w, ev, projectAgentPromptState)
	case event.BotAgentDeliveryClaimed:
		return applyAgentFact(w, ev, projectAgentDeliveryClaim)
	case event.BotAgentDeliverySeen:
		return applyAgentFact(w, ev, projectAgentDeliveryEvidence)
	case event.BotAgentReplyReferenced:
		return applyAgentFact(w, ev, projectAgentReplyReference)
	case event.BotAgentDeliveryEnded:
		return applyAgentFact(w, ev, projectAgentDeliveryEnd)
	case event.BotAgentMCPReleased:
		return applyAgentFact(w, ev, projectAgentMCPRelease)
	case event.BotAgentInterruptPut:
		return applyAgentFact(w, ev, projectAgentInterrupt)
	case event.BotAgentCallPut:
		return applyAgentFact(w, ev, projectAgentCall)
	case event.BotAgentAskPut:
		return applyAgentFact(w, ev, projectAgentAsk)
	case event.BotAgentResumeBegun:
		return applyAgentFact(w, ev, projectAgentResumeBegin)
	case event.BotAgentResumeState:
		return applyAgentFact(w, ev, projectAgentResumeState)
	case event.BotAgentMergePut:
		return applyAgentFact(w, ev, projectMergeCandidate)
	case event.BotAgentPublishSeen:
		return applyAgentFact(w, ev, projectPublishEvidence)
	case event.BotAgentWarningPut:
		return applyAgentFact(w, ev, projectScopeWarning)
	case event.BotAgentSummaryPut:
		return applyAgentFact(w, ev, projectAgentSummary)
	case event.BotAgentMergeOrder:
		return applyAgentFact(w, ev, projectMergeOrder)
	case event.BotAgentMergeApprovalUsed:
		return applyAgentFact(w, ev, projectManualMergeApprovalUse)
	case event.BotAgentMergeNotified:
		return applyAgentFact(w, ev, projectMergeAgentNotice)
	case event.BotQuotaChanged:
		return applyAgentFact(w, ev, func(_ *Writer, _ event.Event, p event.BotQuotaChangedPayload) error {
			if !agentKey(p.PoolID) || !agentOneOf(p.Reason, "limit", "cooldown", "leases", "available") {
				return ErrBotConflict
			}
			return nil
		})
	case event.BotWorkWarningChanged:
		return applyAgentFact(w, ev, func(_ *Writer, _ event.Event, p event.BotWorkWarningChangedPayload) error {
			if !agentKey(p.BotID) || !agentKey(p.ProjectID) || !agentKey(p.WarningID) || p.Revision <= 0 || !agentOneOf(p.Action, "upsert", "resolve") {
				return ErrBotConflict
			}
			return nil
		})
	}
	return fmt.Errorf("unknown bot agent projection %q", ev.Type)
}

// Records in these internal projections always have the id/index columns
// populated by their typed projector. No public response uses this JSON.
func agentRecord[T any](ctx context.Context, q botQuerier, query string, args ...any) (T, error) {
	return scanAgentRecord[T](q.QueryRowContext(ctx, query, args...))
}

func scanAgentRecord[T any](row botRow) (T, error) {
	var data string
	var rec T
	if err := row.Scan(&data); err != nil {
		return rec, botNotFound(err)
	}
	err := json.Unmarshal([]byte(data), &rec)
	return rec, err
}

func agentRecords[T any](ctx context.Context, q botQuerier, query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]T, 0)
	for rows.Next() {
		rec, err := scanAgentRecord[T](rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (w *Writer) agentExec(query string, args ...any) error {
	result, err := w.tx.ExecContext(w.ctx, query, args...)
	var code interface{ Code() int }
	if errors.As(err, &code) && code.Code()&0xff == 19 { // SQLITE_CONSTRAINT
		return fmt.Errorf("%w: %v", ErrBotConflict, err)
	}
	return requireBotRow(result, err)
}

func agentRecordJSON(rec any) string {
	// All record shapes consist of strings, integers, booleans and slices of
	// those or nested records, so there is no failing JSON conversion here.
	data, err := json.Marshal(rec)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func agentVersion(expected, actual int64, err error) error {
	switch {
	case errors.Is(err, ErrNotFound) && expected == 0:
		return nil
	case errors.Is(err, ErrNotFound), err == nil && (expected <= 0 || expected != actual):
		return ErrBotConflict
	default:
		return err
	}
}

func agentOneOf(s string, values ...string) bool { return slices.Contains(values, s) }

func agentKey(s string) bool {
	return s != "" && len(s) <= 256 && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsSpace) && !strings.ContainsFunc(s, unicode.IsControl)
}

func agentPaths(paths []string, limit int) bool {
	if len(paths) > limit {
		return false
	}
	for _, p := range paths {
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") || len(p) > 1024 || path.IsAbs(p) || path.Clean(p) != p ||
			strings.ContainsAny(p, `\:*?"<>|`) || strings.ContainsFunc(p, unicode.IsControl) || !utf8.ValidString(p) {
			return false
		}
		for _, part := range strings.Split(p, "/") {
			if strings.EqualFold(strings.TrimRight(part, ". "), ".git") {
				return false
			}
		}
	}
	return true
}

func agentLimit(limit int) int {
	if limit <= 0 || limit > 1000 {
		return 1000
	}
	return limit
}

type agentWorkOwner struct {
	BotID, ProjectID, DelegationID, HelperID, DirectoryEpoch, Protocol, State string
	Active                                                                    bool
}

func (w *Writer) agentWorkOwner(taskID string) (agentWorkOwner, error) {
	var a agentWorkOwner
	err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(x.bot_id,''),x.project_id,COALESCE(x.delegation_id,''),x.helper,x.epoch,
 x.execution_protocol,x.state,COALESCE(b.archived_at=0 AND b.project_id=p.id AND p.archived_at=0,0)
 FROM auto_work x LEFT JOIN bots b ON b.id=x.bot_id LEFT JOIN projects p ON p.id=x.project_id WHERE x.id=?`, taskID).
		Scan(&a.BotID, &a.ProjectID, &a.DelegationID, &a.HelperID, &a.DirectoryEpoch, &a.Protocol, &a.State, &a.Active)
	return a, botNotFound(err)
}

func (a agentWorkOwner) p3() bool {
	return a.Protocol == BotAgentWorkProtocol && a.ProjectID != "" && a.BotID != "" && a.DelegationID != ""
}

// MarkBotAgentWork fences one newly registered task from a P2 worker. It
// must be called in the same writer that registers the P3 task.
func (w *Writer) MarkBotAgentWork(taskID string) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	a, err := w.agentWorkOwner(taskID)
	if err != nil || a.p3() {
		return err
	}
	_, err = w.appendAgentFact(event.BotAgentWorkMarked, taskID, 0, agentWorkMark{TaskID: taskID})
	return err
}

func projectAgentWorkMark(w *Writer, ev event.Event, p agentWorkMark) error {
	a, err := w.agentWorkOwner(p.TaskID)
	if err != nil {
		return err
	}
	if !a.Active || a.DelegationID == "" || !agentOneOf(a.State, "queued", "waiting_deps", "awaiting_confirm") || a.Protocol != "" || ev.TaskID != p.TaskID {
		return ErrBotConflict
	}
	return w.agentExec(`UPDATE auto_work SET execution_protocol=? WHERE id=? AND execution_protocol=''`, BotAgentWorkProtocol, p.TaskID)
}

func (w *Writer) agentQuotaChanged(ev event.Event, poolID, reason string) error {
	return w.queueBotPublic(event.BotQuotaChanged, "", ev.TS, event.BotQuotaChangedPayload{PoolID: poolID, Reason: reason})
}

func (w *Writer) agentTeamChanged(ev event.Event, botID, taskID, conversationID, reason string) error {
	return w.queueBotPublic(event.BotTeamChanged, "", ev.TS, event.BotTeamChangedPayload{
		BotID: botID, TaskID: taskID, ConversationID: conversationID, Reason: reason,
	})
}
