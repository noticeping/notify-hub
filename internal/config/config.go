package config

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	Listen         string            `json:"listen"`
	APIToken       string            `json:"api_token"`
	DBPath         string            `json:"db_path"`
	Channel        string            `json:"channel"`
	DefaultProject string            `json:"default_project"`
	Projects       map[string]string `json:"projects"`
	Telegram       TelegramConfig    `json:"telegram"`
	Feishu         FeishuConfig      `json:"feishu"`
	Codex          CodexConfig       `json:"codex"`
	MCP            MCPConfig         `json:"mcp"`
}

type TelegramConfig struct {
	BotToken       string  `json:"bot_token"`
	AllowedChatIDs []int64 `json:"allowed_chat_ids"`
	AllowedUserIDs []int64 `json:"allowed_user_ids"`
	PollTimeoutSec int     `json:"poll_timeout_sec"`
	APIBaseURL     string  `json:"api_base_url"`
}

type FeishuConfig struct {
	AppID          string   `json:"app_id"`
	AppSecret      string   `json:"app_secret"`
	AllowedChatIDs []string `json:"allowed_chat_ids"`
	AllowedOpenIDs []string `json:"allowed_open_ids"`
	APIBaseURL     string   `json:"api_base_url"`
}

type CodexConfig struct {
	Binary          string `json:"binary"`
	DefaultSandbox  string `json:"default_sandbox"`
	Profile         string `json:"profile"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort"`
	FastMode        bool   `json:"fast_mode"`
	ServiceTier     string `json:"service_tier"`
	TimeoutSec      int    `json:"timeout_sec"`
}

type WakeEmailConfig struct {
	Enabled    bool   `json:"enabled"`
	Provider   string `json:"provider"`
	APIBaseURL string `json:"api_base_url"`
	APIKey     string `json:"api_key"`
	CustomAuth string `json:"custom_auth"`
	From       string `json:"from"`
	To         string `json:"to"`
	ReplyHint  string `json:"reply_hint"`
}

type MCPConfig struct {
	Enabled      bool            `json:"enabled"`
	Token        string          `json:"token"`
	DefaultAgent string          `json:"default_agent"`
	WakeEmail    WakeEmailConfig `json:"wake_email"`
}

func read(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	for _, entry := range []struct {
		name   string
		target *string
	}{
		{"NOTIFY_HUB_API_TOKEN", &cfg.APIToken},
		{"NOTIFY_HUB_CHANNEL", &cfg.Channel},
		{"NOTIFY_HUB_TELEGRAM_BOT_TOKEN", &cfg.Telegram.BotToken},
		{"NOTIFY_HUB_FEISHU_APP_ID", &cfg.Feishu.AppID},
		{"NOTIFY_HUB_FEISHU_APP_SECRET", &cfg.Feishu.AppSecret},
		{"NOTIFY_HUB_MCP_TOKEN", &cfg.MCP.Token},
		{"NOTIFY_HUB_RESEND_API_KEY", &cfg.MCP.WakeEmail.APIKey},
		{"NOTIFY_HUB_WAKE_EMAIL_API_KEY", &cfg.MCP.WakeEmail.APIKey},
		{"NOTIFY_HUB_WAKE_EMAIL_CUSTOM_AUTH", &cfg.MCP.WakeEmail.CustomAuth},
		{"NOTIFY_HUB_LISTEN", &cfg.Listen},
		{"NOTIFY_HUB_DB_PATH", &cfg.DBPath},
	} {
		if value := os.Getenv(entry.name); value != "" {
			*entry.target = value
		}
	}
	return cfg, nil
}

func validateClient(cfg Config) error {
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen must be a loopback host:port")
	}
	switch host {
	case "127.0.0.1", "localhost", "::1":
	default:
		return fmt.Errorf("listen host must be 127.0.0.1, localhost or ::1")
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("listen port must be between 1 and 65535")
	}
	if cfg.APIToken == "" {
		return fmt.Errorf("api_token is required")
	}
	return nil
}

func LoadClientConfig(path string) (listen, token string, err error) {
	cfg, err := read(path)
	if err != nil {
		return "", "", err
	}
	if err := validateClient(cfg); err != nil {
		return "", "", err
	}
	return cfg.Listen, cfg.APIToken, nil
}

func Load(path string) (Config, error) {
	cfg, err := read(path)
	if err != nil {
		return Config{}, err
	}
	if err := validateClient(cfg); err != nil {
		return Config{}, err
	}
	if cfg.DBPath == "" {
		return Config{}, fmt.Errorf("db_path is required")
	}
	for name, dir := range cfg.Projects {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return Config{}, fmt.Errorf("project %q: %w", name, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return Config{}, fmt.Errorf("project %q: %w", name, err)
		}
		if !info.IsDir() {
			return Config{}, fmt.Errorf("project %q is not a directory", name)
		}
		cfg.Projects[name] = abs
	}
	if cfg.DefaultProject != "" {
		if _, ok := cfg.Projects[cfg.DefaultProject]; !ok {
			return Config{}, fmt.Errorf("default_project must exist in projects")
		}
	}
	if cfg.Codex.Binary == "" {
		cfg.Codex.Binary = "codex"
	}
	if cfg.Codex.DefaultSandbox == "" {
		cfg.Codex.DefaultSandbox = "workspace-write"
	}
	if cfg.Codex.FastMode && cfg.Codex.ServiceTier == "" {
		cfg.Codex.ServiceTier = "fast"
	}
	switch cfg.Codex.DefaultSandbox {
	case "workspace-write", "read-only":
	default:
		return Config{}, fmt.Errorf("codex.default_sandbox must be workspace-write or read-only")
	}
	if cfg.Codex.TimeoutSec == 0 {
		cfg.Codex.TimeoutSec = 1800
	}
	if cfg.Telegram.PollTimeoutSec == 0 {
		cfg.Telegram.PollTimeoutSec = 30
	}
	if cfg.Codex.TimeoutSec < 0 || cfg.Telegram.PollTimeoutSec < 0 {
		return Config{}, fmt.Errorf("timeouts must be positive")
	}
	if cfg.Telegram.APIBaseURL == "" {
		cfg.Telegram.APIBaseURL = "https://api.telegram.org"
	}
	if cfg.Feishu.APIBaseURL == "" {
		cfg.Feishu.APIBaseURL = "https://open.feishu.cn"
	}
	switch cfg.Channel {
	case "", "telegram", "feishu", "noop":
	default:
		return Config{}, fmt.Errorf("channel must be telegram, feishu or noop")
	}
	if cfg.Channel == "" {
		cfg.Channel = "noop"
		if cfg.Feishu.AppID != "" {
			cfg.Channel = "feishu"
		}
		if cfg.Telegram.BotToken != "" {
			cfg.Channel = "telegram"
		}
	}
	if cfg.Channel == "telegram" {
		if cfg.Telegram.BotToken == "" {
			return Config{}, fmt.Errorf("telegram.bot_token is required when channel is telegram")
		}
		if len(cfg.Telegram.AllowedChatIDs) == 0 {
			return Config{}, fmt.Errorf("telegram.allowed_chat_ids is required when channel is telegram")
		}
	}
	if cfg.Channel == "feishu" {
		if cfg.Feishu.AppID == "" || cfg.Feishu.AppSecret == "" {
			return Config{}, fmt.Errorf("feishu.app_id and feishu.app_secret are required when channel is feishu")
		}
		if len(cfg.Feishu.AllowedChatIDs) == 0 {
			return Config{}, fmt.Errorf("feishu.allowed_chat_ids is required when channel is feishu")
		}
	}
	cfg.MCP.DefaultAgent = strings.TrimSpace(cfg.MCP.DefaultAgent)
	if cfg.MCP.DefaultAgent == "" {
		cfg.MCP.DefaultAgent = "muse"
	}
	if cfg.MCP.Enabled && cfg.MCP.Token == "" {
		return Config{}, fmt.Errorf("mcp.token is required when mcp is enabled")
	}
	cfg.MCP.WakeEmail.Provider = strings.TrimSpace(cfg.MCP.WakeEmail.Provider)
	if cfg.MCP.WakeEmail.Provider == "" {
		cfg.MCP.WakeEmail.Provider = "resend"
	}
	switch cfg.MCP.WakeEmail.Provider {
	case "resend", "cloudflare_temp_email":
	default:
		return Config{}, fmt.Errorf("mcp.wake_email.provider must be resend or cloudflare_temp_email")
	}
	cfg.MCP.WakeEmail.APIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.MCP.WakeEmail.APIBaseURL), "/")
	if cfg.MCP.WakeEmail.APIBaseURL == "" && cfg.MCP.WakeEmail.Provider == "resend" {
		cfg.MCP.WakeEmail.APIBaseURL = "https://api.resend.com"
	}
	cfg.MCP.WakeEmail.From = strings.TrimSpace(cfg.MCP.WakeEmail.From)
	cfg.MCP.WakeEmail.To = strings.TrimSpace(cfg.MCP.WakeEmail.To)
	cfg.MCP.WakeEmail.ReplyHint = strings.TrimSpace(cfg.MCP.WakeEmail.ReplyHint)
	if cfg.MCP.WakeEmail.ReplyHint == "" {
		cfg.MCP.WakeEmail.ReplyHint = "回复请通过飞书 NotifyHub 发给我。"
	}
	if cfg.MCP.WakeEmail.Enabled {
		if cfg.MCP.WakeEmail.APIKey == "" {
			return Config{}, fmt.Errorf("mcp.wake_email.api_key is required when wake_email is enabled")
		}
		if !strings.Contains(cfg.MCP.WakeEmail.To, "@") {
			return Config{}, fmt.Errorf("mcp.wake_email.to must be a valid email address")
		}
		if cfg.MCP.WakeEmail.Provider == "resend" && !strings.Contains(cfg.MCP.WakeEmail.From, "@") {
			return Config{}, fmt.Errorf("mcp.wake_email.from must be a valid email address for resend")
		}
		if cfg.MCP.WakeEmail.Provider == "cloudflare_temp_email" && cfg.MCP.WakeEmail.APIBaseURL == "" {
			return Config{}, fmt.Errorf("mcp.wake_email.api_base_url is required for cloudflare_temp_email")
		}
	}
	return cfg, nil
}
