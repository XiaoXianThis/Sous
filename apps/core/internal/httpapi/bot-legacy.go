package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// GuardLegacyChat keeps compatibility endpoints from using backing threads as
// alternate bot APIs. Install inside existing auth wrappers (including device
// and agent binding routes), so the response cannot disclose object existence.
func GuardLegacyChat(st *store.Store, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		enabled := st.BotChatEnabled()
		ctx := r.Context()
		family, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "device/"), "/")
		id := r.PathValue("id")
		if !enabled && (family != "threads" || id == "") {
			h(w, r)
			return
		}
		if enabled && r.URL.Path == "/api/v1/notes" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			listBotNotes(st, w, r)
			return
		}
		if id == "" {
			if (family == "threads" || family == "meetings") && r.Method == http.MethodPost {
				writeError(w, 409, "legacy_read_only", "请使用 Bot 会话")
				return
			}
			h(w, r)
			return
		}
		var thread string
		var err error
		switch family {
		case "threads", "meetings":
			thread = id
		case "topics":
			var topic store.Topic
			topic, err = st.Topic(ctx, id)
			thread = topic.ThreadID
		case "messages":
			var m store.Message
			m, err = st.MessageByID(ctx, id)
			thread = m.ThreadID
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			internal(w, err)
			return
		}
		if thread != "" {
			managed, err := managedChatThread(ctx, st, thread, enabled)
			if err != nil {
				internal(w, err)
				return
			}
			if managed {
				if !enabled || r.Method == http.MethodGet || r.Method == http.MethodHead {
					botError(w, store.ErrNotFound)
				} else {
					writeError(w, 409, "legacy_read_only", "请使用 Bot 会话")
				}
				return
			}
		}
		if family == "threads" && strings.HasSuffix(r.URL.Path, "/dm") && r.Method == http.MethodPost && guardAgentDM(st, w, r) {
			return
		}
		h(w, r)
	}
}

// An unmanaged legacy project thread may still offer DM. It cannot use a P3
// task (or a Run associated with it) as an alternate routing target.
func guardAgentDM(st *store.Store, w http.ResponseWriter, r *http.Request) bool {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, 400, "invalid", "请求无效")
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var req struct {
		To struct {
			TaskID string `json:"task_id"`
			RunID  string `json:"run_id"`
		} `json:"to"`
	}
	if json.NewDecoder(bytes.NewReader(raw)).Decode(&req) != nil || req.To.TaskID == "" && req.To.RunID == "" {
		return false
	}
	var managed bool
	err = st.DB().QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM auto_work WHERE execution_protocol=?
		AND (id=? OR id IN (SELECT task_id FROM runs WHERE id=?)))`, store.BotAgentWorkProtocol, req.To.TaskID, req.To.RunID).Scan(&managed)
	if err != nil {
		internal(w, err)
		return true
	}
	if managed {
		writeError(w, 409, "legacy_read_only", "请使用 Bot 会话")
	}
	return managed
}

func managedChatThread(ctx context.Context, st *store.Store, id string, includeHistory bool) (bool, error) {
	var managed bool
	err := st.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM threads WHERE id=? AND kind IN (?,?)) OR
		(? AND (EXISTS(SELECT 1 FROM conversations WHERE thread_id=?) OR EXISTS(SELECT 1 FROM conversation_legacy_parts WHERE thread_id=?)))`,
		id, event.KindBotMain, event.KindBotAgent, includeHistory, id, id).Scan(&managed)
	return managed, err
}

func (s *Server) botStreamVisible(ctx context.Context, ev event.Event, device bool) (bool, error) {
	st := s.log.Store
	enabled := st.BotChatEnabled()
	if ev.Type.IsBot() {
		if device || !enabled || !ev.Type.BotPublic() || (ev.Seq == 0) != ev.Type.Ephemeral() {
			return false, nil
		}
		if ev.Type == event.BotCollaborationChanged || ev.Type == event.BotCollaborationQueueChanged {
			return collaborationStreamVisible(ev), nil
		}
		if ev.Type == event.BotCollaborationQuestionChanged {
			var change store.CollaborationQuestionEscalation
			if ev.Decode(&change) != nil || change.ConversationID == "" {
				return false, nil
			}
			c, err := s.userConversation(ctx, change.ConversationID)
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return err == nil && c.ThreadID == ev.ThreadID, err
		}
		if ev.Type.IsBotAgents() {
			return s.p3StreamVisible(ctx, ev)
		}
		var ref struct {
			BotID          string `json:"bot_id"`
			ConversationID string `json:"conversation_id"`
			TaskID         string `json:"task_id"`
			MessageID      string `json:"message_id"`
			Kind           string `json:"kind"`
			SourceID       string `json:"source_id"`
		}
		if err := ev.Decode(&ref); err != nil {
			return false, nil
		}
		if ev.Type == event.BotTodoChanged && ref.Kind == "blocked_work" {
			_, install := store.HelperInstallTodoAgent(ref.SourceID)
			if install && !s.browserHelperInstalls(ctx) || !install && !s.browserBotAgents(ctx) {
				return false, nil
			}
		}
		if ref.ConversationID != "" {
			c, err := s.userConversation(ctx, ref.ConversationID)
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			if err != nil || ref.BotID != "" && ref.BotID != c.BotID {
				return false, err
			}
			if c.Kind == "agent" {
				if ref.TaskID != "" && ref.TaskID != c.SubjectID {
					return false, nil
				}
				ref.TaskID, ref.BotID = c.SubjectID, c.BotID
			}
			if !s.browserBotAgents(ctx) && ref.MessageID != "" {
				var notice bool
				err := st.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages WHERE id=?
					AND json_extract(flags,'$.agent_ask_notice')=1)`, ref.MessageID).Scan(&notice)
				if err != nil || notice {
					return false, err
				}
			}
			if c.Kind == "agent" || ev.Type == event.BotTeamChanged && ref.TaskID != "" {
				return s.botTaskStreamVisible(ctx, c.BotID, ref.TaskID)
			}
			return true, nil
		}
		if ref.BotID == "" || (ev.Type != event.BotChanged && ev.Type != event.BotTeamChanged) {
			return false, nil
		}
		if ref.TaskID != "" && ev.Type == event.BotTeamChanged {
			return s.botTaskStreamVisible(ctx, ref.BotID, ref.TaskID)
		}
		_, err := st.Bot(ctx, ref.BotID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	name := string(ev.Type)
	legacy := strings.HasPrefix(name, "message.") || strings.HasPrefix(name, "thread.") || ev.Type == event.NoteSent || strings.HasPrefix(name, "meeting.") || strings.HasPrefix(name, "trigger.") || strings.HasPrefix(name, "topic.")
	if ev.ThreadID != "" && (legacy || device) {
		managed, err := managedChatThread(ctx, st, ev.ThreadID, enabled)
		if managed || err != nil {
			return false, err
		}
	}
	// A topic thread is shared by both modes. Suppress the base event of
	// routed messages there as well, including when returning to old mode.
	if ev.Type == event.MessageUser || ev.Type == event.MessageAssistant || ev.Type == event.NoteSent {
		var p struct {
			MessageID string `json:"message_id"`
		}
		if ev.Decode(&p) == nil && p.MessageID != "" {
			routed, err := st.IsBotMessage(ctx, p.MessageID)
			return !routed && err == nil, err
		}
	}
	if ev.Type == event.ThreadCompacted && !enabled {
		var p struct {
			BotChat bool `json:"bot_chat"`
		}
		if ev.Decode(&p) == nil && p.BotChat {
			return false, nil
		}
	}
	return true, nil
}
