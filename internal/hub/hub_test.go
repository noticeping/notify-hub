package hub

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/store"
)

func newTestHub(t *testing.T) (*Hub, *store.Store) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return New(config.Config{}, database, &channel.NoopChannel{}), database
}

func TestNotifyAndWaitedAskResolution(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	ch := &recordingChannel{}
	h := New(config.Config{}, database, ch)
	n, err := h.Notify(context.Background(), NotifyInput{Source: "ci", Level: "success", Title: "done", Body: "all green"})
	if err != nil || n.Status != "sent" || n.ExternalMsgID == "" {
		t.Fatalf("notification %+v err=%v", n, err)
	}
	if len(ch.messages) != 1 || !strings.Contains(ch.messages[0].Text, "✅ [ci] done\nall green") {
		t.Fatalf("formatted notification = %+v", ch.messages)
	}
	type answer struct {
		value store.Ask
		err   error
	}
	result := make(chan answer, 1)
	go func() {
		a, err := h.Ask(context.Background(), AskInput{Source: "test", Prompt: "continue?", Options: []string{"yes"}, Timeout: 5 * time.Second, Wait: true})
		result <- answer{a, err}
	}()
	var pending []store.Ask
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pending, err = database.ListPendingAsks()
		if err == nil && len(pending) == 1 && pending[0].ExternalMsgID != "" {
			break
		}
		time.Sleep(time.Millisecond * 5)
	}
	if len(pending) != 1 {
		t.Fatalf("pending asks = %+v", pending)
	}
	resolved, updated, err := h.ResolveAsk(context.Background(), pending[0].ID, "yes", "approved", "tester")
	if err != nil || !updated || resolved.Status != "answered" {
		t.Fatalf("resolve %+v updated=%v err=%v", resolved, updated, err)
	}
	select {
	case got := <-result:
		if got.err != nil || got.value.Status != "answered" || got.value.ReplyChoice != "yes" {
			t.Fatalf("ask result %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting Ask was not released")
	}
}

func TestAskTimeoutAndStatus(t *testing.T) {
	h, _ := newTestHub(t)
	a, err := h.Ask(context.Background(), AskInput{Prompt: "wait", Timeout: time.Millisecond * 20})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond * 50)
	a, err = h.Store().GetAsk(a.ID)
	if err != nil || a.Status != "timeout" {
		t.Fatalf("ask %+v err=%v", a, err)
	}
	snapshot, err := h.Status(context.Background())
	if err != nil || snapshot.PendingAsks != 0 || snapshot.Channel != "noop" {
		t.Fatalf("status %+v err=%v", snapshot, err)
	}
}

func TestWaitAskWakesOnResolveAndReturnsPendingOnShortWait(t *testing.T) {
	h, _ := newTestHub(t)
	a, err := h.Ask(context.Background(), AskInput{Source: "muse", Prompt: "approve?", Options: []string{"yes", "no"}, Timeout: 5 * time.Second, Wait: false})
	if err != nil {
		t.Fatal(err)
	}
	stillPending, err := h.WaitAsk(context.Background(), a.ID, 25*time.Millisecond)
	if err != nil || stillPending.Status != "pending" {
		t.Fatalf("short wait got %+v err=%v", stillPending, err)
	}
	done := make(chan store.Ask, 1)
	go func() {
		got, waitErr := h.WaitAsk(context.Background(), a.ID, 2*time.Second)
		if waitErr != nil {
			t.Errorf("WaitAsk error: %v", waitErr)
		}
		done <- got
	}()
	time.Sleep(20 * time.Millisecond)
	if _, updated, err := h.ResolveAsk(context.Background(), a.ID, "yes", "", "user"); err != nil || !updated {
		t.Fatalf("ResolveAsk updated=%v err=%v", updated, err)
	}
	select {
	case got := <-done:
		if got.Status != "answered" || got.ReplyChoice != "yes" {
			t.Fatalf("woken ask = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitAsk did not wake after resolve")
	}
}

func TestSchedulePendingAsksAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	for _, a := range []store.Ask{
		{ID: "due", Status: "pending", CreatedAt: now.Unix() - 5, TimeoutSec: 5},
		{ID: "soon", Status: "pending", CreatedAt: now.Unix() - 59, TimeoutSec: 60},
		{ID: "unlimited", Status: "pending", CreatedAt: now.Unix() - 10},
	} {
		if err := db.CreateAsk(a); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RecoverInterrupted(now.Unix() - 1); err != nil {
		t.Fatal(err)
	}
	h := New(config.Config{}, db, &channel.NoopChannel{})
	if err := h.SchedulePendingAsks(now); err != nil {
		t.Fatal(err)
	}
	due, err := db.GetAsk("due")
	if err != nil || due.Status != "timeout" || due.ResponseKind != "system" || due.ChoiceIndex != -1 {
		t.Fatalf("due=%+v err=%v", due, err)
	}
	soon, err := db.GetAsk("soon")
	if err != nil || soon.Status != "pending" {
		t.Fatalf("early timeout=%+v err=%v", soon, err)
	}
	soon, err = h.WaitAsk(t.Context(), "soon", 3*time.Second)
	if err != nil || soon.Status != "timeout" || soon.ResponseKind != "system" || soon.ChoiceIndex != -1 {
		t.Fatalf("timer=%+v err=%v", soon, err)
	}
	unlimited, err := db.GetAsk("unlimited")
	if err != nil || unlimited.Status != "pending" {
		t.Fatalf("unlimited=%+v err=%v", unlimited, err)
	}
}

type spyChannel struct {
	sent  []channel.OutboundMessage
	edits []channel.OutboundMessage
}

func (*spyChannel) Name() string          { return "feishu" }
func (*spyChannel) DefaultChatID() string { return "oc_test" }
func (s *spyChannel) Send(_ context.Context, m channel.OutboundMessage) (string, error) {
	s.sent = append(s.sent, m)
	return "om_1", nil
}
func (s *spyChannel) Edit(_ context.Context, _, _ string, m channel.OutboundMessage) error {
	s.edits = append(s.edits, m)
	return nil
}
func (*spyChannel) SendDocument(context.Context, channel.Document) (string, error) { return "", nil }
func (*spyChannel) AnswerCallback(context.Context, string, string) error           { return nil }
func (*spyChannel) Start(context.Context, func(channel.InboundEvent)) error        { return nil }

func TestAskDisplayPromptProvenanceOnSendAndEdit(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "prov.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	spy := &spyChannel{}
	h := New(config.Config{}, db, spy)

	localAsk, err := h.Ask(context.Background(), AskInput{Source: "task-gate", Prompt: "approve deploy?", Options: []string{"yes"}})
	if err != nil {
		t.Fatal(err)
	}
	if spy.sent[0].Text != "approve deploy?" {
		t.Fatalf("local ask prompt changed: %q", spy.sent[0].Text)
	}
	if _, _, err := h.ResolveAsk(context.Background(), localAsk.ID, "yes", "", "u1"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(spy.edits[0].Text, "approve deploy?\n\n已处理：yes") {
		t.Fatalf("local ask edit changed: %q", spy.edits[0].Text)
	}

	mcpAsk, err := h.Ask(context.Background(), AskInput{Source: "ext-ai", OwnerClientID: "ext-ai", MaxPending: 2, Prompt: "send report?", Options: []string{"ok"}})
	if err != nil {
		t.Fatal(err)
	}
	if spy.sent[1].Text != "❓ [mcp:ext-ai]\nsend report?" {
		t.Fatalf("mcp ask send text=%q", spy.sent[1].Text)
	}
	if mcpAsk.Prompt != "send report?" {
		t.Fatalf("stored mcp prompt mutated: %q", mcpAsk.Prompt)
	}
	if err := h.CancelAsk(context.Background(), mcpAsk.ID); err != nil {
		t.Fatal(err)
	}
	if spy.edits[1].Text != "❓ [mcp:ext-ai]\nsend report?\n\n已取消" {
		t.Fatalf("mcp ask edit text=%q", spy.edits[1].Text)
	}

	longMCPAsk, err := h.Ask(context.Background(), AskInput{Source: "ext-ai", OwnerClientID: "ext-ai", MaxPending: 2, Prompt: strings.Repeat("问", 3150)})
	if err != nil {
		t.Fatal(err)
	}
	fullReply := strings.Repeat("答", 2000)
	if _, _, err := h.ResolveAsk(context.Background(), longMCPAsk.ID, "", fullReply, "u1"); err != nil {
		t.Fatal(err)
	}
	edited := spy.edits[2].Text
	if len([]rune(edited)) > maxMCPAskResultRunes || !strings.HasPrefix(edited, "❓ [mcp:ext-ai]\n") || !strings.HasSuffix(edited, "…") {
		t.Fatalf("edited runes=%d prefix=%v suffix=%v", len([]rune(edited)), strings.HasPrefix(edited, "❓ [mcp:ext-ai]\n"), strings.HasSuffix(edited, "…"))
	}
	stored, err := db.GetAsk(longMCPAsk.ID)
	if err != nil || stored.ReplyText != fullReply {
		t.Fatalf("stored reply truncated or missing: len=%d err=%v", len(stored.ReplyText), err)
	}
}
