package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"notify-hub/internal/config"
	"notify-hub/internal/hub"
	"notify-hub/internal/store"
)

const (
	defaultProtocolVersion = "2025-03-26"
	serverVersion          = "1.4.0"
	maxBodyBytes           = 128 << 10
	maxJSONDepth           = 16
	maxWaitSeconds         = 25
	maxAskTimeoutSeconds   = 86400
	maxInFlightWait        = 4
	maxNotifyTitleRunes    = 200
	maxNotifyBodyRunes     = 3500
	maxNotifyTotalRunes    = 3800
	maxAskTotalRunes       = 3200
	maxAskOptions          = 10
	maxAskOptionRunes      = 64
	maxInboxAckIDs         = 50
	maxIDBytes             = 64
)

var (
	jsonIntPattern   = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	sublabelPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,47}$`)
	rpcRequestFields = map[string]bool{"jsonrpc": true, "id": true, "method": true, "params": true}
	toolCallFields   = map[string]bool{"name": true, "arguments": true, "_meta": true}
	notifySendFields = map[string]bool{"title": true, "body": true, "level": true, "source": true, "allow_reply": true, "reply_agent": true}
	askCreateFields  = map[string]bool{"prompt": true, "options": true, "timeout_sec": true, "source": true}
	askGetFields     = map[string]bool{"ask_id": true, "wait_sec": true}
	askCancelFields  = map[string]bool{"ask_id": true}
	inboxPullFields  = map[string]bool{"agent": true, "limit": true, "include_acked": true}
	inboxAckFields   = map[string]bool{"agent": true, "ids": true}
	emptyFields      = map[string]bool{}
)

type tokenBucket struct {
	mu       sync.Mutex
	rate     float64
	burst    float64
	tokens   float64
	lastTime time.Time
}

func newTokenBucket(perMin, burst int, now time.Time) *tokenBucket {
	return &tokenBucket{
		rate:     float64(perMin) / 60.0,
		burst:    float64(burst),
		tokens:   float64(burst),
		lastTime: now,
	}
}

func (b *tokenBucket) allow(now time.Time) (bool, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if elapsed := now.Sub(b.lastTime).Seconds(); elapsed > 0 {
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.lastTime = now
	}
	if b.tokens >= 1 {
		b.tokens -= 1
		return true, 0
	}
	waitSec := int(math.Ceil((1 - b.tokens) / b.rate))
	if waitSec < 1 {
		waitSec = 1
	}
	return false, waitSec
}

type mcpClient struct {
	id                  string
	tokenHash           [32]byte
	source              string
	allowSourceSublabel bool
	agent               string
	allowReply          bool
	allowedTools        map[string]bool
	maxPendingAsks      int
	limiter             *tokenBucket
	waitSem             chan struct{}
}

type Server struct {
	hub            *hub.Hub
	allowedHosts   map[string]bool
	allowedOrigins map[string]bool
	clients        []*mcpClient
	now            func() time.Time
}

func NewServer(h *hub.Hub, cfg config.MCPConfig) (http.Handler, error) {
	nowFn := time.Now
	now := nowFn()
	hosts := make(map[string]bool, len(cfg.AllowedHosts))
	for _, host := range cfg.AllowedHosts {
		hosts[strings.ToLower(strings.TrimSpace(host))] = true
	}
	origins := make(map[string]bool, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		origins[strings.TrimSpace(origin)] = true
	}
	clients := make([]*mcpClient, 0, len(cfg.Clients))
	for _, c := range cfg.Clients {
		if len(c.TokenSHA256) != 64 || c.TokenSHA256 != strings.ToLower(c.TokenSHA256) {
			return nil, fmt.Errorf("mcp client %q token_sha256 must be 64 lowercase hex characters", c.ID)
		}
		decoded, err := hex.DecodeString(c.TokenSHA256)
		if err != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("mcp client %q token_sha256 is invalid", c.ID)
		}
		var hash [32]byte
		copy(hash[:], decoded)
		tools := make(map[string]bool, len(c.AllowedTools))
		for _, tool := range c.AllowedTools {
			tools[tool] = true
		}
		perMin := c.RateLimitPerMin
		if perMin == 0 {
			perMin = config.DefaultMCPRateLimitPerMin
		}
		burst := c.RateLimitBurst
		if burst == 0 {
			burst = config.DefaultMCPRateLimitBurst
		}
		maxPending := c.MaxPendingAsks
		if maxPending == 0 {
			maxPending = config.DefaultMCPMaxPendingAsks
		}
		clients = append(clients, &mcpClient{
			id:                  c.ID,
			tokenHash:           hash,
			source:              c.Source,
			allowSourceSublabel: c.AllowSourceSublabel,
			agent:               c.Agent,
			allowReply:          c.AllowReply,
			allowedTools:        tools,
			maxPendingAsks:      maxPending,
			limiter:             newTokenBucket(perMin, burst, now),
			waitSem:             make(chan struct{}, maxInFlightWait),
		})
	}
	return &Server{
		hub:            h,
		allowedHosts:   hosts,
		allowedOrigins: origins,
		clients:        clients,
		now:            nowFn,
	}, nil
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

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema jsonSchema      `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callToolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError"`
}

type mcpNotification struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Level     string `json:"level"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Channel   string `json:"channel"`
	Status    string `json:"status"`
	CreatedAt int64  `json:"created_at"`
}

type mcpAsk struct {
	ID           string   `json:"id"`
	Source       string   `json:"source"`
	Prompt       string   `json:"prompt"`
	Options      []string `json:"options"`
	TimeoutSec   int64    `json:"timeout_sec"`
	Channel      string   `json:"channel"`
	Status       string   `json:"status"`
	ReplyChoice  string   `json:"reply_choice"`
	ReplyText    string   `json:"reply_text"`
	CreatedAt    int64    `json:"created_at"`
	AnsweredAt   int64    `json:"answered_at"`
	ResponseKind string   `json:"response_kind"`
	ChoiceIndex  int      `json:"choice_index"`
}

type mcpAskCancelResult struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	AnsweredAt int64  `json:"answered_at"`
}

type mcpInboxMessage struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Channel   string `json:"channel"`
	Text      string `json:"text"`
	Status    string `json:"status"`
	CreatedAt int64  `json:"created_at"`
	AckedAt   int64  `json:"acked_at"`
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	host, ok := parseRequestHost(r.Host)
	if !ok || !s.isAllowedHost(host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	if !s.isAllowedOrigin(r.Header.Values("Origin")) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	client := s.authenticate(r.Header.Values("Authorization"))
	if client == nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodPost, http.MethodDelete:
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isAllowedProtocolHeader(r.Header.Values("MCP-Protocol-Version")) {
		http.Error(w, "unsupported protocol version", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !isJSONContentType(r.Header.Values("Content-Type")) {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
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
	if !utf8.Valid(raw) {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), -32700, "invalid UTF-8")
		return
	}
	if err := validateJSONDocument(raw); err != nil {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), -32700, "invalid JSON")
		return
	}
	fields, err := decodeObjectFields(raw)
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), -32600, "invalid JSON-RPC 2.0 request")
		return
	}
	rawID, hasID := fields["id"]
	if hasID && !isValidRequestID(rawID) {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), -32600, "invalid JSON-RPC 2.0 request id")
		return
	}
	errID := json.RawMessage("null")
	if hasID {
		errID = rawID
	}
	if err := validateAllowedFields(fields, rpcRequestFields); err != nil {
		writeRPCError(w, http.StatusBadRequest, errID, -32600, "invalid JSON-RPC 2.0 request")
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		writeRPCError(w, http.StatusBadRequest, errID, -32600, "invalid JSON-RPC 2.0 request")
		return
	}
	if !hasID {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(w, req)
	case "ping":
		writeRPCResult(w, req.ID, json.RawMessage(`{}`))
	case "tools/list":
		payload, _ := json.Marshal(struct {
			Tools []toolDefinition `json:"tools"`
		}{Tools: filterToolDefinitions(client.allowedTools)})
		writeRPCResult(w, req.ID, payload)
	case "tools/call":
		s.handleToolCall(w, r, client, req)
	default:
		writeRPCError(w, http.StatusOK, req.ID, -32601, "method not found")
	}
}

func (s *Server) isAllowedHost(host string) bool {
	switch host {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return s.allowedHosts[host]
}

func (s *Server) isAllowedOrigin(values []string) bool {
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	return s.allowedOrigins[values[0]]
}

func (s *Server) authenticate(values []string) *mcpClient {
	if len(values) != 1 {
		return nil
	}
	provided, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok || provided == "" {
		return nil
	}
	digest := sha256.Sum256([]byte(provided))
	var matched *mcpClient
	for _, client := range s.clients {
		if subtle.ConstantTimeCompare(digest[:], client.tokenHash[:]) == 1 {
			matched = client
		}
	}
	return matched
}

func (s *Server) handleInitialize(w http.ResponseWriter, req rpcRequest) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if trimmed := bytes.TrimSpace(req.Params); len(trimmed) > 0 {
		if trimmed[0] != '{' {
			writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid initialize params")
			return
		}
		if err := json.Unmarshal(trimmed, &params); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid initialize params")
			return
		}
	}
	version := defaultProtocolVersion
	if isSupportedProtocolVersion(params.ProtocolVersion) {
		version = params.ProtocolVersion
	}
	sessionID, err := newSessionID()
	if err != nil {
		log.Printf("mcp: initialize kind=internal")
		writeRPCError(w, http.StatusInternalServerError, req.ID, -32603, "internal error")
		return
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
		}{Name: "notify-hub", Version: serverVersion},
	})
	writeRPCResult(w, req.ID, payload)
}

func (s *Server) handleToolCall(w http.ResponseWriter, r *http.Request, client *mcpClient, req rpcRequest) {
	fields, err := decodeObjectFields(req.Params)
	if err != nil {
		writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid tools/call params")
		return
	}
	if err := validateAllowedFields(fields, toolCallFields); err != nil {
		writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid tools/call params")
		return
	}
	if rawMeta, hasMeta := fields["_meta"]; hasMeta {
		if trimmed := bytes.TrimSpace(rawMeta); len(trimmed) == 0 || trimmed[0] != '{' {
			writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid tools/call params")
			return
		}
	}
	rawArgs := json.RawMessage(`{}`)
	if providedArgs, hasArgs := fields["arguments"]; hasArgs {
		trimmed := bytes.TrimSpace(providedArgs)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid tools/call params")
			return
		}
		rawArgs = trimmed
	}
	var params struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
		writeRPCError(w, http.StatusOK, req.ID, -32602, "invalid tools/call params")
		return
	}
	if !client.allowedTools[params.Name] {
		writeRPCError(w, http.StatusOK, req.ID, -32602, "unknown tool")
		return
	}
	if isWriteTool(params.Name) {
		if allowed, retryAfter := client.limiter.allow(s.now()); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeRPCError(w, http.StatusTooManyRequests, req.ID, -32000, "rate limit exceeded")
			return
		}
	}
	data, unknown, err := s.callTool(r.Context(), client, params.Name, rawArgs)
	if unknown {
		writeRPCError(w, http.StatusOK, req.ID, -32602, "unknown tool")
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

func (s *Server) callTool(ctx context.Context, client *mcpClient, name string, rawArgs json.RawMessage) ([]byte, bool, error) {
	switch name {
	case "notify_send":
		return s.toolNotifySend(ctx, client, rawArgs)
	case "ask_create":
		return s.toolAskCreate(ctx, client, rawArgs)
	case "ask_get":
		return s.toolAskGet(ctx, client, rawArgs)
	case "ask_cancel":
		return s.toolAskCancel(ctx, client, rawArgs)
	case "inbox_pull":
		return s.toolInboxPull(client, rawArgs)
	case "inbox_ack":
		return s.toolInboxAck(client, rawArgs)
	case "hub_status":
		return s.toolHubStatus(client, rawArgs)
	default:
		return nil, true, nil
	}
}

func (s *Server) toolNotifySend(ctx context.Context, client *mcpClient, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Title      string `json:"title"`
		Body       string `json:"body"`
		Level      string `json:"level"`
		Source     string `json:"source"`
		AllowReply *bool  `json:"allow_reply"`
		ReplyAgent string `json:"reply_agent"`
	}
	if err := decodeStrictObject(rawArgs, notifySendFields, &args); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(args.Title) == "" && strings.TrimSpace(args.Body) == "" {
		return nil, false, errors.New("title or body is required")
	}
	if hasControlChar(args.Title) {
		return nil, false, errors.New("title must not contain control characters")
	}
	if strings.ContainsRune(args.Body, 0) {
		return nil, false, errors.New("body must not contain NUL bytes")
	}
	if utf8.RuneCountInString(args.Title) > maxNotifyTitleRunes {
		return nil, false, fmt.Errorf("title exceeds maximum of %d characters", maxNotifyTitleRunes)
	}
	if utf8.RuneCountInString(args.Body) > maxNotifyBodyRunes {
		return nil, false, fmt.Errorf("body exceeds maximum of %d characters", maxNotifyBodyRunes)
	}
	if args.Level == "" {
		args.Level = "info"
	}
	switch args.Level {
	case "info", "warn", "error", "success":
	default:
		return nil, false, errors.New("level must be one of info, warn, error, success")
	}
	source, err := resolveNotifySource(client, args.Source)
	if err != nil {
		return nil, false, err
	}
	if utf8.RuneCountInString(hub.NotifyDisplayText(source, args.Level, args.Title, args.Body)) > maxNotifyTotalRunes {
		return nil, false, fmt.Errorf("formatted notification exceeds single-card limit of %d characters", maxNotifyTotalRunes)
	}
	allowReply, replyAgent, err := resolveReplyRouting(client, args.AllowReply, args.ReplyAgent)
	if err != nil {
		return nil, false, err
	}
	n, err := s.hub.Notify(ctx, hub.NotifyInput{
		Source:       source,
		Level:        args.Level,
		Title:        args.Title,
		Body:         args.Body,
		ReplyToInbox: allowReply,
		InboxAgent:   replyAgent,
	})
	if err != nil {
		log.Printf("mcp: client=%s tool=notify_send kind=%s", client.id, classifyMCPError(err))
		if errors.Is(err, hub.ErrReplyLinkFailed) {
			return nil, false, errors.New("notify sent without reply routing")
		}
		return nil, false, errors.New("notify failed")
	}
	replyLinked := allowReply && n.ExternalMsgID != ""
	outAgent := ""
	if replyLinked {
		outAgent = replyAgent
	}
	if allowReply && !replyLinked {
		log.Printf("mcp: client=%s tool=notify_send kind=reply_link_missing", client.id)
	}
	data, _ := json.Marshal(struct {
		Notification mcpNotification `json:"notification"`
		ReplyToInbox bool            `json:"reply_to_inbox"`
		ReplyAgent   string          `json:"reply_agent,omitempty"`
	}{
		Notification: toMCPNotification(n),
		ReplyToInbox: replyLinked,
		ReplyAgent:   outAgent,
	})
	return data, false, nil
}

func (s *Server) toolAskCreate(ctx context.Context, client *mcpClient, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Prompt     string   `json:"prompt"`
		Options    []string `json:"options"`
		TimeoutSec int      `json:"timeout_sec"`
		Source     string   `json:"source"`
	}
	if err := decodeStrictObject(rawArgs, askCreateFields, &args); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return nil, false, errors.New("prompt is required")
	}
	if strings.ContainsRune(args.Prompt, 0) {
		return nil, false, errors.New("prompt must not contain NUL bytes")
	}
	if src := strings.TrimSpace(args.Source); src != "" && src != client.source {
		return nil, false, errors.New("source must match client source")
	}
	if utf8.RuneCountInString(hub.AskDisplayPrompt(client.id, client.source, args.Prompt)) > maxAskTotalRunes {
		return nil, false, fmt.Errorf("formatted prompt exceeds single-card limit of %d characters", maxAskTotalRunes)
	}
	if len(args.Options) > maxAskOptions {
		return nil, false, fmt.Errorf("options exceeds maximum of %d items", maxAskOptions)
	}
	var options []string
	if args.Options != nil {
		options = make([]string, 0, len(args.Options))
		for _, rawOpt := range args.Options {
			opt := strings.TrimSpace(rawOpt)
			if opt == "" || hasControlChar(opt) {
				return nil, false, errors.New("each option must be non-empty without control characters")
			}
			if utf8.RuneCountInString(opt) > maxAskOptionRunes {
				return nil, false, fmt.Errorf("option exceeds maximum of %d characters", maxAskOptionRunes)
			}
			options = append(options, opt)
		}
	}
	if args.TimeoutSec < 0 || args.TimeoutSec > maxAskTimeoutSeconds {
		return nil, false, fmt.Errorf("timeout_sec must be between 0 and %d", maxAskTimeoutSeconds)
	}
	timeout := time.Duration(args.TimeoutSec) * time.Second
	if args.TimeoutSec == 0 {
		timeout = 10 * time.Minute
	}
	a, err := s.hub.Ask(ctx, hub.AskInput{
		Source:        client.source,
		Prompt:        args.Prompt,
		Options:       options,
		Timeout:       timeout,
		Wait:          false,
		OwnerClientID: client.id,
		MaxPending:    client.maxPendingAsks,
	})
	if errors.Is(err, store.ErrPendingLimit) {
		return nil, false, errors.New("pending ask limit reached")
	}
	if err != nil {
		log.Printf("mcp: client=%s tool=ask_create kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("ask_create failed")
	}
	data, _ := json.Marshal(toMCPAsk(a))
	return data, false, nil
}

func (s *Server) toolAskGet(ctx context.Context, client *mcpClient, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		AskID   string `json:"ask_id"`
		WaitSec int    `json:"wait_sec"`
	}
	if err := decodeStrictObject(rawArgs, askGetFields, &args); err != nil {
		return nil, false, err
	}
	askID := strings.TrimSpace(args.AskID)
	if askID == "" || len(askID) > maxIDBytes || hasControlChar(askID) {
		return nil, false, errors.New("ask_id is invalid")
	}
	if args.WaitSec < 0 {
		return nil, false, errors.New("wait_sec must be >= 0")
	}
	if args.WaitSec > maxWaitSeconds {
		args.WaitSec = maxWaitSeconds
	}
	a, err := s.hub.Store().GetAsk(askID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && a.OwnerClientID != client.id) {
		return nil, false, errors.New("ask not found")
	}
	if err != nil {
		log.Printf("mcp: client=%s tool=ask_get kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("ask_get failed")
	}
	if a.Status == "pending" && args.WaitSec > 0 {
		select {
		case client.waitSem <- struct{}{}:
			defer func() { <-client.waitSem }()
		default:
			return nil, false, errors.New("too many concurrent ask_get waits")
		}
		a, err = s.hub.WaitAsk(ctx, askID, time.Duration(args.WaitSec)*time.Second)
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, errors.New("ask not found")
		}
		if err != nil {
			log.Printf("mcp: client=%s tool=ask_get kind=%s", client.id, classifyMCPError(err))
			return nil, false, errors.New("ask_get failed")
		}
	}
	data, _ := json.Marshal(toMCPAsk(a))
	return data, false, nil
}

func (s *Server) toolAskCancel(ctx context.Context, client *mcpClient, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		AskID string `json:"ask_id"`
	}
	if err := decodeStrictObject(rawArgs, askCancelFields, &args); err != nil {
		return nil, false, err
	}
	askID := strings.TrimSpace(args.AskID)
	if askID == "" || len(askID) > maxIDBytes || hasControlChar(askID) {
		return nil, false, errors.New("ask_id is invalid")
	}
	a, err := s.hub.Store().GetAsk(askID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && a.OwnerClientID != client.id) {
		return nil, false, errors.New("ask not found")
	}
	if err != nil {
		log.Printf("mcp: client=%s tool=ask_cancel kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("ask_cancel failed")
	}
	err = s.hub.CancelAsk(ctx, askID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, errors.New("ask not found")
	}
	if err != nil {
		log.Printf("mcp: client=%s tool=ask_cancel kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("ask_cancel failed")
	}
	a, err = s.hub.Store().GetAsk(askID)
	if err != nil {
		log.Printf("mcp: client=%s tool=ask_cancel kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("ask_cancel failed")
	}
	data, _ := json.Marshal(mcpAskCancelResult{ID: a.ID, Status: a.Status, AnsweredAt: a.AnsweredAt})
	return data, false, nil
}

func (s *Server) toolInboxPull(client *mcpClient, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Agent        string `json:"agent"`
		Limit        int    `json:"limit"`
		IncludeAcked bool   `json:"include_acked"`
	}
	if err := decodeStrictObject(rawArgs, inboxPullFields, &args); err != nil {
		return nil, false, err
	}
	if client.agent == "" {
		return nil, false, errors.New("inbox is not enabled for this client")
	}
	if agent := strings.TrimSpace(args.Agent); agent != "" && agent != client.agent {
		return nil, false, errors.New("agent must match client agent")
	}
	if args.Limit < 0 {
		return nil, false, errors.New("limit must be >= 0")
	}
	limit := args.Limit
	if limit == 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	items, err := s.hub.Store().ListInboxMessages(client.agent, args.IncludeAcked, limit)
	if err != nil {
		log.Printf("mcp: client=%s tool=inbox_pull kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("inbox_pull failed")
	}
	messages := make([]mcpInboxMessage, 0, len(items))
	for _, item := range items {
		messages = append(messages, mcpInboxMessage{
			ID:        item.ID,
			Agent:     item.Agent,
			Channel:   item.Channel,
			Text:      item.Text,
			Status:    item.Status,
			CreatedAt: item.CreatedAt,
			AckedAt:   item.AckedAt,
		})
	}
	data, _ := json.Marshal(struct {
		Agent    string            `json:"agent"`
		Count    int               `json:"count"`
		Messages []mcpInboxMessage `json:"messages"`
	}{Agent: client.agent, Count: len(messages), Messages: messages})
	return data, false, nil
}

func (s *Server) toolInboxAck(client *mcpClient, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct {
		Agent string   `json:"agent"`
		IDs   []string `json:"ids"`
	}
	if err := decodeStrictObject(rawArgs, inboxAckFields, &args); err != nil {
		return nil, false, err
	}
	if client.agent == "" {
		return nil, false, errors.New("inbox is not enabled for this client")
	}
	if agent := strings.TrimSpace(args.Agent); agent != "" && agent != client.agent {
		return nil, false, errors.New("agent must match client agent")
	}
	if len(args.IDs) == 0 || len(args.IDs) > maxInboxAckIDs {
		return nil, false, fmt.Errorf("ids must contain between 1 and %d message ids", maxInboxAckIDs)
	}
	ids := make([]string, 0, len(args.IDs))
	for _, rawID := range args.IDs {
		id := strings.TrimSpace(rawID)
		if id == "" || len(id) > maxIDBytes || hasControlChar(id) {
			return nil, false, errors.New("each message id must be non-empty without control characters")
		}
		ids = append(ids, id)
	}
	count, err := s.hub.Store().AckInboxMessages(client.agent, ids, s.now().Unix())
	if err != nil {
		log.Printf("mcp: client=%s tool=inbox_ack kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("inbox_ack failed")
	}
	data, _ := json.Marshal(struct {
		Agent string `json:"agent"`
		Acked int64  `json:"acked"`
	}{Agent: client.agent, Acked: count})
	return data, false, nil
}

func (s *Server) toolHubStatus(client *mcpClient, rawArgs json.RawMessage) ([]byte, bool, error) {
	var args struct{}
	if err := decodeStrictObject(rawArgs, emptyFields, &args); err != nil {
		return nil, false, err
	}
	pendingAsks, err := s.hub.Store().CountPendingAsksByOwner(client.id)
	if err != nil {
		log.Printf("mcp: client=%s tool=hub_status kind=%s", client.id, classifyMCPError(err))
		return nil, false, errors.New("hub_status failed")
	}
	pendingInbox := 0
	if client.agent != "" {
		pendingInbox, err = s.hub.Store().CountPendingInbox(client.agent)
		if err != nil {
			log.Printf("mcp: client=%s tool=hub_status kind=%s", client.id, classifyMCPError(err))
			return nil, false, errors.New("hub_status failed")
		}
	}
	data, _ := json.Marshal(struct {
		Channel      string `json:"channel"`
		ClientID     string `json:"client_id"`
		Source       string `json:"source"`
		Agent        string `json:"agent,omitempty"`
		PendingAsks  int    `json:"pending_asks"`
		PendingInbox int    `json:"pending_inbox"`
	}{
		Channel:      s.hub.ChannelName(),
		ClientID:     client.id,
		Source:       client.source,
		Agent:        client.agent,
		PendingAsks:  pendingAsks,
		PendingInbox: pendingInbox,
	})
	return data, false, nil
}

func resolveNotifySource(client *mcpClient, raw string) (string, error) {
	src := strings.TrimSpace(raw)
	if src == "" || src == client.source {
		return client.source, nil
	}
	if !client.allowSourceSublabel {
		return "", errors.New("source must match client source")
	}
	label := strings.TrimPrefix(src, client.source+"/")
	if !sublabelPattern.MatchString(label) || config.IsReservedMCPName(label) {
		return "", errors.New("source sublabel is invalid or reserved")
	}
	return client.source + "/" + label, nil
}

func resolveReplyRouting(client *mcpClient, requested *bool, rawAgent string) (bool, string, error) {
	agent := strings.TrimSpace(rawAgent)
	if !client.allowReply {
		if requested != nil && *requested {
			return false, "", errors.New("allow_reply is not permitted for this client")
		}
		if agent != "" {
			return false, "", errors.New("reply_agent is not permitted when allow_reply is disabled")
		}
		return false, "", nil
	}
	if client.agent == "" {
		return false, "", errors.New("allow_reply is not configured for this client")
	}
	allowReply := true
	if requested != nil {
		allowReply = *requested
	}
	if !allowReply {
		if agent != "" && agent != client.agent {
			return false, "", errors.New("reply_agent must match client agent")
		}
		return false, "", nil
	}
	if agent != "" && agent != client.agent {
		return false, "", errors.New("reply_agent must match client agent")
	}
	return true, client.agent, nil
}

func toMCPNotification(n store.Notification) mcpNotification {
	return mcpNotification{
		ID:        n.ID,
		Source:    n.Source,
		Level:     n.Level,
		Title:     n.Title,
		Body:      n.Body,
		Channel:   n.Channel,
		Status:    n.Status,
		CreatedAt: n.CreatedAt,
	}
}

func toMCPAsk(a store.Ask) mcpAsk {
	replyText := ""
	if a.Status == "answered" {
		replyText = a.ReplyText
	}
	return mcpAsk{
		ID:           a.ID,
		Source:       a.Source,
		Prompt:       a.Prompt,
		Options:      a.Options,
		TimeoutSec:   a.TimeoutSec,
		Channel:      a.Channel,
		Status:       a.Status,
		ReplyChoice:  a.ReplyChoice,
		ReplyText:    replyText,
		CreatedAt:    a.CreatedAt,
		AnsweredAt:   a.AnsweredAt,
		ResponseKind: a.ResponseKind,
		ChoiceIndex:  a.ChoiceIndex,
	}
}

func filterToolDefinitions(allowed map[string]bool) []toolDefinition {
	all := toolDefinitions()
	out := make([]toolDefinition, 0, len(allowed))
	for _, def := range all {
		if allowed[def.Name] {
			out = append(out, def)
		}
	}
	return out
}

func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "notify_send",
			Description: "Send a single-card one-way notification to the user's configured chat channel (Feishu/Telegram). Source and optional reply routing are strictly bound to the authenticated client.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"title":       {Type: "string", Description: "Short notification title (max 200 chars, single line)"},
					"body":        {Type: "string", Description: "Notification markdown/text body (max 3500 chars; total rendered card max 3800 chars)"},
					"level":       {Type: "string", Description: "Severity badge", Enum: []string{"info", "warn", "error", "success"}},
					"source":      {Type: "string", Description: "Optional display source matching the client source (or sublabel if enabled for this client)"},
					"allow_reply": {Type: "boolean", Description: "Route user replies on this card to the client's bound inbox (defaults to client policy; rejected if disabled for client)"},
					"reply_agent": {Type: "string", Description: "Optional inbox agent matching the client's bound agent"},
				},
			},
			Annotations: toolAnnotations{
				ReadOnlyHint:    false,
				DestructiveHint: false,
				IdempotentHint:  false,
				OpenWorldHint:   true,
			},
		},
		{
			Name:        "ask_create",
			Description: "Send a single-card interactive approval/question card prefixed with client provenance and return immediately with ask_id (status='pending'). Call ask_get afterward to poll or short-wait for the answer.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"prompt":      {Type: "string", Description: "Question or approval request shown to the user (formatted text including provenance header max 3200 chars)"},
					"options":     {Type: "array", Description: "Optional clickable choice buttons (max 10 items, each max 64 chars)", Items: &schemaProperty{Type: "string"}},
					"timeout_sec": {Type: "integer", Description: "Expiration timeout in seconds (default 600, max 86400)"},
					"source":      {Type: "string", Description: "Optional source tag matching the client's bound source"},
				},
				Required: []string{"prompt"},
			},
			Annotations: toolAnnotations{
				ReadOnlyHint:    false,
				DestructiveHint: false,
				IdempotentHint:  false,
				OpenWorldHint:   true,
			},
		},
		{
			Name:        "ask_get",
			Description: "Read the status and user reply of an ask owned by this client. Pass wait_sec (0..25) to short-wait for a response.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"ask_id":   {Type: "string", Description: "Ask ID returned by ask_create"},
					"wait_sec": {Type: "integer", Description: "Optional short-wait duration in seconds (0..25, default 0)"},
				},
				Required: []string{"ask_id"},
			},
			Annotations: toolAnnotations{
				ReadOnlyHint:    true,
				DestructiveHint: false,
				IdempotentHint:  true,
				OpenWorldHint:   false,
			},
		},
		{
			Name:        "ask_cancel",
			Description: "Cancel a pending ask owned by this client and update the chat card to canceled. Returns only cancellation status metadata.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"ask_id": {Type: "string", Description: "Ask ID to cancel"},
				},
				Required: []string{"ask_id"},
			},
			Annotations: toolAnnotations{
				ReadOnlyHint:    false,
				DestructiveHint: true,
				IdempotentHint:  true,
				OpenWorldHint:   true,
			},
		},
		{
			Name:        "inbox_pull",
			Description: "Pull pending messages routed to this client's bound agent inbox (oldest first). Call inbox_ack after processing.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"agent":         {Type: "string", Description: "Optional agent name matching this client's bound agent"},
					"limit":         {Type: "integer", Description: "Maximum messages to return (1..50, default 10)"},
					"include_acked": {Type: "boolean", Description: "Include already acknowledged messages (default false)"},
				},
			},
			Annotations: toolAnnotations{
				ReadOnlyHint:    true,
				DestructiveHint: false,
				IdempotentHint:  true,
				OpenWorldHint:   false,
			},
		},
		{
			Name:        "inbox_ack",
			Description: "Mark processed inbox message IDs for this client's bound agent as acknowledged.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]schemaProperty{
					"agent": {Type: "string", Description: "Optional agent name matching this client's bound agent"},
					"ids":   {Type: "array", Description: "Inbox message IDs to acknowledge (1..50 items)", Items: &schemaProperty{Type: "string"}},
				},
				Required: []string{"ids"},
			},
			Annotations: toolAnnotations{
				ReadOnlyHint:    false,
				DestructiveHint: false,
				IdempotentHint:  true,
				OpenWorldHint:   false,
			},
		},
		{
			Name:        "hub_status",
			Description: "Read channel name and this client's own pending ask and inbox counts for connection verification.",
			InputSchema: jsonSchema{
				Type: "object",
			},
			Annotations: toolAnnotations{
				ReadOnlyHint:    true,
				DestructiveHint: false,
				IdempotentHint:  true,
				OpenWorldHint:   false,
			},
		},
	}
}

func isWriteTool(name string) bool {
	switch name {
	case "notify_send", "ask_create", "ask_cancel", "inbox_ack":
		return true
	}
	return false
}

func isSupportedProtocolVersion(version string) bool {
	switch version {
	case "2025-06-18", "2025-03-26", "2024-11-05":
		return true
	}
	return false
}

func isAllowedProtocolHeader(values []string) bool {
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	return isSupportedProtocolVersion(values[0])
}

func isJSONContentType(values []string) bool {
	if len(values) != 1 {
		return false
	}
	mediaType, params, err := mime.ParseMediaType(values[0])
	if err != nil || mediaType != "application/json" {
		return false
	}
	if charset, ok := params["charset"]; ok && !strings.EqualFold(charset, "utf-8") {
		return false
	}
	return true
}

func parseRequestHost(raw string) (string, bool) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/@?#%") {
		return "", false
	}
	if strings.HasPrefix(raw, "[") {
		if strings.HasSuffix(raw, "]") {
			addr, err := netip.ParseAddr(raw[1 : len(raw)-1])
			if err != nil || !addr.Is6() || addr.Zone() != "" {
				return "", false
			}
			return addr.String(), true
		}
		h, port, err := net.SplitHostPort(raw)
		if err != nil || !validPort(port) {
			return "", false
		}
		addr, err := netip.ParseAddr(h)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false
		}
		return addr.String(), true
	}
	host := raw
	if strings.Contains(raw, ":") {
		h, port, err := net.SplitHostPort(raw)
		if err != nil || h == "" || !validPort(port) {
			return "", false
		}
		host = h
	}
	host = strings.ToLower(host)
	if host == "" || strings.HasSuffix(host, ".") || strings.ContainsAny(host, "[]") {
		return "", false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.Is4() {
			return "", false
		}
		return addr.String(), true
	}
	return host, true
}

func validPort(port string) bool {
	num, err := strconv.Atoi(port)
	return err == nil && num >= 1 && num <= 65535 && strconv.Itoa(num) == port
}

func validateJSONDocument(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := walkJSONValue(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func walkJSONValue(dec *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("JSON nesting too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if delim == '{' {
		seen := make(map[string]bool)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("expected JSON object key")
			}
			if seen[key] {
				return errors.New("duplicate JSON key")
			}
			seen[key] = true
			if err := walkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return errors.New("unclosed JSON object")
		}
		return nil
	}
	if delim == '[' {
		for dec.More() {
			if err := walkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return errors.New("unclosed JSON array")
		}
		return nil
	}
	return errors.New("unexpected JSON delimiter")
}

func decodeObjectFields(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("expected JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, errors.New("invalid JSON object")
	}
	return fields, nil
}

func validateAllowedFields(fields map[string]json.RawMessage, allowed map[string]bool) error {
	for key, val := range fields {
		if !allowed[key] {
			return errors.New("unknown field")
		}
		if bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			return errors.New("null field is not allowed")
		}
	}
	return nil
}

func decodeStrictObject(raw []byte, allowed map[string]bool, dst any) error {
	fields, err := decodeObjectFields(raw)
	if err != nil {
		return err
	}
	if err := validateAllowedFields(fields, allowed); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errors.New("invalid arguments")
	}
	return nil
}

func isValidRequestID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '"' {
		return true
	}
	return jsonIntPattern.Match(trimmed)
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func classifyMCPError(err error) string {
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline"
	}
	if errors.Is(err, store.ErrNotFound) {
		return "not_found"
	}
	if errors.Is(err, store.ErrPendingLimit) {
		return "pending_limit"
	}
	if errors.Is(err, hub.ErrReplyLinkFailed) {
		return "reply_link_failed"
	}
	return "internal"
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

func newSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "mcp_" + hex.EncodeToString(raw[:]), nil
}
