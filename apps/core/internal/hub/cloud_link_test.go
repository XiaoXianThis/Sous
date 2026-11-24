package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/cloudlink"
	"github.com/XiaoXianThis/Sous/apps/core/internal/cloudsvc"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
)

// recordingModels captures what the cloud route asks the model profile to
// save.
type recordingModels struct {
	got   *LocalModelInput
	saved *bool
}

func (m recordingModels) View() LocalModelView { return LocalModelView{} }
func (m recordingModels) Prepare(in LocalModelInput) (PreparedLocalModel, error) {
	*m.got = in
	return PreparedLocalModel{
		View:    LocalModelView{Configured: true, Kind: in.Kind, Model: in.Model, BaseURL: in.BaseURL, KeySet: true},
		Factory: fixtureModule("acp", "cloud"),
		Save:    func() (func(bool), error) { *m.saved = true; return func(bool) {}, nil },
		Probe:   func(context.Context) error { return nil },
	}, nil
}

func TestCloudLinkRoutes(t *testing.T) {
	// The cloud service, in process.
	ts := httptest.NewUnstartedServer(nil)
	mail := &cloudsvc.LogMailer{}
	srv, err := cloudsvc.New(&cloudsvc.Config{PublicURL: "http://" + ts.Listener.Addr().String(), DataDir: t.TempDir(), Mail: cloudsvc.MailConfig{Mode: "log"},
		Models: []cloudsvc.ModelRoute{{ID: "sous-default", Kind: "mock", Model: "m"}}}, cloudsvc.Options{Mailer: mail})
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = srv
	ts.Start()
	defer func() { ts.Close(); srv.Close() }()

	var got LocalModelInput
	var saved bool
	cfg := config.ForLocalWorkspace(t.TempDir())
	cfg.LocalDesktopAuth = true
	h, err := OpenLocalWithAgents(cfg, LocalAgents{Default: "none", Choices: map[string]AgentFactory{"acp": fixtureModule("acp", "x")}, Models: recordingModels{&got, &saved}})
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	ctx, stop := context.WithCancel(context.Background())
	h.Started = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.RunOn(ctx, ln) }()
	defer func() { stop(); <-done }()
	<-h.Started

	grant, _ := h.Auth.DesktopGrant(true)
	call := func(method, path, origin, body string, cookies []*http.Cookie, want int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, cfg.PublicURL+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50000"
		r.Header.Set("Content-Type", "application/json")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		for _, c := range cookies {
			r.AddCookie(c)
			if !c.HttpOnly {
				r.Header.Set(auth.CSRFHeader, c.Value)
			}
		}
		w := httptest.NewRecorder()
		h.HTTP.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d != %d: %s", method, path, w.Code, want, w.Body)
		}
		out := map[string]any{"raw": w.Body.String()}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", cfg.PublicURL+"/api/v1/auth/desktop", strings.NewReader(`{"grant":"`+grant+`"}`))
	r.RemoteAddr = "127.0.0.1:50000"
	r.Header.Set("Origin", cfg.PublicURL)
	r.Header.Set("Content-Type", "application/json")
	h.HTTP.ServeHTTP(w, r)
	cookies := w.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("desktop login: %d %s", w.Code, w.Body)
	}

	call("GET", "/api/v1/cloud", "", "", nil, 401)
	if st := call("GET", "/api/v1/cloud", "", "", cookies, 200); st["link"].(map[string]any)["linked"] != false {
		t.Fatalf("status %v", st)
	}
	call("POST", "/api/v1/cloud/login", "http://evil.example", `{"server":"`+ts.URL+`"}`, cookies, 403)
	call("POST", "/api/v1/cloud/login", cfg.PublicURL, `{"server":"http://cloud.example.com"}`, cookies, 400)
	p := call("POST", "/api/v1/cloud/login", cfg.PublicURL, `{"server":"`+ts.URL+`"}`, cookies, 200)["pending"].(map[string]any)

	// The user approves in the browser; the desktop's poll completes it.
	approveInBrowser(t, ts.URL, mail, p["verification_uri_complete"].(string), p["user_code"].(string))
	if ok, err := h.cloud.link.PollLogin(ctx); !ok || err != nil {
		t.Fatalf("poll: %v %v", ok, err)
	}
	_, token, _ := h.cloud.link.Credentials()
	st := call("GET", "/api/v1/cloud", "", "", cookies, 200)
	if strings.Contains(st["raw"].(string), token) || st["account"].(map[string]any)["email"] != "ada@example.com" {
		t.Fatalf("status %s", st["raw"])
	}

	// "Sous 云" model: the gateway with the device token, server side.
	res := call("POST", "/api/v1/cloud/model", cfg.PublicURL, `{"generation":1}`, cookies, 200)
	if strings.Contains(res["raw"].(string), token) {
		t.Fatal("model answer leaks the token")
	}
	if got.Kind != "openai-chat" || got.BaseURL != ts.URL+"/v1" || got.Model != "sous-default" || got.APIKey == nil || *got.APIKey != token || !saved {
		t.Fatalf("model input %+v", got)
	}

	// Inbox: a webhook delivery reaches the local importer.
	call("POST", "/api/v1/cloud/inboxes", "", `{"project_id":"nope"}`, cookies, 404)
	in := call("POST", "/api/v1/cloud/inboxes", "", `{"project_id":"misc"}`, cookies, 201)["inbox"].(map[string]any)
	if r, err := http.Post(in["webhook_url"].(string), "text/plain", strings.NewReader("服务器报警")); err != nil || r.StatusCode != 202 {
		t.Fatalf("webhook: %v", err)
	}
	sync := call("POST", "/api/v1/cloud/sync", "", `{}`, cookies, 200)
	if sync["imported"] != float64(1) {
		t.Fatalf("sync %v", sync)
	}

	call("POST", "/api/v1/cloud/logout", cfg.PublicURL, `{}`, cookies, 200)
	if st := call("GET", "/api/v1/cloud", "", "", cookies, 200); st["link"].(map[string]any)["linked"] != false {
		t.Fatal("still linked")
	}
}

func approveInBrowser(t *testing.T, server string, mail *cloudsvc.LogMailer, link, code string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	post := func(path string, v url.Values) {
		res, err := c.PostForm(server+path, v)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%s: %v", path, err)
		}
		res.Body.Close()
	}
	post("/login/code", url.Values{"email": {"ada@example.com"}})
	post("/login/verify", url.Values{"email": {"ada@example.com"}, "code": {mail.Code("ada@example.com")}})
	res, err := c.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(page)
	if m == nil {
		t.Fatalf("device page %s", page)
	}
	post("/device", url.Values{"csrf": {string(m[1])}, "user_code": {code}, "action": {"approve"}})
}

func TestSignalImportResults(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{201, `{}`, nil},
		{404, `{"error":{"code":"not_found","message":"no such endpoint"}}`, cloudlink.ErrUnavailable},
		{405, ``, cloudlink.ErrUnavailable},
		{404, `{"error":{"code":"not_found","message":"项目不存在"}}`, cloudlink.ErrRejected},
		{400, `{}`, cloudlink.ErrRejected},
	} {
		err := importResult(c.status, []byte(c.body))
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Fatalf("%d %s: %v", c.status, c.body, err)
		}
	}
	if err := importResult(503, nil); err == nil || errors.Is(err, cloudlink.ErrRejected) {
		t.Fatalf("5xx must be retried: %v", err)
	}
}
