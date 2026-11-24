package cloudsvc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	codeTTL        = 10 * time.Minute
	codeAttempts   = 5 // wrong guesses before a code is void
	sessionTTL     = 30 * 24 * time.Hour
	codesPerEmail  = 3 // per 10 minutes
	codesPerDay    = 10
	codesPerIP     = 10 // per hour
	failuresPerIP  = 20 // wrong codes per hour
	sessionCookie  = "sous_cloud_session"
	githubCookie   = "sous_cloud_github"
	githubStateTTL = 10 * time.Minute
)

var (
	errCodeInvalid  = errors.New("验证码不正确")
	errCodeExpired  = errors.New("验证码已过期，请重新获取")
	errCodeTooMany  = errors.New("验证码错误次数过多，请重新获取")
	errRateLimited  = errors.New("请求太频繁，请稍后再试")
	errEmailInvalid = errors.New("请输入有效的邮箱地址")
)

func normalizeEmail(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	a, err := mail.ParseAddress(raw)
	if err != nil || a.Address != raw || len(raw) > 254 || !strings.Contains(raw, "@") || strings.ContainsAny(raw, " \r\n") {
		return "", errEmailInvalid
	}
	return strings.ToLower(raw), nil
}

func sixDigits() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
	return fmt.Sprintf("%06d", n.Int64())
}

// requestCode sends a one-time code. The answer does not reveal whether
// an account exists.
func (s *Server) requestCode(ctx context.Context, email, ip string) error {
	if !s.lim.allow("code-ip:"+ip, codesPerIP, time.Hour) ||
		!s.lim.allow("code-email:"+email, codesPerEmail, 10*time.Minute) ||
		!s.lim.allow("code-day:"+email, codesPerDay, 24*time.Hour) {
		return errRateLimited
	}
	code := sixDigits()
	_, err := s.db.ExecContext(ctx, `INSERT INTO login_codes(email, code_hash, expires_at, attempts) VALUES(?, ?, ?, 0)
		ON CONFLICT(email) DO UPDATE SET code_hash = excluded.code_hash, expires_at = excluded.expires_at, attempts = 0`,
		email, hashOf("code", email, code), now()+int64(codeTTL/time.Second))
	if err != nil {
		return err
	}
	if err := s.mail.SendCode(ctx, email, code); err != nil {
		slog.Warn("cloud: send login code", "error", err)
		return errors.New("验证码发送失败，请稍后再试")
	}
	return nil
}

// verifyCode checks a code and returns the (possibly new) account.
func (s *Server) verifyCode(ctx context.Context, email, code, ip string) (account, error) {
	if s.lim.count("fail-ip:"+ip, time.Hour) >= failuresPerIP {
		return account{}, errRateLimited
	}
	var hash string
	var expires int64
	var attempts int
	err := s.db.QueryRowContext(ctx, `SELECT code_hash, expires_at, attempts FROM login_codes WHERE email = ?`, email).Scan(&hash, &expires, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		s.lim.add("fail-ip:" + ip)
		return account{}, errCodeInvalid
	}
	if err != nil {
		return account{}, err
	}
	if now() >= expires {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM login_codes WHERE email = ?`, email)
		return account{}, errCodeExpired
	}
	code = strings.TrimSpace(code)
	if subtle.ConstantTimeCompare([]byte(hashOf("code", email, code)), []byte(hash)) != 1 {
		s.lim.add("fail-ip:" + ip)
		if attempts+1 >= codeAttempts {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM login_codes WHERE email = ?`, email)
			return account{}, errCodeTooMany
		}
		_, _ = s.db.ExecContext(ctx, `UPDATE login_codes SET attempts = attempts + 1 WHERE email = ?`, email)
		return account{}, errCodeInvalid
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM login_codes WHERE email = ?`, email); err != nil {
		return account{}, err
	}
	return s.db.ensureAccount(ctx, email)
}

type session struct {
	Account account
	CSRF    string
	hash    string
}

func (s *Server) cookieName(base string) string {
	if s.cfg.secure() {
		return "__Host-" + base
	}
	return base
}

func (s *Server) startSession(ctx context.Context, w http.ResponseWriter, a account) error {
	tok := randomToken("scs_")
	t := now()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO sessions(token_hash, account_id, csrf, created_at, expires_at) VALUES(?, ?, ?, ?, ?)`,
		hashOf("session", tok), a.ID, randomID(), t, t+int64(sessionTTL/time.Second)); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(sessionCookie), Value: tok, Path: "/", HttpOnly: true, Secure: s.cfg.secure(),
		SameSite: http.SameSiteLaxMode, MaxAge: int(sessionTTL / time.Second)})
	return nil
}

func (s *Server) session(r *http.Request) (session, bool) {
	c, err := r.Cookie(s.cookieName(sessionCookie))
	if err != nil || c.Value == "" {
		return session{}, false
	}
	h := hashOf("session", c.Value)
	var se session
	var expires int64
	err = s.db.QueryRowContext(r.Context(), `SELECT a.id, a.email, s.csrf, s.expires_at FROM sessions s JOIN accounts a ON a.id = s.account_id WHERE s.token_hash = ?`, h).
		Scan(&se.Account.ID, &se.Account.Email, &se.CSRF, &expires)
	if err != nil || now() >= expires {
		return session{}, false
	}
	se.hash = h
	return se, true
}

// formSession is the session of a browser form post with a matching CSRF
// token and origin.
func (s *Server) formSession(r *http.Request) (session, bool) {
	se, ok := s.session(r)
	if !ok || !s.sameOrigin(r) {
		return session{}, false
	}
	if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(se.CSRF)) != 1 {
		return session{}, false
	}
	return se, true
}

func (s *Server) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(sessionCookie), Value: "", Path: "/", HttpOnly: true, Secure: s.cfg.secure(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// safeNext keeps post-login redirects on this site's own pages.
func safeNext(next string) string {
	if strings.HasPrefix(next, "/device") || next == "/account" {
		if u, err := url.Parse(next); err == nil && u.Host == "" && u.Scheme == "" {
			return next
		}
	}
	return "/account"
}

// ---- browser handlers ----

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.session(r); ok {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, http.StatusOK, "login", pageData{Next: safeNext(r.URL.Query().Get("next")), GitHub: s.cfg.GitHub.ClientID != ""})
}

func (s *Server) loginCode(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.PostFormValue("next"))
	if !s.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	email, err := normalizeEmail(r.PostFormValue("email"))
	if err == nil {
		err = s.requestCode(r.Context(), email, s.clientIP(r))
	}
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errRateLimited) {
			status = http.StatusTooManyRequests
		}
		s.render(w, status, "login", pageData{Next: next, Error: err.Error(), Email: r.PostFormValue("email"), GitHub: s.cfg.GitHub.ClientID != ""})
		return
	}
	s.render(w, http.StatusOK, "verify", pageData{Next: next, Email: email})
}

func (s *Server) loginVerify(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.PostFormValue("next"))
	if !s.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	email, err := normalizeEmail(r.PostFormValue("email"))
	var a account
	if err == nil {
		a, err = s.verifyCode(r.Context(), email, r.PostFormValue("code"), s.clientIP(r))
	}
	if err == nil {
		err = s.startSession(r.Context(), w, a)
	}
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errRateLimited) {
			status = http.StatusTooManyRequests
		}
		s.render(w, status, "verify", pageData{Next: next, Email: email, Error: err.Error()})
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if se, ok := s.formSession(r); ok {
		_, _ = s.db.ExecContext(r.Context(), `DELETE FROM sessions WHERE token_hash = ?`, se.hash)
	}
	s.clearSession(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- GitHub OAuth (optional) ----

func (s *Server) githubStart(w http.ResponseWriter, r *http.Request) {
	g := s.cfg.GitHub
	if g.ClientID == "" {
		http.NotFound(w, r)
		return
	}
	if !s.lim.allow("gh-ip:"+s.clientIP(r), 30, time.Hour) {
		http.Error(w, errRateLimited.Error(), http.StatusTooManyRequests)
		return
	}
	state := randomID()
	next := safeNext(r.URL.Query().Get("next"))
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(githubCookie), Value: state + "|" + url.QueryEscape(next), Path: "/", HttpOnly: true,
		Secure: s.cfg.secure(), SameSite: http.SameSiteLaxMode, MaxAge: int(githubStateTTL / time.Second)})
	q := url.Values{"client_id": {g.ClientID}, "redirect_uri": {s.cfg.PublicURL + "/auth/github/callback"}, "scope": {"user:email"}, "state": {state}, "allow_signup": {"true"}}
	http.Redirect(w, r, g.AuthURL+"?"+q.Encode(), http.StatusFound)
}

func (s *Server) githubCallback(w http.ResponseWriter, r *http.Request) {
	g := s.cfg.GitHub
	if g.ClientID == "" {
		http.NotFound(w, r)
		return
	}
	c, err := r.Cookie(s.cookieName(githubCookie))
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(githubCookie), Value: "", Path: "/", HttpOnly: true, Secure: s.cfg.secure(), MaxAge: -1})
	state, nextRaw, _ := strings.Cut(func() string {
		if err != nil {
			return ""
		}
		return c.Value
	}(), "|")
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(r.URL.Query().Get("state"))) != 1 || r.URL.Query().Get("code") == "" {
		s.render(w, http.StatusBadRequest, "login", pageData{Error: "GitHub 登录已失效，请重试", GitHub: true, Next: "/account"})
		return
	}
	next, _ := url.QueryUnescape(nextRaw)
	id, email, err := s.githubIdentity(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		slog.Warn("cloud: github login", "error", err)
		s.render(w, http.StatusBadGateway, "login", pageData{Error: "GitHub 登录失败：" + err.Error(), GitHub: true, Next: safeNext(next)})
		return
	}
	a, err := s.githubAccount(r.Context(), id, email)
	if err == nil {
		err = s.startSession(r.Context(), w, a)
	}
	if err != nil {
		http.Error(w, "登录失败", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
}

func (s *Server) githubIdentity(ctx context.Context, code string) (int64, string, error) {
	g := s.cfg.GitHub
	form := url.Values{"client_id": {g.ClientID}, "client_secret": {os.Getenv(g.ClientSecretEnv)}, "code": {code}, "redirect_uri": {s.cfg.PublicURL + "/auth/github/callback"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, g.TokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := s.getJSON(req, &tok); err != nil {
		return 0, "", err
	}
	if tok.AccessToken == "" {
		return 0, "", fmt.Errorf("no access token (%s)", tok.Error)
	}
	var user struct {
		ID int64 `json:"id"`
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, g.APIURL+"/user", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	if err := s.getJSON(req, &user); err != nil || user.ID == 0 {
		return 0, "", errors.New("cannot read the GitHub user")
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, g.APIURL+"/user/emails", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	if err := s.getJSON(req, &emails); err != nil {
		return 0, "", errors.New("cannot read the GitHub email")
	}
	for _, e := range emails {
		if e.Primary && e.Verified {
			if email, err := normalizeEmail(e.Email); err == nil {
				return user.ID, email, nil
			}
		}
	}
	return 0, "", errors.New("GitHub 账号没有已验证的主邮箱")
}

func (s *Server) getJSON(req *http.Request, v any) error {
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20)).Decode(v)
}

// githubAccount finds the account linked to the GitHub user, else the one
// with the same verified email (linking it), else a new one.
func (s *Server) githubAccount(ctx context.Context, id int64, email string) (account, error) {
	var a account
	err := s.db.QueryRowContext(ctx, `SELECT id, email FROM accounts WHERE github_id = ?`, id).Scan(&a.ID, &a.Email)
	if err == nil {
		return a, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	a, err = s.db.ensureAccount(ctx, email)
	if err != nil {
		return a, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE accounts SET github_id = ? WHERE id = ? AND github_id IS NULL`, id, a.ID)
	return a, err
}
