package cloudlink

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/cloudsvc"
)

type fakeImporter struct {
	mu   sync.Mutex
	got  []Signal
	fail error
}

func (f *fakeImporter) ImportSignal(_ context.Context, s Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.got = append(f.got, s)
	return nil
}

func cloud(t *testing.T) (*httptest.Server, *cloudsvc.LogMailer) {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	t.Setenv("SOUS_TEST_MAIL_SECRET", "mail-secret")
	mail := &cloudsvc.LogMailer{}
	srv, err := cloudsvc.New(&cloudsvc.Config{PublicURL: "http://" + ts.Listener.Addr().String(), DataDir: t.TempDir(), Mail: cloudsvc.MailConfig{Mode: "log"},
		Models: []cloudsvc.ModelRoute{{ID: "sous-default", Kind: "mock", Model: "m"}},
		Inbox:  cloudsvc.InboxConfig{MailDomain: "in.example.com", MailSecretEnv: "SOUS_TEST_MAIL_SECRET"}}, cloudsvc.Options{Mailer: mail})
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = srv
	ts.Start()
	t.Cleanup(func() { ts.Close(); srv.Close() })
	return ts, mail
}

// approve logs in with an email code in a "browser" and approves the code.
func approve(t *testing.T, ts *httptest.Server, mail *cloudsvc.LogMailer, p Pending) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	post := func(path string, v url.Values) string {
		res, err := c.PostForm(ts.URL+path, v)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, res.StatusCode, b)
		}
		return string(b)
	}
	post("/login/code", url.Values{"email": {"ada@example.com"}})
	post("/login/verify", url.Values{"email": {"ada@example.com"}, "code": {mail.Code("ada@example.com")}})
	res, err := c.Get(p.VerificationURIComplete)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(page)
	if m == nil || !strings.Contains(string(page), "Sous 桌面 · test") {
		t.Fatalf("device page: %s", page)
	}
	post("/device", url.Values{"csrf": {string(m[1])}, "user_code": {p.UserCode}, "action": {"approve"}})
}

func TestLinkLoginInboxAndLogout(t *testing.T) {
	ts, mail := cloud(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), FileName)
	imp := &fakeImporter{}
	l, err := Open(path, imp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.StartLogin(ctx, "http://example.com", "x"); err == nil {
		t.Fatal("plain http to a remote server must be refused")
	}
	linkedCalls := 0
	l.OnLinked = func() { linkedCalls++ }
	p, err := l.StartLogin(ctx, ts.URL+"/", "Sous 桌面 · test")
	if err != nil {
		t.Fatal(err)
	}
	if done, err := l.PollLogin(ctx); done || err != nil {
		t.Fatalf("pending poll: %v %v", done, err)
	}
	approve(t, ts, mail, p)
	if done, err := l.PollLogin(ctx); !done || err != nil {
		t.Fatalf("poll after approval: %v %v", done, err)
	}
	if linkedCalls != 1 {
		t.Fatal("OnLinked not called")
	}
	// The token lives only in the 0600 file, never in the status.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	server, token, ok := l.Credentials()
	raw, _ := os.ReadFile(path)
	if !ok || server != ts.URL || !strings.Contains(string(raw), token) {
		t.Fatal("credentials not saved")
	}
	status, _ := json.Marshal(l.Status())
	if strings.Contains(string(status), token) || strings.Contains(string(status), "private") {
		t.Fatalf("status leaks secrets: %s", status)
	}
	acct, err := l.Me(ctx)
	if err != nil || acct.Email != "ada@example.com" || acct.Models[0] != "sous-default" {
		t.Fatalf("me: %+v %v", acct, err)
	}

	// Reopening reads the same link.
	if l2, err := Open(path, imp); err != nil || !l2.Status().Linked {
		t.Fatal("reopen")
	}

	in, err := l.CreateInbox(ctx, "proj-1")
	if err != nil || in.Email == "" {
		t.Fatalf("inbox: %+v %v", in, err)
	}
	req, _ := http.NewRequest("POST", in.WebhookURL, strings.NewReader(`{"action":"opened","issue":{"title":"登录很慢","body":"点了半天","html_url":"https://github.com/o/r/issues/1"},"sender":{"login":"bob"}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "issues")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 202 {
		t.Fatalf("webhook: %v", err)
	}
	mreq, _ := http.NewRequest("POST", ts.URL+"/in/mail?key=mail-secret", strings.NewReader(url.Values{"recipient": {in.Email}, "sender": {"carol@example.org"}, "subject": {"付款失败"}, "body-plain": {"一直转圈"}}.Encode()))
	mreq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res, err := http.DefaultClient.Do(mreq); err != nil || res.StatusCode != 202 {
		t.Fatalf("mail: %v %d", err, res.StatusCode)
	}

	// While the Hub cannot take signals, items stay on the server.
	imp.fail = ErrUnavailable
	if n, err := l.Sync(ctx); n != 0 || err != ErrUnavailable {
		t.Fatalf("unavailable sync: %d %v", n, err)
	}
	imp.fail = nil
	if n, err := l.Sync(ctx); n != 2 || err != nil {
		t.Fatalf("sync: %d %v", n, err)
	}
	if len(imp.got) != 2 {
		t.Fatalf("imported %+v", imp.got)
	}
	gh, em := imp.got[0], imp.got[1]
	if gh.ProjectID != "proj-1" || gh.Source != "github" || gh.Author != "bob" || gh.URL != "https://github.com/o/r/issues/1" || !strings.Contains(gh.Text, "[issues opened] 登录很慢") {
		t.Fatalf("github signal %+v", gh)
	}
	if em.Source != "email" || em.Author != "carol@example.org" || em.Text != "付款失败\n\n一直转圈" {
		t.Fatalf("mail signal %+v", em)
	}
	if n, err := l.Sync(ctx); n != 0 || err != nil {
		t.Fatalf("items were not acknowledged: %d %v", n, err)
	}

	if err := l.DeleteInbox(ctx, in.ID); err != nil || len(l.Status().Inboxes) != 0 {
		t.Fatalf("delete inbox: %v", err)
	}
	if res, _ := http.Post(in.WebhookURL, "text/plain", strings.NewReader("x")); res.StatusCode != 404 {
		t.Fatalf("deleted inbox still receives: %d", res.StatusCode)
	}

	if err := l.Logout(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("link file kept after logout")
	}
	res, _ := func() (*http.Response, error) {
		r, _ := http.NewRequest("GET", ts.URL+"/api/me", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		return http.DefaultClient.Do(r)
	}()
	if res.StatusCode != 401 {
		t.Fatalf("token still valid after logout: %d", res.StatusCode)
	}
}

func TestDeniedLoginIsReported(t *testing.T) {
	ts, _ := cloud(t)
	l, _ := Open(filepath.Join(t.TempDir(), FileName), nil)
	p, err := l.StartLogin(context.Background(), ts.URL, "x")
	if err != nil {
		t.Fatal(err)
	}
	// Tamper: an unknown device code is treated as expired.
	l.mu.Lock()
	l.pending.deviceCode = "scd_unknown"
	l.mu.Unlock()
	if _, err := l.PollLogin(context.Background()); err == nil {
		t.Fatal("unknown device code accepted")
	}
	if st := l.Status(); st.Pending == nil || st.Pending.Error == "" || st.Pending.UserCode != p.UserCode {
		t.Fatalf("status %+v", st.Pending)
	}
}

func TestToSignalPlainWebhook(t *testing.T) {
	s := toSignal(envelope{Kind: "webhook", Body: "plain text alert"})
	if s.Source != "webhook" || s.Text != "plain text alert" {
		t.Fatalf("%+v", s)
	}
	s = toSignal(envelope{Kind: "webhook", Body: `{"msgtype":"text","text":{"content":"x"},"url":"javascript:alert(1)"}`})
	if s.URL != "" || s.Text != "x" {
		t.Fatalf("%+v", s)
	}
	s = toSignal(envelope{Kind: "webhook", Body: `{"a":1}`})
	if !strings.Contains(s.Text, `"a": 1`) {
		t.Fatalf("%+v", s)
	}
}
