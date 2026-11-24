package acpagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func TestModelPresetsShape(t *testing.T) {
	presets := DesktopProfile{}.ModelPresets()
	want := []string{"openai", "anthropic", "gemini", "deepseek", "moonshot", "dashscope", "zhipu", "volcengine", "siliconflow", "openrouter", "ollama", "lmstudio", "custom"}
	var ids []string
	for _, p := range presets {
		ids = append(ids, p.ID)
		if p.Name == "" || p.Recommended == nil || p.Efforts == nil {
			t.Errorf("%s: incomplete preset %+v", p.ID, p)
		}
		for _, e := range p.Efforts {
			if !slices.Contains(provider.Efforts, e) {
				t.Errorf("%s: effort %q unsupported", p.ID, e)
			}
		}
		if p.ID == "custom" {
			continue
		}
		if _, err := endpointModel(p.Protocol, p.BaseURL, false); err != nil {
			t.Errorf("%s: base url %q rejected: %v", p.ID, p.BaseURL, err)
		}
		if provider.NormalizeBaseURL(p.Protocol, p.BaseURL) != p.BaseURL {
			t.Errorf("%s: base url %q isn't normalized", p.ID, p.BaseURL)
		}
		if p.NeedsKey == p.Local || (p.NeedsKey && !strings.HasPrefix(p.KeyURL, "https://")) {
			t.Errorf("%s: key fields %+v", p.ID, p)
		}
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("presets %v", ids)
	}
	raw, _ := json.Marshal(map[string]any{"presets": presets[:1]})
	for _, field := range []string{`"id"`, `"name"`, `"protocol"`, `"base_url"`, `"key_url"`, `"needs_key"`, `"recommended"`, `"efforts"`} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("missing %s in %s", field, raw)
		}
	}
	presets[0].Recommended[0] = "changed"
	if modelPresets[0].Recommended[0] == "changed" {
		t.Fatal("presets share storage with callers")
	}
}

func TestListModelsShapesAndSavedKey(t *testing.T) {
	var auth, anthropicKey, path atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		switch r.URL.Path {
		case "/v1/models":
			if r.Header.Get("x-api-key") != "" {
				anthropicKey.Store(r.Header.Get("x-api-key"))
				fmt.Fprint(w, `{"data":[{"id":"claude-b","type":"model"},{"id":"claude-a","type":"model"}],"has_more":false}`)
				return
			}
			auth.Store(r.Header.Get("Authorization"))
			fmt.Fprint(w, `{"object":"list","data":[{"id":"models/gemini-x","object":"model"},{"id":"gpt-y","object":"model"},{"id":"gpt-y"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p := DesktopProfile{Home: t.TempDir()}
	ctx := context.Background()
	list, base, err := p.ListModels(ctx, hub.ModelListInput{Protocol: "openai-chat", BaseURL: srv.URL + "/", APIKey: "sk-list"})
	if err != nil || base != "" || !slices.Equal(list, []string{"gemini-x", "gpt-y"}) && !slices.Equal(list, []string{"gpt-y", "gemini-x"}) || auth.Load() != "Bearer sk-list" {
		t.Fatalf("openai list %v %q %v auth %v", list, base, err, auth.Load())
	}
	list, _, err = p.ListModels(ctx, hub.ModelListInput{Protocol: "anthropic-messages", BaseURL: srv.URL + "/v1", APIKey: "ak"})
	if err != nil || !slices.Equal(list, []string{"claude-a", "claude-b"}) || anthropicKey.Load() != "ak" {
		t.Fatalf("anthropic list %v %v", list, err)
	}

	// Save a profile with a key; listing the same address without a key uses
	// it, another address never does.
	key := "sk-saved"
	prepared, err := p.Prepare(hub.LocalModelInput{Kind: "openai-chat", Model: "gpt-y", BaseURL: srv.URL + "/v1", APIKey: &key})
	if err != nil {
		t.Fatal(err)
	}
	finish, err := prepared.Save()
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	if _, _, err := p.ListModels(ctx, hub.ModelListInput{Protocol: "openai-chat", BaseURL: srv.URL}); err != nil || auth.Load() != "Bearer sk-saved" {
		t.Fatalf("saved key not used: %v %v", err, auth.Load())
	}
	other := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	if _, _, err := p.ListModels(ctx, hub.ModelListInput{Protocol: "openai-chat", BaseURL: other}); err != nil || auth.Load() == "Bearer sk-saved" {
		t.Fatalf("saved key sent to another address: %v %v", err, auth.Load())
	}

	// A missing /v1 is retried once with the other form.
	prefixed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/models" {
			fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer prefixed.Close()
	list, base, err = p.ListModels(ctx, hub.ModelListInput{Protocol: "openai-chat", BaseURL: prefixed.URL + "/api/v1"})
	if err != nil || base != prefixed.URL+"/api" || !slices.Equal(list, []string{"m"}) {
		t.Fatalf("alternate form: %v %q %v", list, base, err)
	}
	_, _, err = p.ListModels(ctx, hub.ModelListInput{Protocol: "openai-chat", BaseURL: srv.URL + "/nothing"})
	if code(err) != "base_url" {
		t.Fatalf("wrong address: %v", err)
	}
	if _, _, err := p.ListModels(ctx, hub.ModelListInput{Protocol: "openai-chat", BaseURL: "http://192.168.1.20:8000/v1"}); code(err) != "base_url" {
		t.Fatalf("plaintext LAN accepted without confirmation: %v", err)
	}
	if _, _, err := p.ListModels(ctx, hub.ModelListInput{Protocol: "openai-chat", BaseURL: "http://203.0.113.5/v1", AllowInsecureLAN: true}); err == nil {
		t.Fatal("plaintext public address accepted")
	}
}

func TestLocalModelServersUsesInjectedAddresses(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"object":"list","data":[{"id":"qwen3:8b"},{"id":"llama3.1:8b"}]}`)
	}))
	defer ollama.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + closed.Addr().String() + "/v1"
	closed.Close()
	saved := localServers
	defer func() { localServers = saved }()
	localServers = []localServer{{"ollama", "Ollama", ollama.URL + "/v1"}, {"lmstudio", "LM Studio", dead}, {"slow", "Slow", slow.URL + "/v1"}}
	start := time.Now()
	got := DesktopProfile{}.LocalModelServers(context.Background())
	if time.Since(start) > 3*time.Second {
		t.Fatal("discovery waited for a slow server")
	}
	if len(got) != 1 || got[0].ID != "ollama" || got[0].BaseURL != ollama.URL+"/v1" || !slices.Equal(got[0].Models, []string{"llama3.1:8b", "qwen3:8b"}) {
		t.Fatalf("servers %+v", got)
	}
}

func code(err error) string {
	var pe *ProbeError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func TestProbeModelCodes(t *testing.T) {
	const toolCall = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"sous_connection_check","arguments":"{\"ok\":true}"}}]}}]}

data: [DONE]
`
	const textOnly = `data: {"choices":[{"delta":{"content":"OK"}}]}

data: [DONE]
`
	for _, c := range []struct {
		name, want string
		handler    http.HandlerFunc
	}{
		{"tool call", "", sse(toolCall)},
		{"text only", "no_tools", sse(textOnly)},
		{"empty page", "base_url", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>hello</html>") }},
		{"401", "auth", status(401, `{"error":{"message":"Incorrect API key"}}`)},
		{"403", "auth", status(403, `{"error":"forbidden"}`)},
		{"404 model", "not_found", status(404, `{"error":{"message":"The model 'x' does not exist","code":"model_not_found"}}`)},
		{"404 path", "base_url", status(404, `404 page not found`)},
		{"404 html", "base_url", status(404, `<!DOCTYPE html><title>Not Found</title>`)},
		{"400 model", "not_found", status(400, `{"error":{"message":"Model Not Exist"}}`)},
		{"400 tools", "no_tools", status(400, `{"error":{"message":"registry.ollama.ai/library/gemma does not support tools"}}`)},
		{"429", "rate_limit", status(429, `{"error":"slow down"}`)},
		{"500", "unknown", status(500, `boom`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.handler)
			defer srv.Close()
			m := Model{Kind: "openai-chat", ID: "x", BaseURL: srv.URL + "/v1"}
			prov, err := newModelProvider(m, "k")
			if err != nil {
				t.Fatal(err)
			}
			err = ProbeModel(context.Background(), prov, m)
			if got := code(err); got != c.want || (c.want == "" && err != nil) {
				t.Fatalf("code %q (%v), want %q", got, err, c.want)
			}
			if err != nil && (err.Error() == "" || strings.Contains(err.Error(), "boom")) {
				t.Fatalf("message %q", err.Error())
			}
		})
	}
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	m := Model{Kind: "openai-chat", ID: "x", BaseURL: "http://" + closed.Addr().String() + "/v1"}
	closed.Close()
	prov, _ := newModelProvider(m, "")
	if err := ProbeModel(context.Background(), prov, m); code(err) != "network" {
		t.Fatalf("refused: %v", err)
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer slow.Close()
	m.BaseURL = slow.URL + "/v1"
	prov, _ = newModelProvider(m, "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := ProbeModel(ctx, prov, m); code(err) != "timeout" {
		t.Fatalf("deadline: %v", err)
	}
	// Errors from validation keep their code too.
	if _, err := endpointModel("openai-chat", "ftp://x.test", false); code(err) != "base_url" {
		t.Fatalf("validation code: %v", err)
	}
}

func sse(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, body)
	}
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { http.Error(w, body, code) }
}

func TestModelClientProxyFromEnvironment(t *testing.T) {
	var connect atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connect.Store(r.Method + " " + r.Host)
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer proxy.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "direct") }))
	defer direct.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")

	_, err := modelClient("https://models.example.test/v1").Get("https://models.example.test/v1/models")
	if err == nil || connect.Load() != "CONNECT models.example.test:443" {
		t.Fatalf("remote model did not use the proxy: %v %v", err, connect.Load())
	}
	connect.Store("")
	res, err := modelClient(direct.URL).Get(direct.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || connect.Load() != "" {
		t.Fatalf("loopback model went through the proxy: %d %v", res.StatusCode, connect.Load())
	}
	if c := modelClient("http://192.168.1.20:8000/v1"); c.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("private LAN model uses the proxy")
	}
}

func TestDesktopProfileHelperAndLAN(t *testing.T) {
	p := DesktopProfile{Home: t.TempDir()}
	if _, _, _, ok, err := p.LeadModel(); ok || err != nil {
		t.Fatalf("unconfigured: %v %v", ok, err)
	}
	in := hub.LocalModelInput{Kind: "openai-chat", Model: "lead", HelperModel: "cheap", BaseURL: "http://192.168.1.20:8000"}
	if _, err := p.Prepare(in); code(err) != "base_url" {
		t.Fatalf("LAN accepted without confirmation: %v", err)
	}
	in.AllowInsecureLAN = true
	prepared, err := p.Prepare(in)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Probe == nil || prepared.View.BaseURL != "http://192.168.1.20:8000/v1" || prepared.View.HelperModel != "cheap" {
		t.Fatalf("view %+v", prepared.View)
	}
	finish, err := prepared.Save()
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	lead, prov, leadID, ok, err := p.LeadModel()
	if err != nil || !ok || prov == nil || lead.ID != "lead" || !lead.AllowLAN {
		t.Fatalf("lead %+v %v %v", lead, ok, err)
	}
	helper, prov, helperID, ok, err := p.HelperModel()
	if err != nil || !ok || prov == nil || helper.ID != "cheap" || helperID == leadID {
		t.Fatalf("helper %+v %v %v", helper, ok, err)
	}
	// The lead identity is the ACP binding fingerprint of the saved model.
	if want, _ := fingerprint(lead); want != leadID {
		t.Fatal("identity differs from the configuration fingerprint")
	}

	// Without a helper model, HelperModel equals LeadModel.
	in.HelperModel, in.BaseURL, in.AllowInsecureLAN = "", "http://127.0.0.1:11434/v1", false
	prepared, err = p.Prepare(in)
	if err != nil {
		t.Fatal(err)
	}
	finish, err = prepared.Save()
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	_, _, a, _, _ := p.LeadModel()
	h, _, b, _, _ := p.HelperModel()
	if a != b || h.ID != "lead" {
		t.Fatalf("helper default: %q %q %+v", a, b, h)
	}
}
