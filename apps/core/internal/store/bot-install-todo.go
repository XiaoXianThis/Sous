package store

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

const HelperInstallTodoPrefix = "helper-install:"

type HelperInstallNotice struct {
	Host         string `json:"host,omitempty"`
	Task         string `json:"task,omitempty"`
	ProbeFailure string `json:"probe_failure,omitempty"`
}

type helperInstallFlags struct {
	Presentation string              `json:"presentation"`
	Install      HelperInstallNotice `json:"helper_install"`
}

func HelperInstallTodoAgent(source string) (guestwork.Agent, bool) {
	id, ok := strings.CutPrefix(source, HelperInstallTodoPrefix)
	if !ok {
		return guestwork.Agent{}, false
	}
	return guestwork.AgentByID(id)
}

func helperInstallReason(a guestwork.Agent, n HelperInstallNotice) (code, detail string) {
	if n.Host == "" {
		if n.ProbeFailure != "" {
			if guestwork.CleanInstallProbeFailure(n.ProbeFailure) != n.ProbeFailure {
				return "", ""
			}
			return guestwork.FailureAgentInstall, n.ProbeFailure
		}
		return guestwork.FailureAgentInstall, guestwork.FailureText(guestwork.FailureAgentInstall)
	}
	if n.ProbeFailure == "" && slices.Contains(a.InstallHosts(), n.Host) {
		return guestwork.FailureProxyFakeIP, guestwork.ProxyFakeIPDetail(n.Host)
	}
	return "", ""
}

func (w *Writer) installTodoConversation(a guestwork.Agent, task string) (Conversation, error) {
	bot := event.BotSupervisorID
	if task != "" {
		var project string
		if err := w.tx.QueryRowContext(w.ctx, `SELECT project_id FROM auto_work WHERE id=? AND helper=? AND execution_protocol=''`, task, a.ID).Scan(&project); err != nil {
			return Conversation{}, botNotFound(err)
		}
		b, err := w.BotForProject(project)
		if err != nil {
			return Conversation{}, err
		}
		bot = b.ID
	}
	return w.BotMainConversation(bot)
}

// HelperInstallTodo looks up only the workstation's current notice for one
// registered installer. Its revision fences stale retry requests.
func (w *Writer) HelperInstallTodo(id string) (BotTodo, HelperInstallNotice, error) {
	t, err := w.blockedWorkTodo(HelperInstallTodoPrefix + id)
	if err != nil {
		return t, HelperInstallNotice{}, err
	}
	m, err := w.ResolveMessage(t.ConversationID, t.MessageID)
	if err != nil {
		return t, HelperInstallNotice{}, err
	}
	var f helperInstallFlags
	if err := json.Unmarshal(m.Flags, &f); err != nil || f.Presentation != "todo" {
		return t, f.Install, ErrBotConflict
	}
	return t, f.Install, nil
}

// SetHelperInstallTodo opens only on a positive fake-IP observation. A later
// install failure can update the same open notice; it cannot create one.
func (w *Writer) SetHelperInstallTodo(id string, n HelperInstallNotice) error {
	a, ok := guestwork.AgentByID(id)
	if !w.botChat || !ok {
		return ErrBotConflict
	}
	t, old, err := w.HelperInstallTodo(id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	open := t.ID != "" && t.ClosedAt == 0
	if !open && n.Host == "" {
		return nil
	}
	if open && n.Task == "" {
		n.Task = old.Task
	}
	code, detail := helperInstallReason(a, n)
	if code == "" {
		return ErrBotConflict
	}
	c, err := w.installTodoConversation(a, n.Task)
	if err != nil {
		return err
	}
	if c.ArchivedAt != 0 && n.Task != "" {
		n.Task = ""
		c, err = w.installTodoConversation(a, "")
		if err != nil {
			return err
		}
	}
	if c.ArchivedAt != 0 {
		return ErrBotConflict
	}
	if open && old == n {
		return nil
	}
	source := HelperInstallTodoPrefix + id
	t = BotTodo{ID: blockedWorkTodoKind + ":" + source, Kind: blockedWorkTodoKind, SourceID: source,
		ConversationID: c.ID, MessageID: ids.New(), Revision: t.Revision + 1}
	return w.botAgentSavepoint(func() error {
		flags, err := json.Marshal(helperInstallFlags{Presentation: "todo", Install: n})
		if err != nil {
			return err
		}
		var about []event.BotObject
		if n.Task != "" {
			about = []event.BotObject{{Type: "task", ID: n.Task}}
		}
		base := event.New(event.MessageAssistant, event.ActorSystem, c.ThreadID, event.MessagePayload{MessageID: t.MessageID, Content: detail})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: t.MessageID, From: "system", Origin: "system", Kind: "info", Flags: flags, About: about,
			Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
		}); err != nil {
			return err
		}
		return w.appendBlockedWorkTodo(t, "upsert", code, base.TS)
	})
}

func (w *Writer) CloseHelperInstallTodo(id string) error {
	t, _, err := w.HelperInstallTodo(id)
	if errors.Is(err, ErrNotFound) || err == nil && t.ClosedAt != 0 {
		return nil
	}
	if err != nil {
		return err
	}
	return w.appendBlockedWorkTodo(t, "remove", "", 0)
}

func projectHelperInstallTodo(w *Writer, ev event.Event, p event.BotTodoChangedPayload, a guestwork.Agent) error {
	if ev.Actor != event.ActorSystem || p.TodoID != blockedWorkTodoKind+":"+p.SourceID || p.Revision <= 0 {
		return ErrBotConflict
	}
	if p.Action == "remove" && p.ReasonCode == "" {
		return w.agentExec(`UPDATE bot_todos SET closed_at=? WHERE id=? AND kind=? AND source_id=? AND conversation_id=? AND message_id=? AND revision=? AND closed_at=0`,
			ev.TS, p.TodoID, p.Kind, p.SourceID, p.ConversationID, p.MessageID, p.Revision)
	}
	if p.Action != "upsert" {
		return ErrBotConflict
	}
	m, err := w.ResolveMessage(p.ConversationID, p.MessageID)
	if err != nil {
		return err
	}
	var f helperInstallFlags
	if err := json.Unmarshal(m.Flags, &f); err != nil || f.Presentation != "todo" || m.From != "system" || m.Origin != "system" || m.BotKind != "info" {
		return ErrBotConflict
	}
	code, detail := helperInstallReason(a, f.Install)
	c, err := w.installTodoConversation(a, f.Install.Task)
	if err != nil {
		return err
	}
	if f.Install.Task == "" && len(m.About) != 0 || f.Install.Task != "" && (len(m.About) != 1 || m.About[0] != (event.BotObject{Type: "task", ID: f.Install.Task})) {
		return ErrBotConflict
	}
	if code == "" || p.ReasonCode != code || m.Content != detail || c.ID != p.ConversationID || c.ArchivedAt != 0 || m.ThreadID != c.ThreadID {
		return ErrBotConflict
	}
	old, err := w.blockedWorkTodo(p.SourceID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if p.Revision != old.Revision+1 || code != guestwork.FailureProxyFakeIP && (old.ID == "" || old.ClosedAt != 0) {
		return ErrBotConflict
	}
	return requireBotRow(w.tx.ExecContext(w.ctx, `INSERT INTO bot_todos(id,kind,source_id,conversation_id,message_id,created_at,reason_code,revision) VALUES(?,?,?,?,?,?,?,?)
	 ON CONFLICT(kind,source_id) DO UPDATE SET conversation_id=excluded.conversation_id,message_id=excluded.message_id,
	 created_at=excluded.created_at,reason_code=excluded.reason_code,revision=excluded.revision,closed_at=0
	 WHERE bot_todos.id=excluded.id AND (SELECT event_seq FROM messages WHERE id=bot_todos.message_id)<?`,
		p.TodoID, p.Kind, p.SourceID, p.ConversationID, p.MessageID, m.CreatedAt, p.ReasonCode, p.Revision, m.Seq))
}
