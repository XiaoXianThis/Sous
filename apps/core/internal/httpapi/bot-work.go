package httpapi

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type botBudget struct {
	Limit  int64  `json:"limit"`
	Unit   string `json:"unit"`
	Window string `json:"window"`
}

type permissionValues struct {
	ProjectIDs  []string   `json:"project_ids"`
	MaxParallel int        `json:"max_parallel"`
	Helpers     []string   `json:"helpers"`
	PoolIDs     []string   `json:"pool_ids"`
	Tools       []string   `json:"tools"`
	Network     string     `json:"network"`
	AutoMerge   bool       `json:"auto_merge"`
	Budget      *botBudget `json:"budget,omitempty"`
}

func (s *Server) getBotPermissions(w http.ResponseWriter, r *http.Request) {
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	b, err := s.log.Store.Bot(r.Context(), r.PathValue("id"))
	if err != nil {
		botError(w, err)
		return
	}
	// Report the policy ceiling, not a directory grant or authorization to
	// execute a particular turn. A server without the resolver is read-only.
	requested := permissionValues{ProjectIDs: []string{}, Helpers: []string{}, PoolIDs: []string{}, Tools: []string{}, Network: "off"}
	if b.ProjectID != "" {
		requested.ProjectIDs = append(requested.ProjectIDs, b.ProjectID)
	} else {
		ps, err := s.log.Store.Projects(r.Context())
		if err != nil {
			botError(w, err)
			return
		}
		for _, p := range ps {
			if p.ID != "misc" && p.ArchivedAt == 0 {
				requested.ProjectIDs = append(requested.ProjectIDs, p.ID)
			}
		}
	}
	effective := requested
	if b.ArchivedAt != 0 {
		effective.ProjectIDs = []string{}
	}
	if s.BotPermissions != nil {
		p, err := s.BotPermissions(r.Context(), b)
		if err != nil {
			botError(w, err)
			return
		}
		effective.ProjectIDs = botArray(p.Projects)
		effective.Tools = botArray(p.Tools)
		effective.Helpers = botArray(p.Helpers)
		effective.MaxParallel = p.MaxParallel
		requested.Tools, requested.Helpers, requested.MaxParallel = effective.Tools, effective.Helpers, effective.MaxParallel
	}
	writeJSON(w, 200, map[string]any{"permissions": map[string]any{
		"version": b.PermVersion, "requested": requested, "effective": effective,
		"unsupported": []string{"max_parallel", "helpers", "pool_ids", "tools", "network", "auto_merge", "budget"},
	}, "last_seq": seq})
}

func (s *Server) patchBotPermissions(w http.ResponseWriter, r *http.Request) {
	b, err := s.log.Store.Bot(r.Context(), r.PathValue("id"))
	if err != nil {
		botError(w, err)
		return
	}
	if !s.auth.RequireFresh(w, r) {
		return
	}
	var req struct {
		Version int64 `json:"version"`
		Changes struct {
			MaxParallel *int       `json:"max_parallel"`
			Helpers     *[]string  `json:"helpers"`
			PoolIDs     *[]string  `json:"pool_ids"`
			Tools       *[]string  `json:"tools"`
			Network     *string    `json:"network"`
			AutoMerge   *bool      `json:"auto_merge"`
			Budget      *botBudget `json:"budget"`
		} `json:"changes"`
	}
	if err := decodeBotRequest(r, &req); err != nil || req.Version <= 0 ||
		(req.Changes.MaxParallel == nil && req.Changes.Helpers == nil && req.Changes.PoolIDs == nil && req.Changes.Tools == nil &&
			req.Changes.Network == nil && req.Changes.AutoMerge == nil && req.Changes.Budget == nil) ||
		(req.Changes.MaxParallel != nil && (*req.Changes.MaxParallel < 0 || *req.Changes.MaxParallel > 10)) ||
		(req.Changes.Network != nil && *req.Changes.Network != "off" && *req.Changes.Network != "configured") {
		botError(w, botchat.ErrInvalid)
		return
	}
	switch {
	case b.ArchivedAt != 0:
		botError(w, botchat.ErrArchived)
	case b.PermVersion != req.Version:
		botError(w, botchat.ErrStaleVersion)
	default:
		// In the absence of an enforcement adapter no policy write is safe.
		botError(w, botchat.ErrUnsupportedPhase)
	}
}

type botTeamItem struct {
	ID             string `json:"id"`
	TaskID         string `json:"task_id"`
	HelperID       string `json:"helper_id"`
	ConversationID string `json:"conversation_id,omitempty"`
	Title          string `json:"title"`
	State          string `json:"state"`
	Phase          string `json:"phase,omitempty"`
	ReasonCode     string `json:"reason_code,omitempty"`
	UpdatedAt      int64  `json:"updated_at"`
	FileCount      *int   `json:"file_count,omitempty"`
}

func (s *Server) getBotTeam(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	b, err := s.log.Store.Bot(ctx, r.PathValue("id"))
	if err != nil {
		botError(w, err)
		return
	}
	items := []botTeamItem{}
	var maxParallel, running, queued int
	if s.BotPermissions != nil {
		p, err := s.BotPermissions(ctx, b)
		if err != nil {
			botError(w, err)
			return
		}
		maxParallel = p.MaxParallel
	}
	if b.Kind == "lead" {
		rows, err := s.log.Store.DB().QueryContext(ctx, `SELECT a.id,a.helper,a.title,a.state,a.reason,a.updated_at,COALESCE(c.id,''),
			CASE WHEN json_valid(CAST(a.result AS TEXT)) THEN CASE
			WHEN json_type(CAST(a.result AS TEXT),'$.changes')='integer' AND json_extract(CAST(a.result AS TEXT),'$.changes') BETWEEN 0 AND 2048
			THEN json_extract(CAST(a.result AS TEXT),'$.changes') END END FROM auto_work a
			LEFT JOIN conversations c ON c.kind='agent' AND c.subject_id=a.id AND c.bot_id=a.bot_id
			AND EXISTS(SELECT 1 FROM conversation_members WHERE conversation_id=c.id AND participant='user')
			WHERE a.bot_id=? AND a.project_id=? AND (? OR a.state IN ('awaiting_confirm','waiting_deps','queued','running'))
			ORDER BY a.created_at DESC,a.id`, b.ID, b.ProjectID, r.URL.Query().Get("include_finished") == "1")
		if err != nil {
			botError(w, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var i botTeamItem
			var reason string
			if err := rows.Scan(&i.ID, &i.HelperID, &i.Title, &i.State, &reason, &i.UpdatedAt, &i.ConversationID, &i.FileCount); err != nil {
				botError(w, err)
				return
			}
			i.TaskID = i.ID
			switch i.State {
			case "running":
				running++
				i.Phase = reason
			case "queued":
				queued++
			case "waiting_deps":
				i.ReasonCode = "dependency"
			case "awaiting_confirm":
				i.ReasonCode = "confirmation"
			}
			items = append(items, i)
		}
		if err := rows.Err(); err != nil {
			botError(w, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"bot_id": b.ID, "max_parallel": maxParallel, "running_count": running,
		"queued_count": queued, "items": items, "pools": []any{}, "last_seq": seq})
}

var todoKinds = []botchat.TodoKind{botchat.TodoPlan, botchat.TodoAsk, botchat.TodoBlockedChange, botchat.TodoAccess}

type todoCursor struct {
	At int64  `json:"at"`
	ID string `json:"id"`
}

func (s *Server) listBotTodos(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	kind, botID, raw := q.Get("kind"), q.Get("bot_id"), q.Get("cursor")
	limit, err := botLimit(r)
	var cursor todoCursor
	if err != nil || kind != "" && !slices.Contains(todoKinds, botchat.TodoKind(kind)) ||
		raw != "" && (parseBotCursor(raw, &cursor) != nil || cursor.ID == "" || cursor.At <= 0) {
		botError(w, botchat.ErrInvalid)
		return
	}
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	st := s.log.Store
	if botID != "" {
		if _, err := st.Bot(ctx, botID); err != nil {
			botError(w, err)
			return
		}
	}
	// Router.Todos owns source validity, expiry, titles and action targets.
	// It can only provide the newest 200 per kind; report a possible cap
	// rather than presenting a bounded count as a workspace-wide total.
	const window = 200
	now := time.Now()
	router := botchat.Router{Log: s.log, Now: func() time.Time { return now }}
	counts := make(map[botchat.TodoKind]int, len(todoKinds))
	var capped []botchat.TodoKind
	visible := map[string]bool{}
	out := []botchat.Todo{}
	for _, group := range todoKinds {
		todos, err := router.Todos(ctx, group, botID, window)
		if err != nil {
			botError(w, err)
			return
		}
		if len(todos) == window {
			capped = append(capped, group)
		}
		counts[group] = 0
		for _, t := range todos {
			allowed, checked := visible[t.ConversationID]
			if !checked {
				_, err := s.userConversation(ctx, t.ConversationID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					botError(w, err)
					return
				}
				allowed = err == nil
				visible[t.ConversationID] = allowed
			}
			if !allowed {
				continue
			}
			counts[group]++
			if (kind == "" || botchat.TodoKind(kind) == group) &&
				(cursor.ID == "" || t.CreatedAt < cursor.At || t.CreatedAt == cursor.At && t.ID > cursor.ID) {
				t.Title = excerpt(t.Title)
				out = append(out, t)
			}
		}
	}
	slices.SortFunc(out, func(a, b botchat.Todo) int {
		if n := cmp.Compare(b.CreatedAt, a.CreatedAt); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	res := map[string]any{"counts": counts, "last_seq": seq}
	if len(capped) > 0 {
		res["counts_truncated"] = capped
	}
	if len(out) > limit {
		last := out[limit-1]
		res["next_cursor"] = botCursor(todoCursor{At: last.CreatedAt, ID: last.ID})
		out = out[:limit]
	}
	res["todos"] = out
	writeJSON(w, 200, res)
}
