package hub

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// botReadPolicy is shared by HTTP, the binding and its tools. The resolver
// can run under a Store writer: it never reads the database or widens policy
// from profile text. Only committed lifecycle events update the read scope.
type botReadPolicy struct {
	mu           sync.RWMutex
	projects     map[string]botProjectAccess
	work         bool
	agentEnabled func() bool
}

type botProjectAccess struct {
	active bool
	seq    int64
}

func (p *botReadPolicy) resolve(_ context.Context, row store.Bot) (botchat.BotPerms, error) {
	a := botchat.BotPerms{BotID: row.ID, ProjectID: row.ProjectID, Version: row.PermVersion, Active: row.ArchivedAt == 0}
	if !a.Active {
		return a, nil
	}
	switch row.Kind {
	case string(botchat.RoleLead):
		a.Projects = []string{row.ProjectID}
	case string(botchat.RoleSupervisor):
		p.mu.RLock()
		for id, access := range p.projects {
			if access.active {
				a.Projects = append(a.Projects, id)
			}
		}
		p.mu.RUnlock()
		slices.Sort(a.Projects)
	default:
		return a, botchat.ErrDenied
	}
	role := botchat.Role(row.Kind)
	a.Tools = botchat.P2ToolNames(role, botchat.ModeChat)
	work := p.work && role == botchat.RoleLead
	a.Tools = slices.DeleteFunc(a.Tools, func(name string) bool {
		return name == "topic_merge" || !work && (name == "delegate" || name == "plan_start")
	})
	if work {
		// The scheduler still enforces the machine, pool and physical limits.
		a.Operations = []botchat.Operation{botchat.OpDelegate, botchat.OpExecute}
		a.MaxParallel = 1
		if p.agentEnabled != nil && p.agentEnabled() {
			applyDesktopBotMergePermission(row, &a)
			a.MaxParallel = desktopAgentBotLimit
		}
		a.Helpers = []string{guestwork.HelperLite}
		for _, helper := range guestwork.Agents {
			a.Helpers = append(a.Helpers, helper.ID)
		}
	}
	for _, name := range botchat.P2ToolNames(role, botchat.ModeTriage) {
		if !slices.Contains(a.Tools, name) {
			a.Tools = append(a.Tools, name)
		}
	}
	return a, nil
}

func (h *Hub) enableBotChat(ctx context.Context, selection string) error {
	if selection != leadChoice && selection != "none" {
		return nil
	}
	if _, err := h.Log.EnsureMainThread(ctx); err != nil {
		return err
	}
	if err := h.Tasks.Seed(ctx); err != nil {
		return err
	}
	if err := h.Log.EnableBotChat(ctx); err != nil {
		return err
	}
	bots, err := h.Store.Bots(ctx, true)
	if err != nil {
		return err
	}
	p := h.botPolicy
	p.projects = make(map[string]botProjectAccess, len(bots))
	for _, b := range bots {
		if b.ProjectID != "" {
			p.projects[b.ProjectID] = botProjectAccess{active: b.ArchivedAt == 0}
		}
	}
	h.botWake = make(chan struct{}, 1)
	h.stopBotPolicy = h.Log.Listen(func(ev event.Event) {
		if ev.Type != event.BotChanged {
			return
		}
		var change event.BotChangedPayload
		if ev.Decode(&change) != nil || change.ProjectID == "" {
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if ev.Seq > p.projects[change.ProjectID].seq {
			p.projects[change.ProjectID] = botProjectAccess{active: !change.Archived, seq: ev.Seq}
		}
	})
	return nil
}

func (h *Hub) wakeBotDelivery() {
	select {
	case h.botWake <- struct{}{}:
	default:
	}
}

// runBotDelivery advances receipts independently of an AI binding. It cannot
// claim messages, run tools, or mark a bot's messages read.
func (h *Hub) runBotDelivery(ctx context.Context) {
	router := h.botRouter
	unlisten := h.Log.Listen(func(ev event.Event) {
		if ev.Type == event.BotMessageCreated || ev.Type == event.TaskStatus {
			h.wakeBotDelivery()
		}
	})
	defer unlisten()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	deliver := func() {
		if err := router.DeliverPending(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("bot chat: inbox delivery", "err", err)
		}
	}
	deliver()
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.botWake:
			deliver()
		case <-ticker.C:
			if err := router.TickCollaborations(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("bot chat: reconcile collaborations", "err", err)
			}
			if err := router.ExpireQuestions(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("bot chat: expire questions", "err", err)
			}
			deliver()
		}
	}
}
