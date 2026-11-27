//go:build darwin && arm64 && cgo && sous_bot_live_test

package localrun

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

const liveCodexMaxUpstream = 10 // global hard cap across both role turns

var (
	liveCodexStarted atomic.Bool
	errLiveCodexCap  = errors.New("live Codex upstream request cap reached")
)

func init() { runLiveCodexQualification = qualifyLiveCodex }

func qualifyLiveCodex(t *testing.T) {
	t.Helper()
	if count := flag.Lookup("test.count"); count == nil || count.Value.String() != "1" || !liveCodexStarted.CompareAndSwap(false, true) {
		t.Fatal("live Codex qualification requires a single test execution (-count=1)")
	}
	cfg, model := liveCodexConfig(t)
	w := prepareBotCodexGuest(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	// No environment proxies, connection reuse, transparent replay, or redirects.
	tr := &http.Transport{DisableKeepAlives: true, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}
	defer tr.CloseIdleConnections()
	meter := &codexHTTPMeter{next: tr, abort: cancel}
	cfg.Client = &http.Client{Transport: meter, Timeout: 2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p, err := provider.New(cfg)
	if err != nil {
		t.Fatal("could not construct Hub qualification provider")
	}
	var total liveCodexReading
	defer func() {
		t.Logf("total: upstream attempts=%d, requests written=%d, usage=%+v", meter.calls.Load(), meter.written.Load(), total.Usage)
	}()
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		if !t.Run(string(role), func(t *testing.T) {
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal("could not open isolated qualification ledger")
			}
			defer st.Close()
			before := readLiveCodexLedger(t, st, role)
			calls, written := meter.calls.Load(), meter.written.Load()
			recorder := &codexUsageRecorder{Provider: p, abort: cancel}
			turnErr := supervisor.QualifyCodexTurn(ctx, eventlog.New(st, event.NewBus()), recorder, model, role, BotGuest{Workstation: w, BotID: string(role)}, meter.allowModel)
			after := readLiveCodexLedger(t, st, role) // independent of the turn's cancellation
			attempts := int(meter.calls.Load() - calls)
			actual := liveCodexReading{Reservations: attempts, Requests: int(meter.written.Load() - written), Usage: recorder.usage}
			total.add(actual.Usage)
			t.Logf("ledger before=%+v; after=%+v; delta=%+v; upstream=%+v; transport attempts=%d", before, after, after.minus(before), actual, attempts)
			if cause := context.Cause(ctx); cause != nil {
				t.Error(cause) // only fixed, value-free stage labels are passed to cancel
			}
			if turnErr != nil {
				t.Error(turnErr)
			}
			if after.minus(before) != actual || actual.Requests != attempts || actual.Requests == 0 || actual.Usage.InputTokens <= 0 || actual.Usage.OutputTokens <= 0 {
				t.Error("bot ledger does not match actual upstream request and token totals")
			}
		}) {
			return // no next role after a failure, no retries
		}
	}
}

func liveCodexConfig(t *testing.T) (provider.Config, string) {
	t.Helper()
	const keyEnv = "SOUS_TEST_BOT_MODEL_API_KEY"
	key := os.Getenv(keyEnv)
	// Remove the only supplied credential before any child process is built
	// or launched. The host provider retains it; the relay receives no key.
	t.Setenv(keyEnv, "")
	kind, model := os.Getenv("SOUS_TEST_BOT_MODEL_PROVIDER"), os.Getenv("SOUS_TEST_BOT_MODEL")
	base := os.Getenv("SOUS_TEST_BOT_MODEL_BASE_URL")
	u, err := url.Parse(base)
	if key == "" || strings.TrimSpace(model) == "" || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("live qualification requires a host-only API key, model, and HTTPS API base URL without credentials or query")
	}
	switch kind {
	case "openai-responses", "openai-chat", "anthropic-messages":
	default:
		t.Fatal("live qualification requires an explicit supported provider family")
	}
	return provider.Config{Name: "codex-qualification", Kind: kind, BaseURL: base, APIKey: key}, model
}

type codexHTTPMeter struct {
	next    http.RoundTripper
	abort   context.CancelCauseFunc
	calls   atomic.Int64
	written atomic.Int64
}

func (m *codexHTTPMeter) allowModel() bool {
	if m.calls.Load() < liveCodexMaxUpstream {
		return true
	}
	m.abort(errLiveCodexCap)
	return false
}

func (m *codexHTTPMeter) RoundTrip(r *http.Request) (*http.Response, error) {
	for {
		n := m.calls.Load()
		if n >= liveCodexMaxUpstream {
			m.abort(errLiveCodexCap)
			return nil, errLiveCodexCap // never forward request 11
		}
		if m.calls.CompareAndSwap(n, n+1) {
			break
		}
	}
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			m.written.Add(1)
		}
	}}
	return m.next.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
}

type qualificationTransportFunc func(*http.Request) (*http.Response, error)

func (f qualificationTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCodexQualificationCapsUpstreamAtTen(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	forwarded := 0
	m := &codexHTTPMeter{abort: cancel, next: qualificationTransportFunc(func(r *http.Request) (*http.Response, error) {
		forwarded++
		httptrace.ContextClientTrace(r.Context()).WroteRequest(httptrace.WroteRequestInfo{})
		return &http.Response{StatusCode: http.StatusOK}, nil
	})}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://qualification.invalid/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if !m.allowModel() {
			t.Fatalf("blocked attempt %d before the cap", i+1)
		}
		if _, err := m.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
	}
	if m.allowModel() || !errors.Is(context.Cause(ctx), errLiveCodexCap) {
		t.Fatal("request 11 did not abort before the Hub reservation")
	}
	if _, err := m.RoundTrip(req); !errors.Is(err, errLiveCodexCap) || forwarded != 10 || m.written.Load() != 10 {
		t.Fatalf("request 11 reached transport: forwards=%d, written=%d, err=%v", forwarded, m.written.Load(), err)
	}
}

type codexUsageRecorder struct {
	provider.Provider
	abort context.CancelCauseFunc
	usage provider.Usage // the leased executor serializes streams and drains on return
}

func (m *codexUsageRecorder) Stream(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	res, err := m.Provider.Stream(ctx, req, emit)
	m.usage.InputTokens += res.Usage.InputTokens
	m.usage.OutputTokens += res.Usage.OutputTokens
	m.usage.CachedTokens += res.Usage.CachedTokens
	if err != nil {
		// Never pass arbitrary upstream error bodies to the Guest or the test
		// log. Abort the whole qualification before Codex can retry the error.
		cause, _ := provider.FailureCause(err)
		m.abort(errors.New("qualification upstream failed: " + cause))
		return res, errors.New("qualification upstream failed")
	}
	return res, nil
}

type liveCodexReading struct {
	Reservations int
	Requests     int
	Usage        provider.Usage
}

func (v *liveCodexReading) add(u provider.Usage) {
	v.Usage.InputTokens += u.InputTokens
	v.Usage.OutputTokens += u.OutputTokens
	v.Usage.CachedTokens += u.CachedTokens
}

func (v liveCodexReading) minus(before liveCodexReading) liveCodexReading {
	return liveCodexReading{Reservations: v.Reservations - before.Reservations, Requests: v.Requests - before.Requests, Usage: provider.Usage{
		InputTokens: v.Usage.InputTokens - before.Usage.InputTokens, OutputTokens: v.Usage.OutputTokens - before.Usage.OutputTokens, CachedTokens: v.Usage.CachedTokens - before.Usage.CachedTokens,
	}}
}

func readLiveCodexLedger(t *testing.T, st *store.Store, role botchat.Role) liveCodexReading {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
	defer cancel()
	var v liveCodexReading
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_turn_steps WHERE tool='@model'`).Scan(&v.Reservations); err != nil {
		t.Fatal("could not count bot model reservations")
	}
	events, err := st.AuditEventsSince(ctx, 0, 1000)
	if err != nil {
		t.Fatal("could not read bot usage events")
	}
	for _, ev := range events {
		if ev.Type != event.UsageRecorded {
			continue
		}
		var u event.UsagePayload
		if ev.Decode(&u) != nil || u.Role != string(role) || u.BotID == "" || u.ConversationID == "" || u.TurnNo != 1 || u.RequestNo != v.Requests+1 {
			t.Fatal("invalid bot-attributed usage record")
		}
		v.Requests++
		v.add(provider.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CachedTokens: u.CachedTokens})
	}
	return v
}
