package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	DefaultMCPRateLimitPerMin = 30
	MaxMCPRateLimitPerMin     = 600
	DefaultMCPRateLimitBurst  = 10
	MaxMCPRateLimitBurst      = 100
	DefaultMCPMaxPendingAsks  = 5
	MaxMCPMaxPendingAsks      = 50
)

var (
	mcpIdentPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	mcpSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	dnsLabelPattern  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	knownMCPTools    = []string{
		"notify_send",
		"ask_create",
		"ask_get",
		"ask_cancel",
		"inbox_pull",
		"inbox_ack",
		"hub_status",
	}
	reservedMCPNames = map[string]bool{
		"task-gate":   true,
		"notify-hub":  true,
		"antigravity": true,
		"bp-center":   true,
		"systemd":     true,
		"cli":         true,
		"codex":       true,
		"admin":       true,
		"system":      true,
		"root":        true,
		"local":       true,
		"internal":    true,
	}
)

func KnownMCPTools() []string {
	out := make([]string, len(knownMCPTools))
	copy(out, knownMCPTools)
	return out
}

func IsKnownMCPTool(name string) bool {
	for _, tool := range knownMCPTools {
		if tool == name {
			return true
		}
	}
	return false
}

func IsReservedMCPName(name string) bool {
	lower := strings.ToLower(name)
	return reservedMCPNames[lower] || strings.HasPrefix(lower, "agy_")
}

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

type MCPClientConfig struct {
	ID                  string   `json:"id"`
	TokenSHA256         string   `json:"token_sha256"`
	Source              string   `json:"source"`
	AllowSourceSublabel bool     `json:"allow_source_sublabel"`
	Agent               string   `json:"agent"`
	AllowReply          bool     `json:"allow_reply"`
	AllowedTools        []string `json:"allowed_tools"`
	RateLimitPerMin     int      `json:"rate_limit_per_min"`
	RateLimitBurst      int      `json:"rate_limit_burst"`
	MaxPendingAsks      int      `json:"max_pending_asks"`
}

type MCPConfig struct {
	Enabled        bool              `json:"enabled"`
	DefaultAgent   string            `json:"default_agent"`
	AllowedHosts   []string          `json:"allowed_hosts"`
	AllowedOrigins []string          `json:"allowed_origins"`
	Clients        []MCPClientConfig `json:"clients"`
	WakeEmail      WakeEmailConfig   `json:"wake_email"`
}

func read(path string) (Config, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, false, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, false, fmt.Errorf("decode config: %w", err)
	}
	var legacy struct {
		MCP struct {
			Token json.RawMessage `json:"token"`
		} `json:"mcp"`
	}
	_ = json.Unmarshal(data, &legacy)
	trimmedToken := bytes.TrimSpace(legacy.MCP.Token)
	hasLegacyMCPToken := len(trimmedToken) > 0 && !bytes.Equal(trimmedToken, []byte("null"))
	for _, entry := range []struct {
		name   string
		target *string
	}{
		{"NOTIFY_HUB_API_TOKEN", &cfg.APIToken},
		{"NOTIFY_HUB_CHANNEL", &cfg.Channel},
		{"NOTIFY_HUB_TELEGRAM_BOT_TOKEN", &cfg.Telegram.BotToken},
		{"NOTIFY_HUB_FEISHU_APP_ID", &cfg.Feishu.AppID},
		{"NOTIFY_HUB_FEISHU_APP_SECRET", &cfg.Feishu.AppSecret},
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
	return cfg, hasLegacyMCPToken, nil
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
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	var raw struct {
		Listen   string `json:"listen"`
		APIToken string `json:"api_token"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", "", fmt.Errorf("decode config: %w", err)
	}
	if value := os.Getenv("NOTIFY_HUB_LISTEN"); value != "" {
		raw.Listen = value
	}
	if value := os.Getenv("NOTIFY_HUB_API_TOKEN"); value != "" {
		raw.APIToken = value
	}
	if err := validateClient(Config{Listen: raw.Listen, APIToken: raw.APIToken}); err != nil {
		return "", "", err
	}
	return raw.Listen, raw.APIToken, nil
}

func Load(path string) (Config, error) {
	cfg, hasLegacyMCPToken, err := read(path)
	if err != nil {
		return Config{}, err
	}
	if hasLegacyMCPToken || os.Getenv("NOTIFY_HUB_MCP_TOKEN") != "" {
		return Config{}, fmt.Errorf("mcp.token and NOTIFY_HUB_MCP_TOKEN have been removed; migrate to mcp.clients with token_sha256")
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
	if err := validateMCP(&cfg.MCP, cfg.APIToken); err != nil {
		return Config{}, err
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

func validateMCP(m *MCPConfig, apiToken string) error {
	seenHosts := make(map[string]bool, len(m.AllowedHosts))
	for i, raw := range m.AllowedHosts {
		host, err := normalizeAllowedHost(raw)
		if err != nil {
			return fmt.Errorf("mcp.allowed_hosts[%d]: %w", i, err)
		}
		if seenHosts[host] {
			return fmt.Errorf("mcp.allowed_hosts contains duplicate host %q", host)
		}
		seenHosts[host] = true
		m.AllowedHosts[i] = host
	}
	seenOrigins := make(map[string]bool, len(m.AllowedOrigins))
	for i, raw := range m.AllowedOrigins {
		origin, err := normalizeAllowedOrigin(raw)
		if err != nil {
			return fmt.Errorf("mcp.allowed_origins[%d]: %w", i, err)
		}
		if seenOrigins[origin] {
			return fmt.Errorf("mcp.allowed_origins contains duplicate origin %q", origin)
		}
		seenOrigins[origin] = true
		m.AllowedOrigins[i] = origin
	}
	if m.Enabled && len(m.Clients) == 0 {
		return fmt.Errorf("mcp.clients must contain at least one client when mcp is enabled")
	}
	apiDigest := sha256.Sum256([]byte(apiToken))
	apiDigestHex := hex.EncodeToString(apiDigest[:])
	seenID := make(map[string]bool, len(m.Clients))
	seenToken := make(map[string]bool, len(m.Clients))
	seenSource := make(map[string]bool, len(m.Clients))
	seenAgent := make(map[string]bool, len(m.Clients))
	for i := range m.Clients {
		c := &m.Clients[i]
		if !mcpIdentPattern.MatchString(c.ID) || IsReservedMCPName(c.ID) {
			return fmt.Errorf("mcp.clients[%d].id is invalid or reserved", i)
		}
		if seenID[c.ID] {
			return fmt.Errorf("mcp.clients contains duplicate id %q", c.ID)
		}
		seenID[c.ID] = true
		if !mcpSHA256Pattern.MatchString(c.TokenSHA256) {
			return fmt.Errorf("mcp client %q token_sha256 must be 64 lowercase hex characters", c.ID)
		}
		if c.TokenSHA256 == apiDigestHex {
			return fmt.Errorf("mcp client %q token_sha256 must not reuse api_token", c.ID)
		}
		if seenToken[c.TokenSHA256] {
			return fmt.Errorf("mcp client %q token_sha256 duplicates another client", c.ID)
		}
		seenToken[c.TokenSHA256] = true
		if !mcpIdentPattern.MatchString(c.Source) || IsReservedMCPName(c.Source) {
			return fmt.Errorf("mcp client %q source is invalid or reserved", c.ID)
		}
		if seenSource[c.Source] {
			return fmt.Errorf("mcp client %q source %q duplicates another client", c.ID, c.Source)
		}
		seenSource[c.Source] = true
		if c.Agent != "" {
			if !mcpIdentPattern.MatchString(c.Agent) || IsReservedMCPName(c.Agent) {
				return fmt.Errorf("mcp client %q agent is invalid or reserved", c.ID)
			}
			if seenAgent[c.Agent] {
				return fmt.Errorf("mcp client %q agent %q duplicates another client", c.ID, c.Agent)
			}
			seenAgent[c.Agent] = true
		}
		if c.AllowReply && c.Agent == "" {
			return fmt.Errorf("mcp client %q allow_reply requires agent", c.ID)
		}
		if len(c.AllowedTools) == 0 {
			return fmt.Errorf("mcp client %q allowed_tools must not be empty", c.ID)
		}
		seenTool := make(map[string]bool, len(c.AllowedTools))
		for _, tool := range c.AllowedTools {
			if !IsKnownMCPTool(tool) {
				return fmt.Errorf("mcp client %q unknown tool %q", c.ID, tool)
			}
			if seenTool[tool] {
				return fmt.Errorf("mcp client %q duplicate tool %q", c.ID, tool)
			}
			if (tool == "inbox_pull" || tool == "inbox_ack") && c.Agent == "" {
				return fmt.Errorf("mcp client %q tool %q requires agent", c.ID, tool)
			}
			seenTool[tool] = true
		}
		if c.RateLimitPerMin == 0 {
			c.RateLimitPerMin = DefaultMCPRateLimitPerMin
		}
		if c.RateLimitPerMin < 0 || c.RateLimitPerMin > MaxMCPRateLimitPerMin {
			return fmt.Errorf("mcp client %q rate_limit_per_min must be between 1 and %d", c.ID, MaxMCPRateLimitPerMin)
		}
		if c.RateLimitBurst == 0 {
			c.RateLimitBurst = DefaultMCPRateLimitBurst
		}
		if c.RateLimitBurst < 0 || c.RateLimitBurst > MaxMCPRateLimitBurst {
			return fmt.Errorf("mcp client %q rate_limit_burst must be between 1 and %d", c.ID, MaxMCPRateLimitBurst)
		}
		if c.MaxPendingAsks == 0 {
			c.MaxPendingAsks = DefaultMCPMaxPendingAsks
		}
		if c.MaxPendingAsks < 0 || c.MaxPendingAsks > MaxMCPMaxPendingAsks {
			return fmt.Errorf("mcp client %q max_pending_asks must be between 1 and %d", c.ID, MaxMCPMaxPendingAsks)
		}
	}
	return nil
}

func normalizeAllowedHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	if host == "" || len(host) > 253 {
		return "", fmt.Errorf("must be a non-empty hostname or IP address")
	}
	if strings.ContainsAny(host, " \t\r\n/*[]@?#%") {
		return "", fmt.Errorf("must be a bare hostname or IP address without scheme, port or wildcard")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String(), nil
	}
	if strings.Contains(host, ":") || strings.HasSuffix(host, ".") {
		return "", fmt.Errorf("must be a bare hostname or IP address without port or trailing dot")
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabelPattern.MatchString(label) {
			return "", fmt.Errorf("invalid hostname %q", raw)
		}
	}
	return host, nil
}

func normalizeAllowedOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "null") || strings.Contains(trimmed, "*") || strings.HasSuffix(trimmed, "/") || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", fmt.Errorf("must be an exact http(s)://host[:port] origin")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid origin: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("origin scheme must be http or https")
	}
	if u.User != nil || u.Opaque != "" || u.Host == "" || strings.HasSuffix(u.Host, ":") || u.Path != "" || u.RawPath != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || u.RawFragment != "" {
		return "", fmt.Errorf("origin must not contain userinfo, path, query or fragment")
	}
	if _, err := normalizeAllowedHost(u.Hostname()); err != nil {
		return "", err
	}
	if port := u.Port(); port != "" {
		num, err := strconv.Atoi(port)
		if err != nil || num < 1 || num > 65535 || strconv.Itoa(num) != port {
			return "", fmt.Errorf("invalid origin port")
		}
	}
	return scheme + "://" + strings.ToLower(u.Host), nil
}
