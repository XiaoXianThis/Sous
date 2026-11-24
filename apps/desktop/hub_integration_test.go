package main

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestManagedHubAutoLogin runs the real Hub (set SOUS_TEST_HUB=1 with the
// built sous on PATH and SOUS_WEB_DIR pointing at build/web): port fallback,
// the silent startup grant over the private pipe and its exchange for the
// WebView session.
func TestManagedHubAutoLogin(t *testing.T) {
	if os.Getenv("SOUS_TEST_HUB") != "1" {
		t.Skip("set SOUS_TEST_HUB=1 to run against a built sous")
	}
	if _, err := exec.LookPath("sous"); err != nil {
		t.Skip("sous not on PATH")
	}
	home := t.TempDir()
	prefs := openPrefs(home)
	if !portFree(defaultPort) {
		t.Log("8787 is busy: exercising the fallback port")
	}
	h := &LocalHub{Home: home, NativeAuth: true, Prefs: prefs}
	defer h.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	origin := h.Origin()
	if saved := prefs.get().Port; originFor(saved) != origin {
		t.Fatalf("port %d not persisted for %s", saved, origin)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	get := func(path string) int {
		resp, err := client.Get(origin + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := get("/api/v1/capabilities"); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request = %d", code)
	}
	d := &desktopWorkspace{hub: h, prefs: prefs}
	if err := d.allowAutoLogin(time.Now()); err != nil {
		t.Fatal(err)
	}
	var grant string
	if err := h.dispatch(ctx, sandboxPipeRequest{Action: "desktop-login", Outcome: "native"}, &grant); err != nil || len(grant) != 43 {
		t.Fatalf("grant %q: %v", grant, err)
	}
	redeem := func(origin string) int {
		req, _ := http.NewRequest("POST", h.Origin()+"/api/v1/auth/desktop", strings.NewReader(`{"grant":"`+grant+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := redeem("http://localhost:1"); code != http.StatusForbidden {
		t.Fatalf("cross-origin redeem = %d", code)
	}
	if code := redeem(origin); code != http.StatusOK {
		t.Fatalf("redeem = %d", code)
	}
	if code := redeem(origin); code != http.StatusForbidden {
		t.Fatalf("grant reused: %d", code)
	}
	if code := get("/api/v1/capabilities"); code != http.StatusOK {
		t.Fatalf("session request = %d", code)
	}
	// Model settings accept the desktop session without a fresh Touch ID.
	u, _ := url.Parse(origin)
	var csrf string
	for _, c := range jar.Cookies(u) {
		if strings.Contains(strings.ToLower(c.Name), "csrf") {
			csrf = c.Value
		}
	}
	req, _ := http.NewRequest("PUT", origin+"/api/v1/supervisor/model", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "reauth") {
		t.Fatalf("model settings asked for re-authentication: %d %s", resp.StatusCode, body)
	}
	t.Logf("hub %s: model settings PUT {} -> %d %s", origin, resp.StatusCode, strings.TrimSpace(string(body)))
}
