package main

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notify-hub/internal/api"
	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/hub"
	"notify-hub/internal/store"
)

func TestRunStatusSendAndAsk(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "cli.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	core := hub.New(config.Config{}, database, &channel.NoopChannel{})
	handler := api.NewServer(core, "cli-test-token")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listener unavailable: %v", err)
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	endpoint := "http://" + listener.Addr().String()
	args := []string{"--endpoint", endpoint, "--token", "cli-test-token"}
	if code := run(append([]string{"status"}, args...)); code != 0 {
		t.Fatalf("status exit code %d", code)
	}
	if code := run(append([]string{"send"}, append(args, "--title", "test", "--body", "sent")...)); code != 0 {
		t.Fatalf("send exit code %d", code)
	}
	if items, err := database.ListNotifications(10); err != nil || len(items) != 1 || items[0].Status != "sent" {
		t.Fatalf("notifications %+v err=%v", items, err)
	}
	result := make(chan int, 1)
	go func() {
		result <- run(append([]string{"ask"}, append(args, "--prompt", "approve?", "--options", "yes,no", "--timeout", "5s", "--json")...))
	}()
	var pending []store.Ask
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pending, err = database.ListPendingAsks()
		if err == nil && len(pending) == 1 && pending[0].ExternalMsgID != "" {
			break
		}
		time.Sleep(time.Millisecond * 5)
	}
	if len(pending) != 1 {
		t.Fatalf("pending asks %+v", pending)
	}
	if _, updated, err := core.ResolveAsk(context.Background(), pending[0].ID, "yes", "", "tester"); err != nil || !updated {
		t.Fatalf("resolve updated=%v err=%v", updated, err)
	}
	select {
	case code := <-result:
		if code != 0 {
			t.Fatalf("answered ask exit code %d", code)
		}
	case <-time.After(time.Second * 2):
		t.Fatal("ask command did not exit after answer")
	}
	if code := runWithStdin(append([]string{"send"}, append(args, "--title", "pipe", "--body", "-")...), strings.NewReader("from stdin\n")); code != 0 {
		t.Fatalf("piped send exit code %d", code)
	}
	if items, err := database.ListNotifications(10); err != nil || len(items) != 2 || items[0].Body != "from stdin" {
		t.Fatalf("piped notifications %+v err=%v", items, err)
	}
	if code := runWithStdin(append([]string{"ask"}, append(args, "--prompt", "-", "--timeout", "1s")...), strings.NewReader("stdin ask?\n")); code != 2 {
		t.Fatalf("piped timeout ask exit code %d", code)
	}
}

func TestBuildHTTPHandlerIsolatesMCPAndAPITokens(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "mcp-route.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	cfg := config.Config{
		APIToken: "local-api-token",
		MCP:      config.MCPConfig{Enabled: true, Token: "remote-mcp-token", DefaultAgent: "muse"},
	}
	core := hub.New(cfg, database, &channel.NoopChannel{})
	handler := buildHTTPHandler(core, cfg)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listener unavailable: %v", err)
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	base := "http://" + listener.Addr().String()

	// Local API token must NOT access /mcp
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer local-api-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("api token on /mcp status=%d, want 401", resp.StatusCode)
	}

	// Remote MCP token must NOT access /api/v1/status
	req, _ = http.NewRequest(http.MethodGet, base+"/api/v1/status", nil)
	req.Header.Set("Authorization", "Bearer remote-mcp-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("mcp token on /api/v1/status status=%d, want 401", resp.StatusCode)
	}

	// Remote MCP token works on /mcp
	req, _ = http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer remote-mcp-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mcp token on /mcp status=%d, want 200", resp.StatusCode)
	}
}
