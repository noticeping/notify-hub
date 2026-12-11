package mailer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"notify-hub/internal/config"
)

func TestResendClientSendAndRedactErrors(t *testing.T) {
	var gotAuth string
	var gotPayload struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		Text    string   `json:"text"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/emails" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"em_123"}`))
	}))
	defer server.Close()

	client := NewResend(config.WakeEmailConfig{
		Enabled:    true,
		APIBaseURL: server.URL,
		APIKey:     "re_super_secret_key",
		From:       "botsubscr@azhen.de",
		To:         "me@muse.ai",
	})
	id, err := client.Send(context.Background(), "[NotifyHub] m_1", "hello muse")
	if err != nil {
		t.Fatal(err)
	}
	if id != "em_123" || gotAuth != "Bearer re_super_secret_key" || gotPayload.From != "botsubscr@azhen.de" || len(gotPayload.To) != 1 || gotPayload.To[0] != "me@muse.ai" || gotPayload.Subject != "[NotifyHub] m_1" || gotPayload.Text != "hello muse" {
		t.Fatalf("unexpected send capture: id=%q auth=%q payload=%+v", id, gotAuth, gotPayload)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`invalid key re_super_secret_key`))
	}))
	defer errServer.Close()

	failClient := NewResend(config.WakeEmailConfig{
		Enabled:    true,
		APIBaseURL: errServer.URL,
		APIKey:     "re_super_secret_key",
		From:       "botsubscr@azhen.de",
		To:         "me@muse.ai",
	})
	_, err = failClient.Send(context.Background(), "sub", "body")
	if err == nil {
		t.Fatal("expected error on 403")
	}
	if strings.Contains(err.Error(), "re_super_secret_key") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected redacted error, got %q", err.Error())
	}
}
