package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDefaultsAndNormalizesProjects(t *testing.T) {
	project := t.TempDir()
	path := writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"local-test-token","db_path":"./data.db","projects":{"work":"`+project+`"},"telegram":{"bot_token":""},"codex":{}}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Codex.Binary != "codex" || cfg.Codex.DefaultSandbox != "workspace-write" || cfg.Codex.TimeoutSec != 1800 {
		t.Fatalf("unexpected codex defaults: %+v", cfg.Codex)
	}
	if cfg.Telegram.PollTimeoutSec != 30 || cfg.Telegram.APIBaseURL != "https://api.telegram.org" {
		t.Fatalf("unexpected telegram defaults: %+v", cfg.Telegram)
	}
	if cfg.Projects["work"] != project {
		t.Fatalf("project path = %q, want %q", cfg.Projects["work"], project)
	}
}

func TestLoadFastModeDefaultsServiceTier(t *testing.T) {
	path := writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"local-test-token","db_path":"./data.db","codex":{"fast_mode":true}}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Codex.FastMode || cfg.Codex.ServiceTier != "fast" {
		t.Fatalf("unexpected fast mode config: %+v", cfg.Codex)
	}
}

func TestLoadRejectsNonLoopbackAndUnknownProject(t *testing.T) {
	for _, value := range []string{
		`{"listen":"0.0.0.0:8787","api_token":"x","db_path":"x"}`,
		`{"listen":"127.0.0.1:0","api_token":"x","db_path":"x"}`,
		`{"listen":"127.0.0.1:8787","api_token":"x","db_path":"x","default_project":"missing"}`,
		`{"listen":"127.0.0.1:8787","api_token":"x","db_path":"x","codex":{"default_sandbox":"danger"}}`,
	} {
		if _, err := Load(writeConfig(t, value)); err == nil {
			t.Fatalf("Load(%s) unexpectedly succeeded", value)
		}
	}
}

func TestEnvironmentOverridesAndClientLoadSkipsProjects(t *testing.T) {
	path := writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"file-token","db_path":"./data.db","projects":{"gone":"/path/that/does/not/exist"}}`)
	t.Setenv("NOTIFY_HUB_LISTEN", "localhost:9000")
	t.Setenv("NOTIFY_HUB_API_TOKEN", "env-token")
	listen, token, err := LoadClientConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if listen != "localhost:9000" || token != "env-token" {
		t.Fatalf("got %q, %q", listen, token)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("full Load accepted missing project directory")
	}
}
