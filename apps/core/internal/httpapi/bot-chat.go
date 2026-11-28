package httpapi

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (s *Server) botRoutes() {
	for pattern, h := range map[string]http.HandlerFunc{
		"GET /api/v1/bot/questions":                                  s.listCollaborationQuestions,
		"GET /api/v1/bot/collaborations":                             s.listCollaborations,
		"GET /api/v1/bot/collaborations/queue":                       s.collaborationQueue,
		"GET /api/v1/bot/collaborations/{id}":                        s.getCollaboration,
		"POST /api/v1/bot/collaborations/{id}/stop":                  s.stopCollaboration,
		"GET /api/v1/bot/collaborations/{id}/questions":              s.collaborationQuestions,
		"GET /api/v1/bots":                                           s.listBots,
		"GET /api/v1/bot-drivers":                                    s.listBotDrivers,
		"GET /api/v1/bots/{id}":                                      s.getBot,
		"PATCH /api/v1/bots/{id}":                                    s.patchBot,
		"GET /api/v1/bots/{id}/permissions":                          s.getBotPermissions,
		"PATCH /api/v1/bots/{id}/permissions":                        s.patchBotPermissions,
		"GET /api/v1/bots/{id}/team":                                 s.getBotTeam,
		"GET /api/v1/bots/{id}/work-warnings":                        s.getWorkWarnings,
		"GET /api/v1/quota-pools":                                    s.getQuotaPools,
		"PATCH /api/v1/quota-pools/{id}":                             s.patchQuotaPool,
		"GET /api/v1/bots/{id}/memories":                             s.listBotMemories,
		"GET /api/v1/conversations":                                  s.listConversations,
		"GET /api/v1/conversations/{id}":                             s.getConversation,
		"GET /api/v1/conversations/{id}/messages":                    s.listBotMessages,
		"POST /api/v1/conversations/{id}/messages":                   s.postBotMessage,
		"POST /api/v1/conversations/{id}/messages/{messageId}/retry": s.retryBotMessage,
		"POST /api/v1/conversations/{id}/read":                       s.readBotConversation,
		"GET /api/v1/todos":                                          s.listBotTodos,
		"POST /api/v1/auto-tasks/{id}/delivery-action":               s.postDeliveryAction,
	} {
		protected := s.auth.Require(h)
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if !s.log.Store.BotChatEnabled() {
				botError(w, store.ErrBotChatDisabled)
				return
			}
			protected.ServeHTTP(w, r)
		})
	}
}

func botError(w http.ResponseWriter, err error) {
	var ambiguous *botchat.AmbiguousMentionError
	switch {
	case errors.As(err, &ambiguous):
		writeJSON(w, 409, map[string]any{"error": map[string]any{"code": "ambiguous_mention", "message": "请指定收件人", "candidates": ambiguous.Candidates}})
	case errors.Is(err, store.ErrNotFound), errors.Is(err, sql.ErrNoRows), errors.Is(err, store.ErrBotChatDisabled):
		writeError(w, 404, "not_found", "找不到")
	case errors.Is(err, botchat.ErrInvalid):
		writeError(w, 400, "invalid", "请求无效")
	case errors.Is(err, store.ErrPlainRefreshUnproven):
		writeError(w, 409, "verify_unproven", "无法证明候选满足当前验收命令")
	case errors.Is(err, botchat.ErrDenied), errors.Is(err, store.ErrPlainRefreshDenied):
		writeError(w, 403, "forbidden", "不允许此操作")
	case errors.Is(err, botchat.ErrArchived):
		writeError(w, 409, "archived", "已归档")
	case errors.Is(err, botchat.ErrAskAnswered):
		writeError(w, 409, "ask_already_answered", "这个问题已经回答")
	case errors.Is(err, botchat.ErrStaleVersion):
		writeError(w, 409, "stale_version", "资料或权限已更新，请刷新后重试")
	case errors.Is(err, botchat.ErrManualMergeNeedsReview):
		writeError(w, 409, "needs_review", "交付候选需要重新审查")
	case errors.Is(err, botchat.ErrAgentBusy), errors.Is(err, botchat.ErrAskPending):
		writeError(w, 409, "agent_busy", "助手当前无法接受此操作")
	case errors.Is(err, botchat.ErrUnsupportedDelivery):
		writeError(w, 422, "unsupported_delivery", "这个助手不支持此送达方式")
	case errors.Is(err, botchat.ErrIdempotencyConflict):
		writeError(w, 409, "idempotency_conflict", "请求与已有记录冲突")
	case errors.Is(err, botchat.ErrScopeConflict), errors.Is(err, store.ErrBotConflict):
		writeError(w, 409, "scope_conflict", "请求与已有记录冲突")
	case errors.Is(err, botchat.ErrUnsupportedPhase), errors.Is(err, store.ErrBotAgentsDisabled):
		writeError(w, 422, "unsupported_phase", "当前不支持此操作")
	default:
		internal(w, err)
	}
}

func decodeBotRequest(r *http.Request, out any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	// Null is not a request object, even though Decode accepts it into a struct.
	var raw json.RawMessage
	if err := d.Decode(&raw); err != nil || len(raw) == 0 || raw[0] != '{' || d.Decode(new(any)) != io.EOF {
		return botchat.ErrInvalid
	}
	d = json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return botchat.ErrInvalid
	}
	return nil
}

func botLimit(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 50, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 200 {
		return 0, botchat.ErrInvalid
	}
	return n, nil
}

func botCursor(v any) string {
	data, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(data)
}

func parseBotCursor(raw string, v any) error {
	if len(raw) > 4096 {
		return botchat.ErrInvalid
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || json.Unmarshal(data, v) != nil {
		return botchat.ErrInvalid
	}
	return nil
}

func botArray[T any](a []T) []T {
	if a == nil {
		return []T{}
	}
	return a
}

// The Hub database belongs to a single authenticated workspace owner. The
// conversation membership check is additional to, not a substitute for, auth.
func (s *Server) userConversation(ctx context.Context, id string) (store.Conversation, error) {
	c, err := s.log.Store.Conversation(ctx, id)
	if err == nil {
		_, _, err = s.log.Store.BotReadCursor(ctx, id, "user")
	}
	return c, err
}

// Read the replay watermark before composing a view. A concurrent update may
// appear in both REST and replay, but cannot be skipped on subscription.
func (s *Server) botWatermark(w http.ResponseWriter, r *http.Request) (int64, bool) {
	seq, err := s.log.Store.LastSeq(r.Context())
	if err != nil {
		botError(w, err)
	}
	return seq, err == nil
}

func (s *Server) listBots(w http.ResponseWriter, r *http.Request) {
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	bots, err := s.log.Store.Bots(r.Context(), r.URL.Query().Get("include_archived") == "1")
	if err != nil {
		botError(w, err)
		return
	}
	for i := range bots {
		bots[i] = botProfile(bots[i])
	}
	writeJSON(w, 200, map[string]any{"bots": botArray(bots), "last_seq": seq})
}

func (s *Server) getBot(w http.ResponseWriter, r *http.Request) {
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	b, err := s.log.Store.Bot(r.Context(), r.PathValue("id"))
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"bot": botProfile(b), "last_seq": seq})
}

// Legacy seeds store an empty avatar object; the wire always gives it a
// deterministic initial without editing the profile or its version.
func botProfile(b store.Bot) store.Bot {
	var a botAvatar
	if json.Unmarshal(b.Avatar, &a) != nil || a.Value == "" || (a.Kind != "initial" && a.Kind != "pattern" && a.Kind != "image") {
		initial, _ := utf8.DecodeRuneInString(strings.TrimSpace(b.Name))
		a = botAvatar{Kind: "initial", Value: string(initial)}
	}
	b.Avatar, _ = json.Marshal(a)
	return b
}

type botAvatar struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

func (s *Server) patchBot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version int64      `json:"profile_version"`
		Name    *string    `json:"name"`
		Avatar  *botAvatar `json:"avatar"`
		Persona *string    `json:"persona"`
	}
	if err := decodeBotRequest(r, &req); err != nil || req.Version <= 0 ||
		(req.Name == nil && req.Persona == nil && req.Avatar == nil) ||
		(req.Name != nil && (strings.TrimSpace(*req.Name) == "" || utf8.RuneCountInString(*req.Name) > 100)) ||
		(req.Persona != nil && utf8.RuneCountInString(*req.Persona) > 2000) {
		botError(w, botchat.ErrInvalid)
		return
	}
	id := r.PathValue("id")
	p := event.BotPutPayload{BotID: id, ExpectedProfile: &req.Version, Name: req.Name, Persona: req.Persona}
	if a := req.Avatar; a != nil {
		valid := a.Value != "" && utf8.RuneCountInString(a.Value) <= 64
		switch a.Kind {
		case "initial", "pattern":
		case "image":
			a, err := s.files.Resolve([]string{a.Value})
			valid = valid && err == nil && len(a) == 1 && strings.HasPrefix(a[0].Mime, "image/")
		default:
			valid = false
		}
		if !valid {
			botError(w, botchat.ErrInvalid)
			return
		}
		p.Avatar, _ = json.Marshal(a)
	}
	_, err := s.log.Write(r.Context(), func(w *store.Writer) error {
		b, err := w.Bot(id)
		if err != nil {
			return err
		}
		if b.ArchivedAt != 0 {
			return botchat.ErrArchived
		}
		if b.ProfileVersion != req.Version {
			return botchat.ErrStaleVersion
		}
		_, err = w.Append(event.New(event.BotPut, event.ActorUser, "", p))
		return err
	})
	if err != nil {
		botError(w, err)
		return
	}
	s.getBot(w, r)
}

func (s *Server) postBotMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	c, err := s.userConversation(ctx, id)
	if err != nil {
		botError(w, err)
		return
	}
	var req botchat.UserMessage
	if err := decodeBotRequest(r, &req); err != nil {
		botError(w, err)
		return
	}
	var router AgentMessageSource = &botchat.Router{Log: s.log, Files: s.files}
	agentID, routed := strings.CutPrefix(req.To, "agent:")
	agentRoute := routed || c.Kind == "agent"
	if agentRoute && s.browserBotAgents(ctx) && s.BotAgents.Messages != nil {
		if req.Kind == botchat.KindSteer || req.Kind == botchat.KindStop {
			if req.DelegationID == "" {
				botError(w, botchat.ErrInvalid)
				return
			}
		}
		if routed {
			var visible bool
			err := s.log.Store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_sessions a
				JOIN conversations c ON c.id=a.conversation_id AND c.kind='agent' AND c.bot_id=a.bot_id AND c.subject_id=a.task_id
				JOIN conversation_members u ON u.conversation_id=c.id AND u.participant='user'
				WHERE a.id=? AND a.bot_id=? AND (?='main' OR (?='agent' AND c.id=?)))`, agentID, c.BotID, c.Kind, c.Kind, c.ID).Scan(&visible)
			if err != nil || !visible {
				if err == nil {
					err = store.ErrNotFound
				}
				botError(w, err)
				return
			}
		}
		router = s.BotAgents.Messages
	} else if agentRoute {
		// Don't let a P3 idempotency key replay through the unconfigured P2 router.
		botError(w, botchat.ErrUnsupportedPhase)
		return
	}
	posted, err := router.PostUser(ctx, id, req)
	if err != nil {
		if agentRoute && errors.Is(err, botchat.ErrDenied) {
			writeError(w, 409, "agent_unavailable", "助手权限已变更或会话已关闭")
			return
		}
		botError(w, err)
		return
	}
	if s.BotInboxChanged != nil && !posted.Replayed {
		s.BotInboxChanged(posted.ConversationID)
	}
	writeJSON(w, 202, posted)
}

func (s *Server) retryBotMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TurnNo int64 `json:"turn_no"`
	}
	if err := decodeBotRequest(r, &req); err != nil || req.TurnNo <= 0 {
		botError(w, botchat.ErrInvalid)
		return
	}
	_, err := s.log.Write(r.Context(), func(w *store.Writer) error {
		return w.RequestBotModelRetry(r.PathValue("id"), r.PathValue("messageId"), req.TurnNo)
	})
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]int64{"turn_no": req.TurnNo})
}

func (s *Server) readBotConversation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := s.userConversation(ctx, id); err != nil {
		botError(w, err)
		return
	}
	var req struct {
		Through int64 `json:"through_seq"`
	}
	if err := decodeBotRequest(r, &req); err != nil || req.Through <= 0 {
		botError(w, botchat.ErrInvalid)
		return
	}
	router := botchat.Router{Log: s.log}
	read, err := router.MarkRead(ctx, id, req.Through)
	if errors.Is(err, store.ErrNotFound) {
		err = botchat.ErrInvalid
	}
	if err != nil {
		botError(w, err)
		return
	}
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, map[string]any{"conversation_id": id, "read_seq": read.ReadSeq, "unread_count": read.UnreadCount, "last_seq": seq})
}
