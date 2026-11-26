package store

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

const (
	TaskReportReviewRequired = "review_required"
	TaskReportReviewNotice   = "等待改动审查，需要老板审批"
)

type taskReportFlags struct {
	Presentation string `json:"presentation"`
	Summary      string `json:"summary,omitempty"`
	Notice       string `json:"report_notice"`
}

// AppendTaskReport publishes the card and its short wake notice under one
// task/state key. Both remain data; the full body stays available by message ID.
func (w *Writer) AppendTaskReport(c Conversation, taskID, state, body, summary, notice string, toUser bool) error {
	id := fmt.Sprintf("task-report-%x", sha256.Sum256([]byte(taskID+"\x00"+state)))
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
	flags, err := json.Marshal(taskReportFlags{Presentation: "event", Summary: summary, Notice: notice})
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

// TaskReportNotice is for implicit model context only, not for timeline or
// thread_read. Older task reports have no reliable state field to quote.
func (m ConversationMessage) TaskReportNotice() string {
	if m.Origin != "system" || m.From != "system" || m.BotKind != "report" {
		return ""
	}
	for _, about := range m.About {
		if about.Type != "task" {
			continue
		}
		var flags taskReportFlags
		if json.Unmarshal(m.Flags, &flags) != nil || flags.Notice == "" {
			flags.Notice = "有一条历史状态汇报，按需查看"
		}
		return fmt.Sprintf("任务 %s：%s（卡片消息 %s）。", about.ID, flags.Notice, m.ID)
	}
	return ""
}
