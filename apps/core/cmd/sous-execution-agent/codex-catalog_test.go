package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/pelletier/go-toml/v2"
)

func TestCodexRelayCatalogMatchesConfiguredModel(t *testing.T) {
	a, ok := guestwork.AgentByID("codex")
	if !ok {
		t.Fatal("Codex not registered")
	}
	home := t.TempDir()
	for _, tc := range []struct{ configured, slug string }{{"", "sous"}, {"provider/custom-model", "provider/custom-model"}} {
		_, err := agentEnv(a, &guestwork.AgentRun{Home: home, Source: guestwork.SourceSous, Model: tc.configured}, "http://127.0.0.1:1234", "relay-fixture")
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Model    string `toml:"model"`
			Provider string `toml:"model_provider"`
			Catalog  string `toml:"model_catalog_json"`
		}
		raw, err := os.ReadFile(filepath.Join(home, ".codex-sous", "config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if err := toml.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Model != tc.slug || cfg.Provider != "sous" || cfg.Catalog != filepath.Join(home, ".codex-sous", "models.json") {
			t.Fatalf("unexpected Codex config: %+v", cfg)
		}
		raw, err = os.ReadFile(cfg.Catalog)
		if err != nil {
			t.Fatal(err)
		}
		var catalog struct {
			Models []struct {
				Slug              string   `json:"slug"`
				BaseInstructions  string   `json:"base_instructions"`
				ReasoningLevels   []string `json:"supported_reasoning_levels"`
				ExperimentalTools []string `json:"experimental_supported_tools"`
				ShellType         string   `json:"shell_type"`
				Truncation        struct {
					Mode  string `json:"mode"`
					Limit int    `json:"limit"`
				} `json:"truncation_policy"`
			} `json:"models"`
		}
		if err := json.Unmarshal(raw, &catalog); err != nil {
			t.Fatal(err)
		}
		if len(catalog.Models) != 1 {
			t.Fatalf("expected one Codex catalog entry, got %+v", catalog)
		}
		m := catalog.Models[0]
		if m.Slug != cfg.Model || m.BaseInstructions == "" || m.ReasoningLevels == nil || m.ExperimentalTools == nil ||
			m.ShellType != "unified_exec" || m.Truncation.Mode != "bytes" || m.Truncation.Limit != 10000 {
			t.Fatalf("incomplete Codex model metadata: %+v", m)
		}
	}
}
