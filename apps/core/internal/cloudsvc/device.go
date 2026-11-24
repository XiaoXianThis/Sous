package cloudsvc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// The desktop signs in with the OAuth 2.0 device authorization grant
// (RFC 8628): it asks for a user code, shows it, the user approves it in a
// browser after logging in, and the desktop polls for its device token.
const (
	grantTTL      = 10 * time.Minute
	grantInterval = 5 // seconds between polls
	userCodeChars = "BCDFGHJKLMNPQRSTVWXZ"
)

type deviceIdentity struct {
	Account   account
	DeviceID  string
	Name      string
	PublicKey []byte
}

func userCode() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	out := make([]byte, 0, 9)
	for i, c := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, userCodeChars[int(c)%len(userCodeChars)])
	}
	return string(out)
}

// normalizeUserCode accepts lower case, spaces and a missing dash.
func normalizeUserCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(raw) {
		if strings.ContainsRune(userCodeChars, r) {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) != 8 {
		return ""
	}
	return s[:4] + "-" + s[4:]
}

func decodeKey(s string) ([]byte, bool) {
	k, err := base64.StdEncoding.DecodeString(s)
	return k, err == nil && len(k) == 32
}

func (s *Server) deviceCode(w http.ResponseWriter, r *http.Request) {
	if !s.lim.allow("grant-ip:"+s.clientIP(r), 10, 10*time.Minute) {
		oauthFail(w, http.StatusTooManyRequests, "slow_down", errRateLimited.Error())
		return
	}
	var in struct {
		Name      string `json:"name"`
		PublicKey string `json:"public_key"`
	}
	if decodeJSON(r, &in) != nil {
		oauthFail(w, http.StatusBadRequest, "invalid_request", "invalid JSON")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 64 || strings.ContainsAny(in.Name, "\r\n\x00") {
		oauthFail(w, http.StatusBadRequest, "invalid_request", "name is required (at most 64 characters)")
		return
	}
	if _, ok := decodeKey(in.PublicKey); !ok {
		oauthFail(w, http.StatusBadRequest, "invalid_request", "public_key must be a base64 X25519 key")
		return
	}
	dc := randomToken("scd_")
	var uc string
	for range 5 {
		uc = userCode()
		_, err := s.db.ExecContext(r.Context(), `INSERT INTO device_grants(device_code_hash, user_code, name, public_key, expires_at, interval_s) VALUES(?, ?, ?, ?, ?, ?)`,
			hashOf("grant", dc), uc, in.Name, in.PublicKey, now()+int64(grantTTL/time.Second), grantInterval)
		if err == nil {
			break
		}
		uc = ""
	}
	if uc == "" {
		oauthFail(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again")
		return
	}
	verify := s.cfg.PublicURL + "/device"
	reply(w, http.StatusOK, map[string]any{
		"device_code": dc, "user_code": uc, "verification_uri": verify,
		"verification_uri_complete": verify + "?code=" + uc,
		"expires_in":                int(grantTTL / time.Second), "interval": grantInterval,
	})
}

func (s *Server) deviceToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		DeviceCode string `json:"device_code"`
		GrantType  string `json:"grant_type"`
	}
	if decodeJSON(r, &in) != nil || in.DeviceCode == "" {
		oauthFail(w, http.StatusBadRequest, "invalid_request", "device_code is required")
		return
	}
	ctx := r.Context()
	h := hashOf("grant", in.DeviceCode)
	var g struct {
		name, key        string
		expires, last    int64
		interval, denied int
		acct             sql.NullString
	}
	err := s.db.QueryRowContext(ctx, `SELECT name, public_key, expires_at, last_poll, interval_s, denied, account_id FROM device_grants WHERE device_code_hash = ?`, h).
		Scan(&g.name, &g.key, &g.expires, &g.last, &g.interval, &g.denied, &g.acct)
	if errors.Is(err, sql.ErrNoRows) {
		oauthFail(w, http.StatusBadRequest, "invalid_grant", "unknown device code")
		return
	}
	if err != nil {
		oauthFail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	t := now()
	switch {
	case t >= g.expires:
		_, _ = s.db.ExecContext(ctx, `DELETE FROM device_grants WHERE device_code_hash = ?`, h)
		oauthFail(w, http.StatusBadRequest, "expired_token", "登录码已过期，请重新开始")
		return
	case g.denied != 0:
		_, _ = s.db.ExecContext(ctx, `DELETE FROM device_grants WHERE device_code_hash = ?`, h)
		oauthFail(w, http.StatusBadRequest, "access_denied", "登录已被拒绝")
		return
	case !g.acct.Valid:
		if g.last != 0 && t-g.last < int64(g.interval) {
			_, _ = s.db.ExecContext(ctx, `UPDATE device_grants SET interval_s = interval_s + 5, last_poll = ? WHERE device_code_hash = ?`, t, h)
			oauthFail(w, http.StatusBadRequest, "slow_down", "polling too fast")
			return
		}
		_, _ = s.db.ExecContext(ctx, `UPDATE device_grants SET last_poll = ? WHERE device_code_hash = ?`, t, h)
		oauthFail(w, http.StatusBadRequest, "authorization_pending", "等待在浏览器中确认")
		return
	}
	a, err := s.db.accountByID(ctx, g.acct.String)
	if err != nil {
		oauthFail(w, http.StatusBadRequest, "invalid_grant", "account is gone")
		return
	}
	tok := randomToken("sct_")
	id := randomID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		oauthFail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM device_grants WHERE device_code_hash = ?`, h)
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		oauthFail(w, http.StatusBadRequest, "invalid_grant", "already used")
		return
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id, account_id, name, token_hash, public_key, created_at, last_seen) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		id, a.ID, g.name, hashOf("device", tok), g.key, t, t); err != nil || tx.Commit() != nil {
		oauthFail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	reply(w, http.StatusOK, map[string]any{"access_token": tok, "token_type": "Bearer", "device_id": id, "email": a.Email})
}

// device wraps handlers authenticated by a device token.
func (s *Server) device(next func(http.ResponseWriter, *http.Request, deviceIdentity)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		tok, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || !strings.HasPrefix(tok, "sct_") {
			fail(w, http.StatusUnauthorized, "unauthorized", "请先在 Sous 桌面端登录 Sous 云")
			return
		}
		var d deviceIdentity
		var key string
		var seen int64
		err := s.db.QueryRowContext(r.Context(), `SELECT d.id, d.name, d.public_key, d.last_seen, a.id, a.email FROM devices d JOIN accounts a ON a.id = d.account_id WHERE d.token_hash = ?`,
			hashOf("device", tok)).Scan(&d.DeviceID, &d.Name, &key, &seen, &d.Account.ID, &d.Account.Email)
		if err != nil {
			fail(w, http.StatusUnauthorized, "unauthorized", "这台设备已退出 Sous 云，请重新登录")
			return
		}
		d.PublicKey, _ = decodeKey(key)
		if t := now(); t-seen > 60 {
			_, _ = s.db.ExecContext(r.Context(), `UPDATE devices SET last_seen = ? WHERE id = ?`, t, d.DeviceID)
		}
		next(w, r, d)
	}
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	used, err := s.usedThisWeek(r.Context(), d.Account.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	models := []string{}
	for _, m := range s.models {
		models = append(models, m.route.ID)
	}
	reply(w, http.StatusOK, map[string]any{
		"email": d.Account.Email, "device_id": d.DeviceID, "device_name": d.Name,
		"quota":  map[string]any{"limit": s.cfg.Quota.FreeWeeklyTokens, "used": used, "resets_at": weekEnd(nowFunc()).Format(time.RFC3339)},
		"models": models, "inbox_mail": s.cfg.Inbox.MailDomain != "",
	})
}

func (s *Server) revokeSelf(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM devices WHERE id = ?`, d.DeviceID); err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- browser pages for the grant and the account ----

func (s *Server) devicePage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.session(r)
	code := normalizeUserCode(r.URL.Query().Get("code"))
	if !ok {
		next := "/device"
		if code != "" {
			next += "?code=" + code
		}
		http.Redirect(w, r, "/login?next="+urlQuery(next), http.StatusSeeOther)
		return
	}
	data := pageData{Email: se.Account.Email, CSRF: se.CSRF, Code: code}
	if code != "" {
		_ = s.db.QueryRowContext(r.Context(), `SELECT name FROM device_grants WHERE user_code = ? AND expires_at > ? AND account_id IS NULL AND denied = 0`, code, now()).Scan(&data.DeviceName)
	}
	s.render(w, http.StatusOK, "device", data)
}

func (s *Server) deviceDecide(w http.ResponseWriter, r *http.Request) {
	se, ok := s.formSession(r)
	if !ok {
		http.Error(w, "请刷新页面后重试", http.StatusForbidden)
		return
	}
	data := pageData{Email: se.Account.Email, CSRF: se.CSRF}
	if !s.lim.allow("usercode:"+se.Account.ID, 10, 10*time.Minute) {
		data.Error = errRateLimited.Error()
		s.render(w, http.StatusTooManyRequests, "device", data)
		return
	}
	code := normalizeUserCode(r.PostFormValue("user_code"))
	data.Code = code
	var q string
	switch r.PostFormValue("action") {
	case "approve":
		q = `UPDATE device_grants SET account_id = ? WHERE user_code = ? AND expires_at > ? AND account_id IS NULL AND denied = 0`
	case "deny":
		q = `UPDATE device_grants SET denied = 1 WHERE (? IS NOT NULL) AND user_code = ? AND expires_at > ? AND account_id IS NULL`
	default:
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	res, err := s.db.ExecContext(r.Context(), q, se.Account.ID, code, now())
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		data.Error = "登录码无效或已过期，请在桌面端重新开始"
		s.render(w, http.StatusBadRequest, "device", data)
		return
	}
	data.Done = r.PostFormValue("action")
	s.render(w, http.StatusOK, "device", data)
}

type deviceRow struct {
	ID, Name           string
	Created, Seen      string
	PendingItems, Hubs int
}

func (s *Server) accountPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.session(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	data, err := s.accountData(r.Context(), se)
	if err != nil {
		http.Error(w, "database", http.StatusInternalServerError)
		return
	}
	data.Notice = r.URL.Query().Get("done")
	s.render(w, http.StatusOK, "account", data)
}

func (s *Server) accountData(ctx context.Context, se session) (pageData, error) {
	data := pageData{Email: se.Account.Email, CSRF: se.CSRF, Limit: s.cfg.Quota.FreeWeeklyTokens}
	used, err := s.usedThisWeek(ctx, se.Account.ID)
	if err != nil {
		return data, err
	}
	data.Used, data.Resets = used, weekEnd(nowFunc()).In(beijing).Format("2006-01-02 15:04")
	rows, err := s.db.QueryContext(ctx, `SELECT d.id, d.name, d.created_at, d.last_seen,
		(SELECT COUNT(*) FROM inboxes i WHERE i.device_id = d.id),
		(SELECT COUNT(*) FROM inbox_items it JOIN inboxes i ON i.id = it.inbox_id WHERE i.device_id = d.id)
		FROM devices d WHERE d.account_id = ? ORDER BY d.created_at`, se.Account.ID)
	if err != nil {
		return data, err
	}
	defer rows.Close()
	for rows.Next() {
		var d deviceRow
		var c, l int64
		if err := rows.Scan(&d.ID, &d.Name, &c, &l, &d.Hubs, &d.PendingItems); err != nil {
			return data, err
		}
		d.Created = time.Unix(c, 0).In(beijing).Format("2006-01-02 15:04")
		d.Seen = time.Unix(l, 0).In(beijing).Format("2006-01-02 15:04")
		data.Devices = append(data.Devices, d)
	}
	return data, rows.Err()
}

func (s *Server) revokeDevicePage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.formSession(r)
	if !ok {
		http.Error(w, "请刷新页面后重试", http.StatusForbidden)
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM devices WHERE id = ? AND account_id = ?`, r.PathValue("id"), se.Account.ID); err != nil {
		http.Error(w, "database", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/account?done=revoked", http.StatusSeeOther)
}

func (s *Server) deleteAccountPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.formSession(r)
	if !ok {
		http.Error(w, "请刷新页面后重试", http.StatusForbidden)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostFormValue("confirm")), se.Account.Email) {
		data, _ := s.accountData(r.Context(), se)
		data.Error = "请输入你的邮箱地址以确认删除"
		s.render(w, http.StatusBadRequest, "account", data)
		return
	}
	if err := s.db.deleteAccount(r.Context(), se.Account); err != nil {
		http.Error(w, "database", http.StatusInternalServerError)
		return
	}
	s.clearSession(w)
	s.render(w, http.StatusOK, "deleted", pageData{})
}
