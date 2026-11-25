package autowork

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// StartPlan is the retained plan_start hook. Its execution authorization comes
// from the immutable plan approval, not from the model or plan delivery prose.
func (b *BotBridge) StartPlan(ctx context.Context, w *store.Writer, bt tool.BotTurn, p store.Plan, execute bool) (string, error) {
	if !b.enabled() || bt.Policy.ProjectID != p.ProjectID || bt.Policy.Mode != botchat.ModeChat {
		return "", botchat.ErrDenied
	}
	p, err := readApprovedPlan(ctx, w, p.ID)
	if err != nil || bt.Policy.ProjectID != p.ProjectID {
		return "", botchat.ErrDenied
	}
	if !slices.Contains(bt.Policy.ApprovalSeqs, p.ApprovedSeq) && !tool.HasBotInstruction(ctx, w, bt) {
		return "", botchat.ErrDenied
	}
	ids, err := b.startApproved(ctx, w, bt.Policy, p, execute)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(map[string]any{"plan_id": p.ID, "task_ids": ids})
	return string(raw), err
}

// StartApprovedPlan is the old Approve/Start endpoint's P2 adapter. User
// approval is already committed; all task registrations and PlanStarted are
// then committed together or left retryable as one batch. No legacy fallback.
func (s *Service) StartApprovedPlan(ctx context.Context, id string) ([]TaskView, error) {
	b := s.bot
	if !b.enabled() {
		return nil, botchat.ErrDenied
	}
	var tasks []string
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		p, err := readApprovedPlan(ctx, w, id)
		if err != nil {
			return err
		}
		row, err := w.BotForProject(p.ProjectID)
		if err != nil {
			return botchat.ErrDenied
		}
		g, err := directoryGrant(ctx, w, p.ProjectID)
		if err != nil {
			return botchat.ErrDenied
		}
		turn := botchat.Turn{Mode: botchat.ModeChat, BotID: row.ID, ProjectID: row.ProjectID, Generation: p.ApprovedSeq, PermVersion: row.PermVersion, DirectoryEpoch: BotDirectoryEpoch(g.Epoch)}
		tasks, err = b.startApproved(ctx, w, turn, p, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.poke()
	out := make([]TaskView, 0, len(tasks))
	for _, id := range tasks {
		v, err := s.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func readApprovedPlan(ctx context.Context, w *store.Writer, id string) (store.Plan, error) {
	var p store.Plan
	var body string
	err := w.Tx().QueryRowContext(ctx, `SELECT id,project_id,topic_id,version,title,status,body,approved_by,approved_seq,approved_at FROM plans WHERE id=?`, id).
		Scan(&p.ID, &p.ProjectID, &p.TopicID, &p.Version, &p.Title, &p.Status, &body, &p.ApprovedBy, &p.ApprovedSeq, &p.ApprovedAt)
	if err != nil || p.ApprovedBy != event.ActorUser || p.ApprovedSeq <= 0 || p.ApprovedAt <= 0 || (p.Status != event.PlanApprovedSt && p.Status != event.PlanExecuting) {
		return p, botchat.ErrDenied
	}
	if err := json.Unmarshal([]byte(body), &p.Body); err != nil || len(p.Body.Tasks) == 0 || len(p.Body.Tasks) > 16 {
		return p, botchat.ErrDenied
	}
	return p, nil
}

func (b *BotBridge) startApproved(ctx context.Context, w *store.Writer, turn botchat.Turn, p store.Plan, execute bool) ([]string, error) {
	if _, err := b.s.runtime(); err != nil {
		return nil, err
	}
	perms, err := b.effective(ctx, w, turn.BotID)
	if err != nil || perms.ProjectID != p.ProjectID {
		return nil, botchat.ErrDenied
	}
	g, err := directoryGrant(ctx, w, p.ProjectID)
	if err != nil || BotDirectoryEpoch(g.Epoch) != turn.DirectoryEpoch {
		return nil, botchat.ErrDenied
	}
	settings, err := botSettings(ctx, w)
	if err != nil {
		return nil, err
	}
	// Keep the approved-sequence key stable if discussion threads move or
	// become archived; TopicID still identifies the actual plan discussion.
	c, err := w.BotMainConversation(turn.BotID)
	if err != nil || c.ArchivedAt != 0 {
		return nil, botchat.ErrDenied
	}
	// A plan root lives while that exact user-approved version stays valid.
	// It has no independent user-set deadline in P2.
	until := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	targets := []botchat.ObjectRef{{Type: botchat.ObjectPlan, ID: p.ID}, {Type: botchat.ObjectTopic, ID: p.TopicID}}
	rootScope := botchat.ProjectScope{ProjectID: p.ProjectID, Scope: botchat.Scope{Objects: targets, Operations: []botchat.Operation{botchat.OpDelegate, botchat.OpExecute}}}
	scope := botchat.Scope{Objects: targets, Operations: []botchat.Operation{botchat.OpExecute}}
	ids := make([]string, len(p.Body.Tasks))
	for i, task := range p.Body.Tasks {
		// Use the already assigned helper on replay, not today's default.
		helper := settings.Default
		err := w.Tx().QueryRowContext(ctx, `SELECT a.helper FROM auto_work a JOIN bot_delegations d ON d.id=a.delegation_id
		 WHERE a.thread_id=? AND a.first_seq=? AND a.idx=? AND a.bot_id=? AND d.source_seq=? AND d.task_index=?`, c.ThreadID, p.ApprovedSeq, i, turn.BotID, p.ApprovedSeq, i).Scan(&helper)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == sql.ErrNoRows && p.Status == event.PlanExecuting {
			return nil, botchat.ErrDenied
		} // do not take over a legacy batch
		pt := &botchat.PlanTask{PlanID: p.ID, Version: int64(p.Version), Ordinal: i}
		root := botchat.Grant{ID: fmt.Sprintf("plan:%s:%d", p.ID, i), Kind: botchat.GrantPlanApproved, BotID: turn.BotID, SourceSeq: p.ApprovedSeq,
			Scope: rootScope, ExpiresAt: until, Plan: &botchat.PlanApproval{Task: *pt, CurrentVersion: pt.Version, Actor: botchat.Actor{Kind: botchat.ActorUser, ID: "user"}, Approved: true}}
		t := turn
		t.GrantIDs = []string{root.ID}
		// This specific event (already verified by checkRoot) is a user's
		// approval of this task, independent of any accompanying data turn.
		t.ApprovalSeqs = []int64{p.ApprovedSeq}
		a := botchat.Authorization{Now: time.Now(), Stage: botchat.StageApproval, Operation: botchat.OpDelegate, Turn: t, Perms: perms,
			Grant: root, Directory: botchat.DirectoryGrant{Active: true, Epoch: turn.DirectoryEpoch, Scope: rootScope}, Assignee: botchat.Assignee{HelperID: helper},
			ProjectID: p.ProjectID, Targets: targets, NewScope: &scope, Deadline: until, PlanTask: pt}
		if err := b.checkAuthorization(ctx, w, &a, ""); err != nil {
			return nil, err
		}
		if !slices.Contains(a.Rules.Allowed, botchat.OpExecute) {
			return nil, botchat.ErrDenied
		}
		r := Request{ThreadID: c.ThreadID, TopicID: p.TopicID, ProjectID: p.ProjectID, PlanID: p.ID, SourceSeq: p.ApprovedSeq, Index: i,
			Helper: helper, Kind: task.Kind, Title: task.Title, Goal: task.Goal, Acceptance: task.Acceptance}
		if task.Kind == "dev" || task.Kind == "review" {
			r.Acceptance += "\n\n方案的验收标准：\n- " + strings.Join(p.Body.Acceptance, "\n- ")
			r.Acceptance = strings.ToValidUTF8(r.Acceptance[:min(3900, len(r.Acceptance))], "")
		}
		if len(task.DependsOn) > 16 {
			return nil, botchat.ErrInvalid
		}
		for _, d := range task.DependsOn {
			if d < 0 || d >= i {
				return nil, botchat.ErrInvalid
			}
			if execute {
				r.DependsOn = append(r.DependsOn, ids[d])
			}
		}
		if err := normalizeRequest(&r); err != nil {
			return nil, err
		}
		if !execute {
			continue
		}
		receipt, err := b.create(ctx, w, c, a, r)
		if err != nil {
			return nil, err
		}
		ids[i] = receipt.TaskID
	}
	if execute && p.Status == event.PlanApprovedSt {
		if _, err := w.Append(event.New(event.PlanStarted, event.ActorSupervisor, c.ThreadID, event.PlanActionPayload{PlanID: p.ID, TaskIDs: ids})); err != nil {
			return nil, err
		}
		return ids, b.s.syncPlan(ctx, w, p.ID)
	}
	return ids, nil
}

func (s *Service) syncPlan(ctx context.Context, w *store.Writer, id string) error {
	r := &botchat.Router{}
	if s.bot != nil && s.bot.options.Router != nil {
		r = s.bot.options.Router
	}
	return r.SyncPlanTodo(ctx, w, id)
}
