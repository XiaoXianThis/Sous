package cloudsvc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// fakeUpstream answers every request with a fixed usage; it calls the
// first offered tool so the desktop's probe would pass.
type fakeUpstream struct {
	calls int
	got   []provider.Request
}

func (f *fakeUpstream) Name() string { return "fake" }
func (f *fakeUpstream) Stream(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	f.calls++
	f.got = append(f.got, req)
	msg := provider.Text(provider.RoleAssistant, "你好")
	if len(req.Tools) > 0 {
		msg.Parts = append(msg.Parts, provider.Part{ToolCall: &provider.ToolCall{ID: "c1", Name: req.Tools[0].Name, Args: json.RawMessage(`{"ok":true}`)}})
	}
	return provider.Response{Message: msg, Usage: provider.Usage{InputTokens: 100, OutputTokens: 50}}, nil
}

type env struct {
	t    *testing.T
	srv  *Server
	ts   *httptest.Server
	mail *LogMailer
	up   *fakeUpstream
}

func newEnv(t *testing.T, mutate func(*Config)) *env {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	cfg := &Config{PublicURL: "http://" + ts.Listener.Addr().String(), DataDir: t.TempDir(), Mail: MailConfig{Mode: "log"},
		Models: []ModelRoute{{ID: "sous-default", Kind: "mock", Model: "upstream-model"}},
		Inbox:  InboxConfig{MailDomain: "in.example.com", MailSecretEnv: "SOUS_TEST_MAIL_SECRET"}}
	t.Setenv("SOUS_TEST_MAIL_SECRET", "mail-secret")
	if mutate != nil {
		mutate(cfg)
	}
	e := &env{t: t, mail: &LogMailer{}, up: &fakeUpstream{}}
	var err error
	e.srv, err = New(cfg, Options{Mailer: e.mail, Upstreams: map[string]provider.Provider{"sous-default": e.up}})
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = e.srv
	ts.Start()
	e.ts = ts
	t.Cleanup(func() { ts.Close(); e.srv.Close() })
	return e
}

func (e *env) browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func (e *env) form(c *http.Client, path string, v url.Values) (int, string) {
	e.t.Helper()
	res, err := c.PostForm(e.ts.URL+path, v)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (e *env) get(c *http.Client, path string) (int, string) {
	e.t.Helper()
	res, err := c.Get(e.ts.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// api calls a JSON endpoint, with a device token when tok is set.
func (e *env) api(method, path, tok string, in any, out any) int {
	e.t.Helper()
	var body io.Reader
	if in != nil {
		raw, _ := json.Marshal(in)
		body = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, body)
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if out != nil {
		_ = json.Unmarshal(raw, out)
	}
	return res.StatusCode
}

func (e *env) login(email string) *http.Client {
	e.t.Helper()
	c := e.browser()
	if st, body := e.form(c, "/login/code", url.Values{"email": {email}}); st != 200 {
		e.t.Fatalf("code: %d %s", st, body)
	}
	if st, body := e.form(c, "/login/verify", url.Values{"email": {email}, "code": {e.mail.Code(email)}}); st != 200 || !strings.Contains(body, email) {
		e.t.Fatalf("verify: %d %s", st, body)
	}
	return c
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func csrfOf(t *testing.T, page string) string {
	m := csrfRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no csrf in %s", page)
	}
	return m[1]
}

type grant struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	Complete   string `json:"verification_uri_complete"`
	Interval   int    `json:"interval"`
}

type linked struct {
	token     string
	pub, priv *[32]byte
	browser   *http.Client
}

func (e *env) linkDevice(email string) linked {
	e.t.Helper()
	pub, priv, _ := box.GenerateKey(rand.Reader)
	var g grant
	if st := e.api("POST", "/api/device/code", "", map[string]string{"name": "Mac", "public_key": base64.StdEncoding.EncodeToString(pub[:])}, &g); st != 200 {
		e.t.Fatalf("device code: %d", st)
	}
	c := e.login(email)
	_, page := e.get(c, "/device?code="+g.UserCode)
	if st, body := e.form(c, "/device", url.Values{"csrf": {csrfOf(e.t, page)}, "user_code": {g.UserCode}, "action": {"approve"}}); st != 200 || !strings.Contains(body, "已确认") {
		e.t.Fatalf("approve: %d %s", st, body)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if st := e.api("POST", "/api/device/token", "", map[string]string{"device_code": g.DeviceCode}, &tok); st != 200 || tok.AccessToken == "" {
		e.t.Fatalf("token: %d", st)
	}
	return linked{token: tok.AccessToken, pub: pub, priv: priv, browser: c}
}

func withClock(t *testing.T, at time.Time) func(time.Duration) {
	cur := at
	nowFunc = func() time.Time { return cur }
	t.Cleanup(func() { nowFunc = time.Now })
	return func(d time.Duration) { cur = cur.Add(d) }
}

func TestLoginCodeLimitsAndExpiry(t *testing.T) {
	advance := withClock(t, time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC))
	e := newEnv(t, nil)
	c := e.browser()
	const email = "ada@example.com"
	for i := range 3 {
		if st, body := e.form(c, "/login/code", url.Values{"email": {email}}); st != 200 {
			t.Fatalf("request %d: %d %s", i, st, body)
		}
	}
	if st, _ := e.form(c, "/login/code", url.Values{"email": {email}}); st != http.StatusTooManyRequests {
		t.Fatalf("4th code in 10 minutes: %d", st)
	}
	code := e.mail.Code(email)
	// Wrong guesses void the code after codeAttempts.
	for i := range codeAttempts {
		st, body := e.form(c, "/login/verify", url.Values{"email": {email}, "code": {"000000"}})
		if code == "000000" || st != http.StatusBadRequest {
			t.Fatalf("guess %d: %d", i, st)
		}
		if i == codeAttempts-1 && !strings.Contains(body, "次数过多") {
			t.Fatalf("last guess: %s", body)
		}
	}
	if st, _ := e.form(c, "/login/verify", url.Values{"email": {email}, "code": {code}}); st != http.StatusBadRequest {
		t.Fatalf("voided code still works: %d", st)
	}
	// A new code expires after 10 minutes.
	advance(11 * time.Minute)
	if st, _ := e.form(c, "/login/code", url.Values{"email": {email}}); st != 200 {
		t.Fatalf("new code: %d", st)
	}
	advance(codeTTL + time.Second)
	if st, body := e.form(c, "/login/verify", url.Values{"email": {email}, "code": {e.mail.Code(email)}}); st != http.StatusBadRequest || !strings.Contains(body, "过期") {
		t.Fatalf("expired code: %d %s", st, body)
	}
	// A fresh code logs in and the session reaches the account page.
	if st, _ := e.form(c, "/login/code", url.Values{"email": {email}}); st != 200 {
		t.Fatal("third code")
	}
	if st, body := e.form(c, "/login/verify", url.Values{"email": {email}, "code": {e.mail.Code(email)}}); st != 200 || !strings.Contains(body, "本周额度") {
		t.Fatalf("login: %d %s", st, body)
	}
	// Cross-site form posts are refused.
	req, _ := http.NewRequest("POST", e.ts.URL+"/login/code", strings.NewReader("email=x%40example.com"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	res, _ := http.DefaultClient.Do(req)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site: %d", res.StatusCode)
	}
	res.Body.Close()
}

func TestDeviceGrantFlow(t *testing.T) {
	advance := withClock(t, time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC))
	e := newEnv(t, nil)
	pub, _, _ := box.GenerateKey(rand.Reader)
	key := base64.StdEncoding.EncodeToString(pub[:])
	if st := e.api("POST", "/api/device/code", "", map[string]string{"name": "Mac", "public_key": "short"}, nil); st != 400 {
		t.Fatalf("bad key accepted: %d", st)
	}
	var g grant
	if st := e.api("POST", "/api/device/code", "", map[string]string{"name": "Ada 的 Mac", "public_key": key}, &g); st != 200 || g.Interval != grantInterval || !strings.HasSuffix(g.Complete, "/device?code="+g.UserCode) {
		t.Fatalf("code: %d %+v", st, g)
	}
	var oe struct {
		Error string `json:"error"`
	}
	poll := func() (int, string) {
		oe.Error = ""
		st := e.api("POST", "/api/device/token", "", map[string]string{"device_code": g.DeviceCode}, &oe)
		return st, oe.Error
	}
	if _, code := poll(); code != "authorization_pending" {
		t.Fatalf("first poll: %s", code)
	}
	if _, code := poll(); code != "slow_down" {
		t.Fatalf("fast poll: %s", code)
	}
	// Unauthenticated browsers are sent to log in first, keeping the code.
	c := e.browser()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, _ := c.Get(e.ts.URL + "/device?code=" + strings.ToLower(strings.ReplaceAll(g.UserCode, "-", "")))
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || !strings.Contains(loc, url.QueryEscape("/device?code="+g.UserCode)) {
		t.Fatalf("redirect: %d %s", res.StatusCode, loc)
	}
	res.Body.Close()
	b := e.login("ada@example.com")
	_, page := e.get(b, "/device?code="+g.UserCode)
	if !strings.Contains(page, "Ada 的 Mac") {
		t.Fatalf("device page: %s", page)
	}
	if st, _ := e.form(b, "/device", url.Values{"csrf": {"wrong"}, "user_code": {g.UserCode}, "action": {"approve"}}); st != http.StatusForbidden {
		t.Fatalf("csrf: %d", st)
	}
	if st, _ := e.form(b, "/device", url.Values{"csrf": {csrfOf(t, page)}, "user_code": {g.UserCode}, "action": {"approve"}}); st != 200 {
		t.Fatalf("approve: %d", st)
	}
	advance(30 * time.Second)
	var tok struct {
		AccessToken string `json:"access_token"`
		DeviceID    string `json:"device_id"`
		Email       string `json:"email"`
	}
	if st := e.api("POST", "/api/device/token", "", map[string]string{"device_code": g.DeviceCode}, &tok); st != 200 || !strings.HasPrefix(tok.AccessToken, "sct_") || tok.Email != "ada@example.com" {
		t.Fatalf("token: %d %+v", st, tok)
	}
	if _, code := poll(); code != "invalid_grant" {
		t.Fatalf("device code reused: %s", code)
	}
	var me struct {
		Email  string   `json:"email"`
		Models []string `json:"models"`
	}
	if st := e.api("GET", "/api/me", tok.AccessToken, nil, &me); st != 200 || me.Email != "ada@example.com" || me.Models[0] != "sous-default" {
		t.Fatalf("me: %d %+v", st, me)
	}
	// Deny and expiry.
	var g2 grant
	e.api("POST", "/api/device/code", "", map[string]string{"name": "PC", "public_key": key}, &g2)
	_, page = e.get(b, "/device")
	e.form(b, "/device", url.Values{"csrf": {csrfOf(t, page)}, "user_code": {g2.UserCode}, "action": {"deny"}})
	if st := e.api("POST", "/api/device/token", "", map[string]string{"device_code": g2.DeviceCode}, &oe); st != 400 || oe.Error != "access_denied" {
		t.Fatalf("denied: %s", oe.Error)
	}
	var g3 grant
	e.api("POST", "/api/device/code", "", map[string]string{"name": "PC", "public_key": key}, &g3)
	advance(grantTTL + time.Second)
	if e.api("POST", "/api/device/token", "", map[string]string{"device_code": g3.DeviceCode}, &oe); oe.Error != "expired_token" {
		t.Fatalf("expired: %s", oe.Error)
	}
	if st, body := e.form(b, "/device", url.Values{"csrf": {csrfOf(t, page)}, "user_code": {g3.UserCode}, "action": {"approve"}}); st != 400 || !strings.Contains(body, "过期") {
		t.Fatalf("approve expired: %d", st)
	}
	// Revoking the device from the account page ends its token.
	_, acct := e.get(b, "/account")
	if st, _ := e.form(b, "/account/devices/"+tok.DeviceID+"/revoke", url.Values{"csrf": {csrfOf(t, acct)}}); st != 200 {
		t.Fatalf("revoke: %d", st)
	}
	if st := e.api("GET", "/api/me", tok.AccessToken, nil, nil); st != 401 {
		t.Fatalf("revoked token: %d", st)
	}
}

func TestGatewayAuthQuotaAndMetering(t *testing.T) {
	withClock(t, time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC))
	e := newEnv(t, func(c *Config) { c.Quota.FreeWeeklyTokens = 300; c.Quota.RequestsPerMin = 3 })
	chat := `{"model":"sous-default","messages":[{"role":"user","content":"hi"}],"stream":true}`
	call := func(path, tok, body string) (int, string) {
		req, _ := http.NewRequest("POST", e.ts.URL+path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if st, _ := call("/v1/chat/completions", "", chat); st != 401 {
		t.Fatalf("no token: %d", st)
	}
	if st, _ := call("/v1/chat/completions", "sct_forged", chat); st != 401 {
		t.Fatalf("forged token: %d", st)
	}
	d := e.linkDevice("ada@example.com")
	st, body := call("/v1/chat/completions", d.token, chat)
	if st != 200 || !strings.Contains(body, "你好") || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("chat: %d %s", st, body)
	}
	if e.up.got[0].Model != "upstream-model" {
		t.Fatalf("upstream model: %s", e.up.got[0].Model)
	}
	st, body = call("/v1/responses", d.token, `{"input":"hi","tools":[{"type":"function","name":"probe","parameters":{"type":"object"}}]}`)
	if st != 200 || !strings.Contains(body, `"name":"probe"`) {
		t.Fatalf("responses: %d %s", st, body)
	}
	// 2 × 150 tokens used of 300: the next request is refused with 402.
	st, body = call("/v1/chat/completions", d.token, chat)
	if st != http.StatusPaymentRequired || !strings.Contains(body, "quota_exhausted") || !strings.Contains(body, "免费额度") || !strings.Contains(body, "11 月 23 日") {
		t.Fatalf("quota: %d %s", st, body)
	}
	if e.up.calls != 2 {
		t.Fatalf("upstream called %d times", e.up.calls)
	}
	var events, tokens int64
	e.srv.db.QueryRow(`SELECT COUNT(*), SUM(input_tokens + output_tokens) FROM usage_events`).Scan(&events, &tokens)
	if events != 2 || tokens != 300 {
		t.Fatalf("metering: %d events, %d tokens", events, tokens)
	}
	var me struct {
		Quota struct{ Used, Limit int64 } `json:"quota"`
	}
	e.api("GET", "/api/me", d.token, nil, &me)
	if me.Quota.Used != 300 || me.Quota.Limit != 300 {
		t.Fatalf("me quota: %+v", me.Quota)
	}
	// 3 requests per minute: the 4th is rate limited.
	if st, body := call("/v1/chat/completions", d.token, chat); st != http.StatusTooManyRequests || !strings.Contains(body, "太频繁") {
		t.Fatalf("rate limit: %d %s", st, body)
	}
	// The usage resets on Monday (Beijing time).
	nowFunc = func() time.Time { return time.Date(2026, 11, 22, 16, 0, 1, 0, time.UTC) }
	e.srv.lim = newLimiter()
	if st, _ := call("/v1/chat/completions", d.token, chat); st != 200 {
		t.Fatalf("after reset: %d", st)
	}
}

func TestInboxIsSealedToTheDevice(t *testing.T) {
	e := newEnv(t, nil)
	d := e.linkDevice("ada@example.com")
	var in struct {
		ID         string `json:"id"`
		WebhookURL string `json:"webhook_url"`
		Email      string `json:"email"`
	}
	if st := e.api("POST", "/api/inboxes", d.token, map[string]any{}, &in); st != 201 || !strings.HasPrefix(in.WebhookURL, e.ts.URL+"/in/") || !strings.HasSuffix(in.Email, "@in.example.com") {
		t.Fatalf("create: %d %+v", st, in)
	}
	secret := strings.TrimPrefix(in.WebhookURL, e.ts.URL+"/in/")
	if len(secret) != 32 {
		t.Fatalf("secret %q", secret)
	}
	res, _ := http.Post(e.ts.URL+"/in/"+strings.Repeat("0", 32), "application/json", strings.NewReader(`{}`))
	if res.StatusCode != 404 {
		t.Fatalf("unknown inbox: %d", res.StatusCode)
	}
	req, _ := http.NewRequest("POST", in.WebhookURL, strings.NewReader(`{"text":"登录页面崩溃了 secret-plaintext"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "issues")
	res, _ = http.DefaultClient.Do(req)
	if res.StatusCode != 202 {
		t.Fatalf("hook: %d", res.StatusCode)
	}
	// Mail: wrong secret, then a Postmark-style JSON delivery.
	mailReq := func(secret string) int {
		r, _ := http.NewRequest("POST", e.ts.URL+"/in/mail", strings.NewReader(`{"From":"bob@example.org","To":"Sous <`+in.Email+`>","Subject":"付款失败","TextBody":"点了支付没反应"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Sous-Inbound-Secret", secret)
		res, _ := http.DefaultClient.Do(r)
		return res.StatusCode
	}
	if st := mailReq("nope"); st != 401 {
		t.Fatalf("mail secret: %d", st)
	}
	if st := mailReq("mail-secret"); st != 202 {
		t.Fatalf("mail: %d", st)
	}
	// The server keeps only ciphertext.
	rows, _ := e.srv.db.Query(`SELECT sealed FROM inbox_items`)
	for rows.Next() {
		var b []byte
		rows.Scan(&b)
		if bytes.Contains(b, []byte("secret-plaintext")) || bytes.Contains(b, []byte("bob@example.org")) {
			t.Fatal("plaintext stored")
		}
	}
	rows.Close()
	var items struct {
		Items []struct {
			ID     int64  `json:"id"`
			Sealed string `json:"sealed"`
		} `json:"items"`
	}
	e.api("GET", "/api/inbox/items", d.token, nil, &items)
	if len(items.Items) != 2 {
		t.Fatalf("items: %+v", items)
	}
	var kinds []string
	for _, it := range items.Items {
		raw, _ := base64.StdEncoding.DecodeString(it.Sealed)
		plain, ok := box.OpenAnonymous(nil, raw, d.pub, d.priv)
		var env Envelope
		if !ok || json.Unmarshal(plain, &env) != nil {
			t.Fatal("cannot open")
		}
		kinds = append(kinds, env.Kind+":"+env.Headers["X-GitHub-Event"]+env.Subject)
	}
	if strings.Join(kinds, ",") != "webhook:issues,email:付款失败" {
		t.Fatalf("envelopes: %v", kinds)
	}
	// Another device of another account can neither read nor ack them.
	other := e.linkDevice("eve@example.com")
	var none struct{ Items []any }
	e.api("GET", "/api/inbox/items", other.token, nil, &none)
	var acked struct{ Deleted int }
	e.api("POST", "/api/inbox/ack", other.token, map[string]any{"ids": []int64{items.Items[0].ID}}, &acked)
	if len(none.Items) != 0 || acked.Deleted != 0 {
		t.Fatal("other account reached the inbox")
	}
	e.api("POST", "/api/inbox/ack", d.token, map[string]any{"ids": []int64{items.Items[0].ID, items.Items[1].ID}}, &acked)
	if acked.Deleted != 2 {
		t.Fatalf("ack: %d", acked.Deleted)
	}
}

func TestDeleteAccountPurgesEverything(t *testing.T) {
	e := newEnv(t, nil)
	d := e.linkDevice("ada@example.com")
	keep := e.linkDevice("bob@example.com")
	var in struct {
		WebhookURL string `json:"webhook_url"`
	}
	e.api("POST", "/api/inboxes", d.token, map[string]any{}, &in)
	http.Post(in.WebhookURL, "text/plain", strings.NewReader("hello"))
	req, _ := http.NewRequest("POST", e.ts.URL+"/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+d.token)
	res, _ := http.DefaultClient.Do(req)
	res.Body.Close()
	_, page := e.get(d.browser, "/account")
	if st, _ := e.form(d.browser, "/account/delete", url.Values{"csrf": {csrfOf(t, page)}, "confirm": {"wrong@example.com"}}); st != 400 {
		t.Fatalf("unconfirmed delete: %d", st)
	}
	if st, body := e.form(d.browser, "/account/delete", url.Values{"csrf": {csrfOf(t, page)}, "confirm": {"ADA@example.com"}}); st != 200 || !strings.Contains(body, "已删除") {
		t.Fatalf("delete: %d %s", st, body)
	}
	left := map[string]string{
		"accounts":      `SELECT COUNT(*) FROM accounts WHERE email = 'ada@example.com'`,
		"login_codes":   `SELECT COUNT(*) FROM login_codes WHERE email = 'ada@example.com'`,
		"sessions":      `SELECT COUNT(*) - 1 FROM sessions`, // bob's remains
		"devices":       `SELECT COUNT(*) - 1 FROM devices`,
		"usage_weeks":   `SELECT COUNT(*) FROM usage_weeks`,
		"usage_events":  `SELECT COUNT(*) FROM usage_events`,
		"inboxes":       `SELECT COUNT(*) FROM inboxes`,
		"inbox_items":   `SELECT COUNT(*) FROM inbox_items`,
		"device_grants": `SELECT COUNT(*) FROM device_grants`,
	}
	for table, q := range left {
		var n int
		if err := e.srv.db.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d rows left (%v)", table, n, err)
		}
	}
	if st := e.api("GET", "/api/me", d.token, nil, nil); st != 401 {
		t.Fatalf("deleted account's token: %d", st)
	}
	if st := e.api("GET", "/api/me", keep.token, nil, nil); st != 200 {
		t.Fatalf("other account: %d", st)
	}
	if st, _ := e.get(d.browser, "/account"); st != 200 { // redirected to /login
		t.Fatalf("after delete: %d", st)
	}
}

func TestGitHubLogin(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.FormValue("code") != "good" || r.FormValue("client_secret") != "gh-secret" {
				w.Write([]byte(`{"error":"bad_verification_code"}`))
				return
			}
			w.Write([]byte(`{"access_token":"gho_x"}`))
		case "/user":
			w.Write([]byte(`{"id":42}`))
		case "/user/emails":
			w.Write([]byte(`[{"email":"other@example.com","primary":false,"verified":true},{"email":"Ada@Example.com","primary":true,"verified":true}]`))
		}
	}))
	defer gh.Close()
	t.Setenv("SOUS_TEST_GH_SECRET", "gh-secret")
	e := newEnv(t, func(c *Config) {
		c.GitHub = GitHubConfig{ClientID: "cid", ClientSecretEnv: "SOUS_TEST_GH_SECRET", AuthURL: gh.URL + "/authorize", TokenURL: gh.URL + "/token", APIURL: gh.URL}
	})
	c := e.browser()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, _ := c.Get(e.ts.URL + "/auth/github?next=/device")
	loc, _ := url.Parse(res.Header.Get("Location"))
	res.Body.Close()
	state := loc.Query().Get("state")
	if !strings.HasPrefix(loc.String(), gh.URL+"/authorize") || state == "" {
		t.Fatalf("authorize redirect %s", loc)
	}
	res, _ = c.Get(e.ts.URL + "/auth/github/callback?code=good&state=forged")
	if res.StatusCode != 400 {
		t.Fatalf("forged state: %d", res.StatusCode)
	}
	res.Body.Close()
	res, _ = c.Get(e.ts.URL + "/auth/github?next=/device")
	state = func() string { u, _ := url.Parse(res.Header.Get("Location")); return u.Query().Get("state") }()
	res.Body.Close()
	res, _ = c.Get(e.ts.URL + "/auth/github/callback?code=good&state=" + state)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/device" {
		t.Fatalf("callback: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	res.Body.Close()
	if _, body := e.get(c, "/account"); !strings.Contains(body, "ada@example.com") {
		t.Fatalf("account: %s", body)
	}
	var gid int64
	e.srv.db.QueryRow(`SELECT github_id FROM accounts WHERE email = 'ada@example.com'`).Scan(&gid)
	if gid != 42 {
		t.Fatalf("github id %d", gid)
	}
}
