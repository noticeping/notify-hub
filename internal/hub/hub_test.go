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
		a, err := h.Ask(context.Background(), AskInput{Source: "test", Prompt: "continue?", Options: []string{"yes"}, Timeout: time.Second, Wait: true})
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
