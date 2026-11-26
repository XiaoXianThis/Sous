package autowork

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type ProjectView struct {
	Enabled bool   `json:"enabled"`
	Ready   bool   `json:"ready"`
	Problem string `json:"problem,omitempty"`
}

func (s *Service) ProjectName(ctx context.Context, id string) (string, error) {
	if id == "" || id == "misc" || len(id) > 64 {
		return "", errors.New("请选择具体项目")
	}
	p, e := s.log.Store.Project(ctx, id)
	if e != nil || p.Archived() {
		return "", errors.New("项目不存在或已归档")
	}
	return p.Name, nil
}
func (s *Service) projectView(ctx context.Context, id string) (p ProjectView) {
	model := s.Identity()
	if model == "" {
		p.Problem = "请先在设置里选好模型"
		return
	}
	_, err := s.grant(ctx, id)
	p.Enabled = err == nil
	if _, err = s.runtime(); err != nil {
		p.Problem = err.Error()
		return
	}
	p.Ready = true
	return
}
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// executionStageSQL exposes telemetry separately from task and approval state.
const executionStageSQL = `CASE WHEN a.execution_protocol<>'p3' THEN '' WHEN a.state='blocked' THEN 'blocked'
 WHEN p.stage IS NOT NULL AND (p.stage='agent_terminal' OR a.state='running') THEN p.stage WHEN a.state='running' AND EXISTS (SELECT 1 FROM bot_agent_copies c WHERE c.task_id=a.id AND json_extract(c.record,'$.State') IN ('ready','active')) THEN 'copy_ready' ELSE '' END`

func ReadExecutionObservation(ctx context.Context, tx *sql.Tx, taskID string) (stage string, lastActivityAt int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT `+executionStageSQL+`,COALESCE(p.last_activity_at,0) FROM auto_work a LEFT JOIN bot_agent_progress p ON p.task_id=a.id WHERE a.id=?`, taskID).Scan(&stage, &lastActivityAt)
	return
}

// LastActivityAt is host Unix time in milliseconds; zero means no observation.
// terminal_wait_timeout is passive (10 minutes of inactivity), not a cancel.
type resultView struct {
	ExecutionStage  string            `json:"execution_stage,omitempty"`
	LastActivityAt  int64             `json:"last_activity_at,omitempty"`
	FailureCategory string            `json:"failure_category,omitempty"`
	State           string            `json:"state"`
	Reason          string            `json:"reason"`
	Summary         string            `json:"summary,omitempty"`
	BaselineExit    *int              `json:"baseline_exit,omitempty"`
	VerifyExit      *int              `json:"verify_exit,omitempty"`
	Changes         []localrun.Change `json:"changes,omitempty"`
}

func (s *Service) lookup(ctx context.Context, id string) (v resultView, r guestwork.Result, err error) {
	if len(id) != 26 {
		return v, r, sql.ErrNoRows
	}
	var raw, candidate []byte
	var protocol, project, verify string
	db := s.log.Store.DB()
	if s.log.Store.BotAgentsEnabled() {
		err = db.QueryRowContext(ctx, `SELECT a.state,a.reason,a.result,a.execution_protocol,a.project_id,a.verify,`+executionStageSQL+`,COALESCE(p.last_activity_at,0),
			CASE WHEN a.execution_protocol=? AND a.state IN ('done','merged') THEN
				(SELECT c.record FROM bot_merge_entries c WHERE c.task_id=a.id AND c.project_id=a.project_id ORDER BY c.candidate_rev DESC LIMIT 1)
			END FROM auto_work a LEFT JOIN bot_agent_progress p ON p.task_id=a.id WHERE a.id=?`, store.BotAgentWorkProtocol, id).Scan(&v.State, &v.Reason, &raw, &protocol, &project, &verify, &v.ExecutionStage, &v.LastActivityAt, &candidate)
	} else {
		err = db.QueryRowContext(ctx, `SELECT state,reason,result,verify FROM auto_work WHERE id=?`, id).Scan(&v.State, &v.Reason, &raw, &verify)
	}
	if err == nil && protocol == store.BotAgentWorkProtocol && v.State == StateBlocked {
		if guestwork.IsFailureCode(v.Reason) {
			v.FailureCategory = v.Reason
		}
		v.Reason = store.BlockedWorkText(v.Reason)
		var blocked guestwork.Result
		if len(raw) != 0 && json.Unmarshal(raw, &blocked) == nil && blocked.Directory == "" && blocked.Changes == 0 {
			v.Summary = blocked.Summary
		}
		return
	}
	if err != nil || len(raw) == 0 {
		return
	}
	if json.Unmarshal(raw, &r) != nil {
		return v, r, errUnavailableResult
	}
	if protocol == store.BotAgentWorkProtocol {
		if v.State != StateDone && v.State != StateMerged || r.Directory != "" || r.VerifyExit != 0 ||
			r.BaselineExit < 0 || r.BaselineExit > 255 || r.Changes < 0 || len(r.Summary) > 4096 {
			return v, r, errUnavailableResult
		}
		if r.Changes > 0 {
			r, err = s.resolveAgentResult(ctx, id, project, r, candidate)
			if err != nil {
				return v, r, err
			}
		}
	} else if !validResult(&r) {
		return v, r, errUnavailableResult
	}
	v.Summary = r.Summary
	if verify != "" {
		v.BaselineExit, v.VerifyExit = &r.BaselineExit, &r.VerifyExit
	}
	return
}

var errUnavailableResult = errors.New("unavailable receipt")

func (s *Service) resolveAgentResult(ctx context.Context, task, project string, stored guestwork.Result, raw []byte) (guestwork.Result, error) {
	var c store.MergeCandidate
	if s.bot == nil || s.bot.options.ResolveAgentResult == nil || json.Unmarshal(raw, &c) != nil ||
		c.TaskID != task || c.ProjectID != project || c.Revision <= 0 || c.RuntimeEpoch <= 0 || c.SourceCheckpointSeq <= 0 {
		return guestwork.Result{}, errUnavailableResult
	}
	result, err := s.bot.options.ResolveAgentResult(ctx, DeliveryEntry{MergeCandidate: c})
	// The Hub commits the ACP summary; the native copy receipt only attests to the artifact.
	result.Summary = stored.Summary
	if err != nil || !validResult(&result) {
		return guestwork.Result{}, errors.Join(errUnavailableResult, err)
	}
	stored.Directory = result.Directory
	if stored != result {
		return guestwork.Result{}, errUnavailableResult
	}
	return result, nil
}

func (s *Service) Routes(_ *http.ServeMux, protect func(string, http.HandlerFunc)) {
	s.helperRoutes(protect)
	protect("GET /api/v1/auto-tasks", func(w http.ResponseWriter, r *http.Request) {
		project := r.URL.Query().Get("project")
		if len(project) > 64 {
			respond(w, 400, map[string]any{"error": map[string]string{"code": "invalid", "message": "项目无效"}})
			return
		}
		list, err := s.List(r.Context(), project, r.URL.Query().Get("active") == "1")
		if err != nil {
			respond(w, 500, map[string]any{"error": map[string]string{"code": "unknown", "message": "无法读取任务"}})
			return
		}
		if list == nil {
			list = []TaskView{}
		}
		respond(w, 200, map[string]any{"tasks": list})
	})
	protect("GET /api/v1/auto-tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			respond(w, 404, map[string]any{"error": map[string]string{"code": "not_found", "message": "没有这个任务"}})
			return
		}
		respond(w, 200, v)
	})
	actions := map[string]func(context.Context, string) error{"confirm": s.Confirm, "cancel": s.Cancel, "merge": s.Merge, "discard": s.Discard, "undo": s.Undo}
	for name, act := range actions {
		protect("POST /api/v1/auto-tasks/{id}/"+name, func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if _, err := s.Get(r.Context(), id); err != nil {
				respond(w, 404, map[string]any{"error": map[string]string{"code": "not_found", "message": "没有这个任务"}})
				return
			}
			if err := act(r.Context(), id); err != nil {
				status, code := 409, "state"
				if errors.Is(err, ErrConflict) {
					code = "conflict"
				}
				respond(w, status, map[string]any{"error": map[string]string{"code": code, "message": err.Error()}})
				return
			}
			v, _ := s.Get(r.Context(), id)
			respond(w, 200, map[string]any{"task": v})
		})
	}
	protect("GET /api/v1/projects/{id}/auto-work", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, s.projectView(r.Context(), r.PathValue("id")))
	})
	protect("GET /api/v1/tasks/{id}/auto-work", func(w http.ResponseWriter, r *http.Request) {
		v, result, err := s.lookup(r.Context(), r.PathValue("id"))
		if errors.Is(err, sql.ErrNoRows) {
			respond(w, 200, map[string]any{"work": nil})
			return
		}
		if err == nil && result.Directory != "" {
			var m localrun.Report
			m, err = s.manifest(result)
			if err == nil {
				for _, c := range m.Changes {
					v.Changes = append(v.Changes, localrun.Change{Path: c.Path, Operation: c.Operation})
				}
			}
		}
		if err != nil {
			status, code := 500, "unknown"
			if errors.Is(err, errUnavailableResult) {
				status, code = http.StatusConflict, "evidence_incomplete"
			}
			respond(w, status, map[string]any{"error": map[string]string{"code": code, "message": "无法读取隔离成果"}})
			return
		}
		respond(w, 200, map[string]any{"work": v})
	})
	protect("GET /api/v1/tasks/{id}/auto-work/log", func(w http.ResponseWriter, r *http.Request) {
		_, rec, err := s.lookup(r.Context(), r.PathValue("id"))
		if err != nil || rec.Directory == "" {
			http.NotFound(w, r)
			return
		}
		root, err := s.resultRoot()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer root.Close()
		f, err := root.Open(rec.Directory + "/guest.log")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		b, err := io.ReadAll(io.LimitReader(f, (128<<10)+1))
		if err != nil || len(b) > 128<<10 {
			http.NotFound(w, r)
			return
		}
		respond(w, 200, map[string]string{"text": strings.ToValidUTF8(string(b), "�")})
	})

	protect("GET /api/v1/tasks/{id}/auto-work/files/{index}", func(w http.ResponseWriter, r *http.Request) {
		_, rec, err := s.lookup(r.Context(), r.PathValue("id"))
		index, e := strconv.Atoi(r.PathValue("index"))
		if err != nil || e != nil || index < 0 || index >= rec.Changes || rec.Directory == "" {
			http.NotFound(w, r)
			return
		}
		m, err := s.manifest(rec)
		if err != nil || len(m.Changes) <= index {
			http.NotFound(w, r)
			return
		}
		root, err := s.resultRoot()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer root.Close()
		c := m.Changes[index]
		before, err := artifact(root, rec.Directory, index, c.BeforeFile, c.Before, "before")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		after, err := artifact(root, rec.Directory, index, c.AfterFile, c.After, "after")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		respond(w, 200, map[string]any{"path": c.Path, "before": before, "after": after})
	})
}

func (s *Service) manifest(r guestwork.Result) (localrun.Report, error) {
	root, err := s.resultRoot()
	if err != nil {
		return localrun.Report{}, err
	}
	defer root.Close()
	m, err := readReport(root, r.Directory)
	if err == nil && (len(m.Changes) != r.Changes || m.ExitCode != r.VerifyExit) {
		err = errors.New("artifact no longer matches receipt")
	}
	return m, err
}

type preview struct {
	Text      string `json:"text,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func artifact(root *os.Root, dir string, i int, name, want, side string) (v preview, err error) {
	if name == "" && want == "" {
		return
	}
	b, err := artifactBytes(root, dir, i, name, want, side)
	if err != nil {
		return v, err
	}
	if !utf8.Valid(b) || strings.ContainsRune(string(b), 0) {
		v.Binary = true
		return
	}
	if len(b) > 64<<10 {
		b = b[:64<<10]
		v.Truncated = true
	}
	v.Text = strings.ToValidUTF8(string(b), "\uFFFD")
	return
}

// artifactBytes reads one verified result file.
func artifactBytes(root *os.Root, dir string, i int, name, want, side string) ([]byte, error) {
	n := strconv.Itoa(i + 1)
	n = strings.Repeat("0", max(0, 4-len(n))) + n
	if name != "change-"+n+"-"+side || len(want) != 64 {
		return nil, errors.New("invalid artifact reference")
	}
	f, err := root.Open(dir + "/" + name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > localrun.MaxFile {
		return nil, errors.New("invalid artifact type or size")
	}
	b, err := io.ReadAll(io.LimitReader(f, localrun.MaxFile+1))
	if err != nil || len(b) > localrun.MaxFile {
		return nil, errors.New("invalid artifact size")
	}
	if want != digestHex(b) {
		return nil, errors.New("artifact checksum changed")
	}
	return b, nil
}

func digestHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ResultDirectory is the private result folder of a finished task, for the
// desktop to show in the file manager.
func (s *Service) ResultDirectory(ctx context.Context, id string) (string, error) {
	_, rec, err := s.lookup(ctx, id)
	if err != nil || rec.Directory == "" {
		return "", errors.New("没有这个成果")
	}
	return filepath.Join(s.cfg.Home, "auto-results", rec.Directory), nil
}
