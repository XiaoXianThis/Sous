package main

import (
	"slices"
	"testing"
)

func TestLocalHubLaunchArgs(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		nativeAuth, debug, sandbox bool
		flags                      []string
	}{
		{name: "passkey"},
		{name: "native", nativeAuth: true, flags: []string{"--desktop-native-auth"}},
		{name: "debug", debug: true, flags: []string{"--desktop-debug-workspace"}},
		{name: "debug with sandbox", nativeAuth: true, debug: true, sandbox: true, flags: []string{"--desktop-native-auth", "--desktop-debug-workspace", "--desktop-sandbox-dispatch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &LocalHub{Home: "Sous Home", NativeAuth: tc.nativeAuth, Debug: tc.debug}
			want := append([]string{"hub", "--home", h.Home, "--web-dir", "Bundled Web", "--listen", "127.0.0.1:9100", "--agent", "lead", "--app-managed", "--desktop-agent-switch"}, tc.flags...)
			if got := h.launchArgs("Bundled Web", 9100, tc.sandbox); !slices.Equal(got, want) {
				t.Fatalf("launch args = %q; want %q", got, want)
			}
		})
	}
}

func TestLocalPage(t *testing.T) {
	for _, tc := range []struct{ name, record, want string }{
		{"existing", `{"origin":"http://localhost:8787","setup_url":""}`, "http://localhost:8787"},
		{"first run", `{"origin":"http://localhost:8787","setup_url":"http://localhost:8787/setup#token=one"}`, "http://localhost:8787/setup#token=one"},
		{"unexpected origin", `{"origin":"https://example.test"}`, ""},
		{"cross origin setup", `{"origin":"http://localhost:8787","setup_url":"http://localhost:9999/setup#token=one"}`, ""},
		{"query token", `{"origin":"http://localhost:8787","setup_url":"http://localhost:8787/setup?token=one"}`, ""},
		{"no token", `{"origin":"http://localhost:8787","setup_url":"http://localhost:8787/setup"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := localPage([]byte(tc.record), "http://localhost:8787")
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted unexpected URL %q", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q (%v); want %q", got, err, tc.want)
			}
		})
	}
}

func TestLocalHubStopSealsFutureEnsure(t *testing.T) {
	h := &LocalHub{}
	h.Stop()
	h.Stop()
	if err := h.Ensure(t.Context()); err == nil || err.Error() != "桌面正在退出" {
		t.Fatalf("shutdown allowed another Hub launch: %v", err)
	}
}
