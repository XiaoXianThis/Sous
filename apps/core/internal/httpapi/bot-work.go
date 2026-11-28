package httpapi

import (
	"cmp"
	"context"
	"database/sql"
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
	unsupported := []string{"max_parallel", "helpers", "pool_ids", "tools", "network", "auto_merge", "budget"}
	supportsAutoMerge := s.canSetBotAutoMerge(r.Context(), b)
	if supportsAutoMerge {
		requested.AutoMerge = botchat.RequestedAutoMerge(b)
		unsupported = slices.DeleteFunc(unsupported, func(field string) bool { return field == "auto_merge" })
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
		effective.AutoMerge = supportsAutoMerge && requested.AutoMerge && p.AutoMerge
		requested.Tools, requested.Helpers, requested.MaxParallel = effective.Tools, effective.Helpers, effective.MaxParallel
	}
	writeJSON(w, 200, map[string]any{"permissions": map[string]any{
		"version": b.PermVersion, "requested": requested, "effective": effective, "unsupported": unsupported,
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
	case s.canSetBotAutoMerge(r.Context(), b) && req.Changes.AutoMerge != nil && req.Changes.MaxParallel == nil &&
		req.Changes.Helpers == nil && req.Changes.PoolIDs == nil && req.Changes.Tools == nil && req.Changes.Network == nil && req.Changes.Budget == nil:
		s.patchBotAutoMerge(w, r, b.ID, req.Version, *req.Changes.AutoMerge)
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
	if s.browserBotAgents(ctx) && s.BotAgents.Team != nil {
		s.getAgentTeam(w, r)
		return
	}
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
	At             int64  `json:"at"`
	ID             string `json:"id"`
	IncludeExpired bool   `json:"include_expired,omitempty"`
}

type mergeTodoView struct {
	store.MergeTodo
	CandidateRev int64           `json:"candidate_rev,omitempty"`
	ApprovalPin  *MergeSelection `json:"approval_pin,omitempty"`
}

type botTodoView struct {
	store.BotTodo
	MergeTodo      *mergeTodoView      `json:"merge_todo,omitempty"`
	Title          string              `json:"title"`
	Detail         string              `json:"detail,omitempty"`
	Deadline       int64               `json:"deadline,omitempty"`
	Action         *botchat.TodoAction `json:"action,omitempty"`
	ExpiredOutcome string              `json:"expired_outcome,omitempty"`
}

func (s *Server) listBotTodos(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	kind, botID, raw := q.Get("kind"), q.Get("bot_id"), q.Get("cursor")
	limit, err := botLimit(r)
	var cursor todoCursor
	agents := s.browserBotAgents(ctx)
	installs := s.browserHelperInstalls(ctx)
	groups := todoKinds
	if agents || installs {
		groups = append(slices.Clone(todoKinds), botchat.TodoBlockedWork)
	}
	includeExpired := agents && q.Get("include_expired") == "1"
	if err != nil || kind != "" && !slices.Contains(groups, botchat.TodoKind(kind)) ||
		agents && q.Get("include_expired") != "" && !includeExpired ||
		raw != "" && (parseBotCursor(raw, &cursor) != nil || cursor.ID == "" || cursor.At <= 0 || cursor.IncludeExpired != includeExpired) {
		botError(w, botchat.ErrInvalid)
		return
	}
	now := time.Now()
	router := botchat.Router{Log: s.log, Now: func() time.Time { return now }}
	db := s.log.Store.DB()
	var page map[string]any
	var seq int64
	if agents || installs {
		page, seq, err = botSnapshot(ctx, db, func(tx *sql.Tx) (map[string]any, error) {
			page, err := botTodoPage(ctx, tx, func(ctx context.Context, kind botchat.TodoKind, id string, n int) ([]botchat.Todo, error) {
				return router.TodosInTx(ctx, tx, kind, id, n)
			}, groups, kind, botID, cursor, limit, agents, installs, includeExpired)
			if err != nil || s.BotAgents.Merge == nil {
				return page, err
			}
			for i := range page["todos"].([]botTodoView) {
				row := &page["todos"].([]botTodoView)[i]
				if m := row.MergeTodo; m != nil && m.Approval {
					live, err := s.BotAgents.Merge.TaskMerge(ctx, tx, m.TaskID)
					if err != nil {
						return nil, err
					}
					if live != nil && live.CandidateRev == m.Revision && live.Approval != nil && approvableMerge(*live) {
						m.ApprovalPin = live.Approval
						continue
					}
					m.Approval = false
					row.Title = "等待审查或确认"
					if live != nil && live.CandidateRev == m.Revision && live.BlockedCode == "review_failed" {
						m.Reason, m.Code, m.ReviewReason = "review_failed", "review_failed", live.ReviewReason
						row.ReasonCode, row.Title = m.Reason, "审查未通过"
					}
				}
			}
			return page, nil
		})
	} else {
		seq, err = s.log.Store.LastSeq(ctx)
		if err == nil {
			page, err = botTodoPage(ctx, db, router.Todos, groups, kind, botID, cursor, limit, agents, installs, includeExpired)
		}
	}
	if err != nil {
		botError(w, err)
		return
	}
	page["last_seq"] = seq
	writeJSON(w, 200, page)
}

func botTodoPage(ctx context.Context, db botQuery, load func(context.Context, botchat.TodoKind, string, int) ([]botchat.Todo, error),
	groups []botchat.TodoKind, kind, botID string, cursor todoCursor, limit int, agents, installs, includeExpired bool) (map[string]any, error) {
	if botID != "" {
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bots WHERE id=?)`, botID).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, store.ErrNotFound
		}
	}
	// Router owns source validity, expiry, titles and action targets. Report
	// a possible cap rather than treating a bounded count as the total.
	const window = 200
	counts := make(map[string]int, len(groups))
	var capped []string
	visible := map[string]bool{}
	out := []botTodoView{}
	for _, group := range groups {
		countName := string(group)
		if group == botchat.TodoBlockedWork {
			countName = "blocked"
		}
		todos, err := load(ctx, group, botID, window)
		if err != nil {
			return nil, err
		}
		if len(todos) == window {
			capped = append(capped, countName)
		}
		counts[countName] = 0
		for _, t := range todos {
			if t.Action.Kind == "retry_install" && !installs || group == botchat.TodoBlockedWork && t.Action.Kind != "retry_install" && !agents {
				continue
			}
			allowed, checked := visible[t.ConversationID]
			if !checked {
				if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_members WHERE conversation_id=? AND participant='user')`, t.ConversationID).Scan(&allowed); err != nil {
					return nil, err
				}
				visible[t.ConversationID] = allowed
			}
			if !allowed {
				continue
			}
			if !agents && t.MergeTodo != nil {
				continue // Desktop P3 notices must not offer actions over the tunnel.
			}
			if !agents && group == botchat.TodoAsk {
				var p3 bool
				if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_asks WHERE message_id=?)`, t.SourceID).Scan(&p3); err != nil {
					return nil, err
				}
				if p3 {
					continue
				}
			}
			counts[countName]++
			if (kind == "" || botchat.TodoKind(kind) == group) &&
				(cursor.ID == "" || t.CreatedAt < cursor.At || t.CreatedAt == cursor.At && t.ID > cursor.ID) {
				row := botTodoView{BotTodo: t.BotTodo, Title: excerpt(t.Title), Detail: t.Detail, Deadline: t.Deadline, Action: &t.Action}
				if t.MergeTodo != nil {
					row.MergeTodo = &mergeTodoView{MergeTodo: *t.MergeTodo}
					if t.MergeTodo.FailureGeneration > 0 {
						row.MergeTodo.CandidateRev = t.MergeTodo.Revision
					}
				}
				out = append(out, row)
			}
		}
	}
	if includeExpired && (kind == "" || kind == string(botchat.TodoAsk)) {
		expired, err := expiredAgentTodos(ctx, db, botID, cursor, limit+1)
		if err != nil {
			return nil, err
		}
		out = append(out, expired...)
	}
	slices.SortFunc(out, func(a, b botTodoView) int {
		if n := cmp.Compare(b.CreatedAt, a.CreatedAt); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	res := map[string]any{"counts": counts}
	if len(capped) > 0 {
		res["counts_truncated"] = capped
	}
	if len(out) > limit {
		last := out[limit-1]
		res["next_cursor"] = botCursor(todoCursor{At: last.CreatedAt, ID: last.ID, IncludeExpired: includeExpired})
		out = out[:limit]
	}
	res["todos"] = out
	return res, nil
}
