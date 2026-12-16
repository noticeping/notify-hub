package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/runner"
	"notify-hub/internal/store"
)

var ErrReplyLinkFailed = errors.New("reply link failed")

type Hub struct {
	cfg               config.Config
	store             *store.Store
	ch                channel.Channel
	mu                sync.Mutex
	askWaiters        map[string][]chan store.Ask
	promptHandler     func(context.Context, PromptRequest)
	stopHandler       func(chatID, runID string) (string, bool)
	runner            runner.Runner
	wakeEmail         WakeEmailSender
	activeRuns        map[string]*activeRun
	pendingReplaces   map[string]pendingReplace
	progressInterval  time.Duration
	heartbeatInterval time.Duration
}

type WakeEmailSender interface {
	Send(ctx context.Context, subject, text string) (string, error)
}

type NotifyInput struct {
	Source       string
	Level        string
	Title        string
	Body         string
	SessionID    string
	ReplyToInbox bool
	InboxAgent   string
}

type StatusSnapshot struct {
	DefaultProject string          `json:"default_project"`
	Projects       []string        `json:"projects"`
	Channel        string          `json:"channel"`
	PendingAsks    int             `json:"pending_asks"`
	PendingInbox   int             `json:"pending_inbox"`
	RecentSessions []store.Session `json:"recent_sessions"`
	ActiveRuns     int             `json:"active_runs"`
}

func New(cfg config.Config, database *store.Store, ch channel.Channel) *Hub {
	return &Hub{
		cfg:               cfg,
		store:             database,
		ch:                ch,
		askWaiters:        make(map[string][]chan store.Ask),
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
	text := NotifyDisplayText(input.Source, input.Level, input.Title, input.Body)
	chatID := h.ch.DefaultChatID()
	msgID, sendErr := h.ch.Send(ctx, channel.OutboundMessage{ChatID: chatID, Text: text})
	if sendErr == nil {
		n.Status, n.ExternalMsgID = "sent", msgID
	}
	if sendErr != nil {
		n.Status, n.Error = "failed", sendErr.Error()
	}
	if err := h.store.UpdateNotificationDelivery(n.ID, n.Status, n.ExternalMsgID, n.Error); err != nil {
		return n, err
	}
	if sendErr == nil && input.ReplyToInbox && msgID != "" {
		targetAgent := input.InboxAgent
		if targetAgent == "" {
			targetAgent = input.Source
		}
		if targetAgent == "" {
			targetAgent = h.DefaultInboxAgent()
		}
		if err := h.store.PutMessageLink(store.MessageLink{
			Channel:       n.Channel,
			ChatID:        chatID,
			ExternalMsgID: msgID,
			Kind:          "inbox",
			TargetID:      targetAgent,
			CreatedAt:     time.Now().Unix(),
		}); err != nil {
			return n, errors.Join(ErrReplyLinkFailed, err)
		}
	}
	return n, sendErr
}

func (h *Hub) DefaultInboxAgent() string {
	if h.cfg.MCP.DefaultAgent != "" {
		return h.cfg.MCP.DefaultAgent
	}
	return "muse"
}

func (h *Hub) EnqueueInbox(agent, chName, chatID, sender, senderID, text, replyToMsgID, externalMsgID string) (store.InboxMessage, bool, error) {
	id, err := newID("m")
	if err != nil {
		return store.InboxMessage{}, false, err
	}
	if agent == "" {
		agent = h.DefaultInboxAgent()
	}
	if chName == "" {
		chName = h.ch.Name()
	}
	msg := store.InboxMessage{
		ID:            id,
		Agent:         agent,
		Channel:       chName,
		ChatID:        chatID,
		Sender:        sender,
		SenderID:      senderID,
		ExternalMsgID: externalMsgID,
		Text:          text,
		ReplyToMsgID:  replyToMsgID,
		Status:        "pending",
		CreatedAt:     time.Now().Unix(),
	}
	return h.store.CreateInboxMessage(msg)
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
	pendingInbox, err := h.store.CountPendingInbox("")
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
		PendingInbox:   pendingInbox,
		RecentSessions: sessions,
		ActiveRuns:     activeRuns,
	}, nil
}

func (h *Hub) Store() *store.Store { return h.store }

func NotifyDisplayText(source, level, title, body string) string {
	icon := "ℹ️"
	switch level {
	case "success":
		icon = "✅"
	case "warn":
		icon = "⚠️"
	case "error":
		icon = "❌"
	}
	text := icon
	if source != "" {
		text += " [" + source + "]"
	}
	if title != "" {
		text += " " + title
	}
	if body != "" {
		text += "\n" + body
	}
	return text
}

func (h *Hub) ChannelName() string { return h.ch.Name() }

func (h *Hub) AttachWakeEmail(sender WakeEmailSender) { h.wakeEmail = sender }
