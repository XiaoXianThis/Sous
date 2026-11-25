package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (s *Server) p3StreamVisible(ctx context.Context, ev event.Event) (bool, error) {
	if !s.browserBotAgents(ctx) {
		return false, nil
	}
	switch ev.Type {
	case event.BotQuotaChanged:
		var p event.BotQuotaChangedPayload
		if s.BotAgents.Quota == nil || ev.Decode(&p) != nil || p.PoolID == "" ||
			!slices.Contains([]string{"limit", "cooldown", "leases", "available"}, p.Reason) {
			return false, nil
		}
		pools, _, err := s.quotaSnapshot(ctx)
		return err == nil && slices.ContainsFunc(pools, func(v QuotaPoolView) bool { return v.ID == p.PoolID }), err
	case event.BotWorkWarningChanged:
		var p event.BotWorkWarningChangedPayload
		if s.BotAgents.Warnings == nil || ev.Decode(&p) != nil || p.WarningID == "" || p.Revision <= 0 || p.Action != "upsert" && p.Action != "resolve" {
			return false, nil
		}
		var visible bool
		err := s.log.Store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_scope_warnings w
			JOIN projects p ON p.id=w.project_id AND p.archived_at=0
			JOIN bots b ON b.project_id=p.id AND b.kind='lead' AND b.archived_at=0
			WHERE w.id=? AND p.id=? AND b.id=?)`, p.WarningID, p.ProjectID, p.BotID).Scan(&visible)
		return visible, err
	default:
		return false, nil
	}
}

func (s *Server) botTaskStreamVisible(ctx context.Context, botID, taskID string) (bool, error) {
	if taskID == "" || botID == "" {
		return false, nil
	}
	var protocol string
	var visible bool
	err := s.log.Store.DB().QueryRowContext(ctx, `SELECT a.execution_protocol,
		NOT EXISTS(SELECT 1 FROM conversations c WHERE c.subject_id=a.id AND c.kind='agent' AND c.bot_id=a.bot_id
		AND NOT EXISTS(SELECT 1 FROM conversation_members m WHERE m.conversation_id=c.id AND m.participant='user'))
		FROM auto_work a JOIN bots b ON b.id=a.bot_id AND b.project_id=a.project_id
		WHERE a.id=? AND b.id=?`, taskID, botID).Scan(&protocol, &visible)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && visible && (protocol != store.BotAgentWorkProtocol || s.browserBotAgents(ctx)), err
}

// The new invalidation frames carry only the fields in their wire contracts.
// Never forward incidental metadata from a typed event producer.
func publicAgentFrame(ev event.Event) (event.Event, error) {
	var payload any
	switch ev.Type {
	case event.BotQuotaChanged:
		payload = &event.BotQuotaChangedPayload{}
	case event.BotWorkWarningChanged:
		payload = &event.BotWorkWarningChangedPayload{}
	case event.BotTeamChanged:
		payload = &event.BotTeamChangedPayload{}
	default:
		return ev, nil
	}
	if err := ev.Decode(payload); err != nil {
		return ev, err
	}
	if ev.Type.IsBotAgents() {
		ev.ThreadID, ev.TaskID, ev.RunID = "", "", ""
	}
	var err error
	ev.Payload, err = json.Marshal(payload)
	return ev, err
}
