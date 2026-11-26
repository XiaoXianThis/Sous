package hub

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentAuthority struct {
	bridge  *autowork.BotBridge
	profile agentProfileLookup
}

func (a agentAuthority) messaging() *botchat.AgentMessaging {
	return &botchat.AgentMessaging{
		Ledger:      botchat.NewAgentLedger,
		Authorize:   a.authorize,
		StopBlocked: a.bridge.AuthorizeBlockedAgentStop,
		Modes: func(ref store.AgentRef, mode store.DeliveryMode) bool {
			if ref.Pool.Source != store.PoolProvider {
				return false
			}
			p, ok := qualifiedAgentProfile(a.profile, ref.HelperID, ref.AdapterVersion)
			return ok && slices.Contains(p.DeliveryModes(), string(mode))
		},
	}
}

// State and version can change during a legitimate message or turn. Every
// ownership and binding field must still match the caller's session.
func sameAgentSession(live, ref store.AgentRef) bool {
	live.State, live.Version = ref.State, ref.Version
	return live == ref
}

func (a agentAuthority) authorize(ctx context.Context, w *store.Writer, ref store.AgentRef, action botchat.AgentAction) (time.Time, error) {
	var denied time.Time
	if _, ok := qualifiedAgentProfile(a.profile, ref.HelperID, ref.AdapterVersion); !ok || ref.Pool.Source != store.PoolProvider {
		return denied, botchat.ErrDenied
	}
	bound, err := a.bridge.AuthorizeAgentJob(ctx, w, ref.TaskID, action)
	if err != nil {
		return denied, err
	}
	if !sameAgentSession(bound.Agent, ref) {
		return denied, botchat.ErrDenied
	}
	copy, err := w.CopyLease(ref.CopyID)
	if err != nil {
		return denied, err
	}
	if copy.AgentID != ref.ID || copy.TaskID != ref.TaskID || copy.ProjectID != ref.ProjectID ||
		copy.RuntimeEpoch != ref.RuntimeEpoch || copy.DirectoryEpoch != bound.Epoch || copy.PhysicalKey == "" ||
		!slices.Contains([]string{"reserved", "ready", "active"}, copy.State) {
		return denied, botchat.ErrDenied
	}
	var effect autowork.AgentEffect
	switch action {
	case botchat.AgentPrompt:
		effect = autowork.AgentPromptSend
	case botchat.AgentMCP, botchat.AgentInterrupt:
		effect = autowork.AgentMCPReturn
	case botchat.AgentSend, botchat.AgentSteer, botchat.AgentStop:
		return bound.ExpiresAt, nil // No live slot is needed to queue or stop.
	default:
		return denied, botchat.ErrDenied
	}
	if copy.BaseManifestDigest == "" || (copy.State != "ready" && copy.State != "active") {
		return denied, botchat.ErrDenied
	}
	var leaseID string
	if err := w.Tx().QueryRowContext(ctx, `SELECT id FROM bot_work_leases WHERE task_id=? AND kind='execution' AND state='active'`, ref.TaskID).Scan(&leaseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = botchat.ErrDenied
		}
		return denied, err
	}
	if err := autowork.CheckAgentEffect(ctx, w, effect, ref, leaseID); err != nil {
		return denied, err
	}
	return bound.ExpiresAt, nil
}
