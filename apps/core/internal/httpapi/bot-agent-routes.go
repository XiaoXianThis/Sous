package httpapi

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (s *Server) botAgentsOn() bool {
	return s.log.Store.BotChatEnabled() && s.log.Store.BotAgentsEnabled()
}

func (s *Server) browserBotAgents(ctx context.Context) bool {
	_, tunnel := auth.TunnelOf(ctx)
	return !tunnel && s.botAgentsOn()
}

func (s *Server) browserHelperInstalls(ctx context.Context) bool {
	_, tunnel := auth.TunnelOf(ctx)
	return !tunnel && s.cfg.LocalWorkspace && s.cfg.LocalDesktopAuth
}

type botQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func botSnapshot[T any](ctx context.Context, db *sql.DB, view func(*sql.Tx) (T, error)) (T, int64, error) {
	var data T
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data, 0, err
	}
	defer tx.Rollback()
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events`).Scan(&seq); err != nil {
		return data, 0, err
	}
	data, err = view(tx)
	return data, seq, err
}

func (s *Server) getQuotaPools(w http.ResponseWriter, r *http.Request) {
	pools, seq, err := s.quotaSnapshot(r.Context())
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pools": botArray(pools), "last_seq": seq})
}

func (s *Server) quotaSnapshot(ctx context.Context) ([]QuotaPoolView, int64, error) {
	if !s.browserBotAgents(ctx) || s.BotAgents.Quota == nil {
		return nil, 0, store.ErrNotFound
	}
	return botSnapshot(ctx, s.log.Store.DB(), func(tx *sql.Tx) ([]QuotaPoolView, error) {
		return s.BotAgents.Quota.QuotaPools(ctx, tx)
	})
}

func (s *Server) patchQuotaPool(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !s.browserBotAgents(ctx) || s.BotAgents.Quota == nil {
		botError(w, store.ErrNotFound)
		return
	}
	if !s.auth.RequireFresh(w, r) {
		return
	}
	var req struct {
		ConfigVersion   int64 `json:"config_version"`
		ConfiguredLimit int   `json:"configured_limit"`
	}
	if err := decodeBotRequest(r, &req); err != nil || req.ConfigVersion <= 0 || req.ConfiguredLimit < 1 || req.ConfiguredLimit > autowork.MaxQuotaPoolLimit {
		botError(w, botchat.ErrInvalid)
		return
	}
	id := r.PathValue("id")
	// Read authorization and edit under the same writer. This prevents a
	// stale or removed binding from being edited with a previously read ID.
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		pools, err := s.BotAgents.Quota.QuotaPools(ctx, w.Tx())
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(pools, func(p QuotaPoolView) bool { return p.ID == id })
		if idx < 0 {
			return store.ErrNotFound
		}
		if pools[idx].ConfigVersion != req.ConfigVersion {
			return botchat.ErrStaleVersion
		}
		return s.BotAgents.Quota.SetQuotaLimit(ctx, w, id, req.ConfigVersion, req.ConfiguredLimit)
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrBotConflict):
			err = botchat.ErrStaleVersion
		case errors.Is(err, autowork.ErrQuotaLimitRange):
			err = botchat.ErrInvalid
		}
		botError(w, err)
		return
	}
	pools, seq, err := s.quotaSnapshot(ctx)
	if err != nil {
		botError(w, err)
		return
	}
	idx := slices.IndexFunc(pools, func(p QuotaPoolView) bool { return p.ID == id })
	if idx < 0 {
		botError(w, store.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pool": pools[idx], "last_seq": seq})
}

func visibleChild(ctx context.Context, q botQuery, conversationID, botID, taskID string) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c
		JOIN conversation_members m ON m.conversation_id=c.id AND m.participant='user'
		JOIN auto_work a ON a.id=c.subject_id AND a.bot_id=c.bot_id
		JOIN bots b ON b.id=c.bot_id AND b.project_id=a.project_id
		WHERE c.id=? AND c.kind='agent' AND c.bot_id=? AND a.id=?)`, conversationID, botID, taskID).Scan(&ok)
	return ok, err
}

func (s *Server) getAgentTeam(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	botID := r.PathValue("id")
	team, seq, err := botSnapshot(ctx, s.log.Store.DB(), func(tx *sql.Tx) (AgentTeamView, error) {
		var kind string
		if err := tx.QueryRowContext(ctx, `SELECT kind FROM bots WHERE id=?`, botID).Scan(&kind); err != nil {
			return AgentTeamView{}, err
		}
		if kind != "lead" {
			return AgentTeamView{}, nil // The supervisor has no execution team.
		}
		team, err := s.BotAgents.Team.Team(ctx, tx, botID, r.URL.Query().Get("include_finished") == "1")
		if err != nil {
			return team, err
		}
		team.Items = slices.Clone(team.Items)
		for i := range team.Items {
			item := &team.Items[i]
			item.ID = item.TaskID
			item.DeliveryModes = botArray(item.DeliveryModes)
			if item.ConversationID == "" {
				item.AgentID, item.DelegationID, item.DeliveryModes = "", "", []string{}
				continue
			}
			visible, err := visibleChild(ctx, tx, item.ConversationID, botID, item.TaskID)
			if err != nil {
				return team, err
			}
			if !visible {
				item.ConversationID, item.AgentID, item.DelegationID = "", "", ""
				item.DeliveryModes = []string{}
			}
		}
		return team, nil
	})
	if err != nil {
		botError(w, err)
		return
	}
	team.Items, team.Pools = botArray(team.Items), botArray(team.Pools)
	writeJSON(w, http.StatusOK, struct {
		BotID string `json:"bot_id"`
		AgentTeamView
		LastSeq int64 `json:"last_seq"`
	}{botID, team, seq})
}

type warningCursor struct {
	BotID  string          `json:"bot_id"`
	Active bool            `json:"active"`
	After  WarningPosition `json:"after"`
}

func warningProject(ctx context.Context, q botQuery, botID string) (string, error) {
	var project string
	err := q.QueryRowContext(ctx, `SELECT p.id FROM bots b JOIN projects p ON p.id=b.project_id
		WHERE b.id=? AND b.kind='lead' AND b.archived_at=0 AND p.archived_at=0`, botID).Scan(&project)
	return project, err
}

func (s *Server) getWorkWarnings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !s.browserBotAgents(ctx) || s.BotAgents.Warnings == nil {
		botError(w, store.ErrNotFound)
		return
	}
	botID, q := r.PathValue("id"), r.URL.Query()
	limit, err := botLimit(r)
	var cursor warningCursor
	raw, active := q.Get("cursor"), q.Get("active")
	if err != nil || active != "" && active != "0" && active != "1" || raw != "" &&
		(parseBotCursor(raw, &cursor) != nil || cursor.BotID != botID || cursor.Active != (active == "1") || cursor.After.ID == "" || cursor.After.UpdatedAt <= 0) {
		botError(w, botchat.ErrInvalid)
		return
	}
	warnings, seq, err := botSnapshot(ctx, s.log.Store.DB(), func(tx *sql.Tx) ([]WorkWarningView, error) {
		project, err := warningProject(ctx, tx, botID)
		if err != nil {
			return nil, err
		}
		out, err := s.BotAgents.Warnings.WorkWarnings(ctx, tx, botID, project, active == "1", cursor.After, limit+1)
		if err != nil {
			return nil, err
		}
		out = slices.Clone(out)
		for i := range out {
			x := &out[i]
			if x.ProjectID != project {
				return nil, store.ErrNotFound
			}
			paths := make([]string, 0, min(100, len(x.Paths)))
			for _, path := range x.Paths {
				if len(paths) == 100 {
					break
				}
				if path != "." && fs.ValidPath(path) && !strings.ContainsAny(path, "\\:\x00") {
					paths = append(paths, path)
				}
			}
			x.Paths, x.Tasks = paths, botArray(slices.Clone(x.Tasks))
			for j := range x.Tasks {
				t := &x.Tasks[j]
				if t.ConversationID == "" {
					t.AgentID = ""
					continue
				}
				ok, err := visibleChild(ctx, tx, t.ConversationID, botID, t.TaskID)
				if err != nil {
					return nil, err
				}
				if !ok {
					t.ConversationID, t.AgentID = "", ""
				}
			}
			if x.AnchorMessageID != "" {
				var visible bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages m
					JOIN conversations c ON c.id=m.conversation_id AND c.bot_id=?
					JOIN conversation_members u ON u.conversation_id=c.id AND u.participant='user'
					WHERE m.id=?)`, botID, x.AnchorMessageID).Scan(&visible); err != nil {
					return nil, err
				}
				if !visible {
					x.AnchorMessageID = ""
				}
			}
		}
		return out, nil
	})
	if err != nil {
		botError(w, err)
		return
	}
	out := map[string]any{"last_seq": seq}
	if len(warnings) > limit {
		last := warnings[limit-1]
		out["next_cursor"] = botCursor(warningCursor{botID, active == "1", WarningPosition{last.UpdatedAt, last.ID}})
		warnings = warnings[:limit]
	}
	out["warnings"] = botArray(warnings)
	writeJSON(w, http.StatusOK, out)
}

// AutoWork already owns these patterns. Interpose only for P3 tasks; in
// particular an unavailable P3 route must never fall back to the P2 writer.
func (s *Server) guardAutoTask(pattern string, legacy http.HandlerFunc) http.HandlerFunc {
	const detail = "GET /api/v1/auto-tasks/{id}"
	const merge = "POST /api/v1/auto-tasks/{id}/merge"
	const rawLog = "GET /api/v1/tasks/{id}/auto-work/log"
	if pattern != detail && pattern != merge && pattern != rawLog {
		return legacy
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, id := r.Context(), r.PathValue("id")
		var protocol string
		err := s.log.Store.DB().QueryRowContext(ctx, `SELECT execution_protocol FROM auto_work WHERE id=?`, id).Scan(&protocol)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			botError(w, err)
			return
		}
		if protocol != store.BotAgentWorkProtocol || pattern == detail && !s.browserBotAgents(ctx) {
			legacy(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		switch pattern {
		case rawLog:
			botError(w, store.ErrNotFound)
		case merge:
			s.postManualMerge(w, r)
		default:
			s.getAgentTask(w, r)
		}
	}
}

// Keep the existing AutoWork detail shape, but read the P3 task and merge in
// one snapshot; domain records and their raw receipts never go on the wire.
func (s *Server) getAgentTask(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	type detail struct {
		autowork.TaskView
		TranscriptTail string         `json:"transcript_tail,omitempty"`
		Merge          *TaskMergeView `json:"merge,omitempty"`
		Follows        string         `json:"follows,omitempty"`
		LastSeq        int64          `json:"last_seq"`
	}
	out, seq, err := botSnapshot(ctx, s.log.Store.DB(), func(tx *sql.Tx) (detail, error) {
		var out detail
		var raw []byte
		var deps, reason, verify string
		err := tx.QueryRowContext(ctx, `SELECT a.id,a.project_id,a.thread_id,a.topic_id,a.plan_id,a.kind,a.title,a.state,a.reason,
			a.result,a.branch,a.helper,a.depends_on,a.created_at,a.updated_at,a.verify FROM auto_work a
			JOIN bots b ON b.id=a.bot_id AND b.project_id=a.project_id WHERE a.id=? AND a.execution_protocol=?`, id, store.BotAgentWorkProtocol).
			Scan(&out.ID, &out.ProjectID, &out.ThreadID, &out.TopicID, &out.PlanID, &out.Kind, &out.Title, &out.State, &reason,
				&raw, &out.Branch, &out.Helper, &deps, &out.CreatedAt, &out.UpdatedAt, &verify)
		if err != nil {
			return out, err
		}
		if link, err := store.ReadConflictFollowup(ctx, tx, id, false); err == nil {
			out.Follows = link.Original
		} else if !errors.Is(err, store.ErrNotFound) {
			return out, err
		}
		out.ExecutionStage, out.LastActivityAt, err = autowork.ReadExecutionObservation(ctx, tx, id)
		if err != nil {
			return out, err
		}
		if out.State == autowork.StateBlocked {
			reason = store.BlockedWorkText(reason)
		}
		out.Phase = autowork.RunningPhase(store.BotAgentWorkProtocol, out.State, reason, out.ExecutionStage)
		if out.State != autowork.StateRunning {
			out.Summary, _ = botchat.SplitHelperOutput(reason)
		}
		var result guestwork.Result
		if len(raw) > 0 && json.Unmarshal(raw, &result) == nil {
			out.Changes = result.Changes
			if verify != "" {
				out.VerifyExit, out.VerificationPerformed = result.VerifyExit, true
			}
			out.TranscriptTail = result.TranscriptTail
		}
		_ = json.Unmarshal([]byte(deps), &out.DependsOn)
		if s.BotAgents.Merge != nil {
			out.Merge, err = s.BotAgents.Merge.TaskMerge(ctx, tx, id)
			if out.Merge != nil && out.Merge.State == "rejected" && out.State == autowork.StateDone {
				out.State, out.Phase = autowork.StateDiscarded, "已丢弃"
			}
			if m := out.Merge; m != nil && m.Approval != nil && !approvableMerge(*m) {
				withoutApproval := *m
				withoutApproval.Approval = nil
				out.Merge = &withoutApproval
			}
		}
		return out, err
	})
	if err != nil {
		botError(w, err)
		return
	}
	out.LastSeq = seq
	writeJSON(w, http.StatusOK, out)
}

func approvableMerge(m TaskMergeView) bool {
	a := *m.Approval
	if a.CandidateRev != m.CandidateRev || !validMergeResult(a) || !validMergeApprovalVersion(a.ApprovalVersion) || m.WarningID != "" {
		return false
	}
	if m.TargetBranch != "" {
		return m.State == "blocked" && a.ManifestDigest == "" && oid(a.TargetOID)
	}
	return (m.State == "blocked" || m.State == "queued") && a.ManifestDigest != "" && a.TargetOID == ""
}

func validMergeResult(m MergeSelection) bool {
	return m.CandidateRev > 0 && ((oid(m.CandidateOID) && oid(m.CandidateTreeOID) && m.ManifestDigest == "") ||
		(m.CandidateOID == "" && m.CandidateTreeOID == "" && len(m.ManifestDigest) == 64 && oid(m.ManifestDigest)))
}

func validMergeApprovalVersion(s string) bool {
	return len(s) == 64 && oid(s)
}

func oid(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (s *Server) postDeliveryAction(w http.ResponseWriter, r *http.Request) {
	ctx, taskID := r.Context(), r.PathValue("id")
	if !s.browserBotAgents(ctx) || s.BotAgents.Merge == nil {
		botError(w, botchat.ErrUnsupportedPhase)
		return
	}
	if !s.auth.RequireFresh(w, r) {
		return
	}
	var body struct {
		Action                 string          `json:"action"`
		Revision               int64           `json:"candidate_rev"`
		CandidateOID           json.RawMessage `json:"candidate_oid"`
		FailureGeneration      json.RawMessage `json:"failure_generation"`
		ManifestDigest         json.RawMessage `json:"manifest_digest"`
		InvalidationGeneration json.RawMessage `json:"invalidation_generation"`
	}
	if err := decodeBotRequest(r, &body); err != nil || body.Revision <= 0 {
		botError(w, botchat.ErrInvalid)
		return
	}
	var refresh store.PlainReviewRefresh
	if body.Action != "refresh_review" && (body.ManifestDigest != nil || body.InvalidationGeneration != nil) {
		botError(w, botchat.ErrInvalid)
		return
	}
	var candidateOID string
	var failureGeneration int64
	switch body.Action {
	case "refresh_review":
		refresh.Revision = body.Revision
		if body.CandidateOID != nil || body.FailureGeneration != nil ||
			json.Unmarshal(body.ManifestDigest, &refresh.ManifestDigest) != nil || !validMergeApprovalVersion(refresh.ManifestDigest) ||
			json.Unmarshal(body.InvalidationGeneration, &refresh.Generation) != nil || !validMergeApprovalVersion(refresh.Generation) {
			botError(w, botchat.ErrInvalid)
			return
		}
	case "retry_review":
		if json.Unmarshal(body.CandidateOID, &candidateOID) != nil || !oid(candidateOID) ||
			json.Unmarshal(body.FailureGeneration, &failureGeneration) != nil || failureGeneration <= 0 {
			botError(w, botchat.ErrInvalid)
			return
		}
	case "discard", "requeue", "resolve_conflict":
		if body.CandidateOID != nil || body.FailureGeneration != nil {
			botError(w, botchat.ErrInvalid)
			return
		}
	default:
		botError(w, botchat.ErrInvalid)
		return
	}
	var out struct {
		Seq    int64  `json:"seq"`
		TaskID string `json:"task_id,omitempty"`
	}
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		var err error
		if body.Action == "resolve_conflict" {
			if s.BotAgents.Conflict == nil {
				return botchat.ErrUnsupportedPhase
			}
			out.Seq, out.TaskID, err = s.BotAgents.Conflict.ResolveConflict(ctx, w, taskID, body.Revision)
			return err
		}
		if body.Action == "retry_review" {
			out.Seq, err = w.RetryDeliveryReview(taskID, body.Revision, candidateOID, failureGeneration)
			return err
		}
		if body.Action == "refresh_review" {
			out.Seq, err = w.RefreshPlainDeliveryReview(taskID, refresh)
			return err
		}
		out.Seq, err = w.ApplyDeliveryAction(taskID, body.Action, body.Revision)
		return err
	})
	if errors.Is(err, store.ErrBotConflict) {
		err = botchat.ErrStaleVersion
	}
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, out)
}

func (s *Server) postManualMerge(w http.ResponseWriter, r *http.Request) {
	ctx, taskID := r.Context(), r.PathValue("id")
	if !s.browserBotAgents(ctx) || s.BotAgents.Merge == nil {
		botError(w, botchat.ErrUnsupportedPhase)
		return
	}
	if !s.auth.RequireFresh(w, r) {
		return
	}
	var body struct {
		MergeSelection
		// Presence matters: even null or an empty target is not a manifest pin.
		Target json.RawMessage `json:"target_oid"`
	}
	if err := decodeBotRequest(r, &body); err != nil || !validMergeResult(body.MergeSelection) {
		botError(w, botchat.ErrInvalid)
		return
	}
	req := body.MergeSelection
	if !validMergeApprovalVersion(req.ApprovalVersion) {
		botError(w, botchat.ErrStaleVersion)
		return
	}
	id := ids.New()
	var seq int64
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		pin, err := s.BotAgents.Merge.ManualMerge(ctx, w, taskID)
		if errors.Is(err, botchat.ErrManualMergeNeedsReview) {
			return botchat.ErrStaleVersion
		}
		if err != nil {
			return err
		}
		a := pin.Approval
		c, err := w.MergeCandidate(taskID, a.Revision)
		if errors.Is(err, store.ErrNotFound) {
			return botchat.ErrStaleVersion
		}
		if err != nil {
			return err
		}
		version := MergeApprovalVersion(c, a.PolicyRev)
		if req.ApprovalVersion != version {
			return botchat.ErrStaleVersion
		}
		if c.TargetRef == "" {
			if body.Target != nil {
				return botchat.ErrUnsupportedPhase
			}
		} else {
			// A source commit/tree is not an approval pin. Only the trusted
			// blocked preflight can say what would be merged and into what.
			if c.State != "blocked" || c.BlockedCode != "review_required" || !oid(c.ExpectedTargetOID) ||
				!oid(c.CandidateTreeOID) || c.ExpectedResultOID != "" || c.PolicyVersion <= 0 || c.PolicyVersion != a.PolicyRev {
				return botchat.ErrStaleVersion
			}
			if json.Unmarshal(body.Target, &req.TargetOID) != nil || !oid(req.TargetOID) {
				return botchat.ErrInvalid
			}
		}
		if c.State != "queued" && c.State != "blocked" || c.CandidateTreeOID != a.CandidateTreeOID || c.ExpectedTargetOID != a.TargetOID ||
			a.TaskID != taskID || (MergeSelection{ApprovalVersion: version, CandidateRev: a.Revision, CandidateOID: a.CandidateOID,
			CandidateTreeOID: a.CandidateTreeOID, TargetOID: a.TargetOID, ManifestDigest: a.ManifestDigest}) != req {
			return botchat.ErrStaleVersion
		}
		a.ID, a.At, a.ConsumedBy = id, time.Now().UnixMilli(), ""
		if err := w.RecordManualMergeApproval(a); err != nil {
			return err
		}
		seq, err = w.EnqueueManualMerge(store.ManualMergeIntent{ID: id, ProjectID: a.ProjectID, TaskID: a.TaskID, Revision: a.Revision, RuntimeEpoch: pin.RuntimeEpoch}, pin.QueueVersion)
		return err
	})
	if err != nil {
		botError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"approval_id": id, "seq": seq})
}
