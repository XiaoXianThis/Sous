package plans

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	var e *Error
	switch {
	case errors.As(err, &e):
		respond(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid", "message": e.Msg}})
	case errors.Is(err, store.ErrNotFound):
		respond(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "not_found", "message": "找不到"}})
	case errors.Is(err, context.Canceled):
	default:
		slog.Error("plans: request failed", "err", err)
		respond(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{"code": "unknown", "message": "操作失败"}})
	}
}

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return refuse("请求无效")
	}
	return nil
}

// TopicView is a project topic as the project page lists it.
type TopicView struct {
	store.ProjectTopic
	// Group: needs_you / discussing / executing / ended (§6.1).
	Group   string            `json:"group"`
	Signals int               `json:"signals"`
	Plans   []PlanBrief       `json:"plans"`
	Tasks   []TaskBrief       `json:"tasks"`
	Links   []store.TopicLink `json:"links,omitempty"`
}

// PlanBrief is a plan as a topic card shows it.
type PlanBrief struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Version int    `json:"version"`
	Status  string `json:"status"`
}

// TaskBrief is a helper task as a topic card shows it.
type TaskBrief struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Kind   string `json:"kind"`
	State  string `json:"state"`
	PlanID string `json:"plan_id,omitempty"`
}

// Group is where a topic goes on the project page.
func Group(t store.ProjectTopic, plans []PlanBrief, tasks []TaskBrief, needsUser int) string {
	if t.Status == event.TopicClosed {
		return "ended"
	}
	for _, p := range plans {
		if p.Status == event.PlanPending {
			return "needs_you"
		}
	}
	for _, v := range tasks {
		if v.State == autowork.StateAwaitingConfirm {
			return "needs_you"
		}
	}
	if needsUser > 0 {
		return "needs_you"
	}
	if t.Stage == event.StageExecuting {
		return "executing"
	}
	return "discussing"
}

func (s *Service) topicViews(ctx context.Context, project string, topics []store.ProjectTopic) ([]TopicView, error) {
	tasks := map[string][]TaskBrief{}
	if s.work != nil {
		if vs, err := s.work.List(ctx, project, false); err == nil {
			for _, v := range vs {
				if v.TopicID != "" {
					tasks[v.TopicID] = append(tasks[v.TopicID], TaskBrief{v.ID, v.Title, v.Kind, v.State, v.PlanID})
				}
			}
		}
	}
	plans := map[string][]PlanBrief{}
	if ps, err := s.st().Plans(ctx, store.PlanFilter{ProjectID: project, Limit: 500}); err == nil {
		for _, p := range ps {
			if p.Status == event.PlanSuperseded {
				continue
			}
			for _, t := range p.TopicIDs {
				plans[t] = append(plans[t], PlanBrief{p.ID, p.Title, p.Version, p.Status})
			}
		}
	}
	needs := map[string]int{}
	if sigs, err := s.st().Signals(ctx, store.SignalFilter{ProjectID: project, Status: event.SignalNeedsUser, Limit: 1000}); err == nil {
		for _, sg := range sigs {
			needs[sg.TopicID]++
		}
	}
	out := []TopicView{}
	for _, t := range topics {
		v := TopicView{ProjectTopic: t, Signals: t.Heat, Plans: plans[t.ID], Tasks: tasks[t.ID]}
		if v.Plans == nil {
			v.Plans = []PlanBrief{}
		}
		if v.Tasks == nil {
			v.Tasks = []TaskBrief{}
		}
		v.Group = Group(t, v.Plans, v.Tasks, needs[t.ID])
		out = append(out, v)
	}
	return out, nil
}

// PlanView is a plan with what its page needs.
type PlanView struct {
	Plan     store.Plan          `json:"plan"`
	Previous *store.Plan         `json:"previous,omitempty"`
	Versions []PlanBrief         `json:"versions"`
	Comments []store.PlanComment `json:"comments"`
	Tasks    []TaskBrief         `json:"tasks"`
	Topic    *store.ProjectTopic `json:"topic,omitempty"`
}

func (s *Service) planView(ctx context.Context, p store.Plan) (PlanView, error) {
	v := PlanView{Plan: p, Versions: []PlanBrief{}, Tasks: []TaskBrief{}}
	if p.PreviousID != "" {
		if prev, err := s.st().Plan(ctx, p.PreviousID); err == nil {
			v.Previous = &prev
		}
	}
	// The version chain, newest first.
	for cur := p; ; {
		v.Versions = append(v.Versions, PlanBrief{cur.ID, cur.Title, cur.Version, cur.Status})
		if cur.PreviousID == "" || len(v.Versions) > 50 {
			break
		}
		prev, err := s.st().Plan(ctx, cur.PreviousID)
		if err != nil {
			break
		}
		cur = prev
	}
	cs, err := s.st().PlanComments(ctx, p.ID)
	if err != nil {
		return v, err
	}
	v.Comments = cs
	if t, err := s.st().ProjectTopic(ctx, p.TopicID); err == nil {
		v.Topic = &t
	}
	if s.work != nil && len(p.TaskIDs) > 0 {
		if vs, err := s.work.List(ctx, p.ProjectID, false); err == nil {
			for _, t := range vs {
				if t.PlanID == p.ID {
					v.Tasks = append(v.Tasks, TaskBrief{t.ID, t.Title, t.Kind, t.State, t.PlanID})
				}
			}
		}
	}
	return v, nil
}

// Routes are the topics-and-plans HTTP API (docs/api/core-topics-plans.md).
func (s *Service) Routes(_ *http.ServeMux, protect func(string, http.HandlerFunc)) {
	protect("GET /api/v1/signals", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		status := q.Get("status")
		switch status {
		case "", event.SignalPending, event.SignalIgnored, event.SignalTopic, event.SignalNeedsUser:
		default:
			fail(w, refuse("状态无效"))
			return
		}
		list, err := s.Inbox(r.Context(), q.Get("project"), status, q.Get("all") == "1")
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, 200, map[string]any{"signals": list})
	})
	protect("POST /api/v1/signals", func(w http.ResponseWriter, r *http.Request) {
		var a struct {
			ProjectID   string   `json:"project_id"`
			Text        string   `json:"text"`
			Source      string   `json:"source"`
			Author      string   `json:"author"`
			URL         string   `json:"url"`
			Attachments []string `json:"attachments"`
		}
		if err := decode(r, &a); err != nil {
			fail(w, err)
			return
		}
		sig, dup, err := s.AddSignal(r.Context(), SignalInput{ProjectID: a.ProjectID, Source: a.Source, Author: a.Author, URL: a.URL, Content: a.Text, Attachments: a.Attachments}, event.ActorUser)
		if err != nil {
			fail(w, err)
			return
		}
		status := http.StatusCreated
		if dup {
			status = http.StatusOK
		}
		respond(w, status, map[string]any{"signal": sig, "duplicate": dup})
	})
	protect("POST /api/v1/signals/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		sig, err := s.Restore(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, 200, map[string]any{"signal": sig})
	})
	protect("GET /api/v1/projects/{id}/topics", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ts, err := s.st().ProjectTopics(r.Context(), id)
		if err != nil {
			fail(w, err)
			return
		}
		views, err := s.topicViews(r.Context(), id, ts)
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, 200, map[string]any{"topics": views})
	})
	protect("POST /api/v1/projects/{id}/topics", func(w http.ResponseWriter, r *http.Request) {
		var a struct {
			Title   string   `json:"title"`
			Kind    string   `json:"kind"`
			Signals []string `json:"signals"`
		}
		if err := decode(r, &a); err != nil {
			fail(w, err)
			return
		}
		t, err := s.OpenTopic(r.Context(), TopicInput{ProjectID: r.PathValue("id"), Title: a.Title, Kind: a.Kind, Origin: "user", Actor: event.ActorUser, Signals: a.Signals})
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, http.StatusCreated, map[string]any{"topic": t})
	})
	protect("GET /api/v1/project-topics/{id}", func(w http.ResponseWriter, r *http.Request) {
		t, err := s.st().ProjectTopic(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		views, err := s.topicViews(r.Context(), t.ProjectID, []store.ProjectTopic{t})
		if err != nil {
			fail(w, err)
			return
		}
		v := views[0]
		v.Links, _ = s.st().TopicLinks(r.Context(), t.ID)
		sigs, err := s.st().Signals(r.Context(), store.SignalFilter{ProjectID: t.ProjectID, TopicID: t.ID, Limit: 200})
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, 200, map[string]any{"topic": v, "signals": sigs})
	})
	protect("POST /api/v1/project-topics/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		var a struct {
			Reason  string `json:"reason"`
			Summary string `json:"summary"`
		}
		if err := decode(r, &a); err != nil {
			fail(w, err)
			return
		}
		if err := s.Close(r.Context(), "", r.PathValue("id"), a.Reason, a.Summary, event.ActorUser); err != nil {
			fail(w, err)
			return
		}
		t, err := s.st().ProjectTopic(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, 200, map[string]any{"topic": t})
	})
	protect("GET /api/v1/projects/{id}/plans", func(w http.ResponseWriter, r *http.Request) {
		ps, err := s.st().Plans(r.Context(), store.PlanFilter{ProjectID: r.PathValue("id")})
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, 200, map[string]any{"plans": ps})
	})
	protect("GET /api/v1/plans/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, err := s.st().Plan(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		v, err := s.planView(r.Context(), p)
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, 200, v)
	})
	planAction := func(pattern string, act func(*http.Request, string) error) {
		protect("POST /api/v1/plans/{id}/"+pattern, func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if err := act(r, id); err != nil {
				fail(w, err)
				return
			}
			p, err := s.st().Plan(r.Context(), id)
			if err != nil {
				fail(w, err)
				return
			}
			v, err := s.planView(r.Context(), p)
			if err != nil {
				fail(w, err)
				return
			}
			respond(w, 200, v)
		})
	}
	planAction("approve", func(r *http.Request, id string) error {
		var a struct {
			Via string `json:"via"`
		}
		if err := decode(r, &a); err != nil {
			return err
		}
		_, _, err := s.Approve(r.Context(), id, strings.TrimSpace(a.Via))
		var e *Error
		if err != nil && !errors.As(err, &e) {
			// Approved, but the tasks could not all be registered: the
			// plan stays approved and start can be retried.
			if p, perr := s.st().Plan(r.Context(), id); perr == nil && p.Status == event.PlanApprovedSt {
				return refuse("方案已通过，但任务没能全部开始：%s", err.Error())
			}
		}
		return err
	})
	planAction("start", func(r *http.Request, id string) error {
		_, err := s.Start(r.Context(), "", id)
		return err
	})
	planAction("reject", func(r *http.Request, id string) error {
		var a struct {
			Reason     string `json:"reason"`
			CloseTopic bool   `json:"close_topic"`
		}
		if err := decode(r, &a); err != nil {
			return err
		}
		_, err := s.Reject(r.Context(), id, a.Reason, a.CloseTopic)
		return err
	})
	planAction("comments", func(r *http.Request, id string) error {
		var a struct {
			Section string `json:"section"`
			Index   int    `json:"index"`
			Text    string `json:"text"`
		}
		if err := decode(r, &a); err != nil {
			return err
		}
		_, err := s.Comment(r.Context(), id, a.Section, a.Index, a.Text)
		return err
	})
	planAction("request-changes", func(r *http.Request, id string) error {
		var a struct {
			Note string `json:"note"`
		}
		if err := decode(r, &a); err != nil {
			return err
		}
		_, err := s.RequestChanges(r.Context(), id, a.Note)
		return err
	})
}
