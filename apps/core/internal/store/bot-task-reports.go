package store

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

const TaskReportACPSeparated = 1 // First report format that never embeds ACP transcript text.

const (
	TaskReportReviewRequired = "review_required"
	TaskReportReviewNotice   = "等待改动审查，需要老板审批"
)

type TaskReportKind string

const (
	TaskReportResult   TaskReportKind = "result"
	TaskReportStatus   TaskReportKind = "status"
	TaskReportApproval TaskReportKind = "approval"
	TaskReportDelivery TaskReportKind = "delivery"
)

type TaskReportInfo struct {
	Kind  TaskReportKind `json:"report_kind,omitempty"`
	State string         `json:"report_state,omitempty"`
}

type taskReportFlags struct {
	TaskReportInfo
	Presentation  string `json:"presentation"`
	Summary       string `json:"summary,omitempty"`
	ResultSummary string `json:"result_summary,omitempty"`
	Version       int    `json:"report_version,omitempty"`
	Notice        string `json:"report_notice"`
}

// AppendTaskReport publishes the card and its short wake notice under one
// task/state key. Both remain data; the full body stays available by message ID.
func (w *Writer) AppendTaskReport(c Conversation, taskID, state, body, summary, notice string, toUser bool) error {
	return w.appendTaskReport(c, taskID, state, body, summary, notice, toUser, "")
}

// AppendAgentTaskReport labels the producer's purpose separately from text.
func (w *Writer) AppendAgentTaskReport(c Conversation, taskID, state, body, summary, notice string, toUser bool, kind TaskReportKind) error {
	return w.appendTaskReport(c, taskID, state, body, summary, notice, toUser, kind)
}

func (w *Writer) appendTaskReport(c Conversation, taskID, state, body, summary, notice string, toUser bool, kind TaskReportKind) error {
	id := taskReportID(taskID, state)
	var exists, owned bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages WHERE id=?),
 EXISTS(SELECT 1 FROM tasks t JOIN bots b ON b.project_id=t.project_id WHERE t.id=? AND b.id=? AND b.project_id<>'')`,
		id, taskID, c.BotID).Scan(&exists, &owned); err != nil {
		return err
	}
	if !owned {
		return ErrBotConflict
	}
	if exists {
		return nil
	}
	report := taskReportFlags{Presentation: "event", Summary: summary, Notice: notice}
	if kind != "" {
		report.TaskReportInfo = TaskReportInfo{Kind: kind, State: state}
		report.Version = TaskReportACPSeparated
		if kind == TaskReportResult {
			resultSummary, err := w.AgentResultSummary(taskID)
			if err != nil {
				return err
			}
			report.Summary, report.ResultSummary = "", resultSummary
		}
	}
	flags, err := json.Marshal(report)
	if err != nil {
		return err
	}
	routes := []event.BotRoute{{Recipient: "bot:" + c.BotID, Authority: "data"}}
	if toUser {
		routes = append(routes, event.BotRoute{Recipient: "user", Authority: "data"})
	}
	base := event.New(event.MessageAssistant, event.ActorSystem, c.ThreadID, event.MessagePayload{MessageID: id, Content: body})
	_, _, err = w.AppendBotMessage(base, event.BotMessageRoutedPayload{
		ConversationID: c.ID, MessageID: id, From: "system", Origin: "system", Kind: "report",
		Flags: flags, About: []event.BotObject{{Type: "task", ID: taskID}}, Routes: routes,
	})
	return err
}

func taskReportID(taskID, state string) string {
	return fmt.Sprintf("task-report-%x", sha256.Sum256([]byte(taskID+"\x00"+state)))
}

// TaskReportStateKey matches the immutable deduplication key of a task report.
// Several producers can share a state, so a matched key does not prove its kind.
func (m ConversationMessage) TaskReportStateKey(taskID, state string) bool {
	return m.ID == taskReportID(taskID, state)
}

// TaskReportTask identifies the task of a system-owned report, not a helper reply.
func (m ConversationMessage) TaskReportTask() string {
	if m.Origin == "system" && m.From == "system" && m.BotKind == "report" && !m.Legacy {
		for _, about := range m.About {
			if about.Type == "task" {
				return about.ID
			}
		}
	}
	return ""
}

// TaskReportNotice is for implicit model context only, not for timeline or
// thread_read. Older task reports have no reliable state field to quote.
func (m ConversationMessage) TaskReportNotice() string {
	taskID := m.TaskReportTask()
	if taskID == "" {
		return ""
	}
	var flags taskReportFlags
	if json.Unmarshal(m.Flags, &flags) != nil || flags.Notice == "" {
		flags.Notice = "有一条历史状态汇报，按需查看"
	}
	return fmt.Sprintf("任务 %s：%s（卡片消息 %s）。", taskID, flags.Notice, m.ID)
}
