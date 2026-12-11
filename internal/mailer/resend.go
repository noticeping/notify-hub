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

type ResendClient struct {
	baseURL string
	apiKey  string
	from    string
	to      string
	http    *http.Client
}

func NewResend(cfg config.WakeEmailConfig) *ResendClient {
	baseURL := strings.TrimRight(cfg.APIBaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.resend.com"
	}
	return &ResendClient{
		baseURL: baseURL,
		apiKey:  cfg.APIKey,
		from:    cfg.From,
		to:      cfg.To,
		http:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *ResendClient) redact(text string) string {
	if c.apiKey == "" {
		return text
	}
	return strings.ReplaceAll(text, c.apiKey, "[redacted]")
}

func (c *ResendClient) Send(ctx context.Context, subject, text string) (string, error) {
	payload, err := json.Marshal(struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		Text    string   `json:"text"`
	}{
		From:    c.from,
		To:      []string{c.to},
		Subject: subject,
		Text:    text,
	})
	if err != nil {
		return "", fmt.Errorf("resend encode failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/emails", bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("resend request failed: %s", c.redact(err.Error()))
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "notify-hub/1.3")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("resend send failed: %s", c.redact(err.Error()))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(c.redact(string(body)))
		return "", fmt.Errorf("resend API status %d: %s", resp.StatusCode, detail)
	}
	var parsed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &parsed)
	return parsed.ID, nil
}
