// Package leadagent assembles the resident first-party lead ("Sous",
// decision D6): the in-process supervisor loop in lead mode, with tools
// that hand work to local helpers (autowork) and a per-turn board.
package leadagent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/attach"
	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/plans"
	"github.com/XiaoXianThis/Sous/apps/core/internal/prompts"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

// Name is the binding and module name of the lead.
const Name = "lead"

// Model is the model the lead thinks with.
type Model struct {
	ID, Effort string
	// Identity is a safe fingerprint of the configuration (no secrets).
	Identity string
	Provider provider.Provider
	// ContextWindow is the model's window in tokens; 0 means the default.
	ContextWindow int
}

// Options configure a lead module.
type Options struct {
	Model Model
	// Probe tests the model with real requests before the module is bound;
	// nil sends one short text request.
	Probe func(context.Context) error
	// TaskBatch and Gather override the supervisor's waits (tests use
	// negative values for none); 0 keeps the defaults.
	TaskBatch, Gather time.Duration
	Now               func() time.Time
}

// New assembles the lead for a Hub.
func New(d hub.AgentDeps, o Options) (hub.AgentModule, error) {
	return newModule(d, o, nil)
}

// NewBot assembles the opted-in desktop binding. Hub must backfill before
// Start and run the delivery pump independently (also with no model bound).
func NewBot(d hub.AgentDeps, o Options, bot supervisor.BotOptions) (hub.AgentModule, error) {
	bot.BindingVersion = o.Model.Identity
	if bot.Team == nil && d.AutoWork != nil {
		bot.Team = func(ctx context.Context, projectID string) ([]supervisor.BotTeamItem, error) {
			tasks, err := d.AutoWork.List(ctx, projectID, false)
			if err != nil {
				return nil, err
			}
			var out []supervisor.BotTeamItem
			for _, task := range tasks {
				state := stateText(task.State)
				if task.State == autowork.StateDone {
					pending, err := d.Log.Store.MergeReviewPending(ctx, task.ID)
					if err != nil {
						return nil, err
					}
					if pending {
						state = "等待改动审查"
					}
				}
				out = append(out, supervisor.BotTeamItem{ID: task.ID, Title: task.Title, Helper: task.Helper, State: state})
				if len(out) == 10 {
					break
				}
			}
			return out, nil
		}
	}
	if bot.Capacity == nil && d.AutoWork != nil {
		bot.Capacity = func(ctx context.Context, b store.Bot, botLimit int) (int, int, int, int, error) {
			return d.AutoWork.BotSlotCapacity(ctx, b.ID, b.ProjectID, botLimit)
		}
	}
	return newModule(d, o, &bot)
}

func newModule(d hub.AgentDeps, o Options, bot *supervisor.BotOptions) (hub.AgentModule, error) {
	m := o.Model
	if m.Provider == nil || strings.TrimSpace(m.ID) == "" || m.Identity == "" {
		return hub.AgentModule{}, errors.New("负责人还没有可用的模型")
	}
	if d.Log == nil || d.Config == nil {
		return hub.AgentModule{}, errors.New("负责人缺少工作区")
	}
	prov := provider.WithRetry(provider.WithEffort(m.Provider, m.Effort), 3, 2*time.Second)
	gather := o.Gather
	switch {
	case gather == 0:
		gather = supervisor.DefaultGather
	case gather < 0:
		gather = 0
	}
	opt := supervisor.Options{
		Log: d.Log, Provider: prov, Model: m.ID, Tools: Tools(d), Now: o.Now,
		Environment:    Board(d, o.Now),
		Compactor:      prov,
		CompactorModel: m.ID,
		Attachments:    attach.Open(filepath.Join(d.Config.DataDir, "attachments")),
		TaskBatch:      o.TaskBatch,
		Gather:         gather,
		// The lead starts resident: pending input is answered at once.
		KeepPendingWithoutModel: true,
		Lead:                    true,
		System:                  prompts.Lead,
		HideOnInternal:          HideOnInternal,
	}
	if d.Plans != nil {
		opt.TriageTools = plans.TriageTools
	}
	if m.ContextWindow > 0 {
		opt.ContextWindow = func(context.Context) int { return m.ContextWindow }
	}
	if d.Tasks != nil {
		opt.DescribeContext = d.Tasks.DescribeContext
	}
	if bot != nil {
		opt.Bot = bot
		opt.Provider = provider.WithEffort(m.Provider, m.Effort) // requests are metered in the bot loop
		opt.Compactor = opt.Provider
		opt.Tools, opt.Environment, opt.DescribeContext = nil, nil, nil
		if bot.Gather == 0 {
			bot.Gather = o.Gather
		}
	}
	if d.AutoWork != nil && bot == nil {
		opt.TaskState = func(ctx context.Context, id string) (string, bool) {
			v, err := d.AutoWork.Get(ctx, id)
			if err != nil {
				return "", false
			}
			return v.State, true
		}
	}
	sup := supervisor.New(opt)
	probe := o.Probe
	if probe == nil {
		probe = func(ctx context.Context) error { return Probe(ctx, prov, m.ID) }
	}
	return hub.AgentModule{
		Name: Name, Identity: m.Identity, Probe: probe,
		Start: sup.Start, Wait: sup.Wait, Active: sup.Active, PauseIfIdle: sup.PauseIfIdle, Resume: sup.Resume,
		Available: func(context.Context) bool { return true },
		Routes:    []httpapi.Routes{sup.Routes},
	}, nil
}

// Probe sends one synthetic request with no workspace data.
func Probe(ctx context.Context, p provider.Provider, model string) error {
	resp, err := p.Stream(ctx, provider.Request{Model: model, System: "Connection check.", MaxTokens: 16,
		Messages: []provider.Message{provider.Text(provider.RoleUser, "Reply OK only.")}}, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(resp.Message.PlainText()) == "" && len(resp.Message.ToolCalls()) == 0 {
		return errors.New("模型没有返回内容")
	}
	return nil
}

// Board is the lead's per-turn environment: the projects it may hand work
// to, the unfinished tasks and what waits for the user. It goes into the
// tail of the newest message (prompts.Tail), never the system prompt.
func Board(d hub.AgentDeps, now func() time.Time) func(ctx context.Context, threadID string) []string {
	if now == nil {
		now = time.Now
	}
	return func(ctx context.Context, threadID string) []string {
		scope := ""
		if t, err := d.Log.Store.Thread(ctx, threadID); err == nil {
			scope = t.ProjectID
		}
		names := map[string]string{}
		if ps, err := d.Log.Store.Projects(ctx); err == nil {
			for _, p := range ps {
				names[p.ID] = p.Name
			}
		}
		label := func(id string) string {
			if n := names[id]; n != "" {
				return fmt.Sprintf("%s（%s）", clip(n, 60), id)
			}
			return id
		}
		var lines []string
		if d.AutoWork == nil {
			return []string{"这台电脑还不能交给助手干活（没有打开本机自动执行）。"}
		}
		granted, err := d.AutoWork.Granted(ctx)
		if err != nil {
			return []string{"看板暂时读不到。"}
		}
		var allowed []string
		for _, id := range granted {
			if scope == "" || id == scope {
				allowed = append(allowed, label(id))
			}
		}
		if len(allowed) == 0 {
			lines = append(lines, "可以派活的项目：还没有（老板要先在项目里选择文件夹授权）")
		} else {
			lines = append(lines, "可以派活的项目："+strings.Join(allowed, "、"))
		}
		tasks, err := d.AutoWork.List(ctx, scope, false)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return lines
		}
		var active, waiting, finished []string
		cutoff := now().Add(-24 * time.Hour).UnixMilli()
		for _, v := range tasks {
			line := fmt.Sprintf("%s「%s」%s · %s", v.ID, clip(v.Title, 60), label(v.ProjectID), stateText(v.State))
			switch v.State {
			case autowork.StateRunning, autowork.StateQueued, autowork.StateWaitingDeps:
				if v.Phase != "" {
					line += "（" + clip(v.Phase, 60) + "）"
				}
				active = append(active, line)
			case autowork.StateAwaitingConfirm:
				waiting = append(waiting, line+"：等老板确认后才开始")
			case autowork.StateDone:
				if v.UpdatedAt >= cutoff {
					waiting = append(waiting, line+"：做完了，等老板决定合并还是丢弃")
				}
			case autowork.StateFailed, autowork.StateBlocked, autowork.StateInterrupted:
				if v.UpdatedAt >= cutoff {
					finished = append(finished, line)
				}
			}
		}
		add := func(title string, items []string, limit int) {
			if len(items) == 0 {
				return
			}
			if len(items) > limit {
				items = append(items[:limit], fmt.Sprintf("还有 %d 个", len(items)-limit))
			}
			lines = append(lines, title+"："+strings.Join(items, "；"))
		}
		if len(active) == 0 {
			lines = append(lines, "进行中的任务：没有")
		}
		add("进行中的任务", active, 12)
		add("等老板决定", waiting, 8)
		add("最近没做成的任务", finished, 5)
		return lines
	}
}

func stateText(state string) string {
	switch state {
	case autowork.StateAwaitingConfirm:
		return "待确认"
	case autowork.StateWaitingDeps:
		return "等依赖"
	case autowork.StateQueued:
		return "排队中"
	case autowork.StateRunning:
		return "进行中"
	case autowork.StateDone:
		return "已完成"
	case autowork.StateFailed:
		return "失败"
	case autowork.StateBlocked:
		return "受阻"
	case autowork.StateInterrupted:
		return "被中断"
	case autowork.StateCancelled:
		return "已取消"
	case autowork.StateMerged:
		return "已合并"
	case autowork.StateDiscarded:
		return "已丢弃"
	}
	return state
}
