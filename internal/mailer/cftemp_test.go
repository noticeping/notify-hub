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

func TestCFTempEmailSendHeadersEndpointAndRedaction(t *testing.T) {
	var gotAuth, gotCustom, gotPath string
	var gotBody struct {
		FromName string `json:"from_name"`
		ToMail   string `json:"to_mail"`
		ToName   string `json:"to_name"`
		Subject  string `json:"subject"`
		Content  string `json:"content"`
		IsHTML   bool   `json:"is_html"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("x-custom-auth")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"cf_1"}`))
	}))
	defer server.Close()

	sender := New(config.WakeEmailConfig{
		Enabled:    true,
		Provider:   "cloudflare_temp_email",
		APIBaseURL: server.URL,
		APIKey:     "jwt_secret_token",
		CustomAuth: "site_custom_pass",
		To:         "me@muse.ai",
	})
	id, err := sender.Send(context.Background(), "[NotifyHub] m_1", "hello from feishu")
	if err != nil {
		t.Fatal(err)
	}
	if id != "cf_1" || gotPath != "/api/send_mail" || gotAuth != "Bearer jwt_secret_token" || gotCustom != "site_custom_pass" {
		t.Fatalf("capture id=%q path=%q auth=%q custom=%q", id, gotPath, gotAuth, gotCustom)
	}
	if gotBody.FromName != "" || gotBody.ToMail != "me@muse.ai" || gotBody.ToName != "" || gotBody.Subject != "[NotifyHub] m_1" || gotBody.Content != "hello from feishu" || gotBody.IsHTML {
		t.Fatalf("unexpected payload: %+v", gotBody)
	}

	// Explicit /api/send_mail suffix should not be duplicated
	gotPath = ""
	direct := NewCFTempEmail(config.WakeEmailConfig{
		APIBaseURL: server.URL + "/api/send_mail",
		APIKey:     "jwt_secret_token",
		To:         "me@muse.ai",
	})
	if _, err := direct.Send(context.Background(), "s", "b"); err != nil || gotPath != "/api/send_mail" {
		t.Fatalf("direct path=%q err=%v", gotPath, err)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad jwt_secret_token and site_custom_pass"))
	}))
	defer errServer.Close()

	failClient := NewCFTempEmail(config.WakeEmailConfig{
		APIBaseURL: errServer.URL,
		APIKey:     "jwt_secret_token",
		CustomAuth: "site_custom_pass",
		To:         "me@muse.ai",
	})
	_, err = failClient.Send(context.Background(), "s", "b")
	if err == nil {
		t.Fatal("expected error on 401")
	}
	if strings.Contains(err.Error(), "jwt_secret_token") || strings.Contains(err.Error(), "site_custom_pass") {
		t.Fatalf("secrets leaked in error: %q", err.Error())
	}
}
