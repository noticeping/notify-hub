package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/hub"
	"notify-hub/internal/store"
)

func TestServerAuthNotificationsAndAsks(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	core := hub.New(config.Config{}, database, &channel.NoopChannel{})
	handler := NewServer(core, "test-token")
	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if health.Code != http.StatusOK {
		t.Fatalf("health status %d", health.Code)
	}
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status %d", unauthorized.Code)
	}
	missingPrefixReq := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	missingPrefixReq.Header.Set("Authorization", "test-token")
	missingPrefix := httptest.NewRecorder()
	handler.ServeHTTP(missingPrefix, missingPrefixReq)
	if missingPrefix.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer prefix status %d", missingPrefix.Code)
	}
	post := func(path, body string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response.Result()
	}
	resp := post("/api/v1/notifications", `{"title":"build","body":"passed"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("notification status %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = post("/api/v1/asks", `{"prompt":"review?","options":["yes"],"wait":false}`)
	var ask store.Ask
	if err := json.NewDecoder(resp.Body).Decode(&ask); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || ask.ID == "" || ask.Status != "pending" {
		t.Fatalf("ask response status=%d value=%+v", resp.StatusCode, ask)
	}
	resp = post("/api/v1/asks/"+ask.ID+"/cancel", "{}")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel status %d", resp.StatusCode)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/asks/"+ask.ID, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	get := httptest.NewRecorder()
	handler.ServeHTTP(get, req)
	if get.Code != http.StatusOK {
		t.Fatalf("get ask status %d", get.Code)
	}
}
