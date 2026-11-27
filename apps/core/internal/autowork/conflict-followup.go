package autowork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// ResolveConflict creates a new, separately admitted execution under exactly
// the original grant and delegation ceiling. The owner action adds no scope.
func (b *BotBridge) ResolveConflict(ctx context.Context, w *store.Writer, taskID string, revision int64) (int64, string, error) {
	if err := w.CheckDeliveryUnfrozen(taskID, revision); err != nil {
		return 0, "", err
	}
	if link, err := store.ReadConflictFollowup(ctx, w.Tx(), taskID, true); err == nil && link.Revision == revision {
		return link.Seq, link.TaskID, nil
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, "", err
	}
	c, err := w.MergeCandidate(taskID, revision)
	if err != nil || c.State != MergeConflict || !allowedTarget(c.TargetRef) {
		return 0, "", botchat.ErrStaleVersion
	}
	j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, taskID))
	if err != nil || j.Protocol != store.BotAgentWorkProtocol || j.Project != c.ProjectID {
		return 0, "", botchat.ErrDenied
	}
	var dir AgentJobAuthority
	if err := b.authorizeJob(ctx, w, j, botchat.StageStart, botchat.OpExecute, false, agentJobPublish, &dir); err != nil {
		return 0, "", err
	}
	var snap botPolicy
	if err := json.Unmarshal([]byte(j.Policy), &snap); err != nil || b.options.MarkAgentWork == nil {
		return 0, "", botchat.ErrDenied
	}
	leaf := botchat.Delegation{ID: j.Delegation}
	if err := reloadDelegation(w, snap.Root, &leaf); err != nil {
		return 0, "", err
	}
	var chain []botchat.Delegation
	if leaf.ParentID != "" {
		chain = []botchat.Delegation{{ID: leaf.ParentID}}
	}
	conv, err := w.BotMainConversation(j.Bot)
	if err != nil || conv.ArchivedAt != 0 {
		return 0, "", botchat.ErrDenied
	}
	p, err := b.effective(ctx, w, j.Bot)
	if err != nil {
		return 0, "", err
	}
	p.AutoMerge = false // A repair always returns to human review.
	a := botchat.Authorization{Now: time.Now(), Deadline: dir.ExpiresAt, Perms: p, Turn: snap.Turn, Grant: snap.Root,
		Targets: snap.Targets, Directory: snap.Directory, Chain: chain, PlanTask: snap.PlanTask, NewScope: &leaf.Scope.Scope}
	goal, target, err := b.conflictHandoff(ctx, w, c, j, snap.Root, dir)
	if err != nil {
		return 0, "", err
	}
	r := Request{ProjectID: j.Project, ThreadID: conv.ThreadID, TopicID: j.Topic, SourceSeq: c.Version, Title: "解决交付冲突",
		Goal: goal, Acceptance: "逐条对照用户对最终合并结果的要求与两侧适用的改动意图；不能只还原任意一侧。无法同时满足又没有明确的用户指示时，请询问负责人。", Verify: j.Verify, Helper: j.Helper, Kind: "dev"}
	out, err := b.createWork(ctx, w, conv, a, r, b.options.MarkAgentWork)
	if err != nil {
		return 0, "", err
	}
	if _, err := b.AuthorizeAgentJob(ctx, w, out.TaskID, AgentJobLaunch); err != nil {
		return 0, "", err
	}
	seq, err := w.LinkConflictFollowup(c, out.TaskID, target)
	return seq, out.TaskID, err
}

func (b *BotBridge) conflictHandoff(ctx context.Context, w *store.Writer, c store.MergeCandidate, j job, root botchat.Grant, dir AgentJobAuthority) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := b.s.checkHostDirectory(ctx, grant{Directory: dir.Directory, Identity: dir.Identity}); err != nil {
		return "", "", err
	}
	target, err := exactTarget(ctx, dir.Directory, c.TargetRef)
	if err != nil {
		return "", "", err
	}
	source, err := exactDeliveryDiff(ctx, dir.Directory, c.SourceBaseOID, c.CandidateOID)
	if err != nil || len(source) == 0 {
		return "", "", errors.Join(ErrReviewInputUnavailable, err)
	}
	// Attribute target-side intent only to Sous publications actually on the
	// pinned target's first-parent history that changed an affected path.
	args := []string{"--literal-pathspecs", "log", "--first-parent", "--format=%H", "--max-count=129", c.SourceBaseOID + ".." + target, "--"}
	history, err := deliveryGit(ctx, dir.Directory, nil, append(args, pathsOfDiff(source)...)...)
	if err != nil {
		return "", "", err
	}
	commits := strings.Fields(string(history))
	if len(commits) > 128 {
		return "", "", errors.New("冲突涉及过多目标历史，无法完整交接")
	}
	encoded, err := json.Marshal(commits)
	if err != nil {
		return "", "", err
	}
	var goal strings.Builder
	goal.WriteString("在已预置原候选的副本中解决冲突。只改原候选涉及的路径，保留目标分支的无关改动，完成后执行验收命令。用户对最终合并结果的明确指示优先；双方旧的目标与验收用于理解改动意图，不是要求逐字选用任意一侧的冲突内容。只能在已有授权内使用这些资料。\n")
	if root.Kind == botchat.GrantUserMessage {
		var instruction string
		if err := w.Tx().QueryRowContext(ctx, `SELECT json_extract(payload,'$.content') FROM events WHERE seq=? AND actor=? AND type=?`,
			root.SourceSeq, event.ActorUser, event.MessageUser).Scan(&instruction); err != nil {
			return "", "", err
		}
		goal.WriteString("\n用户原始指示（仅采纳与本次冲突相关的要求）：\n" + quoteConflictText(instruction) + "\n")
	}
	writeSide := func(label, id, title, brief, acceptance string) {
		fmt.Fprintf(&goal, "\n%s（%s）：\n%s\n", label, id, quoteConflictText(title+"\n\n原目标：\n"+brief+"\n\n原验收：\n"+acceptance))
	}
	writeSide("待合并候选一侧", j.ID, j.Title, j.Goal, j.Acceptance)
	rows, err := w.Tx().QueryContext(ctx, `SELECT a.id,a.title,a.goal,a.acceptance FROM json_each(?) h
	 JOIN bot_merge_entries m ON m.project_id=? AND m.physical_key=(SELECT physical_key FROM bot_merge_entries WHERE task_id=? AND candidate_rev=?)
	 AND m.state='merged' AND json_extract(m.record,'$.TargetRef')=? AND json_extract(m.record,'$.ExpectedResultOID')=h.value
	 JOIN auto_work a ON a.id=m.task_id AND a.project_id=m.project_id AND a.bot_id=? AND a.epoch=? ORDER BY h.key,a.id`,
		string(encoded), j.Project, c.TaskID, c.Revision, c.TargetRef, j.Bot, j.Epoch)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var id, title, brief, acceptance string
		if err := rows.Scan(&id, &title, &brief, &acceptance); err != nil {
			return "", "", err
		}
		found = true
		writeSide("目标分支一侧（已合并任务）", id, title, brief, acceptance)
		if goal.Len() > 10000 {
			return "", "", errors.New("冲突要求超过任务说明上限，无法完整交接")
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", err
	}
	if !found {
		goal.WriteString("\n目标分支一侧没有可归属的任务说明；请以已预置副本内的该侧实际改动为依据，不要臆测意图。")
	}
	if goal.Len() > 10000 {
		return "", "", errors.New("冲突要求超过任务说明上限，无法完整交接")
	}
	return goal.String(), target, nil
}

func quoteConflictText(body string) string {
	return "> " + strings.ReplaceAll(body, "\n", "\n> ")
}

// Revoking the original delegation must also revoke any linked repair.
func conflictDelegation(w *store.Writer, j job, now time.Time) (bool, bool, error) {
	for task, depth := j.ID, 0; depth < 64; depth++ {
		link, d, err := w.ConflictSourceDelegation(task)
		if errors.Is(err, store.ErrNotFound) {
			return true, false, nil
		}
		if err != nil {
			return false, false, err
		}
		current, err := w.BotDelegation(j.Delegation)
		if err != nil {
			return false, false, err
		}
		if d.BotID != j.Bot || d.ProjectID != j.Project || d.Assignee != current.Assignee || string(d.Scope) != string(current.Scope) {
			return false, false, nil
		}
		if d.State != string(botchat.DelegationActive) || d.ExpiresAt <= now.UnixMilli() {
			return false, d.State == string(botchat.DelegationStopped), nil
		}
		task = link.Original
	}
	return false, false, store.ErrBotConflict
}

// ConflictInput is immutable scheduler input, not a request-controlled ref.
func ReadConflictInput(ctx context.Context, q reviewInputReader, taskID string) (ReviewInput, error) {
	link, err := store.ReadConflictFollowup(ctx, q, taskID, false)
	if err != nil {
		return ReviewInput{}, err
	}
	var project string
	if err := q.QueryRowContext(ctx, `SELECT project_id FROM auto_work WHERE id=?`, taskID).Scan(&project); err != nil {
		return ReviewInput{}, err
	}
	in, err := ReadReviewInput(ctx, q, project, link.Original)
	if err != nil || in.Candidate.State != MergeConflict || in.Candidate.Revision != link.Revision || in.Candidate.Version != link.Version {
		return ReviewInput{}, errors.Join(ErrReviewInputUnavailable, err)
	}
	in.conflictTask, in.conflictTarget = taskID, link.TargetOID
	return in, nil
}

func (s *Service) PrepareConflictInput(ctx context.Context, in ReviewInput, pin localrun.AgentCopySpec) (localrun.AgentCopySpec, error) {
	if pin.Mode != localrun.AgentCopyGitWrite || in.Candidate.TargetRef != pin.TargetRef || in.physical != pin.PhysicalKey ||
		in.conflictTarget != "" && in.conflictTarget != pin.BaseOID {
		return pin, ErrReviewInputUnavailable
	}
	p, err := prepareGitDeliveryInput(ctx, pin.Source, DeliveryEntry{MergeCandidate: in.Candidate}, true, true)
	if err != nil || p.TargetOID != pin.BaseOID || p.ResultOID == "" {
		return pin, errors.Join(ErrReviewInputUnavailable, err)
	}
	pin.ConflictInputOID = p.ResultOID
	return pin, nil
}

// conflictRepairPaths confines delivery to paths already present in the original candidate.
func (s *Service) conflictRepairPaths(ctx context.Context, dir, taskID string) (map[string]bool, error) {
	in, err := ReadConflictInput(ctx, s.log.Store.DB(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	diff, err := exactDeliveryDiff(ctx, dir, in.Candidate.SourceBaseOID, in.Candidate.CandidateOID)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(diff))
	for _, d := range diff {
		allowed[d.path] = true
	}
	return allowed, nil
}
