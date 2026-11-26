//go:build cgo && darwin && arm64

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

const maxQualificationRequests = 20

type qualificationRelay func(context.Context, guestwork.ModelInput) guestwork.ModelOutput

func unixMillisInTenMinutes() string {
	return strconv.FormatInt(time.Now().Add(10*time.Minute).UnixMilli(), 10)
}

func fixtureModelRelay(_ context.Context, input guestwork.ModelInput) guestwork.ModelOutput {
	if input.Path == "/v1/messages" && input.Body == `{"model":"`+fixtureRelay+`"}` {
		return guestwork.ModelOutput{Status: 200, Type: "application/json", Body: `{"ok":true}`}
	}
	return guestwork.ModelOutput{Status: 400, Type: "application/json", Body: `{"error":"unexpected fixture request"}`}
}

func configuredQualificationRelay(t *testing.T, adapter string) (qualificationRelay, string) {
	t.Helper()
	a, _ := guestwork.AgentByID(adapter)
	if a.Wire == "" {
		t.Fatal("adapter has no Sous model wire")
	}
	prefix := "SOUS_TEST_P3_" + strings.ToUpper(adapter) + "_"
	base, err := url.Parse(os.Getenv(prefix + "BASE_URL"))
	if err != nil || !validQualificationEndpoint(base) {
		t.Fatalf("set %sBASE_URL to an API base ending before or at /v1 (HTTPS or local loopback HTTP)", prefix)
	}
	key, model := os.Getenv(prefix+"API_KEY"), os.Getenv(prefix+"MODEL")
	if !guestwork.ValidKey(key) || model == "" || len(model) > 200 || strings.ContainsAny(model, "\"\\\n\r") {
		t.Fatalf("set %sAPI_KEY and %sMODEL for the authorized provider", prefix, prefix)
	}
	// These credentials are host-only. Do not follow redirects, inherit proxy
	// configuration, dump requests, or copy authorization into Guest frames.
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true, // prevent automatic retries on reused connections
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 80 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var requests, forwarded atomic.Int32
	t.Cleanup(func() { t.Logf("upstream HTTP requests written: %d", forwarded.Load()) })
	relay := func(ctx context.Context, r guestwork.ModelInput) guestwork.ModelOutput {
		if !relayPath(a.Wire, r.Path) {
			return guestwork.ModelOutput{Status: 400, Type: "application/json", Body: `{"error":"invalid qualification route"}`}
		}
		if requests.Add(1) > maxQualificationRequests {
			return guestwork.ModelOutput{Status: 429, Type: "application/json", Body: `{"error":"qualification call budget exhausted"}`}
		}
		failed := guestwork.ModelOutput{Status: 502, Type: "application/json", Body: `{"error":"qualification upstream failed"}`}
		u := *base
		u.Path = strings.TrimSuffix(strings.TrimRight(base.Path, "/"), "/v1") + r.Path
		u.RawPath = ""
		method := http.MethodPost
		if r.Path == "/v1/models" {
			method = http.MethodGet
		}
		trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				forwarded.Add(1)
			}
		}}
		ctx = httptrace.WithClientTrace(ctx, trace)
		req, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(r.Body))
		if err != nil {
			return failed
		}
		req.Header.Set("Content-Type", "application/json")
		if adapter == "claude" {
			req.Header.Set("x-api-key", key)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		if err != nil {
			return failed
		}
		defer resp.Body.Close()
		const max = guestwork.MaxSessionFrame / 8 // leave room for JSON escaping
		body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
		contentType := resp.Header.Get("Content-Type")
		if err != nil || len(body) > max || len(contentType) > 128 || strings.Contains(contentType, key) || strings.Contains(string(body), key) {
			return failed
		}
		return guestwork.ModelOutput{Status: resp.StatusCode, Type: contentType, Body: string(body)}
	}
	return relay, model
}

func validQualificationEndpoint(u *url.URL) bool {
	if u == nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.RawPath != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "http" && ip != nil && ip.IsLoopback()
}

func TestQualificationRelayKeepsCredentialsHostSideAndBoundsCalls(t *testing.T) {
	const key = "fixture-qualification-not-a-real-key"
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := attempts.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/provider/v1/messages" || r.Header.Get("x-api-key") != key || r.Header.Get("anthropic-version") == "" {
			t.Error("relay did not send the bound provider request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if attempt == 1 {
			http.Redirect(w, r, "/must-not-follow", http.StatusTemporaryRedirect)
			return
		}
		if attempt == 2 {
			_, _ = io.WriteString(w, key)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: ok\n\n")
	}))
	defer srv.Close()
	t.Setenv("SOUS_TEST_P3_CLAUDE_BASE_URL", srv.URL+"/provider/v1/")
	t.Setenv("SOUS_TEST_P3_CLAUDE_API_KEY", key)
	t.Setenv("SOUS_TEST_P3_CLAUDE_MODEL", "fixture")
	relay, model := configuredQualificationRelay(t, "claude")
	if model != "fixture" {
		t.Fatal("wrong model")
	}
	input := guestwork.ModelInput{Path: "/v1/messages", Body: `{}`}
	if got := relay(t.Context(), input); got.Status != http.StatusTemporaryRedirect || attempts.Load() != 1 {
		t.Fatal("relay followed a redirect")
	}
	if got := relay(t.Context(), input); got.Status != http.StatusBadGateway || strings.Contains(got.Body, key) {
		t.Fatal("relay passed a reflected credential to the Guest")
	}
	for range maxQualificationRequests - 2 {
		if got := relay(t.Context(), input); got.Status != 200 || got.Type != "text/event-stream" || got.Body != "data: ok\n\n" {
			t.Fatal("relay did not preserve the provider response")
		}
	}
	if got := relay(t.Context(), input); got.Status != http.StatusTooManyRequests || attempts.Load() != maxQualificationRequests {
		t.Fatal("relay exceeded the qualification request budget")
	}
}
