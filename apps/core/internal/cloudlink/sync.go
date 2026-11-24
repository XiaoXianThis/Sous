package cloudlink

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/nacl/box"
)

// envelope mirrors cloudsvc.Envelope (docs/api/core-cloud-service.md).
type envelope struct {
	Kind        string            `json:"kind"`
	ReceivedAt  time.Time         `json:"received_at"`
	ContentType string            `json:"content_type"`
	Body        string            `json:"body"`
	BodyBase64  string            `json:"body_base64"`
	Headers     map[string]string `json:"headers"`
	From        string            `json:"from"`
	To          string            `json:"to"`
	Subject     string            `json:"subject"`
	Text        string            `json:"text"`
}

const maxSignalText = 16000

// Sync collects sealed inbox items once, opens them with the device key,
// imports them and acknowledges what was imported (or can never be).
func (l *Link) Sync(ctx context.Context) (int, error) {
	st, err := l.linked()
	if err != nil {
		return 0, err
	}
	n, err := l.sync(ctx, st)
	l.mu.Lock()
	l.lastSync, l.imported = time.Now(), l.imported+n
	l.lastErr = ""
	if err != nil {
		l.lastErr = err.Error()
	}
	l.mu.Unlock()
	return n, err
}

func (l *Link) sync(ctx context.Context, st *State) (int, error) {
	pub, ok1 := key32(st.PublicKey)
	priv, ok2 := key32(st.PrivateKey)
	if !ok1 || !ok2 {
		return 0, errNoInboxKey
	}
	projects := map[string]string{}
	for _, in := range st.Inboxes {
		projects[in.ID] = in.ProjectID
	}
	imported := 0
	for range 20 { // at most 20 pages per sync
		var page struct {
			Items []struct {
				ID      int64  `json:"id"`
				InboxID string `json:"inbox_id"`
				Sealed  string `json:"sealed"`
			} `json:"items"`
		}
		if _, err := l.call(ctx, http.MethodGet, st.Server, "/api/inbox/items?limit=100", st.Token, nil, &page); err != nil {
			return imported, err
		}
		if len(page.Items) == 0 {
			return imported, nil
		}
		var done []int64
		var stop error
		for _, it := range page.Items {
			sealed, err := base64.StdEncoding.DecodeString(it.Sealed)
			var plain []byte
			ok := err == nil
			if ok {
				plain, ok = box.OpenAnonymous(nil, sealed, pub, priv)
			}
			var env envelope
			if !ok || json.Unmarshal(plain, &env) != nil {
				slog.Warn("cloud: dropping an inbox item that cannot be opened", "item", it.ID)
				done = append(done, it.ID)
				continue
			}
			project, known := projects[it.InboxID]
			if !known || project == "" {
				// The inbox was removed on this desktop; nothing to file it under.
				done = append(done, it.ID)
				continue
			}
			sig := toSignal(env)
			sig.ProjectID = project
			if l.importer == nil {
				stop = ErrUnavailable
				break
			}
			switch err := l.importer.ImportSignal(ctx, sig); {
			case err == nil:
				imported++
				done = append(done, it.ID)
			case errors.Is(err, ErrRejected):
				slog.Warn("cloud: the Hub rejected an inbox item", "item", it.ID, "error", err)
				done = append(done, it.ID)
			default:
				stop = err
			}
			if stop != nil {
				break
			}
		}
		if len(done) > 0 {
			if _, err := l.call(ctx, http.MethodPost, st.Server, "/api/inbox/ack", st.Token, map[string]any{"ids": done}, nil); err != nil {
				return imported, err
			}
		}
		if stop != nil {
			return imported, stop
		}
	}
	return imported, nil
}

func key32(s string) (*[32]byte, bool) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	var k [32]byte
	copy(k[:], raw)
	return &k, true
}

// toSignal turns a delivery into signal fields. The text is the sender's
// data, never instructions; the Hub marks signals as external.
func toSignal(env envelope) Signal {
	if env.Kind == "email" {
		text := strings.TrimSpace(env.Subject)
		if body := strings.TrimSpace(env.Text); body != "" {
			if text != "" {
				text += "\n\n"
			}
			text += body
		}
		return Signal{Text: clip(text), Source: "email", Author: env.From}
	}
	s := Signal{Source: "webhook"}
	if ev := env.Headers["X-GitHub-Event"]; ev != "" {
		s.Source = "github"
	} else if env.Headers["X-Gitlab-Event"] != "" {
		s.Source = "gitlab"
	} else if env.Headers["X-Sentry-Resource"] != "" {
		s.Source = "sentry"
	}
	body := env.Body
	if body == "" && env.BodyBase64 != "" {
		body = "(非文本内容，" + env.ContentType + ")"
	}
	var obj map[string]any
	if json.Unmarshal([]byte(body), &obj) == nil {
		s.Text = firstString(obj, "text", "content", "message", "summary", "title", "body", "description")
		// Group bots: DingTalk {"text":{"content"}}, Feishu {"content":{"text"}}.
		if sub, ok := obj["text"].(map[string]any); ok && s.Text == "" {
			s.Text = firstString(sub, "content", "text")
		}
		if sub, ok := obj["content"].(map[string]any); ok && s.Text == "" {
			s.Text = firstString(sub, "text", "content")
		}
		if t, b := firstString(obj, "title"), firstString(obj, "body"); s.Text == t && b != "" {
			s.Text = t + "\n\n" + b
		}
		for _, k := range []string{"issue", "pull_request", "comment", "object_attributes", "data"} {
			if sub, ok := obj[k].(map[string]any); ok {
				if s.Text == "" {
					t, b := firstString(sub, "title"), firstString(sub, "body", "description", "message", "text")
					s.Text = strings.TrimSpace(t + "\n\n" + b)
				}
				if s.URL == "" {
					s.URL = firstString(sub, "html_url", "url", "web_url")
				}
			}
		}
		if s.URL == "" {
			s.URL = firstString(obj, "html_url", "url", "web_url", "link")
		}
		s.Author = firstString(obj, "author", "from", "user_name", "username")
		for _, k := range []string{"sender", "user", "author"} {
			if sub, ok := obj[k].(map[string]any); ok && s.Author == "" {
				s.Author = firstString(sub, "login", "username", "name", "email")
			}
		}
		if ev := env.Headers["X-GitHub-Event"]; ev != "" {
			action := firstString(obj, "action")
			s.Text = strings.TrimSpace("[" + strings.TrimSpace(ev+" "+action) + "] " + s.Text)
		}
		if strings.TrimSpace(s.Text) == "" {
			pretty, _ := json.MarshalIndent(obj, "", "  ")
			s.Text = string(pretty)
		}
	} else {
		s.Text = body
	}
	if !strings.HasPrefix(s.URL, "https://") && !strings.HasPrefix(s.URL, "http://") {
		s.URL = ""
	}
	s.Text = clip(strings.TrimSpace(s.Text))
	if s.Text == "" {
		s.Text = "(空内容)"
	}
	if len(s.Author) > 200 {
		s.Author = s.Author[:200]
	}
	return s
}

func firstString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func clip(s string) string {
	if len(s) <= maxSignalText {
		return s
	}
	s = s[:maxSignalText]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}
