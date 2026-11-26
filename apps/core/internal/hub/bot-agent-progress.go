package hub

import (
	"context"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const agentInactivityLimit = 10 * time.Minute

func (s *agentSession) observeActivity(ctx context.Context, promptID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.active
	if a == nil || s.wireID != promptID {
		return // A late notification is not evidence about the next turn.
	}
	now := time.Now()
	if a.working && !a.stalled && now.Sub(a.lastActivity) < time.Second {
		return
	}
	s.observeStartedLocked(ctx, a)
	s.recordProgress(ctx, s.turn, store.AgentProgressWorking, !a.working || a.stalled)
	a.lastActivity, a.working, a.stalled = now, true, false
}

func (s *agentSession) observeStartedLocked(ctx context.Context, a *agentWireTurn) {
	if !a.started {
		s.recordProgress(ctx, s.turn, store.AgentProgressStarted, true)
		a.lastActivity, a.started, a.stalled = time.Now(), true, false
	}
}

func (s *agentSession) observeStall(ctx context.Context, a *agentWireTurn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == a && !a.stalled && time.Since(a.lastActivity) >= agentInactivityLimit {
		s.recordProgress(ctx, s.turn, store.AgentProgressStalled, true)
		a.stalled = true
	}
}

// Only fixed codes enter the diagnostic tail. These observations do not
// participate in delivery/lease authority or trigger cancellation.
func (s *agentSession) recordProgress(ctx context.Context, turn store.PromptIntent, stage string, diagnostic bool) {
	if s.mcp.Router == nil || s.mcp.Router.Log == nil {
		return
	}
	_, err := s.mcp.Router.Log.Write(ctx, func(w *store.Writer) error {
		return w.RecordAgentProgress(s.ref, turn, stage)
	})
	if err == nil && diagnostic && s.diagnosticsDir != "" {
		var tail guestwork.AgentDiagnosticTail
		tail.Record(stage)
		writeAgentDiagnostics(s.diagnosticsDir, tail.String())
	}
}
