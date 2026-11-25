package httpapi

import (
	"context"
	"errors"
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
		h(w, r)
	}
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
		var ref struct {
			BotID          string `json:"bot_id"`
			ConversationID string `json:"conversation_id"`
		}
		if err := ev.Decode(&ref); err != nil {
			return false, nil
		}
		if ref.ConversationID != "" {
			c, err := s.userConversation(ctx, ref.ConversationID)
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return err == nil && (ref.BotID == "" || ref.BotID == c.BotID), err
		}
		if ref.BotID == "" || (ev.Type != event.BotChanged && ev.Type != event.BotTeamChanged) {
			return false, nil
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
