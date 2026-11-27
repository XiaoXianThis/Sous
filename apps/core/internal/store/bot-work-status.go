package store

// TaskStatus is display data, not execution or delivery authorization.
type TaskStatus struct {
	State   string `json:"state"`
	Phase   string `json:"phase,omitempty"`
	HasTodo bool   `json:"has_todo,omitempty"`
}

// TaskStatusFacts uses the task and session aliases a and s used by the read views.
const TaskStatusFacts = `
 COALESCE((SELECT d.state FROM bot_merge_entries d WHERE d.task_id=a.id AND d.project_id=a.project_id ORDER BY d.candidate_rev DESC LIMIT 1),''),
 COALESCE((SELECT l.state FROM bot_work_leases l WHERE l.task_id=a.id AND l.kind='execution' AND l.state IN ('active','draining')),''),
 EXISTS(SELECT 1 FROM bot_agent_turns turn WHERE turn.agent_id=s.id AND turn.state IN ('intended','accepted','running','cancelling')),
 EXISTS(SELECT 1 FROM bot_agent_asks q WHERE q.agent_id=s.id AND q.state='open' AND q.wait=1),
 EXISTS(SELECT 1 FROM bot_todos t JOIN conversations c ON c.id=t.conversation_id
  WHERE t.kind IN ('blocked_work','blocked_change') AND t.source_id=a.id AND t.closed_at=0 AND c.bot_id=a.bot_id)`

func PublicTaskStatus(work, delivery, session, lease string, prompt, ask, todo bool) TaskStatus {
	out := TaskStatus{State: work, HasTodo: todo}
	if work == "done" {
		switch delivery {
		case "merged":
			out.State = "merged"
		case "rejected":
			out.State = "discarded"
		case "branch_intended":
			out.Phase = "preparing"
		case "queued":
			out.Phase = "merge_queued"
		case "reviewing":
			out.Phase = "verifying"
		case "apply_intended":
			out.Phase = "merging"
		case "conflict":
			out.Phase = "merge_conflict"
		case "blocked", "uncertain":
			out.Phase = "delivery_blocked"
		}
		return out
	}
	if work != "running" || session == "interrupted" || session == "blocked" {
		return out
	}
	switch {
	case lease == "draining" || session == "draining":
		out.Phase = "draining"
	case session == "starting":
		out.Phase = "preparing"
	case session == "waiting_quota", session == "idle":
		out.Phase = session
	case ask || session == "waiting_answer":
		out.Phase = "waiting_answer"
	case session == "recovering":
		out.Phase = session
	case prompt:
		out.Phase = "prompting"
	}
	return out
}
