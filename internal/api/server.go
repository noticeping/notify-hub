package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"notify-hub/internal/hub"
	"notify-hub/internal/store"
)

type Server struct {
	hub   *hub.Hub
	token string
}

func NewServer(h *hub.Hub, token string) http.Handler {
	s := &Server{hub: h, token: token}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("POST /api/v1/notifications", s.createNotification)
	mux.HandleFunc("GET /api/v1/notifications", s.listNotifications)
	mux.HandleFunc("POST /api/v1/asks", s.createAsk)
	mux.HandleFunc("GET /api/v1/asks/{id}", s.getAsk)
	mux.HandleFunc("POST /api/v1/asks/{id}/cancel", s.cancelAsk)
	mux.HandleFunc("GET /api/v1/inbox", s.listInbox)
	mux.HandleFunc("POST /api/v1/inbox/ack", s.ackInbox)
	mux.HandleFunc("GET /api/v1/status", s.status)
	return s.authorize(mux)
}

func (s *Server) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || len(provided) != len(s.token) || subtle.ConstantTimeCompare([]byte(provided), []byte(s.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(struct {
		OK bool `json:"ok"`
	}{OK: true})
}

type notificationRequest struct {
	Source       string `json:"source"`
	Level        string `json:"level"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	SessionID    string `json:"session_id"`
	ReplyToInbox bool   `json:"reply_to_inbox"`
	InboxAgent   string `json:"inbox_agent"`
}

func (s *Server) createNotification(w http.ResponseWriter, r *http.Request) {
	var req notificationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Title) == "" && strings.TrimSpace(req.Body) == "" {
		http.Error(w, "title or body is required", http.StatusBadRequest)
		return
	}
	if req.Level == "" {
		req.Level = "info"
	}
	switch req.Level {
	case "info", "warn", "error", "success":
	default:
		http.Error(w, "invalid level", http.StatusBadRequest)
		return
	}
	n, err := s.hub.Notify(r.Context(), hub.NotifyInput{
		Source: req.Source, Level: req.Level, Title: req.Title, Body: req.Body, SessionID: req.SessionID,
		ReplyToInbox: req.ReplyToInbox, InboxAgent: req.InboxAgent,
	})
	if err != nil && !errors.Is(err, hub.ErrReplyLinkFailed) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(n)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(n)
}

func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	if limit > 100 {
		limit = 100
	}
	items, err := s.hub.Store().ListNotifications(limit)
	if err != nil {
		http.Error(w, "could not list notifications", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(items)
}

type askRequest struct {
	Source     string   `json:"source"`
	Prompt     string   `json:"prompt"`
	Options    []string `json:"options"`
	TimeoutSec int      `json:"timeout_sec"`
	Wait       *bool    `json:"wait"`
}

func (s *Server) createAsk(w http.ResponseWriter, r *http.Request) {
	var req askRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Prompt) == "" || req.TimeoutSec < 0 || int64(req.TimeoutSec) > (1<<63-1)/int64(time.Second) {
		http.Error(w, "prompt is required and timeout_sec must fit a duration", http.StatusBadRequest)
		return
	}
	wait := true
	if req.Wait != nil {
		wait = *req.Wait
	}
	timeout := time.Duration(req.TimeoutSec) * time.Second
	if req.TimeoutSec == 0 {
		timeout = 10 * time.Minute
	}
	a, err := s.hub.Ask(r.Context(), hub.AskInput{
		Source: req.Source, Prompt: req.Prompt, Options: req.Options, Timeout: timeout, Wait: wait,
	})
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(a)
		return
	}
	status := http.StatusCreated
	if wait && (a.Status == "timeout" || a.Status == "canceled") {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(a)
}

func (s *Server) getAsk(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	waitSec := 0
	if q.Has("wait_sec") {
		parsed, err := strconv.Atoi(q.Get("wait_sec"))
		if err != nil || parsed < 0 || parsed > 25 {
			http.Error(w, "invalid wait_sec", http.StatusBadRequest)
			return
		}
		waitSec = parsed
	}
	a, err := s.hub.WaitAsk(r.Context(), r.PathValue("id"), time.Duration(waitSec)*time.Second)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "could not read ask", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(a)
}

func (s *Server) cancelAsk(w http.ResponseWriter, r *http.Request) {
	err := s.hub.CancelAsk(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "could not cancel ask", http.StatusInternalServerError)
		return
	}
	a, err := s.hub.Store().GetAsk(r.PathValue("id"))
	if err != nil {
		http.Error(w, "could not read ask", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(a)
}

func (s *Server) listInbox(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	agent := q.Get("agent")
	if agent == "" {
		agent = s.hub.DefaultInboxAgent()
	}
	includeAcked := false
	if q.Has("include_acked") {
		switch q.Get("include_acked") {
		case "true", "1":
			includeAcked = true
		case "false", "0":
		default:
			http.Error(w, "invalid include_acked", http.StatusBadRequest)
			return
		}
	}
	limit := 20
	if q.Has("limit") {
		parsed, err := strconv.Atoi(q.Get("limit"))
		if err != nil || parsed < 1 || parsed > 100 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	items, err := s.hub.Store().ListInboxMessages(agent, includeAcked, limit)
	if err != nil {
		http.Error(w, "could not list inbox messages", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

func (s *Server) ackInbox(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Agent string   `json:"agent"`
		IDs   []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.IDs) == 0 {
		http.Error(w, "ids are required", http.StatusBadRequest)
		return
	}
	if req.Agent == "" {
		req.Agent = s.hub.DefaultInboxAgent()
	}
	count, err := s.hub.Store().AckInboxMessages(req.Agent, req.IDs, time.Now().Unix())
	if err != nil {
		http.Error(w, "could not acknowledge inbox messages", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Acked int64 `json:"acked"`
	}{Acked: count})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	status, err := s.hub.Status(r.Context())
	if err != nil {
		http.Error(w, "could not read status", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(status)
}
