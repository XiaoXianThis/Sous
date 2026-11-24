package cloudsvc

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/nacl/box"
)

// The inbox stores deliveries sealed to the inbox owner's device key
// (NaCl anonymous sealed box: X25519 + XSalsa20-Poly1305). The service sees
// the envelope only while it seals it and never keeps the plaintext.
const (
	maxInbound       = 256 << 10
	maxInboxes       = 50 // per account
	mailLocalPrefix  = "p-"
	hookSecretLength = 32 // hex characters (128 bits)
)

// Envelope is the plaintext the desktop opens. See
// docs/api/core-cloud-service.md.
type Envelope struct {
	Kind        string            `json:"kind"` // webhook or email
	ReceivedAt  time.Time         `json:"received_at"`
	ContentType string            `json:"content_type,omitempty"`
	Body        string            `json:"body,omitempty"`        // webhook body (UTF-8)
	BodyBase64  string            `json:"body_base64,omitempty"` // webhook body that is not UTF-8
	Headers     map[string]string `json:"headers,omitempty"`
	From        string            `json:"from,omitempty"`
	To          string            `json:"to,omitempty"`
	Subject     string            `json:"subject,omitempty"`
	Text        string            `json:"text,omitempty"`
}

var mailToken = base32.StdEncoding.WithPadding(base32.NoPadding)

func (s *Server) createInbox(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	if len(d.PublicKey) != 32 {
		fail(w, http.StatusConflict, "no_device_key", "这台设备没有收件密钥，请重新登录")
		return
	}
	var n int
	_ = s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM inboxes WHERE account_id = ?`, d.Account.ID).Scan(&n)
	if n >= maxInboxes {
		fail(w, http.StatusConflict, "too_many_inboxes", "收件地址已达上限（50 个），请先删除不用的")
		return
	}
	id, hook := randomID(), randomID()
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	mt := strings.ToLower(mailToken.EncodeToString(raw))
	if _, err := s.db.ExecContext(r.Context(), `INSERT INTO inboxes(id, account_id, device_id, hook_hash, mail_hash, created_at) VALUES(?, ?, ?, ?, ?, ?)`,
		id, d.Account.ID, d.DeviceID, hashOf("hook", hook), hashOf("mail", mt), now()); err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	out := map[string]any{"id": id, "webhook_url": s.cfg.PublicURL + "/in/" + hook}
	if s.cfg.Inbox.MailDomain != "" {
		out["email"] = mailLocalPrefix + mt + "@" + s.cfg.Inbox.MailDomain
	}
	reply(w, http.StatusCreated, out)
}

func (s *Server) listInboxes(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	rows, err := s.db.QueryContext(r.Context(), `SELECT i.id, i.created_at, (SELECT COUNT(*) FROM inbox_items it WHERE it.inbox_id = i.id)
		FROM inboxes i WHERE i.device_id = ? ORDER BY i.created_at`, d.DeviceID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id string
		var at int64
		var pending int
		if rows.Scan(&id, &at, &pending) == nil {
			out = append(out, map[string]any{"id": id, "created_at": time.Unix(at, 0).UTC().Format(time.RFC3339), "pending": pending})
		}
	}
	reply(w, http.StatusOK, map[string]any{"inboxes": out})
}

func (s *Server) deleteInbox(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	ctx := r.Context()
	id := r.PathValue("id")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM inboxes WHERE id = ? AND account_id = ?`, id, d.Account.ID)
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		fail(w, http.StatusNotFound, "not_found", "没有这个收件地址")
		return
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_items WHERE inbox_id = ?`, id); err != nil || tx.Commit() != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) inboxItems(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT it.id, it.inbox_id, it.received_at, it.sealed FROM inbox_items it JOIN inboxes i ON i.id = it.inbox_id
		WHERE i.device_id = ? ORDER BY it.id LIMIT ?`, d.DeviceID, limit)
	if err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, at int64
		var inbox string
		var sealed []byte
		if rows.Scan(&id, &inbox, &at, &sealed) == nil {
			items = append(items, map[string]any{"id": id, "inbox_id": inbox, "received_at": time.Unix(at, 0).UTC().Format(time.RFC3339), "sealed": base64.StdEncoding.EncodeToString(sealed)})
		}
	}
	reply(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) inboxAck(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	var in struct {
		IDs []int64 `json:"ids"`
	}
	if decodeJSON(r, &in) != nil || len(in.IDs) > 500 {
		fail(w, http.StatusBadRequest, "invalid_request_error", "ids must be a list of at most 500 item ids")
		return
	}
	n := 0
	for _, id := range in.IDs {
		res, err := s.db.ExecContext(r.Context(), `DELETE FROM inbox_items WHERE id = ? AND inbox_id IN (SELECT id FROM inboxes WHERE device_id = ?)`, id, d.DeviceID)
		if err == nil {
			k, _ := res.RowsAffected()
			n += int(k)
		}
	}
	reply(w, http.StatusOK, map[string]int{"deleted": n})
}

type inboxTarget struct {
	id  string
	key []byte
}

func (s *Server) inboxBy(r *http.Request, column, hash string) (inboxTarget, error) {
	var t inboxTarget
	var key string
	err := s.db.QueryRowContext(r.Context(), `SELECT i.id, d.public_key FROM inboxes i JOIN devices d ON d.id = i.device_id WHERE i.`+column+` = ?`, hash).Scan(&t.id, &key)
	if err != nil {
		return t, errNotFound
	}
	var ok bool
	if t.key, ok = decodeKey(key); !ok {
		return t, errNotFound
	}
	return t, nil
}

// store seals env to the inbox's device and keeps it.
func (s *Server) store(w http.ResponseWriter, r *http.Request, t inboxTarget, env Envelope) {
	if !s.lim.allow("inbox:"+t.id, 120, time.Minute) {
		fail(w, http.StatusTooManyRequests, "rate_limited", "too many deliveries")
		return
	}
	var n int
	_ = s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM inbox_items WHERE inbox_id = ?`, t.id).Scan(&n)
	if n >= s.cfg.Inbox.MaxItems {
		fail(w, http.StatusInsufficientStorage, "inbox_full", "inbox is full until the owner's desktop collects it")
		return
	}
	plain, _ := json.Marshal(env)
	var key [32]byte
	copy(key[:], t.key)
	sealed, err := box.SealAnonymous(nil, plain, &key, rand.Reader)
	if err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "seal")
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `INSERT INTO inbox_items(inbox_id, received_at, sealed) VALUES(?, ?, ?)`, t.id, now(), sealed); err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "database")
		return
	}
	reply(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (s *Server) inboundHook(w http.ResponseWriter, r *http.Request) {
	secret := r.PathValue("secret")
	if !s.lim.allow("in-ip:"+s.clientIP(r), 600, time.Minute) {
		fail(w, http.StatusTooManyRequests, "rate_limited", "too many deliveries")
		return
	}
	if len(secret) != hookSecretLength {
		fail(w, http.StatusNotFound, "not_found", "unknown inbox")
		return
	}
	t, err := s.inboxBy(r, "hook_hash", hashOf("hook", secret))
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "unknown inbox")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInbound+1))
	if err != nil || len(body) > maxInbound {
		fail(w, http.StatusRequestEntityTooLarge, "too_large", "body is larger than 256 KiB")
		return
	}
	env := Envelope{Kind: "webhook", ReceivedAt: nowFunc().UTC(), ContentType: r.Header.Get("Content-Type"), Headers: map[string]string{}}
	if utf8.Valid(body) {
		env.Body = string(body)
	} else {
		env.BodyBase64 = base64.StdEncoding.EncodeToString(body)
	}
	for _, h := range []string{"User-Agent", "X-GitHub-Event", "X-Gitlab-Event", "X-Event-Key", "X-Sentry-Resource"} {
		if v := r.Header.Get(h); v != "" && len(v) < 200 {
			env.Headers[h] = v
		}
	}
	s.store(w, r, t, env)
}

// inboundMail accepts a mail provider's inbound webhook: JSON (Postmark
// style From/To/Subject/TextBody, or from/to/subject/text) or a form post
// (Mailgun recipient/sender/subject/body-plain, SendGrid to/from/subject/text).
// The provider proves itself with the shared secret in X-Sous-Inbound-Secret,
// ?key= or the HTTP Basic password.
func (s *Server) inboundMail(w http.ResponseWriter, r *http.Request) {
	domain := s.cfg.Inbox.MailDomain
	secret := os.Getenv(s.cfg.Inbox.MailSecretEnv)
	if domain == "" || secret == "" {
		http.NotFound(w, r)
		return
	}
	got := r.Header.Get("X-Sous-Inbound-Secret")
	if got == "" {
		got = r.URL.Query().Get("key")
	}
	if got == "" {
		_, got, _ = r.BasicAuth()
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
		fail(w, http.StatusUnauthorized, "unauthorized", "bad inbound secret")
		return
	}
	m, err := parseMail(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	stored := false
	for _, to := range recipients(m.to) {
		local, host, ok := strings.Cut(strings.ToLower(to), "@")
		if !ok || host != strings.ToLower(domain) || !strings.HasPrefix(local, mailLocalPrefix) {
			continue
		}
		t, err := s.inboxBy(r, "mail_hash", hashOf("mail", strings.TrimPrefix(local, mailLocalPrefix)))
		if err != nil {
			continue
		}
		s.store(w, r, t, Envelope{Kind: "email", ReceivedAt: nowFunc().UTC(), From: m.from, To: to, Subject: m.subject, Text: m.text})
		stored = true
		break // one delivery per mail; the response is already written
	}
	if !stored {
		// Unknown recipients are accepted and dropped so providers don't retry.
		reply(w, http.StatusAccepted, map[string]any{"ok": true, "stored": false})
	}
}

type inboundMessage struct{ from, to, subject, text string }

func parseMail(r *http.Request) (inboundMessage, error) {
	var m inboundMessage
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	pick := func(get func(string) string, keys ...string) string {
		for _, k := range keys {
			if v := get(k); v != "" {
				return v
			}
		}
		return ""
	}
	switch ct {
	case "application/json":
		body, err := io.ReadAll(io.LimitReader(r.Body, maxInbound+1))
		if err != nil || len(body) > maxInbound {
			return m, errors.New("body is larger than 256 KiB")
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			return m, errors.New("invalid JSON")
		}
		lower := map[string]json.RawMessage{}
		for k, v := range raw {
			lower[strings.ToLower(k)] = v
		}
		get := func(k string) string {
			v, ok := lower[k]
			if !ok {
				return ""
			}
			var s string
			if json.Unmarshal(v, &s) == nil {
				return s
			}
			var list []string
			if json.Unmarshal(v, &list) == nil {
				return strings.Join(list, ", ")
			}
			return ""
		}
		m = inboundMessage{from: pick(get, "from", "sender"), to: pick(get, "to", "recipient"), subject: get("subject"), text: pick(get, "text", "textbody", "plain", "body-plain", "stripped-text")}
	case "application/x-www-form-urlencoded", "multipart/form-data":
		if err := r.ParseMultipartForm(maxInbound); err != nil && !errors.Is(err, http.ErrNotMultipart) {
			return m, errors.New("invalid form")
		}
		get := r.FormValue
		m = inboundMessage{from: pick(get, "from", "sender"), to: pick(get, "recipient", "to"), subject: get("subject"), text: pick(get, "text", "body-plain", "stripped-text")}
	default:
		return m, errors.New("send application/json or a form post")
	}
	if m.to == "" {
		return m, errors.New("missing to")
	}
	if len(m.text) > maxInbound {
		m.text = m.text[:maxInbound]
	}
	m.text = string(bytes.ToValidUTF8([]byte(m.text), []byte("\uFFFD")))
	return m, nil
}

func recipients(field string) []string {
	if list, err := mail.ParseAddressList(field); err == nil {
		out := make([]string, 0, len(list))
		for _, a := range list {
			out = append(out, a.Address)
		}
		return out
	}
	var out []string
	for _, p := range strings.Split(field, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, addressOf(p))
		}
	}
	return out
}
