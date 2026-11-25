package acpagent

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
)

func TestDesktopProfileSaveRollbackAndCredentialScope(t *testing.T) {
	p := DesktopProfile{Home: t.TempDir()}
	if got := p.View(); got.Configured || got.KeySet || got.Notice != "" {
		t.Fatalf("fresh profile: %+v", got)
	}
	input := hub.LocalModelInput{Mode: "local", Kind: "openai-chat", Model: "fixture", BaseURL: "http://127.0.0.1:11434/v1"}
	prepare := func(in hub.LocalModelInput) hub.PreparedLocalModel {
		t.Helper()
		p, err := p.Prepare(in)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	save := func(p hub.PreparedLocalModel, success bool) {
		t.Helper()
		finish, err := p.Save()
		if err != nil {
			t.Fatal(err)
		}
		finish(success)
	}
	key := "test-token-not-in-yaml"
	input.APIKey = &key
	candidate := prepare(input)
	if _, err := os.Stat(p.path()); !os.IsNotExist(err) {
		t.Fatalf("preparing wrote the profile: %v", err)
	}
	save(candidate, true)
	original, err := os.ReadFile(p.path())
	if err != nil || bytes.Contains(original, []byte(key)) {
		t.Fatalf("saved config unreadable or contains a raw key: %v", err)
	}
	m, err := parseModel(bytes.NewReader(original))
	if err != nil || m.KeyRef == "" {
		t.Fatalf("saved key reference missing: %v", err)
	}
	if actual, err := p.key(m); err != nil || actual != key {
		t.Fatalf("failed to load stored key: %v", err)
	}
	if view := p.View(); !view.Configured || !view.KeySet || view.Model != input.Model || view.Mode != "local" {
		t.Fatalf("unexpected view: %+v", view)
	}

	input.Model = "other-model"
	input.APIKey = nil
	input.Mode = "" // new clients can update a legacy profile without supplying mode
	if updated := prepare(input); !updated.View.KeySet {
		t.Fatal("same service lost its credential")
	}
	rotation := "test-replacement"
	input.APIKey = &rotation
	save(prepare(input), false)
	after, err := os.ReadFile(p.path())
	keys, listErr := os.ReadDir(p.keys())
	if err != nil || listErr != nil || !bytes.Equal(after, original) || len(keys) != 1 || keys[0].Name() != m.KeyRef {
		t.Fatal("rollback didn't restore the profile and remove the unused key")
	}
	input.APIKey = nil
	input.BaseURL = "https://models.example.test/v1"
	changed := prepare(input)
	if changed.View.KeySet {
		t.Fatal("the old credential was reused for a new endpoint")
	}
	save(changed, true)
	if raw, err := os.ReadFile(p.path()); err != nil || bytes.Contains(raw, []byte("mode:")) {
		t.Fatalf("could not save new profile without a connection mode: %v", err)
	}
	if view := p.View(); !view.Configured || view.BaseURL != input.BaseURL || view.Mode != "remote" {
		t.Fatalf("could not reload non-loopback HTTPS endpoint: %+v", view)
	}
	if _, err := os.Stat(filepath.Join(p.keys(), m.KeyRef)); !os.IsNotExist(err) {
		t.Fatalf("obsolete stored key was not removed: %v", err)
	}
}

func TestDesktopAgentSlotMigrationAndRevision(t *testing.T) {
	p := DesktopProfile{Home: t.TempDir()}
	const legacy = "# Keep this note\nkind: openai-chat\nmodel: lead-fixture\nbase_url: http://localhost/v1\n"
	if err := os.WriteFile(p.path(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	old, err := parseModel(strings.NewReader(legacy))
	if err != nil {
		t.Fatal(err)
	}
	identity, err := fingerprint(old)
	if err != nil {
		t.Fatal(err)
	}
	first, _, ok := p.AgentHelperModel(identity)
	if !ok || !keyRefValid(first.SlotID) || first.SlotRevision != 1 {
		t.Fatalf("legacy profile did not retain its binding and obtain a slot: ok=%v, rev=%d", ok, first.SlotRevision)
	}
	migrated, err := os.ReadFile(p.path())
	if err != nil || !bytes.Contains(migrated, []byte("# Keep this note")) {
		t.Fatalf("migration did not preserve the comment: %v", err)
	}
	if again, _, ok := p.AgentHelperModel(identity); !ok || again.SlotID != first.SlotID || again.SlotRevision != 1 {
		t.Fatal("reading again changed the slot")
	}
	save := func(in hub.LocalModelInput, success bool) {
		t.Helper()
		candidate, err := p.Prepare(in)
		if err != nil {
			t.Fatal(err)
		}
		finish, err := candidate.Save()
		if err != nil {
			t.Fatal(err)
		}
		finish(success)
	}
	in := hub.LocalModelInput{Kind: old.Kind, Model: old.ID, BaseURL: old.BaseURL, HelperModel: "helper-fixture"}
	save(in, false)
	if raw, err := os.ReadFile(p.path()); err != nil || !bytes.Equal(raw, migrated) {
		t.Fatalf("rollback changed the migrated slot: %v", err)
	}
	save(in, true)
	if _, _, ok := p.AgentHelperModel(identity); ok {
		t.Fatal("old supervisor binding could load the new helper model")
	}
	lead, _, bound, ok, err := p.LeadModel()
	if err != nil || !ok || lead.SlotID != first.SlotID || lead.SlotRevision != 2 {
		t.Fatalf("helper model change did not advance the same slot: ok=%v, rev=%d, err=%v", ok, lead.SlotRevision, err)
	}
	if helper, _, ok := p.AgentHelperModel(bound); !ok || helper.ID != in.HelperModel || helper.SlotRevision != lead.SlotRevision {
		t.Fatal("helper did not resolve on the new exact slot revision")
	}
	save(in, true)
	if lead, _, _, ok, err := p.LeadModel(); err != nil || !ok || lead.SlotRevision != 2 {
		t.Fatalf("identical config advanced the slot: ok=%v, rev=%d, err=%v", ok, lead.SlotRevision, err)
	}
}

func TestDesktopProfileValidatesDestinationAndRejectsStaleFile(t *testing.T) {
	p := DesktopProfile{Home: t.TempDir()}
	input := hub.LocalModelInput{Mode: "local", Kind: "openai-chat", Model: "fixture"}
	for _, raw := range []string{"https://example.test/v1", "http://192.0.2.1/v1", "http://user:key@localhost/v1", "http://localhost/v1?key=secret"} {
		input.BaseURL = raw
		if _, err := p.Prepare(input); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("bad endpoint accepted or echoed: %v", err)
		}
	}
	input.Mode, input.BaseURL = "remote", "http://example.test/v1"
	if _, err := p.Prepare(input); err == nil {
		t.Fatal("accepted plaintext remote service")
	}
	input.Mode, input.BaseURL = "local", "http://localhost/v1"
	prepared, err := p.Prepare(input)
	if err != nil {
		t.Fatal(err)
	}
	const edited = "kind: openai-chat\nmodel: changed-elsewhere\nbase_url: http://localhost/v1\n"
	if err := os.WriteFile(p.path(), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepared.Save(); err == nil {
		t.Fatal("overwrote a concurrent edit")
	}
	if got, err := os.ReadFile(p.path()); err != nil || string(got) != edited {
		t.Fatalf("concurrent edit changed: %v", err)
	}
}

func TestModelClientDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	res, err := modelClient(server.URL).Post(server.URL, "text/plain", strings.NewReader("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusTemporaryRedirect || followed.Load() {
		t.Fatalf("redirect followed: %v, status %d", followed.Load(), res.StatusCode)
	}
}
