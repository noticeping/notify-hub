package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sort"
	"sync"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/runner"
	"notify-hub/internal/store"
)

type Hub struct {
	cfg              config.Config
	store            *store.Store
	ch               channel.Channel
	mu               sync.Mutex
	pendingAsks      map[string]chan store.Ask
	promptHandler    func(context.Context, PromptRequest)
	stopHandler      func(chatID, runID string) (string, bool)
	runner            runner.Runner
	activeRuns        map[string]*activeRun
	pendingReplaces   map[string]pendingReplace
	progressInterval  time.Duration
	heartbeatInterval time.Duration
}

type NotifyInput struct {
	Source    string
	Level     string
	Title     string
	Body      string
	SessionID string
}

type StatusSnapshot struct {
	DefaultProject string          `json:"default_project"`
	Projects       []string        `json:"projects"`
	Channel        string          `json:"channel"`
	PendingAsks    int             `json:"pending_asks"`
	RecentSessions []store.Session `json:"recent_sessions"`
	ActiveRuns     int             `json:"active_runs"`
}

func New(cfg config.Config, database *store.Store, ch channel.Channel) *Hub {
	return &Hub{
		cfg:               cfg,
		store:             database,
		ch:                ch,
		pendingAsks:       make(map[string]chan store.Ask),
		activeRuns:        make(map[string]*activeRun),
		pendingReplaces:   make(map[string]pendingReplace),
		progressInterval:  2500 * time.Millisecond,
		heartbeatInterval: 15 * time.Second,
	}
}

func newID(prefix string) (string, error) {
	var raw [5]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + "_" + hex.EncodeToString(raw[:]), nil
}

func (h *Hub) Notify(ctx context.Context, input NotifyInput) (store.Notification, error) {
	id, err := newID("n")
	if err != nil {
		return store.Notification{}, err
	}
	n := store.Notification{
		ID: id, Source: input.Source, Level: input.Level, Title: input.Title,
		Body: input.Body, SessionID: input.SessionID, Channel: h.ch.Name(), Status: "pending", CreatedAt: time.Now().Unix(),
	}
	if err := h.store.CreateNotification(n); err != nil {
		return store.Notification{}, err
	}
	icon := "ℹ️"
	switch input.Level {
	case "success":
		icon = "✅"
	case "warn":
		icon = "⚠️"
	case "error":
		icon = "❌"
	}
	text := icon
	if input.Source != "" {
		text += " [" + input.Source + "]"
	}
	if input.Title != "" {
		text += " " + input.Title
	}
	if input.Body != "" {
		text += "\n" + input.Body
	}
	msgID, sendErr := h.ch.Send(ctx, channel.OutboundMessage{ChatID: h.ch.DefaultChatID(), Text: text})
	if sendErr == nil {
		n.Status, n.ExternalMsgID = "sent", msgID
	}
	if sendErr != nil {
		n.Status, n.Error = "failed", sendErr.Error()
	}
	if err := h.store.UpdateNotificationDelivery(n.ID, n.Status, n.ExternalMsgID, n.Error); err != nil {
		return n, err
	}
	return n, sendErr
}

func (h *Hub) Status(context.Context) (StatusSnapshot, error) {
	projects := make([]string, 0, len(h.cfg.Projects))
	for name := range h.cfg.Projects {
		projects = append(projects, name)
	}
	sort.Strings(projects)
	tasks, err := h.store.ListPendingAsks()
	if err != nil {
		return StatusSnapshot{}, err
	}
	sessions, err := h.store.ListSessions(10)
	if err != nil {
		return StatusSnapshot{}, err
	}
	h.mu.Lock()
	activeRuns := len(h.activeRuns)
	h.mu.Unlock()
	return StatusSnapshot{
		DefaultProject: h.cfg.DefaultProject,
		Projects:       projects,
		Channel:        h.ch.Name(),
		PendingAsks:    len(tasks),
		RecentSessions: sessions,
		ActiveRuns:     activeRuns,
	}, nil
}

func (h *Hub) Store() *store.Store { return h.store }
