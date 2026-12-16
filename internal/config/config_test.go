package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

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
		t.Fatal("expected error when mcp enabled without clients")
	}
	if _, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"enabled":false,"token":"legacy"}}`)); err == nil {
		t.Fatal("expected error when legacy mcp.token is present")
	}
	if _, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"enabled":false,"token":""}}`)); err == nil {
		t.Fatal("expected error when empty legacy mcp.token key is present")
	}
	t.Run("reject_legacy_env", func(t *testing.T) {
		t.Setenv("NOTIFY_HUB_MCP_TOKEN", "env-mcp-secret")
		if _, err := Load(writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db"}`)); err == nil {
			t.Fatal("expected error when NOTIFY_HUB_MCP_TOKEN is set")
		}
	})

	tokA := shaHex("client-a-secret-token-value")
	tokB := shaHex("client-b-secret-token-value")
	tokAPI := shaHex("tok")

	enabledCfg, err := Load(writeConfig(t, `{
		"listen":"127.0.0.1:8787",
		"api_token":"tok",
		"db_path":"./data.db",
		"mcp":{
			"enabled":true,
			"default_agent":"custom",
			"allowed_hosts":["Notify.Example.COM","2001:DB8::1"],
			"allowed_origins":["HTTPS://Console.Example.COM:8443"],
			"clients":[
				{"id":"muse","token_sha256":"`+tokA+`","source":"muse","allow_source_sublabel":true,"agent":"muse","allow_reply":true,"allowed_tools":["notify_send","ask_create","ask_get","ask_cancel","inbox_pull","inbox_ack","hub_status"]},
				{"id":"worker-1","token_sha256":"`+tokB+`","source":"worker-1","allowed_tools":["notify_send"],"rate_limit_per_min":60,"rate_limit_burst":20,"max_pending_asks":3}
			]
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !enabledCfg.MCP.Enabled || enabledCfg.MCP.DefaultAgent != "custom" || len(enabledCfg.MCP.Clients) != 2 {
		t.Fatalf("unexpected enabled mcp config: %+v", enabledCfg.MCP)
	}
	if enabledCfg.MCP.AllowedHosts[0] != "notify.example.com" || enabledCfg.MCP.AllowedHosts[1] != "2001:db8::1" {
		t.Fatalf("allowed_hosts=%v", enabledCfg.MCP.AllowedHosts)
	}
	if enabledCfg.MCP.AllowedOrigins[0] != "https://console.example.com:8443" {
		t.Fatalf("allowed_origins=%v", enabledCfg.MCP.AllowedOrigins)
	}
	c0 := enabledCfg.MCP.Clients[0]
	if c0.RateLimitPerMin != DefaultMCPRateLimitPerMin || c0.RateLimitBurst != DefaultMCPRateLimitBurst || c0.MaxPendingAsks != DefaultMCPMaxPendingAsks {
		t.Fatalf("unexpected default quotas: %+v", c0)
	}
	if enabledCfg.MCP.WakeEmail.APIBaseURL != "https://api.resend.com" {
		t.Fatalf("unexpected wake_email default base url: %+v", enabledCfg.MCP.WakeEmail)
	}
	if !IsReservedMCPName("Task-Gate") || !IsReservedMCPName("AGY_123") || IsReservedMCPName("muse") {
		t.Fatal("unexpected IsReservedMCPName result")
	}

	badMCPPath := writeConfig(t, `{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"rate_limit_per_min":"bad-type"}]}}`)
	if listen, token, err := LoadClientConfig(badMCPPath); err != nil || listen != "127.0.0.1:8787" || token != "tok" {
		t.Fatalf("LoadClientConfig should ignore unrelated MCP decode errors: listen=%q token=%q err=%v", listen, token, err)
	}
	if _, err := Load(badMCPPath); err == nil {
		t.Fatal("Load should reject invalid MCP field type")
	}

	for _, invalid := range []string{
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"from":"a@b.de","to":"c@muse.ai"}}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"api_key":"re_1","from":"bad","to":"c@muse.ai"}}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"provider":"invalid"}}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"wake_email":{"enabled":true,"provider":"cloudflare_temp_email","api_key":"jwt_1","to":"c@muse.ai"}}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_hosts":["*.example.com"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_hosts":["example.com:443"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_hosts":["example.com."]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_hosts":["a.example.com","A.example.com"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_origins":["null"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_origins":["https://example.com/"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_origins":["https://example.com/path"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_origins":["ftp://example.com"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_origins":["https://example.com:0443"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"allowed_origins":["https://a.example.com","HTTPS://A.EXAMPLE.COM"]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"task-gate","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"agy_1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"Bad","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"not-hex","source":"c1","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokAPI + `","source":"c1","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"task-gate","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","agent":"agy_abc","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allow_reply":true,"allowed_tools":["notify_send"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":[]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["nope"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status","hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["inbox_pull"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["inbox_ack"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status"],"rate_limit_per_min":-1}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status"],"rate_limit_per_min":601}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status"],"rate_limit_burst":101}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"c1","allowed_tools":["hub_status"],"max_pending_asks":51}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"s1","allowed_tools":["hub_status"]},{"id":"c1","token_sha256":"` + tokB + `","source":"s2","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"s1","allowed_tools":["hub_status"]},{"id":"c2","token_sha256":"` + tokA + `","source":"s2","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"s1","allowed_tools":["hub_status"]},{"id":"c2","token_sha256":"` + tokB + `","source":"s1","allowed_tools":["hub_status"]}]}}`,
		`{"listen":"127.0.0.1:8787","api_token":"tok","db_path":"./data.db","mcp":{"clients":[{"id":"c1","token_sha256":"` + tokA + `","source":"s1","agent":"a1","allowed_tools":["hub_status"]},{"id":"c2","token_sha256":"` + tokB + `","source":"s2","agent":"a1","allowed_tools":["hub_status"]}]}}`,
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
