package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type botMemoryCursor struct {
	BotID   string `json:"bot_id"`
	Version int64  `json:"version"`
	At      int64  `json:"at"`
	ID      string `json:"id"`
}

func (s *Server) listBotMemories(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	limit, err := botLimit(r)
	var cursor botMemoryCursor
	raw := r.URL.Query().Get("cursor")
	if err != nil || raw != "" && (parseBotCursor(raw, &cursor) != nil || cursor.BotID != id || cursor.ID == "" || cursor.At < 0) {
		botError(w, botchat.ErrInvalid)
		return
	}
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	b, err := s.log.Store.Bot(ctx, id)
	if err != nil {
		botError(w, err)
		return
	}
	if raw != "" && cursor.Version != b.PermVersion {
		botError(w, botchat.ErrStaleVersion)
		return
	}
	if err := s.checkBotMemoryScope(ctx, b); err != nil {
		botError(w, err)
		return
	}
	// Use the same scope as the bot prompt. Only global profile memories
	// are shared with leads; the supervisor does not read project memories.
	scope := store.MemoryScope{ProjectID: b.ProjectID, IncludeGlobalPreferences: b.ProjectID != ""}
	readLimit := limit + 1
	if raw != "" {
		// The current scoped reader has no seek parameter. Keep the initial
		// page bounded and filter resume pages within the authorized scope.
		readLimit = -1
	}
	memories, err := s.log.Store.ScopedMemories(ctx, scope, "", readLimit)
	if err != nil {
		botError(w, err)
		return
	}
	if raw != "" {
		i := 0
		for ; i < len(memories); i++ {
			m := memories[i]
			if m.UpdatedAt < cursor.At || m.UpdatedAt == cursor.At && m.ID > cursor.ID {
				break
			}
		}
		memories = memories[i:]
	}
	out := map[string]any{"last_seq": seq}
	if len(memories) > limit {
		memories = memories[:limit]
		last := memories[limit-1]
		out["next_cursor"] = botCursor(botMemoryCursor{BotID: b.ID, Version: b.PermVersion, At: last.UpdatedAt, ID: last.ID})
	}
	out["memories"] = botArray(memories)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) checkBotMemoryScope(ctx context.Context, b store.Bot) error {
	if b.ArchivedAt != 0 || b.ID != event.BotSupervisorID && (b.Kind != string(botchat.RoleLead) || b.ProjectID == "") {
		return store.ErrNotFound
	}
	if s.BotPermissions == nil {
		return nil // built-in exact read scope, also used without a bound model
	}
	p, err := s.BotPermissions(ctx, b)
	if err != nil {
		return err
	}
	if !p.Active || p.BotID != b.ID || p.Version != b.PermVersion || p.ProjectID != b.ProjectID ||
		b.ProjectID != "" && !slices.Contains(p.Projects, b.ProjectID) {
		return store.ErrNotFound
	}
	return nil
}

type botNoteSend struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	At             int64  `json:"at"`
}

type botNote struct {
	store.Note
	Sends []botNoteSend `json:"sends"`
}

func listBotNotes(st *store.Store, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, q := r.Context(), r.URL.Query()
	seq, err := st.LastSeq(ctx)
	if err != nil {
		botError(w, err)
		return
	}
	notes, err := st.Notes(ctx, store.NoteFilter{Status: q.Get("status"), ProjectID: q.Get("project_id"), Query: q.Get("q")})
	if err != nil {
		botError(w, err)
		return
	}
	out := make([]botNote, 0, len(notes))
	for _, n := range notes {
		view := botNote{Note: n, Sends: []botNoteSend{}}
		for _, send := range n.Sends {
			id, err := botNoteConversation(ctx, st, send)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				botError(w, err)
				return
			}
			view.Sends = append(view.Sends, botNoteSend{ConversationID: id, MessageID: send.MessageID, At: send.At})
		}
		view.Note.Sends = nil
		out = append(out, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": out, "last_seq": seq})
}

func botNoteConversation(ctx context.Context, st *store.Store, send store.NoteSend) (string, error) {
	visible := func(id string, err error) (string, error) {
		if err != nil {
			return "", err
		}
		if _, _, err := st.BotReadCursor(ctx, id, "user"); err != nil {
			return "", err
		}
		_, err = st.ResolveMessage(ctx, id, send.MessageID)
		return id, err
	}
	id, err := st.BotMessageConversation(ctx, send.MessageID)
	if !errors.Is(err, store.ErrNotFound) {
		return visible(id, err)
	}
	// A pre-Bot send can be linked only if its message still resolves in a
	// readable frozen part. Old routing IDs are server-side hints only.
	if send.TopicID != "" {
		c, err := st.ConversationForSubject(ctx, "topic", send.TopicID)
		if id, err := visible(c.ID, err); !errors.Is(err, store.ErrNotFound) {
			return id, err
		}
	}
	part, err := st.LegacyPartForThread(ctx, send.ThreadID)
	if id, err := visible(part.ConversationID, err); !errors.Is(err, store.ErrNotFound) {
		return id, err
	}
	c, err := st.ConversationForThread(ctx, send.ThreadID)
	return visible(c.ID, err)
}
