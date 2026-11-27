package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (s *Server) listCollaborations(w http.ResponseWriter, r *http.Request) {
	bot := r.URL.Query().Get("bot_id")
	if bot != "" {
		if _, err := s.log.Store.Bot(r.Context(), bot); err != nil {
			botError(w, err)
			return
		}
	}
	items, err := s.log.Store.Collaborations(r.Context(), bot)
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) getCollaboration(w http.ResponseWriter, r *http.Request) {
	ctx, st := r.Context(), s.log.Store
	var after int64
	if raw := r.URL.Query().Get("after_seq"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			botError(w, botchat.ErrInvalid)
			return
		}
		after = v
	}
	c, err := st.Collaboration(ctx, r.PathValue("id"))
	if err != nil {
		botError(w, err)
		return
	}
	messages, err := st.CollaborationMessages(ctx, c.ID, after)
	if err != nil {
		botError(w, err)
		return
	}
	events, err := st.CollaborationEvents(ctx, c.ID, after)
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"collaboration": c, "messages": messages, "events": events})
}

func (s *Server) stopCollaboration(w http.ResponseWriter, r *http.Request) {
	// This control belongs to the workspace user, not to a tunnel session.
	// The common route wrapper checks the workspace cookie and CSRF header.
	if _, tunnel := auth.TunnelOf(r.Context()); tunnel {
		botError(w, botchat.ErrDenied)
		return
	}
	var c store.Collaboration
	_, err := s.log.Write(r.Context(), func(w *store.Writer) error {
		var err error
		c, err = w.StopCollaboration(r.PathValue("id"), time.Now())
		return err
	})
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"collaboration": c})
}

func (s *Server) collaborationQueue(w http.ResponseWriter, r *http.Request) {
	ctx, st := r.Context(), s.log.Store
	bot := r.URL.Query().Get("bot_id")
	if bot == "" {
		botError(w, botchat.ErrInvalid)
		return
	}
	if _, err := st.Bot(ctx, bot); err != nil {
		botError(w, err)
		return
	}
	inbox, err := st.CollaborationQueue(ctx, bot, time.Now())
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, inbox)
}

func (s *Server) collaborationQuestions(w http.ResponseWriter, r *http.Request) {
	ctx, st := r.Context(), s.log.Store
	c, err := st.Collaboration(ctx, r.PathValue("id"))
	if err != nil {
		botError(w, err)
		return
	}
	items, err := st.CollaborationQuestions(ctx, c.ID)
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func collaborationStreamVisible(ev event.Event) bool {
	var p store.CollaborationChange
	if ev.Actor != event.ActorSystem || ev.Decode(&p) != nil || p.CollaborationID == "" || p.Reason == "" {
		return false
	}
	if ev.Type == event.BotCollaborationQueueChanged {
		return p.BotID != ""
	}
	return len(p.BotIDs) > 0
}

func (s *Server) listCollaborationQuestions(w http.ResponseWriter, r *http.Request) {
	if q := r.URL.Query().Get("status"); q != "" && q != "open" {
		botError(w, botchat.ErrInvalid)
		return
	}
	rows, err := s.log.Store.OpenCollaborationQuestions(r.Context())
	if err != nil {
		botError(w, err)
		return
	}
	items := []store.CollaborationQuestion{}
	for _, q := range rows {
		if _, err := s.userConversation(r.Context(), q.ConversationID); errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			botError(w, err)
			return
		}
		items = append(items, q)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
