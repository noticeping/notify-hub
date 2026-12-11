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

func TestChannelSelectionAndFeishuConfig(t *testing.T) {
	feishuCfg, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","channel":"feishu","feishu":{"app_id":"cli_a","app_secret":"sec","allowed_chat_ids":["oc_1"],"allowed_open_ids":["ou_1"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if feishuCfg.Channel != "feishu" || feishuCfg.Feishu.APIBaseURL != "https://open.feishu.cn" {
		t.Fatalf("unexpected feishu config: %+v", feishuCfg)
	}

	autoFeishu, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","feishu":{"app_id":"cli_a","app_secret":"sec","allowed_chat_ids":["oc_1"]}}`))
	if err != nil || autoFeishu.Channel != "feishu" {
		t.Fatalf("auto feishu = %+v err=%v", autoFeishu, err)
	}

	autoNoop, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db"}`))
	if err != nil || autoNoop.Channel != "noop" {
		t.Fatalf("auto noop = %+v err=%v", autoNoop, err)
	}

	t.Run("env_override", func(t *testing.T) {
		t.Setenv("NOTIFY_HUB_CHANNEL", "feishu")
		t.Setenv("NOTIFY_HUB_FEISHU_APP_ID", "cli_env")
		t.Setenv("NOTIFY_HUB_FEISHU_APP_SECRET", "sec_env")
		envCfg, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","feishu":{"allowed_chat_ids":["oc_env"]}}`))
		if err != nil || envCfg.Channel != "feishu" || envCfg.Feishu.AppID != "cli_env" || envCfg.Feishu.AppSecret != "sec_env" {
			t.Fatalf("env feishu = %+v err=%v", envCfg, err)
		}
	})

	for _, invalid := range []string{
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","channel":"unknown"}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","channel":"feishu","feishu":{"app_id":"cli_a","allowed_chat_ids":["oc_1"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","channel":"feishu","feishu":{"app_id":"cli_a","app_secret":"sec"}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","channel":"telegram","telegram":{"allowed_chat_ids":[1]}}`,
	} {
		if _, err := Load(writeConfig(t, invalid)); err == nil {
			t.Fatalf("Load(%s) unexpectedly succeeded", invalid)
		}
	}
}

func TestMCPConfigDefaultsEnvAndValidation(t *testing.T) {
	disabledCfg, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db"}`))
	if err != nil {
		t.Fatal(err)
	}
	if disabledCfg.MCP.Enabled || disabledCfg.MCP.DefaultAgent != "muse" {
		t.Fatalf("unexpected mcp defaults: %+v", disabledCfg.MCP)
	}
	if _, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"enabled":true}}`)); err == nil {
		t.Fatal("expected error when mcp enabled without token")
	}
	t.Setenv("NOTIFY_HUB_MCP_TOKEN", "env-mcp-secret")
	enabledCfg, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"enabled":true,"default_agent":"custom"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !enabledCfg.MCP.Enabled || enabledCfg.MCP.Token != "env-mcp-secret" || enabledCfg.MCP.DefaultAgent != "custom" {
		t.Fatalf("unexpected enabled mcp config: %+v", enabledCfg.MCP)
	}
	if enabledCfg.MCP.WakeEmail.APIBaseURL != "https://api.resend.com" {
		t.Fatalf("unexpected wake_email default base url: %+v", enabledCfg.MCP.WakeEmail)
	}
	for _, invalid := range []string{
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"from":"a@b.de","to":"c@muse.ai"}}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"api_key":"re_1","from":"bad","to":"c@muse.ai"}}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"provider":"invalid"}}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"provider":"cloudflare_temp_email","api_key":"jwt_1","to":"c@muse.ai"}}}`,
	} {
		if _, err := Load(writeConfig(t, invalid)); err == nil {
			t.Fatalf("Load(%s) unexpectedly succeeded", invalid)
		}
	}
	t.Setenv("NOTIFY_HUB_RESEND_API_KEY", "re_env_key")
	wakeCfg, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"from":"bot@azhen.de","to":"me@muse.ai"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !wakeCfg.MCP.WakeEmail.Enabled || wakeCfg.MCP.WakeEmail.Provider != "resend" || wakeCfg.MCP.WakeEmail.APIKey != "re_env_key" || wakeCfg.MCP.WakeEmail.From != "bot@azhen.de" || wakeCfg.MCP.WakeEmail.To != "me@muse.ai" {
		t.Fatalf("unexpected wake_email config: %+v", wakeCfg.MCP.WakeEmail)
	}
	t.Setenv("NOTIFY_HUB_WAKE_EMAIL_API_KEY", "cf_jwt_env")
	t.Setenv("NOTIFY_HUB_WAKE_EMAIL_CUSTOM_AUTH", "site_pw")
	cfCfg, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"provider":"cloudflare_temp_email","api_base_url":"https://mail-api.example.com/","to":"me@muse.ai"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfCfg.MCP.WakeEmail.Provider != "cloudflare_temp_email" || cfCfg.MCP.WakeEmail.APIBaseURL != "https://mail-api.example.com" || cfCfg.MCP.WakeEmail.APIKey != "cf_jwt_env" || cfCfg.MCP.WakeEmail.CustomAuth != "site_pw" || cfCfg.MCP.WakeEmail.ReplyHint != "回复请通过飞书 NotifyHub 发给我。" {
		t.Fatalf("unexpected cf wake_email config: %+v", cfCfg.MCP.WakeEmail)
	}
}
