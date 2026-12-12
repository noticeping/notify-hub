package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/hub"
	"notify-hub/internal/store"
)

func setupMCP(t *testing.T) (*hub.Hub, *store.Store, http.Handler) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	core := hub.New(config.Config{
		DefaultProject: "secret-project",
		Projects:       map[string]string{"secret-project": "/private/secret/path"},
		MCP:            config.MCPConfig{Enabled: true, Token: "mcp-secret", DefaultAgent: "muse"},
	}, database, &channel.NoopChannel{})
	return core, database, NewServer(core, "mcp-secret")
}

func postRPC(t *testing.T, handler http.Handler, token, sessionID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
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

func TestMCPAuthMethodsAndHandshake(t *testing.T) {
	_, _, handler := setupMCP(t)

	unauth := postRPC(t, handler, "", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if unauth.Code != http.StatusUnauthorized || unauth.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauth status=%d header=%q", unauth.Code, unauth.Header().Get("WWW-Authenticate"))
	}
	wrongTok := postRPC(t, handler, "wrong", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if wrongTok.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status=%d", wrongTok.Code)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	getReq.Header.Set("Authorization", "Bearer mcp-secret")
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed || !strings.Contains(getRec.Header().Get("Allow"), "POST") {
		t.Fatalf("GET status=%d allow=%q", getRec.Code, getRec.Header().Get("Allow"))
	}

	initRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	sessionID := initRec.Header().Get("Mcp-Session-Id")
	if initRec.Code != http.StatusOK || sessionID == "" || !strings.Contains(initRec.Body.String(), `"2025-06-18"`) {
		t.Fatalf("init status=%d session=%q body=%s", initRec.Code, sessionID, initRec.Body.String())
	}

	notifRec := postRPC(t, handler, "mcp-secret", sessionID, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if notifRec.Code != http.StatusAccepted || notifRec.Header().Get("Mcp-Session-Id") != sessionID {
		t.Fatalf("notif status=%d session=%q", notifRec.Code, notifRec.Header().Get("Mcp-Session-Id"))
	}

	listRec := postRPC(t, handler, "mcp-secret", sessionID, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"notify_send"`) || !strings.Contains(listRec.Body.String(), `"inbox_pull"`) {
		t.Fatalf("tools/list status=%d body=%s", listRec.Code, listRec.Body.String())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	delReq.Header.Set("Authorization", "Bearer mcp-secret")
	delRec := httptest.NewRecorder()
	handler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status=%d", delRec.Code)
	}
}

func TestMCPNotifyAskAndInboxBidirectionalFlow(t *testing.T) {
	core, db, handler := setupMCP(t)

	notifyRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notify_send","arguments":{"title":"Muse 汇总","body":"今日已完成","level":"success","source":"checkin-linuxdo2"}}}`)
	notifyText, isErr := decodeToolText(t, notifyRec)
	if isErr {
		t.Fatalf("notify_send error: %s", notifyText)
	}
	var notifyOut struct {
		Notification store.Notification `json:"notification"`
		ReplyToInbox bool               `json:"reply_to_inbox"`
		ReplyAgent   string             `json:"reply_agent"`
	}
	if err := json.Unmarshal([]byte(notifyText), &notifyOut); err != nil {
		t.Fatal(err)
	}
	if !notifyOut.ReplyToInbox || notifyOut.Notification.Source != "checkin-linuxdo2" || notifyOut.ReplyAgent != "muse" || notifyOut.Notification.ExternalMsgID == "" {
		t.Fatalf("notifyOut=%+v", notifyOut)
	}

	core.HandleInbound(context.Background(), channel.InboundEvent{
		Channel:      "noop",
		ChatID:       "chat-1",
		UserID:       "ou_1",
		Username:     "user",
		ReplyToMsgID: notifyOut.Notification.ExternalMsgID,
		Text:         "帮我再补充一下明天安排",
	})

	pullRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"inbox_pull","arguments":{}}}`)
	pullText, isErr := decodeToolText(t, pullRec)
	if isErr {
		t.Fatalf("inbox_pull error: %s", pullText)
	}
	var pullOut struct {
		Agent    string               `json:"agent"`
		Count    int                  `json:"count"`
		Messages []store.InboxMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(pullText), &pullOut); err != nil {
		t.Fatal(err)
	}
	if pullOut.Agent != "muse" || pullOut.Count != 1 || pullOut.Messages[0].Text != "帮我再补充一下明天安排" {
		t.Fatalf("pullOut=%+v", pullOut)
	}

	ackRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"inbox_ack","arguments":{"ids":["`+pullOut.Messages[0].ID+`"]}}}`)
	ackText, isErr := decodeToolText(t, ackRec)
	if isErr || !strings.Contains(ackText, `"acked":1`) {
		t.Fatalf("inbox_ack isErr=%v text=%s", isErr, ackText)
	}
	pendingCount, err := db.CountPendingInbox("muse")
	if err != nil || pendingCount != 0 {
		t.Fatalf("pendingCount=%d err=%v", pendingCount, err)
	}

	askRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"确认发送邮件？","options":["批准","拒绝"],"timeout_sec":60}}}`)
	askText, isErr := decodeToolText(t, askRec)
	if isErr {
		t.Fatalf("ask_create error: %s", askText)
	}
	var createdAsk store.Ask
	if err := json.Unmarshal([]byte(askText), &createdAsk); err != nil {
		t.Fatal(err)
	}
	if createdAsk.ID == "" || createdAsk.Status != "pending" {
		t.Fatalf("createdAsk=%+v", createdAsk)
	}

	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _, _ = core.ResolveAsk(context.Background(), createdAsk.ID, "批准", "", "ou_1")
	}()
	getAskRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ask_get","arguments":{"ask_id":"`+createdAsk.ID+`","wait_sec":2}}}`)
	getAskText, isErr := decodeToolText(t, getAskRec)
	if isErr {
		t.Fatalf("ask_get error: %s", getAskText)
	}
	var resolvedAsk store.Ask
	if err := json.Unmarshal([]byte(getAskText), &resolvedAsk); err != nil {
		t.Fatal(err)
	}
	if resolvedAsk.Status != "answered" || resolvedAsk.ReplyChoice != "批准" {
		t.Fatalf("resolvedAsk=%+v", resolvedAsk)
	}

	askToCancelRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"ask_create","arguments":{"prompt":"cancel me"}}}`)
	cancelCreateText, _ := decodeToolText(t, askToCancelRec)
	var toCancel store.Ask
	_ = json.Unmarshal([]byte(cancelCreateText), &toCancel)
	cancelRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"ask_cancel","arguments":{"ask_id":"`+toCancel.ID+`"}}}`)
	cancelText, isErr := decodeToolText(t, cancelRec)
	if isErr || !strings.Contains(cancelText, `"status":"canceled"`) {
		t.Fatalf("ask_cancel isErr=%v text=%s", isErr, cancelText)
	}

	statusRec := postRPC(t, handler, "mcp-secret", "", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"hub_status","arguments":{}}}`)
	statusText, isErr := decodeToolText(t, statusRec)
	if isErr || strings.Contains(statusText, "/private/secret/path") || !strings.Contains(statusText, `"default_agent":"muse"`) {
		t.Fatalf("hub_status isErr=%v text=%s", isErr, statusText)
	}
}
