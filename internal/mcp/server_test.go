package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/hub"
	"notify-hub/internal/store"

	_ "modernc.org/sqlite"
)

const (
	museToken    = "muse-secret-token-value-123456"
	workerToken  = "worker-secret-token-value-1234"
	cancelToken  = "cancel-secret-token-value-1234"
	limitedToken = "limited-secret-token-value-123"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type testChannel struct {
	mu         sync.Mutex
	msgID      string
	emptyMsgID bool
	sendErr    error
	sent       []channel.OutboundMessage
	edits      []channel.OutboundMessage
	seq        int
}

func (*testChannel) Name() string          { return "feishu" }
func (*testChannel) DefaultChatID() string { return "oc_secret_chat" }
func (c *testChannel) Send(_ context.Context, m channel.OutboundMessage) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, m)
	if c.sendErr != nil {
		return "", c.sendErr
	}
	if c.emptyMsgID {
		return "", nil
	}
	if c.msgID != "" {
		return c.msgID, nil
	}
	c.seq++
	return "om_secret_" + string(rune('a'+c.seq)), nil
}
func (c *testChannel) Edit(_ context.Context, _, _ string, m channel.OutboundMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.edits = append(c.edits, m)
	return nil
}
func (*testChannel) SendDocument(context.Context, channel.Document) (string, error) { return "", nil }
func (*testChannel) AnswerCallback(context.Context, string, string) error           { return nil }
func (*testChannel) Start(context.Context, func(channel.InboundEvent)) error        { return nil }

func setupMCP(t *testing.T, ch channel.Channel) (*hub.Hub, *store.Store, string, http.Handler) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "mcp.db")
	database, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if ch == nil {
		ch = &channel.NoopChannel{}
	}
	mcpCfg := config.MCPConfig{
		Enabled:        true,
		DefaultAgent:   "muse",
		AllowedHosts:   []string{"notify.example.com"},
		AllowedOrigins: []string{"https://console.example.com"},
		Clients: []config.MCPClientConfig{
			{
				ID:                  "muse",
				TokenSHA256:         sha256Hex(museToken),
				Source:              "muse",
				AllowSourceSublabel: true,
				Agent:               "muse",
				AllowReply:          true,
				AllowedTools:        config.KnownMCPTools(),
				RateLimitPerMin:     60,
				RateLimitBurst:      20,
				MaxPendingAsks:      3,
			},
			{
				ID:              "worker",
				TokenSHA256:     sha256Hex(workerToken),
				Source:          "worker",
				AllowedTools:    []string{"notify_send", "ask_create", "ask_get", "ask_cancel", "hub_status"},
				RateLimitPerMin: 60,
				RateLimitBurst:  20,
				MaxPendingAsks:  2,
			},
			{
				ID:              "limited",
				TokenSHA256:     sha256Hex(limitedToken),
				Source:          "limited",
				AllowedTools:    []string{"notify_send"},
				RateLimitPerMin: 2,
				RateLimitBurst:  2,
			},
			{
				ID:           "canceler",
				TokenSHA256:  sha256Hex(cancelToken),
				Source:       "canceler",
				AllowedTools: []string{"ask_create", "ask_cancel"},
			},
		},
	}
	core := hub.New(config.Config{
		DefaultProject: "secret-project",
		Projects:       map[string]string{"secret-project": "/private/secret/path"},
		MCP:            mcpCfg,
	}, database, ch)
	handler, err := NewServer(core, mcpCfg)
	if err != nil {
		t.Fatal(err)
	}
	return core, database, dbPath, handler
}

func doRPC(t *testing.T, handler http.Handler, method, host, origin, token, sessionID, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:8787/mcp", strings.NewReader(body))
	if host != "" {
		req.Host = host
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func postRPC(t *testing.T, handler http.Handler, token, sessionID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doRPC(t, handler, http.MethodPost, "127.0.0.1:8787", "", token, sessionID, "application/json", body)
}

func decodeToolText(t *testing.T, rec *httptest.ResponseRecorder) (string, bool) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp rpcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rpc: %v body=%s", err, rec.Body.String())
	}
	if resp.Error != nil {
		t.Fatalf("unexpected rpc error: %+v", resp.Error)
	}
	var result callToolResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("decode tool result: %v", err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("unexpected tool content: %+v", result)
	}
	return result.Content[0].Text, result.IsError
}

func TestMCPHTTPBoundariesAuthAndHandshake(t *testing.T) {
	_, _, _, handler := setupMCP(t, nil)

	for _, badHost := range []string{"evil.example.com", "localhost.:8787", "127.0.0.1:08787", "example.com"} {
		rec := doRPC(t, handler, http.MethodPost, badHost, "", museToken, "", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("host=%q status=%d want 403", badHost, rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing security headers on %q: %+v", badHost, rec.Header())
		}
	}
	for _, goodHost := range []string{"127.0.0.1:8787", "localhost:8787", "[::1]:8787", "[::1]", "NOTIFY.EXAMPLE.COM:443"} {
		rec := doRPC(t, handler, http.MethodPost, goodHost, "", museToken, "", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("good host=%q status=%d body=%s", goodHost, rec.Code, rec.Body.String())
		}
	}

	if rec := doRPC(t, handler, http.MethodPost, "127.0.0.1:8787", "https://evil.example.com", museToken, "", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("bad origin status=%d", rec.Code)
	}
	if rec := doRPC(t, handler, http.MethodPost, "127.0.0.1:8787", "https://console.example.com", museToken, "", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusOK {
		t.Fatalf("allowed origin status=%d", rec.Code)
	}

	dupAuth := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	dupAuth.Header.Add("Authorization", "Bearer "+museToken)
	dupAuth.Header.Add("Authorization", "Bearer "+workerToken)
	dupAuth.Header.Set("Content-Type", "application/json")
	dupRec := httptest.NewRecorder()
	handler.ServeHTTP(dupRec, dupAuth)
	if dupRec.Code != http.StatusUnauthorized || dupRec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("dup auth status=%d", dupRec.Code)
	}

	if rec := postRPC(t, handler, "", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauth status=%d", rec.Code)
	}
	if rec := postRPC(t, handler, "wrong-token", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status=%d", rec.Code)
	}

	badProto := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8787/mcp", nil)
	badProto.Header.Set("Authorization", "Bearer "+museToken)
	badProto.Header.Set("MCP-Protocol-Version", "2099-01-01")
	badProtoRec := httptest.NewRecorder()
	handler.ServeHTTP(badProtoRec, badProto)
	if badProtoRec.Code != http.StatusBadRequest {
		t.Fatalf("bad protocol header on DELETE status=%d", badProtoRec.Code)
	}
	getBadProto := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/mcp", nil)
	getBadProto.Header.Set("Authorization", "Bearer "+museToken)
	getBadProto.Header.Set("MCP-Protocol-Version", "2099-01-01")
	getBadProtoRec := httptest.NewRecorder()
	handler.ServeHTTP(getBadProtoRec, getBadProto)
	if getBadProtoRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET with bad protocol header status=%d want 405", getBadProtoRec.Code)
	}

	if rec := doRPC(t, handler, http.MethodGet, "127.0.0.1:8787", "", museToken, "", "", ""); rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Header().Get("Allow"), "POST") {
		t.Fatalf("GET status=%d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	if rec := doRPC(t, handler, http.MethodPost, "127.0.0.1:8787", "", museToken, "", "text/plain", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("bad content-type status=%d", rec.Code)
	}
	if rec := doRPC(t, handler, http.MethodPost, "127.0.0.1:8787", "", museToken, "", "application/json; charset=latin1", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("bad charset status=%d", rec.Code)
	}
	if rec := doRPC(t, handler, http.MethodPost, "127.0.0.1:8787", "", museToken, "", "application/json; charset=utf-8", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusOK {
		t.Fatalf("utf-8 content-type status=%d", rec.Code)
	}

	initRec := postRPC(t, handler, museToken, "forged-session", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"test","version":"1.0"},"extra":{"nested":true}}}`)
	sessionID := initRec.Header().Get("Mcp-Session-Id")
	if initRec.Code != http.StatusOK || sessionID == "forged-session" || !strings.HasPrefix(sessionID, "mcp_") || len(sessionID) != 36 {
		t.Fatalf("init status=%d session=%q body=%s", initRec.Code, sessionID, initRec.Body.String())
	}
	if !strings.Contains(initRec.Body.String(), `"2025-06-18"`) || !strings.Contains(initRec.Body.String(), `"1.4.0"`) || strings.Contains(initRec.Body.String(), "io.taskgate/profile") {
		t.Fatalf("init body=%s", initRec.Body.String())
	}

	notifRec := postRPC(t, handler, museToken, "forged-session", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if notifRec.Code != http.StatusAccepted || notifRec.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("notif status=%d session=%q", notifRec.Code, notifRec.Header().Get("Mcp-Session-Id"))
	}

	if rec := doRPC(t, handler, http.MethodDelete, "127.0.0.1:8787", "", museToken, "", "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status=%d", rec.Code)
	}
}

func TestMCPStrictJSONAndToolCatalog(t *testing.T) {
	_, db, _, handler := setupMCP(t, nil)

	for _, bad := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","\u006dethod":"ping"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":true,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"Method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","extra":1}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":null}`,
		string([]byte{0xff, 0xfe}),
		strings.Repeat(`{"a":`, 20) + `1` + strings.Repeat(`}`, 20),
	} {
		rec := postRPC(t, handler, museToken, "", bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %q, got %d body=%s", bad, rec.Code, rec.Body.String())
		}
	}

	for _, badCall := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"Name":"hub_status"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hub_status","arguments":null}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hub_status","arguments":[]}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hub_status","_meta":"bad"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hub_status","extra":1}}`,
	} {
		rec := postRPC(t, handler, museToken, "", badCall)
		var resp rpcResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("expected -32602 for %s, got %s", badCall, rec.Body.String())
		}
	}

	for _, badArgs := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notify_send","arguments":{"Title":"hi"}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"hi","allow_reply":null}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"inbox_pull","arguments":{"limit":null}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hub_status","arguments":{"unknown":1}}}`,
	} {
		_, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", badArgs))
		if !isErr {
			t.Fatalf("expected tool error for %s", badArgs)
		}
	}

	metaRec := postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":"req-1","method":"tools/call","params":{"name":"hub_status","_meta":{"progressToken":"p1"}}}`)
	if text, isErr := decodeToolText(t, metaRec); isErr || !strings.Contains(text, `"client_id":"muse"`) {
		t.Fatalf("valid _meta failed: isErr=%v text=%s", isErr, text)
	}

	notifCall := postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"notify_send","arguments":{"title":"must-not-send"}}}`)
	if notifCall.Code != http.StatusAccepted {
		t.Fatalf("notification tools/call status=%d", notifCall.Code)
	}
	if notifs, err := db.ListNotifications(10); err != nil || len(notifs) != 0 {
		t.Fatalf("notification tools/call executed side effect: %+v err=%v", notifs, err)
	}

	defs := toolDefinitions()
	defNames := make([]string, 0, len(defs))
	for _, d := range defs {
		defNames = append(defNames, d.Name)
	}
	if !reflect.DeepEqual(defNames, config.KnownMCPTools()) {
		t.Fatalf("toolDefinitions=%v KnownMCPTools=%v", defNames, config.KnownMCPTools())
	}

	listRec := postRPC(t, handler, workerToken, "", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if listRec.Code != http.StatusOK {
		t.Fatalf("tools/list status=%d", listRec.Code)
	}
	body := listRec.Body.String()
	if strings.Contains(body, `"inbox_pull"`) || strings.Contains(body, `"inbox_ack"`) || !strings.Contains(body, `"notify_send"`) {
		t.Fatalf("tools/list not filtered: %s", body)
	}
	var listEnv struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Annotations map[string]bool `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listEnv); err != nil {
		t.Fatal(err)
	}
	for _, tool := range listEnv.Result.Tools {
		for _, key := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if _, ok := tool.Annotations[key]; !ok {
				t.Fatalf("tool %s missing annotation key %s", tool.Name, key)
			}
		}
		if tool.Name == "ask_cancel" && !tool.Annotations["destructiveHint"] {
			t.Fatalf("ask_cancel should set destructiveHint=true")
		}
	}

	deniedRec := postRPC(t, handler, workerToken, "", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"inbox_pull","arguments":{}}}`)
	var deniedEnv rpcResponse
	_ = json.Unmarshal(deniedRec.Body.Bytes(), &deniedEnv)
	if deniedEnv.Error == nil || deniedEnv.Error.Code != -32602 || deniedEnv.Error.Message != "unknown tool" {
		t.Fatalf("expected unknown tool for unauthorized call, got %s", deniedRec.Body.String())
	}
}

func TestMCPIsolationSanitizationAndBidirectionalFlow(t *testing.T) {
	ch := &testChannel{}
	core, db, dbPath, handler := setupMCP(t, ch)

	notifyRec := postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"Muse 汇总","body":"今日已完成","level":"success","source":"checkin-linuxdo2"}}}`)
	notifyText, isErr := decodeToolText(t, notifyRec)
	if isErr {
		t.Fatalf("notify_send error: %s", notifyText)
	}
	for _, forbidden := range []string{"external_msg_id", "session_id", "om_secret_", "oc_secret_"} {
		if strings.Contains(notifyText, forbidden) {
			t.Fatalf("notify_send leaked %q in %s", forbidden, notifyText)
		}
	}
	var notifyOut struct {
		Notification mcpNotification `json:"notification"`
		ReplyToInbox bool            `json:"reply_to_inbox"`
		ReplyAgent   string          `json:"reply_agent"`
	}
	if err := json.Unmarshal([]byte(notifyText), &notifyOut); err != nil {
		t.Fatal(err)
	}
	if !notifyOut.ReplyToInbox || notifyOut.Notification.Source != "muse/checkin-linuxdo2" || notifyOut.ReplyAgent != "muse" {
		t.Fatalf("notifyOut=%+v", notifyOut)
	}

	storedNotifs, err := db.ListNotifications(5)
	if err != nil || len(storedNotifs) != 1 || storedNotifs[0].ExternalMsgID == "" {
		t.Fatalf("storedNotifs=%+v err=%v", storedNotifs, err)
	}
	core.HandleInbound(context.Background(), channel.InboundEvent{
		Channel:      "feishu",
		ChatID:       "oc_secret_chat",
		UserID:       "ou_secret_user",
		Username:     "ou_secret_user",
		MessageID:    "om_inbound_1",
		ReplyToMsgID: storedNotifs[0].ExternalMsgID,
		Text:         "帮我再补充一下明天安排",
	})
	if _, _, err := core.EnqueueInbox("other", "feishu", "oc_secret_chat", "ou_other", "ou_other", "other msg", "", "om_other_1"); err != nil {
		t.Fatal(err)
	}

	pullText, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"inbox_pull","arguments":{}}}`))
	if isErr {
		t.Fatalf("inbox_pull error: %s", pullText)
	}
	for _, forbidden := range []string{"chat_id", "sender", "sender_id", "reply_to_msg_id", "external_msg_id", "ou_secret_user", "oc_secret_chat", "om_inbound_1"} {
		if strings.Contains(pullText, forbidden) {
			t.Fatalf("inbox_pull leaked %q in %s", forbidden, pullText)
		}
	}
	var pullOut struct {
		Agent    string            `json:"agent"`
		Count    int               `json:"count"`
		Messages []mcpInboxMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(pullText), &pullOut); err != nil || pullOut.Count != 1 || pullOut.Messages[0].Agent != "muse" {
		t.Fatalf("pullOut=%+v err=%v", pullOut, err)
	}

	if _, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"inbox_pull","arguments":{"agent":"other"}}}`)); !isErr {
		t.Fatal("expected cross-agent inbox_pull to fail")
	}
	otherMsgs, _ := db.ListInboxMessages("other", false, 5)
	ackText, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"inbox_ack","arguments":{"ids":["`+pullOut.Messages[0].ID+`","`+otherMsgs[0].ID+`"]}}}`))
	if isErr || !strings.Contains(ackText, `"acked":1`) {
		t.Fatalf("mixed inbox_ack isErr=%v text=%s", isErr, ackText)
	}
	if otherCount, _ := db.CountPendingInbox("other"); otherCount != 1 {
		t.Fatalf("other inbox was acked: %d", otherCount)
	}
	ackedPull, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"inbox_pull","arguments":{"include_acked":true}}}`))
	if isErr || !strings.Contains(ackedPull, `"status":"acked"`) {
		t.Fatalf("include_acked pull failed: %s", ackedPull)
	}

	for _, badSource := range []string{
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"x","source":"Task-Gate"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"x","source":"AGY_123"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"x","source":"muse/a/b"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"x","source":"checkin-linuxdo2"}}}`,
	} {
		if _, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", badSource)); !isErr {
			t.Fatalf("expected source rejection for %s", badSource)
		}
	}
	for _, badWorker := range []string{
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"x","source":"sub"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"x","allow_reply":true}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"x","reply_agent":"muse"}}}`,
	} {
		if _, isErr := decodeToolText(t, postRPC(t, handler, workerToken, "", badWorker)); !isErr {
			t.Fatalf("expected worker rejection for %s", badWorker)
		}
	}

	localAsk, err := core.Ask(context.Background(), hub.AskInput{Source: "task-gate", Prompt: "local secret approval"})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"ask_get", "ask_cancel"} {
		txt, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"`+method+`","arguments":{"ask_id":"`+localAsk.ID+`"}}}`))
		if !isErr || txt != "ask not found" {
			t.Fatalf("cross-channel %s got isErr=%v txt=%q", method, isErr, txt)
		}
	}
	if still, _ := db.GetAsk(localAsk.ID); still.Status != "pending" {
		t.Fatalf("local ask was modified: %+v", still)
	}

	askText, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"确认发送？","options":["批准","拒绝"]}}}`))
	if isErr {
		t.Fatalf("ask_create error: %s", askText)
	}
	var created mcpAsk
	_ = json.Unmarshal([]byte(askText), &created)
	if txt, isErr := decodeToolText(t, postRPC(t, handler, workerToken, "", `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"ask_get","arguments":{"ask_id":"`+created.ID+`"}}}`)); !isErr || txt != "ask not found" {
		t.Fatalf("cross-client ask_get got isErr=%v txt=%q", isErr, txt)
	}
	_, _, _ = core.ResolveAsk(context.Background(), created.ID, "批准", "同意", "ou_secret_user")
	resolvedText, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"ask_get","arguments":{"ask_id":"`+created.ID+`"}}}`))
	if isErr || !strings.Contains(resolvedText, `"reply_text":"同意"`) {
		t.Fatalf("resolved ask_get failed: %s", resolvedText)
	}
	for _, forbidden := range []string{"chat_id", "external_msg_id", "replied_by", "actor_id", "ou_secret_user", "oc_secret_chat"} {
		if strings.Contains(resolvedText, forbidden) {
			t.Fatalf("ask_get leaked %q in %s", forbidden, resolvedText)
		}
	}

	cAskText, isErr := decodeToolText(t, postRPC(t, handler, cancelToken, "", `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"secret?","options":["yes","no"]}}}`))
	if isErr {
		t.Fatalf("canceler ask_create error: %s", cAskText)
	}
	var cAsk mcpAsk
	_ = json.Unmarshal([]byte(cAskText), &cAsk)
	_, _, _ = core.ResolveAsk(context.Background(), cAsk.ID, "yes", "TOP_SECRET_ANSWER", "ou_secret_user")
	cCancelText, isErr := decodeToolText(t, postRPC(t, handler, cancelToken, "", `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"ask_cancel","arguments":{"ask_id":"`+cAsk.ID+`"}}}`))
	if isErr || strings.Contains(cCancelText, "TOP_SECRET_ANSWER") || strings.Contains(cCancelText, "reply_choice") || !strings.Contains(cCancelText, `"status":"answered"`) {
		t.Fatalf("ask_cancel leaked answer or wrong status: isErr=%v text=%s", isErr, cCancelText)
	}

	statusText, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"hub_status","arguments":{}}}`))
	if isErr || strings.Contains(statusText, "default_agent") || strings.Contains(statusText, "total_pending_inbox") || strings.Contains(statusText, "/private/secret/path") || !strings.Contains(statusText, `"pending_asks":0`) || !strings.Contains(statusText, `"pending_inbox":0`) {
		t.Fatalf("hub_status=%s isErr=%v", statusText, isErr)
	}

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })
	ch.mu.Lock()
	ch.sendErr = errors.New("upstream https://secret.internal/api token=xyz")
	ch.mu.Unlock()
	failAsk, _ := core.Ask(context.Background(), hub.AskInput{Source: "muse", OwnerClientID: "muse", Prompt: "fail me"})
	failGet, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"ask_get","arguments":{"ask_id":"`+failAsk.ID+`"}}}`))
	if isErr || strings.Contains(failGet, "secret.internal") {
		t.Fatalf("failed ask leaked internal error in reply_text: %s", failGet)
	}
	failCreate, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"fail2"}}}`))
	if !isErr || failCreate != "ask_create failed" || strings.Contains(logBuf.String(), "secret.internal") {
		t.Fatalf("internal error leaked: text=%q log=%q", failCreate, logBuf.String())
	}

	ch.mu.Lock()
	ch.sendErr = nil
	ch.emptyMsgID = true
	ch.mu.Unlock()
	emptyIDTxt, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"no-id"}}}`))
	if isErr || !strings.Contains(emptyIDTxt, `"reply_to_inbox":false`) || strings.Contains(emptyIDTxt, `"reply_agent"`) {
		t.Fatalf("empty msgID should report reply_to_inbox=false without reply_agent: isErr=%v text=%s", isErr, emptyIDTxt)
	}
	ch.mu.Lock()
	ch.emptyMsgID = false
	ch.mu.Unlock()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`CREATE TRIGGER fail_inbox_link BEFORE INSERT ON message_links WHEN NEW.kind='inbox' BEGIN SELECT RAISE(ABORT, 'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	linkFail, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"hi"}}}`))
	if !isErr || linkFail != "notify sent without reply routing" {
		t.Fatalf("expected link failure message, got isErr=%v text=%q", isErr, linkFail)
	}
}

func TestMCPRateLimitWaitSemAndLengthCaps(t *testing.T) {
	ch := &testChannel{}
	core, _, _, handler := setupMCP(t, ch)

	for i := 0; i < 2; i++ {
		rec := postRPC(t, handler, limitedToken, "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"ok"}}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("burst %d failed: %d", i, rec.Code)
		}
	}
	throttled := postRPC(t, handler, limitedToken, "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"ok"}}}`)
	if throttled.Code != http.StatusTooManyRequests || throttled.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got %d header=%q", throttled.Code, throttled.Header().Get("Retry-After"))
	}
	otherOK := postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"ok"}}}`)
	if otherOK.Code != http.StatusOK {
		t.Fatalf("other client affected by limited rate limit: %d", otherOK.Code)
	}

	ch.mu.Lock()
	ch.sendErr = errors.New("boom")
	ch.mu.Unlock()
	if _, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"fails"}}}`)); !isErr {
		t.Fatal("expected failed send ask_create error")
	}
	ch.mu.Lock()
	ch.sendErr = nil
	ch.mu.Unlock()

	var askIDs []string
	for i := 0; i < 3; i++ {
		txt, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"p"}}}`))
		if isErr {
			t.Fatalf("ask %d failed: %s", i, txt)
		}
		var a mcpAsk
		_ = json.Unmarshal([]byte(txt), &a)
		askIDs = append(askIDs, a.ID)
	}
	if txt, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"p4"}}}`)); !isErr || txt != "pending ask limit reached" {
		t.Fatalf("expected pending ask limit, got isErr=%v txt=%q", isErr, txt)
	}

	srv := handler.(*Server)
	museSem := srv.clients[0].waitSem
	waitForSem := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for len(museSem) != want {
			if time.Now().After(deadline) {
				t.Fatalf("waitSem len=%d want=%d", len(museSem), want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	results := make([]*httptest.ResponseRecorder, maxInFlightWait)
	var wg sync.WaitGroup
	for i := 0; i < maxInFlightWait; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ask_get","arguments":{"ask_id":"`+askIDs[0]+`","wait_sec":2}}}`)
		}(i)
	}
	waitForSem(maxInFlightWait)
	overflowTxt, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ask_get","arguments":{"ask_id":"`+askIDs[0]+`","wait_sec":2}}}`))
	if !isErr || overflowTxt != "too many concurrent ask_get waits" {
		t.Fatalf("expected wait overflow, got isErr=%v txt=%q", isErr, overflowTxt)
	}
	_, _, _ = core.ResolveAsk(context.Background(), askIDs[0], "", "done", "u1")
	wg.Wait()
	for i, rec := range results {
		txt, isErr := decodeToolText(t, rec)
		if isErr || !strings.Contains(txt, `"status":"answered"`) {
			t.Fatalf("waiter %d isErr=%v txt=%s", i, isErr, txt)
		}
	}
	waitForSem(0)
	afterRecCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		afterRecCh <- postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ask_get","arguments":{"ask_id":"`+askIDs[1]+`","wait_sec":2}}}`)
	}()
	waitForSem(1)
	_, _, _ = core.ResolveAsk(context.Background(), askIDs[1], "", "done2", "u1")
	afterTxt, isErr := decodeToolText(t, <-afterRecCh)
	if isErr || !strings.Contains(afterTxt, `"status":"answered"`) {
		t.Fatalf("ask_get wait after slot release failed: isErr=%v txt=%s", isErr, afterTxt)
	}
	waitForSem(0)

	longAsk := strings.Repeat("问", maxAskTotalRunes-utf8.RuneCountInString("❓ [mcp:muse]\n")+1)
	if _, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"`+longAsk+`"}}}`)); !isErr {
		t.Fatal("expected over-budget ask_create to fail")
	}
	longBody := strings.Repeat("字", maxNotifyBodyRunes+1)
	if _, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"notify_send","arguments":{"body":"`+longBody+`"}}}`)); !isErr {
		t.Fatal("expected over-budget notify_send body to fail")
	}
	if _, isErr := decodeToolText(t, postRPC(t, handler, museToken, "", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"line1\nline2"}}}`)); !isErr {
		t.Fatal("expected multiline notify_send title to fail")
	}
}
