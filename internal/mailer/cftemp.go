package mailer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"notify-hub/internal/config"
)

type Sender interface {
	Send(ctx context.Context, subject, text string) (string, error)
}

func New(cfg config.WakeEmailConfig) Sender {
	if cfg.Provider == "cloudflare_temp_email" {
		return NewCFTempEmail(cfg)
	}
	return NewResend(cfg)
}

type CFTempEmailClient struct {
	endpoint   string
	jwt        string
	customAuth string
	to         string
	http       *http.Client
}

func NewCFTempEmail(cfg config.WakeEmailConfig) *CFTempEmailClient {
	endpoint := strings.TrimRight(cfg.APIBaseURL, "/")
	if !strings.HasSuffix(endpoint, "/api/send_mail") {
		endpoint += "/api/send_mail"
	}
	return &CFTempEmailClient{
		endpoint:   endpoint,
		jwt:        cfg.APIKey,
		customAuth: cfg.CustomAuth,
		to:         cfg.To,
		http:       &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *CFTempEmailClient) redact(text string) string {
	if c.jwt != "" {
		text = strings.ReplaceAll(text, c.jwt, "[redacted]")
	}
	if c.customAuth != "" {
		text = strings.ReplaceAll(text, c.customAuth, "[redacted]")
	}
	return text
}

func (c *CFTempEmailClient) Send(ctx context.Context, subject, text string) (string, error) {
	payload, err := json.Marshal(struct {
		FromName string `json:"from_name"`
		ToMail   string `json:"to_mail"`
		ToName   string `json:"to_name"`
		Subject  string `json:"subject"`
		Content  string `json:"content"`
		IsHTML   bool   `json:"is_html"`
	}{
		FromName: "NotifyHub",
		ToMail:   c.to,
		ToName:   "Muse",
		Subject:  subject,
		Content:  text,
		IsHTML:   false,
	})
	if err != nil {
		return "", fmt.Errorf("cloudflare_temp_email encode failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("cloudflare_temp_email request failed: %s", c.redact(err.Error()))
	}
	req.Header.Set("Authorization", "Bearer "+c.jwt)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "notify-hub/1.3")
	if c.customAuth != "" {
		req.Header.Set("x-custom-auth", c.customAuth)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("cloudflare_temp_email send failed: %s", c.redact(err.Error()))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(c.redact(string(body)))
		return "", fmt.Errorf("cloudflare_temp_email API status %d: %s", resp.StatusCode, detail)
	}
	var parsed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &parsed)
	return parsed.ID, nil
}
