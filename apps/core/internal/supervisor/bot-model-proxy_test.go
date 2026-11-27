package supervisor

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestBotModelProxySharesUsageShape(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "builtin", "go", "chat", "user", false, true, false)
	p := scriptedBot(func(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
		if req.Model != "test" {
			t.Fatalf("upstream model = %q", req.Model)
		}
		r := botText("answer")
		r.Model, r.Usage = "actual-model", provider.Usage{InputTokens: 19, OutputTokens: 6, CachedTokens: 8}
		return r, nil
	})
	opt := f.options(p, scriptedBotTools{})
	if !f.next(opt, f.p.ID) {
		t.Fatal("built-in turn did not run")
	}
	first := f.latest(f.p.ID)
	f.msg(f.qm, "external", "go", "chat", "user", false, true, false)
	s := New(opt)
	b, _, err := s.claimBotWork(t.Context(), f.q, store.BotTurn{})
	if err != nil || b.turn.TurnNo == 0 {
		t.Fatalf("claim turn: %+v %v", b.turn, err)
	}
	proxy := s.newBotModelProxy(t.Context(), b, p, "test", "")
	t.Cleanup(func() { proxy.cancel(nil) })
	out := proxy.Serve(t.Context(), "/v1/responses", []byte(`{"model":"guest-choice","input":"go"}`))
	if out.Status != http.StatusOK || out.Usage != (provider.Usage{InputTokens: 19, OutputTokens: 6, CachedTokens: 8}) {
		t.Fatalf("proxy: %+v", out)
	}
	got := proxyUsage(t, f)
	if len(got) != 2 {
		t.Fatalf("usage records = %+v", got)
	}
	for i, want := range []struct {
		id, conv string
		turn     int64
	}{{f.p.ID, f.pm.ID, first.TurnNo}, {f.q.ID, f.qm.ID, b.turn.TurnNo}} {
		expected := event.UsagePayload{Provider: "scripted", Model: "actual-model", Role: f.p.Kind,
			InputTokens: 19, OutputTokens: 6, CachedTokens: 8, BotID: want.id, ConversationID: want.conv, TurnNo: want.turn, RequestNo: 1}
		if got[i] != expected {
			t.Fatalf("usage %d = %+v, want %+v", i, got[i], expected)
		}
	}
}

func TestBotProxyLimitIsDurableAndLeavesInputUnprocessed(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "external", "go", "chat", "user", false, true, false)
	f.msg(f.qm, "other", "go", "chat", "user", false, true, false)
	calls := 0
	p := scriptedBot(func(_ context.Context, _ provider.Request, _ func(provider.Delta)) (provider.Response, error) {
		calls++
		if calls == 1 {
			return provider.Response{}, &provider.APIError{Status: http.StatusTooManyRequests}
		}
		return botText("answer"), nil
	})
	s := New(f.options(p, scriptedBotTools{}))
	ctx := t.Context()
	b, _, err := s.claimBotWork(ctx, f.p, store.BotTurn{})
	if err != nil || b.turn.TurnNo == 0 {
		t.Fatalf("claim turn: %+v %v", b.turn, err)
	}
	body := []byte(`{"input":"go"}`)
	proxy := s.newBotModelProxy(ctx, b, p, "test", "")
	if got := proxy.Serve(ctx, "/v1/models", nil).Status; got != http.StatusOK {
		t.Fatalf("model list: %d", got)
	}
	if got := proxy.Serve(ctx, "/v1/responses", []byte(`{`)).Status; got != http.StatusBadRequest {
		t.Fatalf("malformed request: %d", got)
	}
	if got := proxy.Serve(ctx, "/v1/responses", body).Status; got != http.StatusTooManyRequests {
		t.Fatalf("upstream rate limit: %d", got)
	}
	for i := 1; i < MaxSteps; i++ {
		if got := proxy.Serve(ctx, "/v1/responses", body).Status; got != http.StatusOK {
			t.Fatalf("request %d: %d", i, got)
		}
	}
	proxy.cancel(nil)
	// The next driver instance (after loss of its local state) still sees all
	// reservations, including the upstream 429, on the same Hub claim.
	s = New(f.options(p, scriptedBotTools{}))
	proxy = s.newBotModelProxy(ctx, b, p, "test", "")
	for range 2 {
		out := proxy.Serve(ctx, "/v1/responses", body)
		if out.Status != http.StatusTooManyRequests || !strings.Contains(string(out.Body), `"code":"model_limit"`) {
			t.Fatalf("limit response: %+v", out)
		}
	}
	cause := context.Cause(proxy.ctx)
	if calls != MaxSteps || !errors.Is(cause, errBotBudget) {
		t.Fatalf("limit: upstream requests %d, stop cause %v", calls, cause)
	}
	st, reason := botEndState(cause)
	if err := s.endBotTurn(ctx, b, st, reason, "", 0); err != nil {
		t.Fatal(err)
	}
	if got, r := f.latest(f.p.ID), f.receipt("external"); got.State != "blocked" || got.Reason != "model_limit" || r.ProcessedAt != 0 {
		t.Fatalf("limit turn %+v, receipt %+v", got, r)
	}
	other, _, err := s.claimBotWork(ctx, f.q, store.BotTurn{})
	if err != nil || other.turn.TurnNo == 0 {
		t.Fatalf("claim other turn: %+v %v", other.turn, err)
	}
	independent := s.newBotModelProxy(ctx, other, p, "test", "")
	defer independent.cancel(nil)
	if got := independent.Serve(ctx, "/v1/responses", body).Status; got != http.StatusOK {
		t.Fatalf("other bot blocked: %d", got)
	}
	got := proxyUsage(t, f)
	if len(got) != MaxSteps+1 || got[MaxSteps-1].RequestNo != MaxSteps || got[MaxSteps].RequestNo != 1 || got[MaxSteps].BotID != f.q.ID {
		t.Fatalf("usage count/ordering: %+v", got)
	}
}

func TestBotProxyRejectsRevokedTurnBeforeUpstream(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "revoked", "go", "chat", "user", false, true, false)
	p := scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
		t.Fatal("stale model lease reached upstream")
		return provider.Response{}, nil
	})
	s := New(f.options(p, scriptedBotTools{}))
	ctx := t.Context()
	b, _, err := s.claimBotWork(ctx, f.p, store.BotTurn{})
	if err != nil || b.turn.TurnNo == 0 {
		t.Fatalf("claim: %+v %v", b.turn, err)
	}
	proxy := s.newBotModelProxy(ctx, b, p, "test", "")
	defer proxy.cancel(nil)
	if err := s.endBotTurn(ctx, b, "blocked", "model_limit", "", 0); err != nil {
		t.Fatal(err)
	}
	out := proxy.Serve(ctx, "/v1/responses", []byte(`{"input":"go"}`))
	if out.Status != http.StatusConflict || !errors.Is(context.Cause(proxy.ctx), errBotStale) || len(proxyUsage(t, f)) != 0 {
		t.Fatalf("expired lease: response %+v, stop %v", out, context.Cause(proxy.ctx))
	}
	if _, err := f.st.BotTurnStep(ctx, b.conv.ID, b.turn.TurnNo, store.BotModelOrdinal); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired lease reserved quota: %v", err)
	}
}

func proxyUsage(t *testing.T, f *botFixture) []event.UsagePayload {
	t.Helper()
	evs, err := f.st.AuditEventsSince(t.Context(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var got []event.UsagePayload
	for _, e := range evs {
		if e.Type == event.UsageRecorded {
			var u event.UsagePayload
			if err := e.Decode(&u); err != nil {
				t.Fatal(err)
			}
			got = append(got, u)
		}
	}
	return got
}
