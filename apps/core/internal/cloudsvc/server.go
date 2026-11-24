package cloudsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// Options are test and assembly overrides.
type Options struct {
	Mailer Mailer       // default from cfg.Mail
	Client *http.Client // outgoing calls to GitHub
	// Upstreams replaces the provider of a model route by id.
	Upstreams map[string]provider.Provider
}

type gatewayModel struct {
	route ModelRoute
	prov  provider.Provider
}

// Server is one cloud service instance.
type Server struct {
	cfg    *Config
	db     *db
	mail   Mailer
	lim    *limiter
	client *http.Client
	models []gatewayModel
	mux    *http.ServeMux
}

// New opens the database and assembles the service.
func New(cfg *Config, opt Options) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	d, err := openDB(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("cloud database: %w", err)
	}
	s := &Server{cfg: cfg, db: d, mail: opt.Mailer, lim: newLimiter(), client: opt.Client, mux: http.NewServeMux()}
	if s.client == nil {
		s.client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if s.mail == nil {
		if cfg.Mail.Mode == "smtp" {
			s.mail = smtpMailer{cfg: cfg.Mail}
		} else {
			s.mail = &LogMailer{}
		}
	}
	for _, m := range cfg.Models {
		p := opt.Upstreams[m.ID]
		if p == nil {
			key := ""
			if m.APIKeyEnv != "" {
				key = os.Getenv(m.APIKeyEnv)
			}
			p, err = provider.New(provider.Config{Name: m.ID, Kind: m.Kind, BaseURL: m.BaseURL, APIKey: key})
			if err != nil {
				d.Close()
				return nil, fmt.Errorf("model %s: %w", m.ID, err)
			}
		}
		s.models = append(s.models, gatewayModel{route: m, prov: p})
	}
	s.routes()
	return s, nil
}

// Close releases the database.
func (s *Server) Close() error { return s.db.Close() }

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { reply(w, 200, map[string]string{"status": "ok"}) })
	m.HandleFunc("GET /static/cloud.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write([]byte(pageCSS))
	})
	// Browser pages (cookie session).
	m.HandleFunc("GET /{$}", s.home)
	m.HandleFunc("GET /login", s.loginPage)
	m.HandleFunc("POST /login/code", s.loginCode)
	m.HandleFunc("POST /login/verify", s.loginVerify)
	m.HandleFunc("GET /auth/github", s.githubStart)
	m.HandleFunc("GET /auth/github/callback", s.githubCallback)
	m.HandleFunc("POST /logout", s.logout)
	m.HandleFunc("GET /device", s.devicePage)
	m.HandleFunc("POST /device", s.deviceDecide)
	m.HandleFunc("GET /account", s.accountPage)
	m.HandleFunc("POST /account/devices/{id}/revoke", s.revokeDevicePage)
	m.HandleFunc("POST /account/delete", s.deleteAccountPage)
	// Desktop API (device grant, then Bearer device token).
	m.HandleFunc("POST /api/device/code", s.deviceCode)
	m.HandleFunc("POST /api/device/token", s.deviceToken)
	m.HandleFunc("GET /api/me", s.device(s.me))
	m.HandleFunc("POST /api/device/revoke", s.device(s.revokeSelf))
	m.HandleFunc("GET /api/inboxes", s.device(s.listInboxes))
	m.HandleFunc("POST /api/inboxes", s.device(s.createInbox))
	m.HandleFunc("DELETE /api/inboxes/{id}", s.device(s.deleteInbox))
	m.HandleFunc("GET /api/inbox/items", s.device(s.inboxItems))
	m.HandleFunc("POST /api/inbox/ack", s.device(s.inboxAck))
	// Model gateway.
	m.HandleFunc("GET /v1/models", s.device(s.listModels))
	m.HandleFunc("POST /v1/chat/completions", s.device(s.gateway))
	m.HandleFunc("POST /v1/responses", s.device(s.gateway))
	// Public inbound deliveries.
	m.HandleFunc("POST /in/mail", s.inboundMail)
	m.HandleFunc("POST /in/{secret}", s.inboundHook)
}

// ServeHTTP applies the headers and body limits shared by every route.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	if s.cfg.secure() {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
		h.Set("Cache-Control", "no-store")
	}
	limit := int64(64 << 10)
	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/"):
		limit = 8 << 20
	case strings.HasPrefix(r.URL.Path, "/in/"):
		limit = maxInbound + 64<<10
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	s.mux.ServeHTTP(w, r)
}

// Run serves until ctx ends and sweeps expired rows every 10 minutes.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			if err := s.db.purge(ctx, s.cfg.retention()); err != nil && ctx.Err() == nil {
				slog.Warn("cloud: purge", "error", err)
			}
			s.lim.sweep()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	slog.Info("sous cloud listening", "addr", s.cfg.Listen, "public_url", s.cfg.PublicURL, "mail", s.cfg.Mail.Mode, "github", s.cfg.GitHub.ClientID != "", "models", len(s.models))
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shut)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fail answers in the OpenAI error shape, which the desktop's model
// adapters show verbatim: {"error": {"code", "type", "message"}}.
func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]any{"error": map[string]string{"code": code, "type": code, "message": msg}})
}

// oauthFail answers token-endpoint errors as RFC 8628 / RFC 6749 do.
func oauthFail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]string{"error": code, "error_description": msg})
}

func decodeJSON(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// sameOrigin rejects cross-site browser writes. Non-browser clients send
// no Origin and no Sec-Fetch-Site.
func (s *Server) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" && o != s.cfg.PublicURL {
		return false
	}
	return r.Header.Get("Sec-Fetch-Site") != "cross-site"
}
