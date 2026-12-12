package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"notify-hub/internal/hub"
	"notify-hub/internal/store"
)

const (
	defaultProtocolVersion = "2025-03-26"
	maxBodyBytes           = 1 << 20
	maxWaitSeconds         = 25
	maxAskTimeoutSeconds   = 86400
)

type Server struct {
	hub   *hub.Hub
	token string
}

func NewServer(h *hub.Hub, token string) http.Handler {
	return &Server{hub: h, token: token}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type schemaProperty struct {
	Type        string          `json:"type"`
	Description string          `json:"description,omitempty"`
	Enum        []string        `json:"enum,omitempty"`
	Items       *schemaProperty `json:"items,omitempty"`
}

type jsonSchema struct {
	Type       string                    `json:"type"`
	Properties map[string]schemaProperty `json:"properties,omitempty"`
	Required   []string                  `json:"required,omitempty"`
}

type toolDefinition struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	InputSchema jsonSchema `json:"inputSchema"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callToolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError"`
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(provided) != len(s.token) || subtle.ConstantTimeCompare([]byte(provided), []byte(s.token)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), -32700, "read body failed")
		return
	}
	if len(raw) > maxBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), -32700, "invalid JSON")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeRPCError(w, http.StatusBadRequest, normalizeID(req.ID), -32600, "invalid JSON-RPC 2.0 request")
		return
	}
	if sessionID := r.Header.Get("Mcp-Session-Id"); sessionID != "" {
		w.Header().Set("Mcp-Session-Id", sessionID)
	}
	if len(bytes.TrimSpace(req.ID)) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(w, r, req)
	case "ping":
		writeRPCResult(w, req.ID, json.RawMessage(`{}`))
	case "tools/list":
		payload, _ := json.Marshal(struct {
			Tools []toolDefinition `json:"tools"`
		}{Tools: toolDefinitions()})
		writeRPCResult(w, req.ID, payload)
	case "tools/call":
		s.handleToolCall(w, r, req)
	default:
		writeRPCError(w, http.StatusOK, req.ID, -32601, "method not found: "+req.Method)
	}
}

func (s *Server) handleInitialize(w http.ResponseWriter, r *http.Request, req rpcRequest) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &params)
	}
	version := defaultProtocolVersion
	switch params.ProtocolVersion {
	case "2025-06-18", "2025-03-26", "2024-11-05":
		version = params.ProtocolVersion
	}
	sessionID := r.Header.Get("Mcp-Session-Id")
	if sessionID == "" {
		sessionID = newSessionID()
	}
	w.Header().Set("Mcp-Session-Id", sessionID)
	payload, _ := json.Marshal(struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools struct{} `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}{
		ProtocolVersion: version,
		ServerInfo: struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}{Name: "notify-hub", Version: "1.3.0"},
	})
	writeRPCResult(w, req.ID, payload)
}

func (s *Server) handleToolCall(w http.ResponseWriter, r *http.Request, req rpcRequest) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
		writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid tools/call params")
		return
	}
	data, unknown, err := s.callTool(r.Context(), params.Name, params.Arguments)
	if unknown {
		writeRPCError(w, http.StatusOK, req.ID, -32602, "unknown tool: "+params.Name)
		return
	}
	result := callToolResult{
		Content: []textContent{{Type: "text", Text: string(data)}},
		IsError: false,
	}
	if err != nil {
		result = callToolResult{
			Content: []textContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		}
	}
	payload, _ := json.Marshal(result)
	writeRPCResult(w, req.ID, payload)
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) ([]byte, bool, error) {
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	switch name {
	case "notify_send":
		return s.toolNotifySend(ctx, rawArgs)
	case "ask_create":
		return s.toolAskCreate(ctx, rawArgs)
	case "ask_get":
		return s.toolAskGet(ctx, rawArgs)
	case "ask_cancel":
		return s.toolAskCancel(ctx, rawArgs)
	case "inbox_pull":
		return s.toolInboxPull(rawArgs)
	case "inbox_ack":
		return s.toolInboxAck(rawArgs)
	case "hub_status":
		return s.toolHubStatus(ctx)
	default:
		return nil, true, nil
	}
}

func (s *Server) toolNotifySend(ctx context.Context, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Title      string `json:"title"`
		Body       string `json:"body"`
		Level      string `json:"level"`
		Source     string `json:"source"`
		AllowReply *bool  `json:"allow_reply"`
		ReplyAgent string `json:"reply_agent"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, false, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(args.Title) == "" && strings.TrimSpace(args.Body) == "" {
		return nil, false, errors.New("title or body is required")
	}
	if args.Level == "" {
		args.Level = "info"
	}
	switch args.Level {
	case "info", "warn", "error", "success":
	default:
		return nil, false, errors.New("level must be one of info, warn, error, success")
	}
	if strings.TrimSpace(args.Source) == "" {
		args.Source = s.hub.DefaultInboxAgent()
	}
	allowReply := true
	if args.AllowReply != nil {
		allowReply = *args.AllowReply
	}
	replyAgent := strings.TrimSpace(args.ReplyAgent)
	if replyAgent == "" {
		replyAgent = s.hub.DefaultInboxAgent()
	}
	n, err := s.hub.Notify(ctx, hub.NotifyInput{
		Source:       strings.TrimSpace(args.Source),
		Level:        args.Level,
		Title:        args.Title,
		Body:         args.Body,
		ReplyToInbox: allowReply,
		InboxAgent:   replyAgent,
	})
	if err != nil {
		return nil, false, fmt.Errorf("notify failed: %w", err)
	}
	data, _ := json.Marshal(struct {
		Notification store.Notification `json:"notification"`
		ReplyToInbox bool               `json:"reply_to_inbox"`
		ReplyAgent   string             `json:"reply_agent,omitempty"`
	}{Notification: n, ReplyToInbox: allowReply, ReplyAgent: replyAgent})
	return data, false, nil
}

func (s *Server) toolAskCreate(ctx context.Context, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Prompt     string   `json:"prompt"`
		Options    []string `json:"options"`
		TimeoutSec int      `json:"timeout_sec"`
		Source     string   `json:"source"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, false, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return nil, false, errors.New("prompt is required")
	}
	if args.TimeoutSec < 0 || args.TimeoutSec > maxAskTimeoutSeconds {
		return nil, false, fmt.Errorf("timeout_sec must be between 0 and %d", maxAskTimeoutSeconds)
	}
	timeout := time.Duration(args.TimeoutSec) * time.Second
	if args.TimeoutSec == 0 {
		timeout = 10 * time.Minute
	}
	if strings.TrimSpace(args.Source) == "" {
		args.Source = s.hub.DefaultInboxAgent()
	}
	a, err := s.hub.Ask(ctx, hub.AskInput{
		Source:  strings.TrimSpace(args.Source),
		Prompt:  args.Prompt,
		Options: args.Options,
		Timeout: timeout,
		Wait:    false,
	})
	if err != nil {
		return nil, false, fmt.Errorf("ask_create failed: %w", err)
	}
	data, _ := json.Marshal(a)
	return data, false, nil
}

func (s *Server) toolAskGet(ctx context.Context, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		AskID   string `json:"ask_id"`
		WaitSec int    `json:"wait_sec"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, false, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(args.AskID) == "" {
		return nil, false, errors.New("ask_id is required")
	}
	if args.WaitSec < 0 {
		return nil, false, errors.New("wait_sec must be >= 0")
	}
	if args.WaitSec > maxWaitSeconds {
		args.WaitSec = maxWaitSeconds
	}
	a, err := s.hub.WaitAsk(ctx, args.AskID, time.Duration(args.WaitSec)*time.Second)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, errors.New("ask not found")
	}
	if err != nil {
		return nil, false, fmt.Errorf("ask_get failed: %w", err)
	}
	data, _ := json.Marshal(a)
	return data, false, nil
}

func (s *Server) toolAskCancel(ctx context.Context, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		AskID string `json:"ask_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, false, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(args.AskID) == "" {
		return nil, false, errors.New("ask_id is required")
	}
	err := s.hub.CancelAsk(ctx, args.AskID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, errors.New("ask not found")
	}
	if err != nil {
		return nil, false, fmt.Errorf("ask_cancel failed: %w", err)
	}
	a, err := s.hub.Store().GetAsk(args.AskID)
	if err != nil {
		return nil, false, fmt.Errorf("read canceled ask failed: %w", err)
	}
	data, _ := json.Marshal(a)
	return data, false, nil
}

func (s *Server) toolInboxPull(rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Agent        string `json:"agent"`
		Limit        int    `json:"limit"`
		IncludeAcked bool   `json:"include_acked"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, false, fmt.Errorf("invalid arguments: %w", err)
	}
	agent := strings.TrimSpace(args.Agent)
	if agent == "" {
		agent = s.hub.DefaultInboxAgent()
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	items, err := s.hub.Store().ListInboxMessages(agent, args.IncludeAcked, limit)
	if err != nil {
		return nil, false, fmt.Errorf("inbox_pull failed: %w", err)
	}
	data, _ := json.Marshal(struct {
		Agent    string               `json:"agent"`
		Count    int                  `json:"count"`
		Messages []store.InboxMessage `json:"messages"`
	}{Agent: agent, Count: len(items), Messages: items})
	return data, false, nil
}

func (s *Server) toolInboxAck(rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Agent string   `json:"agent"`
		IDs   []string `json:"ids"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, false, fmt.Errorf("invalid arguments: %w", err)
	}
	if len(args.IDs) == 0 {
		return nil, false, errors.New("ids must contain at least one message id")
	}
	agent := strings.TrimSpace(args.Agent)
	if agent == "" {
		agent = s.hub.DefaultInboxAgent()
	}
	count, err := s.hub.Store().AckInboxMessages(agent, args.IDs, time.Now().Unix())
	if err != nil {
		return nil, false, fmt.Errorf("inbox_ack failed: %w", err)
	}
	data, _ := json.Marshal(struct {
		Agent string `json:"agent"`
		Acked int64  `json:"acked"`
	}{Agent: agent, Acked: count})
	return data, false, nil
}

func (s *Server) toolHubStatus(ctx context.Context) ([]byte, bool, error) {
	snapshot, err := s.hub.Status(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("hub_status failed: %w", err)
	}
	defaultAgent := s.hub.DefaultInboxAgent()
	agentPending, err := s.hub.Store().CountPendingInbox(defaultAgent)
	if err != nil {
		return nil, false, fmt.Errorf("hub_status inbox count failed: %w", err)
	}
	data, _ := json.Marshal(struct {
		Channel           string `json:"channel"`
		DefaultAgent      string `json:"default_agent"`
		PendingAsks       int    `json:"pending_asks"`
		PendingInbox      int    `json:"pending_inbox"`
		TotalPendingInbox int    `json:"total_pending_inbox"`
	}{
		Channel:           snapshot.Channel,
		DefaultAgent:      defaultAgent,
		PendingAsks:       snapshot.PendingAsks,
		PendingInbox:      agentPending,
		TotalPendingInbox: snapshot.PendingInbox,
	})
	return data, false, nil
}

func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "notify_send",
			Description: "Send a one-way notification card to the user's configured chat channel (Feishu/Telegram). When allow_reply is true (default), user replies to that card are routed to reply_agent (defaulting to configured default_agent, independent of display source) and trigger wake email if enabled.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"title":       {Type: "string", Description: "Short notification title"},
					"body":        {Type: "string", Description: "Notification markdown/text body"},
					"level":       {Type: "string", Description: "Severity badge", Enum: []string{"info", "warn", "error", "success"}},
					"source":      {Type: "string", Description: "Display source tag on the card (defaults to configured default_agent, e.g. muse)"},
					"allow_reply": {Type: "boolean", Description: "Allow user replies to this notification card to route to inbox/wake email (default true)"},
					"reply_agent": {Type: "string", Description: "Inbox agent receiving card replies (defaults to configured default_agent, e.g. muse)"},
				},
			},
		},
		{
			Name:        "ask_create",
			Description: "Send an interactive approval/question card to the user and return immediately with ask_id (status='pending'). Call ask_get afterward to poll or short-wait for the user's answer.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"prompt":      {Type: "string", Description: "Question or approval request shown to the user"},
					"options":     {Type: "array", Description: "Optional clickable choice buttons", Items: &schemaProperty{Type: "string"}},
					"timeout_sec": {Type: "integer", Description: "Expiration timeout in seconds (default 600, max 86400)"},
					"source":      {Type: "string", Description: "Agent/source tag (defaults to configured default_agent)"},
				},
				Required: []string{"prompt"},
			},
		},
		{
			Name:        "ask_get",
			Description: "Read an ask's current status and user reply. Pass wait_sec (0..25) to short-poll and wake immediately if the user responds within that window.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"ask_id":   {Type: "string", Description: "Ask ID returned by ask_create"},
					"wait_sec": {Type: "integer", Description: "Optional short-wait duration in seconds (0..25, default 0)"},
				},
				Required: []string{"ask_id"},
			},
		},
		{
			Name:        "ask_cancel",
			Description: "Cancel a pending ask and update the chat card to canceled.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"ask_id": {Type: "string", Description: "Ask ID to cancel"},
				},
				Required: []string{"ask_id"},
			},
		},
		{
			Name:        "inbox_pull",
			Description: "Pull pending messages sent by the user from Feishu/Telegram via /muse, /inbox, or replies to notification cards (oldest first). Call inbox_ack after processing.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"agent":         {Type: "string", Description: "Target agent inbox name (defaults to configured default_agent)"},
					"limit":         {Type: "integer", Description: "Maximum messages to return (1..50, default 10)"},
					"include_acked": {Type: "boolean", Description: "Include already acknowledged messages (default false)"},
				},
			},
		},
		{
			Name:        "inbox_ack",
			Description: "Mark processed inbox message IDs as acknowledged so they are not returned again by inbox_pull.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"agent": {Type: "string", Description: "Target agent inbox name (defaults to configured default_agent)"},
					"ids":   {Type: "array", Description: "Inbox message IDs to acknowledge", Items: &schemaProperty{Type: "string"}},
				},
				Required: []string{"ids"},
			},
		},
		{
			Name:        "hub_status",
			Description: "Read basic gateway health and pending ask/inbox counts for connection verification.",
			InputSchema: jsonSchema{
				Type: "object",
			},
		},
	}
}

func writeRPCResult(w http.ResponseWriter, id, result json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: message},
	})
}

func normalizeID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func newSessionID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return "mcp_" + hex.EncodeToString(raw[:])
}
