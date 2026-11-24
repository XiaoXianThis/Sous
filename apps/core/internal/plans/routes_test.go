package plans

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestRoutes(t *testing.T) {
	e := newEnv(t)
	mux := http.NewServeMux()
	e.s.Routes(mux, func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, h) })
	do := func(method, path string, body any) (int, map[string]any) {
		var buf bytes.Buffer
		if body != nil {
			json.NewEncoder(&buf).Encode(body)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, &buf))
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	code, out := do("POST", "/api/v1/signals", map[string]any{"project_id": "proj", "text": "登录很慢"})
	if code != 201 {
		t.Fatal(code, out)
	}
	if code, out = do("POST", "/api/v1/signals", map[string]any{"project_id": "proj", "text": "登录很慢"}); code != 200 || out["duplicate"] != true {
		t.Fatal("duplicate", code, out)
	}
	if code, _ = do("POST", "/api/v1/signals", map[string]any{"project_id": "proj", "text": "x", "evil": 1}); code != 400 {
		t.Fatal("unknown field accepted", code)
	}
	if code, out = do("GET", "/api/v1/signals?project=proj&status=pending", nil); code != 200 || len(out["signals"].([]any)) != 1 {
		t.Fatal(code, out)
	}
	topic := e.topic(true)
	if code, out = do("GET", "/api/v1/projects/proj/topics", nil); code != 200 || len(out["topics"].([]any)) != 1 {
		t.Fatal(code, out)
	}
	p, _ := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "方案", Body: body("")})
	if code, _ = do("POST", "/api/v1/plans/"+p.ID+"/approve", map[string]any{}); code != 400 {
		t.Fatal("approved a draft", code)
	}
	e.s.Submit(e.ctx, "", p.ID)
	if code, out = do("GET", "/api/v1/projects/proj/topics", nil); out["topics"].([]any)[0].(map[string]any)["group"] != "needs_you" {
		t.Fatal("pending plan not in needs_you", out)
	}
	if code, out = do("POST", "/api/v1/plans/"+p.ID+"/approve", map[string]any{"via": "main_chat"}); code != 200 {
		t.Fatal(code, out)
	}
	plan := out["plan"].(map[string]any)
	if plan["status"] != event.PlanExecuting || len(out["tasks"].([]any)) != 3 {
		t.Fatal(out)
	}
}
