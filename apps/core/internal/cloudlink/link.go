// Package cloudlink is the desktop side of the Sous cloud service (decision
// 0035): device login, the account status, the project inboxes and the
// poller that opens sealed inbox items and hands them to the local Hub as
// signals. The device token and the inbox private key stay in one 0600
// file under SOUS_HOME; nothing here gives them to the page. The contract
// is docs/api/core-cloud-service.md.
package cloudlink

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/nacl/box"
)

// DefaultServer is the official service, set at build time with
// -ldflags "-X github.com/XiaoXianThis/Sous/apps/core/internal/cloudlink.DefaultServer=https://…".
// Empty means the user enters a server address (self-hosted).
var DefaultServer = ""

// FileName is the link state file inside the workspace data directory.
const FileName = "cloud-link.json"

// SyncEvery is how often a linked desktop collects its inbox.
var SyncEvery = time.Minute

// State is what the file holds. Token and PrivateKey never leave the
// desktop process except to the configured server (the token) and the
// local model key store (the token, through the model save path).
type State struct {
	Server     string      `json:"server"`
	DeviceID   string      `json:"device_id"`
	Token      string      `json:"token"`
	Email      string      `json:"email"`
	PublicKey  string      `json:"public_key"`
	PrivateKey string      `json:"private_key"`
	LinkedAt   time.Time   `json:"linked_at"`
	Inboxes    []InboxLink `json:"inboxes,omitempty"`
}

// InboxLink maps a cloud inbox to a local project. The webhook URL and
// mail address are capabilities: whoever has them can deliver.
type InboxLink struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id"`
	WebhookURL string    `json:"webhook_url"`
	Email      string    `json:"email,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Pending is a device login waiting for the browser.
type Pending struct {
	Server                  string    `json:"server"`
	UserCode                string    `json:"user_code"`
	VerificationURI         string    `json:"verification_uri"`
	VerificationURIComplete string    `json:"verification_uri_complete"`
	ExpiresAt               time.Time `json:"expires_at"`
	Error                   string    `json:"error,omitempty"`

	deviceCode string
	interval   time.Duration
	nextPoll   time.Time
	pub, priv  *[32]byte
}

// Signal is one inbox item for the local Hub's signal API.
type Signal struct {
	ProjectID string `json:"-"`
	Text      string `json:"text"`
	Source    string `json:"source"`
	Author    string `json:"author,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Importer files a signal into a local project.
type Importer interface {
	ImportSignal(ctx context.Context, s Signal) error
}

var (
	// ErrUnavailable means the Hub cannot take signals now; items stay on
	// the server and the next sync retries.
	ErrUnavailable = errors.New("signal import unavailable")
	// ErrRejected means the Hub refused this signal for good; it is
	// acknowledged and dropped.
	ErrRejected   = errors.New("signal rejected")
	ErrNotLinked  = errors.New("还没有登录 Sous 云")
	errBadServer  = errors.New("Sous 云地址必须是 https:// 开头的网址（本机测试可用 http://localhost）")
	errNoInboxKey = errors.New("收件密钥不可用，请退出后重新登录 Sous 云")
)

// Link is the desktop's connection to one cloud account.
type Link struct {
	path     string
	client   *http.Client
	importer Importer

	mu       sync.Mutex
	state    *State
	pending  *Pending
	lastSync time.Time
	lastErr  string
	imported int
	wake     chan struct{}
	// OnLinked runs after a device login completes.
	OnLinked func()
}

// Open loads the link state at path (missing means not linked).
func Open(path string, importer Importer) (*Link, error) {
	l := &Link{path: path, importer: importer, wake: make(chan struct{}, 1), client: &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil || st.Token == "" || st.Server == "" {
		return nil, fmt.Errorf("cloud link file %s is invalid", path)
	}
	l.state = &st
	return l, nil
}

// SetClient replaces the HTTP client (tests).
func (l *Link) SetClient(c *http.Client) { l.client = c }

func (l *Link) save(st *State) error {
	if st == nil {
		err := os.Remove(l.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.path), ".cloud-link-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), l.path)
}

// NormalizeServer checks a server address: an https origin, or http on
// loopback for development.
func NormalizeServer(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errBadServer
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	loop := host == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && loop) {
		return "", errBadServer
	}
	return u.Scheme + "://" + u.Host, nil
}

// Status is what the page may see: no token, no key.
type Status struct {
	Linked        bool        `json:"linked"`
	Server        string      `json:"server,omitempty"`
	DefaultServer string      `json:"default_server,omitempty"`
	Email         string      `json:"email,omitempty"`
	DeviceID      string      `json:"device_id,omitempty"`
	LinkedAt      *time.Time  `json:"linked_at,omitempty"`
	Pending       *Pending    `json:"pending,omitempty"`
	Inboxes       []InboxLink `json:"inboxes"`
	LastSync      *time.Time  `json:"last_sync,omitempty"`
	LastError     string      `json:"last_error,omitempty"`
	Imported      int         `json:"imported"`
}

func (l *Link) Status() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := Status{DefaultServer: DefaultServer, Inboxes: []InboxLink{}, LastError: l.lastErr, Imported: l.imported}
	if p := l.pending; p != nil {
		cp := *p
		st.Pending = &cp
	}
	if !l.lastSync.IsZero() {
		t := l.lastSync
		st.LastSync = &t
	}
	if s := l.state; s != nil {
		st.Linked, st.Server, st.Email, st.DeviceID = true, s.Server, s.Email, s.DeviceID
		t := s.LinkedAt
		st.LinkedAt = &t
		st.Inboxes = append(st.Inboxes, s.Inboxes...)
	}
	return st
}

// Credentials returns the gateway base URL and the device token, for the
// Hub's model save path only.
func (l *Link) Credentials() (server, token string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil {
		return "", "", false
	}
	return l.state.Server, l.state.Token, true
}

func (l *Link) call(ctx context.Context, method, server, path, token string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		raw, _ := json.Marshal(in)
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, server+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := l.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("连不上 Sous 云：%w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Error json.RawMessage `json:"error"`
			Desc  string          `json:"error_description"`
		}
		_ = json.Unmarshal(raw, &e)
		var code string
		var obj struct{ Code, Message string }
		if json.Unmarshal(e.Error, &code) == nil {
			return res.StatusCode, &ServerError{Status: res.StatusCode, Code: code, Message: e.Desc}
		}
		if json.Unmarshal(e.Error, &obj) == nil && obj.Code != "" {
			return res.StatusCode, &ServerError{Status: res.StatusCode, Code: obj.Code, Message: obj.Message}
		}
		return res.StatusCode, &ServerError{Status: res.StatusCode, Code: "http", Message: fmt.Sprintf("Sous 云返回 HTTP %d", res.StatusCode)}
	}
	if out != nil && json.Unmarshal(raw, out) != nil {
		return res.StatusCode, errors.New("Sous 云的回答无法识别")
	}
	return res.StatusCode, nil
}

// ServerError is an error answer from the cloud service.
type ServerError struct {
	Status        int
	Code, Message string
}

func (e *ServerError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// StartLogin begins a device login against server (empty: DefaultServer).
func (l *Link) StartLogin(ctx context.Context, server, name string) (Pending, error) {
	if server == "" {
		server = DefaultServer
	}
	server, err := NormalizeServer(server)
	if err != nil {
		return Pending{}, err
	}
	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return Pending{}, err
	}
	var out struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if _, err := l.call(ctx, http.MethodPost, server, "/api/device/code", "", map[string]string{"name": name, "public_key": base64.StdEncoding.EncodeToString(pub[:])}, &out); err != nil {
		return Pending{}, err
	}
	// The page opens this link, so it must stay on the chosen server.
	if !strings.HasPrefix(out.VerificationURIComplete, server+"/") || !strings.HasPrefix(out.VerificationURI, server+"/") || out.DeviceCode == "" {
		return Pending{}, errors.New("Sous 云的登录回答无效")
	}
	if out.Interval <= 0 {
		out.Interval = 5
	}
	p := &Pending{Server: server, UserCode: out.UserCode, VerificationURI: out.VerificationURI, VerificationURIComplete: out.VerificationURIComplete,
		ExpiresAt: time.Now().Add(time.Duration(out.ExpiresIn) * time.Second), deviceCode: out.DeviceCode,
		interval: time.Duration(out.Interval) * time.Second, pub: pub, priv: priv}
	p.nextPoll = time.Now().Add(p.interval)
	l.mu.Lock()
	l.pending = p
	l.mu.Unlock()
	l.poke()
	return *p, nil
}

// CancelLogin forgets a pending login.
func (l *Link) CancelLogin() {
	l.mu.Lock()
	l.pending = nil
	l.mu.Unlock()
}

// PollLogin asks once for the device token. It reports true once linked.
func (l *Link) PollLogin(ctx context.Context) (bool, error) {
	l.mu.Lock()
	p := l.pending
	l.mu.Unlock()
	if p == nil || p.Error != "" {
		return false, nil
	}
	var out struct {
		AccessToken string `json:"access_token"`
		DeviceID    string `json:"device_id"`
		Email       string `json:"email"`
	}
	_, err := l.call(ctx, http.MethodPost, p.Server, "/api/device/token", "", map[string]string{"device_code": p.deviceCode, "grant_type": "urn:ietf:params:oauth:grant-type:device_code"}, &out)
	var se *ServerError
	if errors.As(err, &se) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.pending != p {
			return false, nil
		}
		switch se.Code {
		case "authorization_pending":
			p.nextPoll = time.Now().Add(p.interval)
			return false, nil
		case "slow_down":
			p.interval += 5 * time.Second
			p.nextPoll = time.Now().Add(p.interval)
			return false, nil
		case "access_denied":
			p.Error = "登录已在浏览器中被拒绝"
		case "expired_token", "invalid_grant":
			p.Error = "登录码已过期，请重新登录"
		default:
			p.Error = se.Error()
		}
		return false, err
	}
	if err != nil {
		l.mu.Lock()
		p.nextPoll = time.Now().Add(p.interval)
		l.mu.Unlock()
		return false, err
	}
	st := &State{Server: p.Server, DeviceID: out.DeviceID, Token: out.AccessToken, Email: out.Email, LinkedAt: time.Now().UTC(),
		PublicKey: base64.StdEncoding.EncodeToString(p.pub[:]), PrivateKey: base64.StdEncoding.EncodeToString(p.priv[:])}
	if err := l.save(st); err != nil {
		return false, err
	}
	l.mu.Lock()
	l.state, l.pending, l.lastErr = st, nil, ""
	on := l.OnLinked
	l.mu.Unlock()
	if on != nil {
		on()
	}
	l.poke()
	return true, nil
}

// Logout revokes this device on the server (best effort) and removes the
// local file.
func (l *Link) Logout(ctx context.Context) error {
	l.mu.Lock()
	st := l.state
	l.mu.Unlock()
	if st == nil {
		return nil
	}
	if _, err := l.call(ctx, http.MethodPost, st.Server, "/api/device/revoke", st.Token, map[string]any{}, nil); err != nil {
		var se *ServerError
		if !errors.As(err, &se) || se.Status != http.StatusUnauthorized {
			slog.Warn("cloud: revoke device", "error", err)
		}
	}
	if err := l.save(nil); err != nil {
		return err
	}
	l.mu.Lock()
	l.state, l.lastErr, l.lastSync = nil, "", time.Time{}
	l.mu.Unlock()
	return nil
}

// Account is GET /api/me.
type Account struct {
	Email      string   `json:"email"`
	DeviceID   string   `json:"device_id"`
	DeviceName string   `json:"device_name"`
	Models     []string `json:"models"`
	InboxMail  bool     `json:"inbox_mail"`
	Quota      struct {
		Limit    int64  `json:"limit"`
		Used     int64  `json:"used"`
		ResetsAt string `json:"resets_at"`
	} `json:"quota"`
}

func (l *Link) linked() (*State, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil {
		return nil, ErrNotLinked
	}
	cp := *l.state
	return &cp, nil
}

// Me reads the account and quota.
func (l *Link) Me(ctx context.Context) (Account, error) {
	var a Account
	st, err := l.linked()
	if err != nil {
		return a, err
	}
	_, err = l.call(ctx, http.MethodGet, st.Server, "/api/me", st.Token, nil, &a)
	return a, err
}

// CreateInbox makes a cloud inbox for a local project.
func (l *Link) CreateInbox(ctx context.Context, projectID string) (InboxLink, error) {
	st, err := l.linked()
	if err != nil {
		return InboxLink{}, err
	}
	var out struct {
		ID         string `json:"id"`
		WebhookURL string `json:"webhook_url"`
		Email      string `json:"email"`
	}
	if _, err := l.call(ctx, http.MethodPost, st.Server, "/api/inboxes", st.Token, map[string]any{}, &out); err != nil {
		return InboxLink{}, err
	}
	in := InboxLink{ID: out.ID, ProjectID: projectID, WebhookURL: out.WebhookURL, Email: out.Email, CreatedAt: time.Now().UTC()}
	return in, l.update(func(s *State) { s.Inboxes = append(s.Inboxes, in) })
}

// DeleteInbox removes a cloud inbox and its pending items.
func (l *Link) DeleteInbox(ctx context.Context, id string) error {
	st, err := l.linked()
	if err != nil {
		return err
	}
	if _, err := l.call(ctx, http.MethodDelete, st.Server, "/api/inboxes/"+url.PathEscape(id), st.Token, nil, nil); err != nil {
		var se *ServerError
		if !errors.As(err, &se) || se.Status != http.StatusNotFound {
			return err
		}
	}
	return l.update(func(s *State) {
		kept := s.Inboxes[:0]
		for _, in := range s.Inboxes {
			if in.ID != id {
				kept = append(kept, in)
			}
		}
		s.Inboxes = kept
	})
}

func (l *Link) update(f func(*State)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil {
		return ErrNotLinked
	}
	next := *l.state
	next.Inboxes = append([]InboxLink(nil), l.state.Inboxes...)
	f(&next)
	if err := l.save(&next); err != nil {
		return err
	}
	l.state = &next
	return nil
}

func (l *Link) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// SyncNow asks the background loop to collect the inbox now.
func (l *Link) SyncNow() { l.poke() }

// Run polls a pending login and collects the inbox until ctx ends.
func (l *Link) Run(ctx context.Context) {
	t := time.NewTimer(time.Second)
	defer t.Stop()
	var nextSync time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
			nextSync = time.Time{}
		case <-t.C:
		}
		l.mu.Lock()
		p, linked := l.pending, l.state != nil
		l.mu.Unlock()
		wait := SyncEvery
		if p != nil && p.Error == "" {
			if time.Now().After(p.ExpiresAt) {
				l.mu.Lock()
				p.Error = "登录码已过期，请重新登录"
				l.mu.Unlock()
			} else if !time.Now().Before(p.nextPoll) {
				if _, err := l.PollLogin(ctx); err != nil {
					slog.Info("cloud: device login", "error", err)
				}
			}
			wait = time.Second
		}
		if linked && !time.Now().Before(nextSync) {
			if _, err := l.Sync(ctx); err != nil && ctx.Err() == nil {
				slog.Info("cloud: inbox sync", "error", err)
			}
			nextSync = time.Now().Add(SyncEvery)
		}
		t.Reset(wait)
	}
}
