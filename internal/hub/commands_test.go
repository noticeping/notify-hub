package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/mailer"
	"notify-hub/internal/store"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recordingChannel struct {
	messages []channel.OutboundMessage
	answers  []string
}

func (*recordingChannel) Name() string          { return "telegram" }
func (*recordingChannel) DefaultChatID() string { return "1" }
func (c *recordingChannel) Send(_ context.Context, m channel.OutboundMessage) (string, error) {
	c.messages = append(c.messages, m)
	return "m1", nil
}
func (*recordingChannel) Edit(context.Context, string, string, channel.OutboundMessage) error {
	return nil
}
func (*recordingChannel) SendDocument(context.Context, channel.Document) (string, error) {
	return "d1", nil
}
func (c *recordingChannel) AnswerCallback(_ context.Context, _, text string) error {
	c.answers = append(c.answers, text)
	return nil
}
func (*recordingChannel) Start(context.Context, func(channel.InboundEvent)) error { return nil }

func TestInboundAskReplyAndNormalText(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "commands.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ch := &recordingChannel{}
	h := New(config.Config{DefaultProject: "work", Projects: map[string]string{"work": "/work"}}, db, ch)
	a, err := h.Ask(context.Background(), AskInput{Prompt: "choose", Options: []string{"yes", "no"}})
	if err != nil {
		t.Fatal(err)
	}
	link, err := db.GetMessageLink(a.Channel, "1", a.ExternalMsgID)
	if err != nil || link.ChatID != "1" || link.TargetID != a.ID {
		t.Fatalf("ask link=%+v err=%v", link, err)
	}
	if a.ChatID != "1" || a.ChoiceIndex != -1 || a.ResponseKind != "" {
		t.Fatalf("pending=%+v", a)
	}
	ev := channel.InboundEvent{Channel: "telegram", ChatID: "other", UserID: "user", Username: "alice", CallbackID: "cb", CallbackData: "ask:" + a.ID + ":1", CallbackMsgID: a.ExternalMsgID}
	h.HandleInbound(t.Context(), ev)
	ev.ChatID = "1"
	ev.CallbackMsgID = "wrong"
	h.HandleInbound(t.Context(), ev)
	got, err := db.GetAsk(a.ID)
	if err != nil || got.Status != "pending" || len(ch.answers) != 2 || ch.answers[0] == "已提交" || ch.answers[1] == "已提交" {
		t.Fatalf("mismatch ask=%+v answers=%v err=%v", got, ch.answers, err)
	}
	ev.CallbackMsgID = a.ExternalMsgID
	h.HandleInbound(t.Context(), ev)
	got, err = db.GetAsk(a.ID)
	if err != nil || got.Status != "answered" || got.ResponseKind != "button" || got.ChoiceIndex != 1 ||
		got.ActorID != "user" || got.RepliedBy != "alice" || got.ReplyChoice != "no" || got.ReplyText != "" ||
		len(ch.answers) != 3 || ch.answers[2] != "已提交" {
		t.Fatalf("ask=%+v answers=%v err=%v", got, ch.answers, err)
	}
	const hint = "已作为文本反馈记录（如需确认选项请直接点击卡片按钮）"
	for _, tc := range []struct{ text, receipt string }{
		{"/srv/app", "已收到回复"}, {"批准", hint}, {"同意", hint}, {"YES", hint}, {"free text", "已收到回复"},
	} {
		textAsk, err := h.Ask(t.Context(), AskInput{Prompt: "reply", Options: []string{"yes"}})
		if err != nil {
			t.Fatal(err)
		}
		h.HandleInbound(t.Context(), channel.InboundEvent{Channel: "telegram", ChatID: "1", UserID: "user", Username: "alice", ReplyToMsgID: textAsk.ExternalMsgID, Text: tc.text})
		got, err = db.GetAsk(textAsk.ID)
		receipt := ch.messages[len(ch.messages)-1].Text
		if err != nil || got.ReplyText != tc.text || got.ReplyChoice != "" || got.ResponseKind != "text" || got.ChoiceIndex != -1 ||
			got.ActorID != "user" || got.RepliedBy != "alice" || receipt != tc.receipt {
			t.Fatalf("reply ask=%+v receipt=%q err=%v", got, receipt, err)
		}
	}
	pending, err := h.Ask(context.Background(), AskInput{Prompt: "still pending"})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	h.SetPromptHandler(func(context.Context, PromptRequest) { count++ })
	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "ordinary text"})
	got, err = db.GetAsk(pending.ID)
	if count != 1 || err != nil || got.Status != "pending" {
		t.Fatalf("prompt count=%d", count)
	}
}

func TestLateAskCallbackAndCrossChatReply(t *testing.T) {
	h, db := newTestHub(t)
	a := store.Ask{ID: "a_expired", Status: "pending", ChatID: "one", ExternalMsgID: "card", Options: []string{"yes"}, CreatedAt: time.Now().Unix() - 10, TimeoutSec: 5}
	if err := db.CreateAsk(a); err != nil {
		t.Fatal(err)
	}
	h.HandleInbound(t.Context(), channel.InboundEvent{ChatID: "one", CallbackID: "cb", CallbackData: "ask:" + a.ID + ":0", CallbackMsgID: "card"})
	got, err := db.GetAsk(a.ID)
	if err != nil || got.Status != "pending" || got.ResponseKind != "" || got.ChoiceIndex != -1 {
		t.Fatalf("late callback=%+v err=%v", got, err)
	}
	a.ID = "a_live"
	a.TimeoutSec = 60
	if err := db.CreateAsk(a); err != nil {
		t.Fatal(err)
	}
	if err := db.PutMessageLink(store.MessageLink{Channel: "noop", ExternalMsgID: "card", Kind: "ask", TargetID: a.ID}); err != nil {
		t.Fatal(err)
	}
	h.HandleInbound(t.Context(), channel.InboundEvent{Channel: "noop", ChatID: "two", ReplyToMsgID: "card", Text: "yes"})
	got, err = db.GetAsk(a.ID)
	if err != nil || got.Status != "pending" {
		t.Fatalf("cross-chat reply=%+v err=%v", got, err)
	}
}

func TestCommandsAndPreciseRunReply(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "commands.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ch := &recordingChannel{}
	h := New(config.Config{DefaultProject: "work", Projects: map[string]string{"work": "/work", "other": "/other"}, Codex: config.CodexConfig{DefaultSandbox: "workspace-write"}}, db, ch)
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/projects"})
	if len(ch.messages) != 1 || !strings.Contains(ch.messages[0].Text, "work") {
		t.Fatal(ch.messages)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", CallbackID: "p", CallbackData: "proj:other"})
	state, _ := db.GetChatState("1")
	if state.ActiveProject != "other" {
		t.Fatal(state)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/bind ext-1 work"})
	sessions, err := db.ListSessions(10)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions=%v err=%v", sessions, err)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", CallbackID: "s", CallbackData: "sess:" + sessions[0].ID})
	state, _ = db.GetChatState("1")
	if state.ActiveSessionID != sessions[0].ID {
		t.Fatal(state)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/sessions"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/use ext-1"})
	var requests []PromptRequest
	h.SetPromptHandler(func(_ context.Context, r PromptRequest) { requests = append(requests, r) })
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/new other fix it"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/ro inspect"})
	state, _ = db.GetChatState("1")
	if state.DefaultSandbox != "workspace-write" {
		t.Fatal(state)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/sandbox read-only"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/resume-last continue"})
	if len(requests) != 3 || requests[0].Project != "other" || requests[1].Sandbox != "read-only" || requests[1].ExternalID != "ext-1" || requests[2].Mode != "resume_last" {
		t.Fatalf("requests=%+v", requests)
	}
	if requests[0].SessionID != "" {
		t.Fatalf("new request unexpectedly resumed a session: %+v", requests[0])
	}
	if err := db.PutMessageLink(store.MessageLink{Channel: "telegram", ExternalMsgID: "result-1", Kind: "run_result", TargetID: sessions[0].ID}); err != nil {
		t.Fatal(err)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", ReplyToMsgID: "result-1", Text: "continue target"})
	last := requests[len(requests)-1]
	if last.Mode != "resume" || last.SessionID != sessions[0].ID || last.ExternalID != "ext-1" || last.Sandbox != "read-only" {
		t.Fatalf("reply=%+v", last)
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/profile casa"})
	state, _ = db.GetChatState("1")
	if state.ActiveSessionID != "" {
		t.Fatalf("expected /profile switch to clear active session, got %+v", state)
	}
	if _, err := db.GetSession(sessions[0].ID); err != nil {
		t.Fatalf("expected old session preserved in store, err=%v", err)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/use ext-1"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/profile casa"})
	state, _ = db.GetChatState("1")
	if state.ActiveSessionID != sessions[0].ID {
		t.Fatalf("expected same effective profile to keep active session, got %+v", state)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/model gpt-test"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/effort high"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/fast on"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/resume_last check params"})
	paramReq := requests[len(requests)-1]
	if paramReq.Mode != "resume_last" || paramReq.Profile != "casa" || paramReq.Model != "gpt-test" || paramReq.Effort != "high" || paramReq.FastMode != "on" {
		t.Fatalf("paramReq=%+v", paramReq)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/profile none"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/resume_last no profile"})
	if requests[len(requests)-1].Profile != "none" {
		t.Fatalf("profile none req=%+v", requests[len(requests)-1])
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/profile default"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/model default"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/effort default"})
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/fast default"})
	state, _ = db.GetChatState("1")
	if state.Profile != "" || state.Model != "" || state.Effort != "" || state.FastMode != "" {
		t.Fatalf("reset state=%+v", state)
	}
}

func TestInboxCommandsAndNotificationReplyRouting(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "inbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ch := &recordingChannel{}
	h := New(config.Config{MCP: config.MCPConfig{Enabled: true, DefaultAgent: "muse"}}, db, ch)

	n, err := h.Notify(context.Background(), NotifyInput{
		Source: "muse", Level: "info", Title: "日报", Body: "已整理好", ReplyToInbox: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{
		Channel: "telegram", ChatID: "1", UserID: "u1", Username: "alice",
		ReplyToMsgID: n.ExternalMsgID, Text: "顺便把明天日程也加上",
	})
	h.HandleInbound(context.Background(), channel.InboundEvent{
		Channel: "telegram", ChatID: "1", UserID: "u1", Username: "alice",
		Text: "/muse 帮我查航班",
	})
	h.HandleInbound(context.Background(), channel.InboundEvent{
		Channel: "telegram", ChatID: "1", UserID: "u1", Username: "alice",
		Text: "/inbox @planner check calendar",
	})

	museItems, err := db.ListInboxMessages("muse", false, 10)
	if err != nil || len(museItems) != 2 || museItems[0].Text != "顺便把明天日程也加上" || museItems[0].ReplyToMsgID != n.ExternalMsgID || museItems[1].Text != "帮我查航班" {
		t.Fatalf("muse inbox=%+v err=%v", museItems, err)
	}
	plannerItems, err := db.ListInboxMessages("planner", false, 10)
	if err != nil || len(plannerItems) != 1 || plannerItems[0].Text != "check calendar" {
		t.Fatalf("planner inbox=%+v err=%v", plannerItems, err)
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/inbox"})
	lastMsg := ch.messages[len(ch.messages)-1].Text
	if !strings.Contains(lastMsg, "2 条") || !strings.Contains(lastMsg, museItems[0].ID) {
		t.Fatalf("inbox list reply=%q", lastMsg)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{ChatID: "1", Text: "/inbox clear"})
	musePending, err := db.CountPendingInbox("muse")
	if err != nil || musePending != 0 {
		t.Fatalf("musePending=%d err=%v", musePending, err)
	}
	plannerPending, err := db.CountPendingInbox("planner")
	if err != nil || plannerPending != 1 {
		t.Fatalf("plannerPending=%d err=%v", plannerPending, err)
	}
}

func TestWakeEmailTriggeredForDefaultAgentInboxOnly(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "wake.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var sent []struct {
		Subject string `json:"subject"`
		Text    string `json:"text"`
	}
	failNext := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream down"))
			return
		}
		var body struct {
			Subject string `json:"subject"`
			Text    string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = append(sent, body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"em_wake"}`))
	}))
	defer server.Close()

	ch := &recordingChannel{}
	cfg := config.Config{MCP: config.MCPConfig{
		Enabled:      true,
		DefaultAgent: "muse",
		WakeEmail: config.WakeEmailConfig{
			Enabled:    true,
			APIBaseURL: server.URL,
			APIKey:     "re_test",
			From:       "botsubscr@azhen.de",
			To:         "me@muse.ai",
		},
	}}
	h := New(cfg, db, ch)
	h.AttachWakeEmail(mailer.NewResend(cfg.MCP.WakeEmail))

	ev := channel.InboundEvent{Channel: "feishu", ChatID: "1", UserID: "ou_1", MessageID: "msg-1", Text: "/muse 检查今日邮件\n并整理摘要"}
	h.HandleInbound(t.Context(), ev)
	h.HandleInbound(t.Context(), ev)
	if len(ch.messages) != 1 {
		t.Fatalf("duplicate receipts: %+v", ch.messages)
	}
	wantBody := "检查今日邮件\n并整理摘要\n\n回复请通过飞书 NotifyHub 发给我。"
	if len(sent) != 1 || sent[0].Subject != "检查今日邮件 并整理摘要" || sent[0].Text != wantBody || !strings.Contains(ch.messages[len(ch.messages)-1].Text, "发送唤醒邮件") {
		t.Fatalf("sent=%+v msgs=%+v", sent, ch.messages)
	}

	h.cfg.MCP.WakeEmail.ReplyHint = "none"
	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "feishu", ChatID: "1", UserID: "ou_1", Text: "/muse 纯原话测试"})
	if len(sent) != 2 || sent[1].Text != "纯原话测试" {
		t.Fatalf("expected reply_hint=none to omit suffix, sent=%+v", sent)
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "feishu", ChatID: "1", UserID: "ou_1", Text: "/inbox @other 不发唤醒邮件"})
	if len(sent) != 2 {
		t.Fatalf("expected non-default agent not to trigger wake email, sent=%+v", sent)
	}

	failNext = true
	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "feishu", ChatID: "1", UserID: "ou_1", Text: "/muse 失败回退入箱"})
	if !strings.Contains(ch.messages[len(ch.messages)-1].Text, "邮件唤醒失败") {
		t.Fatalf("expected failure receipt, got %+v", ch.messages[len(ch.messages)-1])
	}
	pending, err := db.CountPendingInbox("muse")
	if err != nil || pending != 3 {
		t.Fatalf("expected all muse messages persisted in inbox, pending=%d err=%v", pending, err)
	}

	failNext = false
	h.cfg.MCP.WakeEmail.ReplyHint = ""
	card, err := h.Notify(context.Background(), NotifyInput{
		Source: "checkin-linuxdo2", Level: "info", Title: "linuxdo2 签到 2026-12-11", Body: "需要手动处理",
		ReplyToInbox: true, InboxAgent: "muse",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{
		Channel: "telegram", ChatID: "1", UserID: "ou_1", ReplyToMsgID: card.ExternalMsgID, Text: "手动签",
	})
	if len(sent) != 3 {
		t.Fatalf("expected card reply to trigger wake email, sent=%+v", sent)
	}
	wantCardReply := "回复「linuxdo2 签到 2026-12-11」：\n手动签\n\n回复请通过飞书 NotifyHub 发给我。"
	if sent[2].Text != wantCardReply || !strings.Contains(sent[2].Subject, "linuxdo2 签到 2026-12-11") {
		t.Fatalf("unexpected card reply wake email: %+v", sent[2])
	}

	if err := db.CreateNotification(store.Notification{
		ID: "n_no_reply", Source: "other", Level: "info", Title: "机密审批标题", Channel: "telegram",
		ExternalMsgID: "ext_no_reply", Status: "sent", CreatedAt: 100,
	}); err != nil {
		t.Fatal(err)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{
		Channel: "telegram", ChatID: "1", UserID: "ou_1", MessageID: "msg-cmd-1", ReplyToMsgID: "ext_no_reply", Text: "/muse 顺便查一下天气",
	})
	if len(sent) != 4 || strings.Contains(sent[3].Text, "机密审批标题") || strings.Contains(sent[3].Subject, "机密审批标题") {
		t.Fatalf("expected /muse reply to non-reply card not to attach title: %+v", sent)
	}

	if err := db.CreateNotification(store.Notification{
		ID: "n_other_agent", Source: "other", Level: "info", Title: "他人代理标题", Channel: "telegram",
		ExternalMsgID: "ext_other_agent", Status: "sent", CreatedAt: 101,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutMessageLink(store.MessageLink{
		Channel: "telegram", ChatID: "1", ExternalMsgID: "ext_other_agent", Kind: "inbox", TargetID: "other", CreatedAt: 101,
	}); err != nil {
		t.Fatal(err)
	}
	h.HandleInbound(context.Background(), channel.InboundEvent{
		Channel: "telegram", ChatID: "1", UserID: "ou_1", MessageID: "msg-cmd-2", ReplyToMsgID: "ext_other_agent", Text: "/inbox 给默认收件箱",
	})
	if len(sent) != 5 || strings.Contains(sent[4].Text, "他人代理标题") || strings.Contains(sent[4].Subject, "他人代理标题") {
		t.Fatalf("expected /inbox reply to other-agent card not to attach title: %+v", sent)
	}
}
