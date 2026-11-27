package store

import (
	"encoding/json"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

// project updates the views for one stored event, inside the write transaction.
func project(w *Writer, ev event.Event) error {
	ctx, tx := w.ctx, w.tx
	if ev.Type.IsBotAgents() {
		return projectBotAgents(w, ev)
	}
	if err := enqueueEffects(w, ev); err != nil {
		return err
	}
	switch ev.Type {
	case event.BotBackfilled, event.BotPut, event.BotConversationPut, event.BotMessageRouted,
		event.BotDelegationPut, event.BotTurnStarted, event.BotTurnFinished, event.BotTurnModelRetry, event.BotTurnStep,
		event.BotInboxProcessed, event.BotAutoWorkAssigned, event.BotMessageReceipt, event.BotConversationRead, event.BotTodoChanged:
		return projectBotChat(w, ev)
	case event.MeetingClosed, event.MeetingReopened, event.MeetingHostSet, event.MinutesDrafted, event.MinutesPosted:
		return projectMeeting(w, ev)
	case event.NotePut, event.NoteDeleted, event.NoteSent:
		return projectNote(w, ev)
	case event.SignalReceived, event.SignalTriaged, event.TopicOpened, event.TopicBoard, event.TopicLinked, event.TopicMerged, event.TopicEnd,
		event.PlanDrafted, event.PlanRevised, event.PlanSubmitted, event.PlanApproved, event.PlanRejected, event.PlanStarted, event.PlanCompleted, event.PlanCommented:
		return projectPlans(w, ev)
	case event.ApprovalChecked:
		return projectApprovalCheck(w, ev)
	case event.ThreadCreated:
		var p event.ThreadCreatedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		host := ""
		if p.Host != nil {
			raw, err := json.Marshal(p.Host)
			if err != nil {
				return err
			}
			host = string(raw)
		}
		status := ""
		if p.Kind == event.KindMeeting {
			status = event.MeetingOpen
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO threads(id, title, kind, project_id, created_at, updated_at, parent_thread_id, parent_topic_id, meeting_topic, brief, host, meeting_status) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			ev.ThreadID, p.Title, p.Kind, p.ProjectID, ev.TS, ev.TS, p.ParentThreadID, p.ParentTopicID, p.MeetingTopic, p.Brief, host, status)
		return err

	case event.MessageUser, event.MessageAssistant:
		var p event.MessagePayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		role := "user"
		if ev.Type == event.MessageAssistant {
			role = "assistant"
		}
		mctx := ""
		if !p.Context.Empty() {
			raw, _ := json.Marshal(p.Context)
			mctx = string(raw)
		}
		atts := ""
		if len(p.Attachments) > 0 {
			raw, _ := json.Marshal(p.Attachments)
			atts = string(raw)
		}
		source := ""
		if p.Source != nil {
			raw, _ := json.Marshal(p.Source)
			source = string(raw)
		}
		tools := ""
		if len(p.Tools) > 0 {
			raw, _ := json.Marshal(p.Tools)
			tools = string(raw)
		}
		topic, err := topicOfMessage(w, ev, p.MessageID, role, p.Kind, p.TopicID, p.TopicTitle, p.Content)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages(id, thread_id, role, content, error, reply_to, kind, event_seq, created_at, context, attachments, source, tools, topic_id, task_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.MessageID, ev.ThreadID, role, p.Content, p.Error, p.ReplyTo, p.Kind, ev.Seq, ev.TS, mctx, atts, source, tools, topic, ev.TaskID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE threads SET updated_at = ? WHERE id = ?`, ev.TS, ev.ThreadID)
		return err

	case event.TopicUpdated, event.MessageMoved:
		return projectTopic(w, ev)

	case event.MessageTools:
		var p event.MessageToolsPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		tools := ""
		if len(p.Tools) > 0 {
			raw, _ := json.Marshal(p.Tools)
			tools = string(raw)
		}
		_, err := tx.ExecContext(ctx, `UPDATE messages SET tools = ? WHERE id = ? AND thread_id = ?`, tools, p.MessageID, ev.ThreadID)
		return err

	case event.ThreadCompacted:
		var p event.CompactedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		profile, _ := json.Marshal(nonNilSlice(p.Profile))
		segment := p.Segment
		if p.BotChat {
			if !w.botChat || segment <= 0 {
				return ErrBotConflict
			}
			segment = -segment // same topic thread, disjoint legacy/bot segments
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO thread_segments(thread_id, segment, covers_up_to, summary, profile, reason, model, input_tokens, event_seq, created_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(thread_id, segment) DO UPDATE SET covers_up_to = excluded.covers_up_to, summary = excluded.summary,
			   profile = excluded.profile, reason = excluded.reason, model = excluded.model,
			   input_tokens = excluded.input_tokens, event_seq = excluded.event_seq, created_at = excluded.created_at`,
			ev.ThreadID, segment, p.CoversUpTo, p.Summary, string(profile), p.Reason, p.Model, p.InputTokens, ev.Seq, ev.TS)
		return err

	case event.MemoryPut:
		var p event.MemoryPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		if p.Scope != nil {
			if !w.botChat {
				return ErrBotChatDisabled
			}
			if *p.Scope != "" {
				b, err := w.BotForProject(*p.Scope)
				if err != nil {
					return err
				}
				if b.ProjectID != *p.Scope || b.ArchivedAt != 0 {
					return ErrBotConflict
				}
			}
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO memories(id, kind, content, source_event, created_at, updated_at,scope,scope_explicit) VALUES (?,?,?,?,?,?,COALESCE(?,''),?)
			 ON CONFLICT(id) DO UPDATE SET kind = excluded.kind, content = excluded.content,
			   source_event = excluded.source_event, updated_at = excluded.updated_at,
			   scope = CASE WHEN excluded.scope_explicit THEN excluded.scope ELSE memories.scope END,
			   scope_explicit = max(memories.scope_explicit,excluded.scope_explicit)`,
			p.MemoryID, p.Kind, p.Content, ev.Seq, ev.TS, ev.TS, p.Scope, p.Scope != nil)
		return err

	case event.MemoryDeleted:
		var p event.MemoryPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE id = ?`, p.MemoryID)
		return err

	case event.NodePaired, event.NodeUpdated, event.NodeRevoked, event.NodeOnline, event.NodeOffline, event.NodeInventory,
		event.RunQueued, event.RunStarted, event.RunUpdate, event.RunEnded,
		event.RunPaused, event.RunResumed, event.RunMessage, event.RunMessageDelivered, event.RunArchived,
		event.RunTurn, event.ConsultClosed,
		event.ApprovalRequested, event.ApprovalDecided, event.ApprovalEscalated:
		return projectRun(w, ev)

	case event.SchedulePut, event.ScheduleDeleted, event.TriggerFired, event.InspectorFinding:
		return projectAuto(w, ev)

	case event.TaskCreated, event.TaskUpdated, event.TaskStatus, event.TaskReviewed, event.TaskGit,
		event.ProjectPut, event.ProjectDeleted, event.ProjectArchived, event.ProjectDeployed:
		return projectTask(w, ev)

	case event.PersonaPut, event.PersonaDeleted, event.NodeRepos, event.NodeRole:
		return projectWorkbench(w, ev)

	case event.UsageRecorded:
		var p event.UsagePayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO usage(event_seq, ts, provider, model, role, input_tokens, output_tokens, cached_tokens, thread_id, task_id, run_id)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			ev.Seq, ev.TS, p.Provider, p.Model, p.Role, p.InputTokens, p.OutputTokens, p.CachedTokens,
			null(ev.ThreadID), null(ev.TaskID), null(ev.RunID))
		return err
	}
	return nil
}
