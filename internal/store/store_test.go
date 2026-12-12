package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	database, err := Open(filepath.Join(t.TempDir(), "notify.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func TestAskAtomicResolveAndRecovery(t *testing.T) {
	database := openTestStore(t)
	task := Ask{ID: "a_test", Prompt: "continue?", Options: []string{"yes", "no"}, TimeoutSec: 60, Status: "pending", CreatedAt: 10}
	if err := database.CreateAsk(task); err != nil {
		t.Fatal(err)
	}
	updated, err := database.ResolveAsk(task.ID, "answered", "yes", "", "user", 20)
	if err != nil || !updated {
		t.Fatalf("first resolve: updated=%v err=%v", updated, err)
	}
	updated, err = database.ResolveAsk(task.ID, "canceled", "", "", "", 30)
	if err != nil || updated {
		t.Fatalf("second resolve: updated=%v err=%v", updated, err)
	}
	got, err := database.GetAsk(task.ID)
	if err != nil || got.Status != "answered" || len(got.Options) != 2 {
		t.Fatalf("got %+v, err=%v", got, err)
	}
	if err := database.CreateAsk(Ask{ID: "a_timeout", Status: "pending", TimeoutSec: 2, CreatedAt: 10}); err != nil {
		t.Fatal(err)
	}
	if err := database.CreateRun(Run{ID: "r_run", Status: "running", StartedAt: 10}); err != nil {
		t.Fatal(err)
	}
	if err := database.RecoverInterrupted(20); err != nil {
		t.Fatal(err)
	}
	got, err = database.GetAsk("a_timeout")
	if err != nil || got.Status != "timeout" {
		t.Fatalf("recovered ask: %+v err=%v", got, err)
	}
	runs, err := database.ListRunningRuns()
	if err != nil || len(runs) != 0 {
		t.Fatalf("running runs: %+v err=%v", runs, err)
	}
}

func TestMissingAskIsRecognizable(t *testing.T) {
	_, err := openTestStore(t).GetAsk("absent")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v", err)
	}
}

func TestConcurrentAskResolutionHasOneWinner(t *testing.T) {
	database := openTestStore(t)
	if err := database.CreateAsk(Ask{ID: "a_race", Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	results := make(chan bool, 2)
	errorsFound := make(chan error, 2)
	for _, status := range []string{"answered", "canceled"} {
		go func(status string) {
			updated, err := database.ResolveAsk("a_race", status, "", "", "", 2)
			results <- updated
			errorsFound <- err
		}(status)
	}
	winners := 0
	for range 2 {
		if <-results {
			winners++
		}
		if err := <-errorsFound; err != nil {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("resolution winners = %d, want 1", winners)
	}
}

func TestNotificationSessionRunChatStateAndMessageLinkCRUD(t *testing.T) {
	database := openTestStore(t)
	if err := database.CreateNotification(Notification{ID: "n_test", Source: "test", Level: "info", Title: "build", Status: "pending", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateNotificationDelivery("n_test", "sent", "msg-1", ""); err != nil {
		t.Fatal(err)
	}
	notifications, err := database.ListNotifications(10)
	if err != nil || len(notifications) != 1 || notifications[0].Status != "sent" || notifications[0].ExternalMsgID != "msg-1" {
		t.Fatalf("notifications %+v err=%v", notifications, err)
	}
	foundNotif, err := database.FindNotificationByExternalMsgID("", "msg-1")
	if err != nil || foundNotif.ID != "n_test" || foundNotif.Title != "build" {
		t.Fatalf("foundNotif %+v err=%v", foundNotif, err)
	}
	session := Session{ID: "s_test", Agent: "codex", ExternalID: "external-1", Project: "work", Workdir: "/tmp", Title: "task", CreatedAt: 1, LastActiveAt: 1}
	if err := database.CreateSession(session); err != nil {
		t.Fatal(err)
	}
	got, err := database.GetSession(session.ID)
	if err != nil || got.ExternalID != session.ExternalID {
		t.Fatalf("session %+v err=%v", got, err)
	}
	got, err = database.FindSessionByExternalID(session.ExternalID)
	if err != nil || got.ID != session.ID {
		t.Fatalf("found session %+v err=%v", got, err)
	}
	if err := database.UpdateSessionExternalID(session.ID, "external-2", 2); err != nil {
		t.Fatal(err)
	}
	if err := database.TouchSession(session.ID, 3); err != nil {
		t.Fatal(err)
	}
	sessions, err := database.ListSessions(10)
	if err != nil || len(sessions) != 1 || sessions[0].ExternalID != "external-2" || sessions[0].LastActiveAt != 3 {
		t.Fatalf("sessions %+v err=%v", sessions, err)
	}
	if err := database.CreateRun(Run{ID: "r_test", SessionID: session.ID, Status: "running", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	runs, err := database.ListRunningRuns()
	if err != nil || len(runs) != 1 || runs[0].ID != "r_test" {
		t.Fatalf("runs %+v err=%v", runs, err)
	}
	if err := database.FinishRun("r_test", "completed", "done", "", 2); err != nil {
		t.Fatal(err)
	}
	runs, err = database.ListRunningRuns()
	if err != nil || len(runs) != 0 {
		t.Fatalf("finished runs %+v err=%v", runs, err)
	}
	state := ChatState{ChatID: "chat-1", ActiveProject: "work", ActiveSessionID: session.ID, DefaultSandbox: "read-only", UpdatedAt: 1}
	if err := database.UpsertChatState(state); err != nil {
		t.Fatal(err)
	}
	state.ActiveProject, state.UpdatedAt = "other", 2
	if err := database.UpsertChatState(state); err != nil {
		t.Fatal(err)
	}
	gotState, err := database.GetChatState(state.ChatID)
	if err != nil || gotState.ActiveProject != "other" || gotState.UpdatedAt != 2 {
		t.Fatalf("chat state %+v err=%v", gotState, err)
	}
	link := MessageLink{Channel: "noop", ExternalMsgID: "msg-1", Kind: "notification", TargetID: "n_test", CreatedAt: 1}
	if err := database.PutMessageLink(link); err != nil {
		t.Fatal(err)
	}
	link.Kind, link.CreatedAt = "ask", 2
	if err := database.PutMessageLink(link); err != nil {
		t.Fatal(err)
	}
	gotLink, err := database.GetMessageLink(link.Channel, link.ExternalMsgID)
	if err != nil || gotLink.Kind != "ask" || gotLink.CreatedAt != 2 {
		t.Fatalf("message link %+v err=%v", gotLink, err)
	}
}

func TestOpenMigratesChatStateColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE chat_state (
		chat_id TEXT PRIMARY KEY, active_project TEXT NOT NULL, active_session_id TEXT NOT NULL,
		default_sandbox TEXT NOT NULL, updated_at INTEGER NOT NULL
	);
	INSERT INTO chat_state VALUES ('chat-1', 'work', 'session-1', 'read-only', 12);`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	state, err := database.GetChatState("chat-1")
	if err != nil || state.ActiveProject != "work" || state.ActiveSessionID != "session-1" || state.DefaultSandbox != "read-only" || state.UpdatedAt != 12 {
		t.Fatalf("migrated state=%+v err=%v", state, err)
	}
	state.Profile, state.Model, state.Effort, state.FastMode = "casa", "gpt-test", "high", "on"
	if err := database.UpsertChatState(state); err != nil {
		t.Fatal(err)
	}
	state, err = database.GetChatState("chat-1")
	if err != nil || state.Profile != "casa" || state.Model != "gpt-test" || state.Effort != "high" || state.FastMode != "on" {
		t.Fatalf("updated state=%+v err=%v", state, err)
	}
}

func TestInboxMessageQueueAckAndClear(t *testing.T) {
	database := openTestStore(t)
	msgs := []InboxMessage{
		{ID: "m_1", Agent: "muse", Channel: "feishu", ChatID: "oc_1", Sender: "ou_1", Text: "first", Status: "pending", CreatedAt: 10},
		{ID: "m_2", Agent: "muse", Channel: "feishu", ChatID: "oc_1", Sender: "ou_1", Text: "second", ReplyToMsgID: "om_1", Status: "pending", CreatedAt: 20},
		{ID: "m_3", Agent: "other", Channel: "feishu", ChatID: "oc_1", Sender: "ou_1", Text: "other agent", Status: "pending", CreatedAt: 15},
	}
	for _, msg := range msgs {
		if err := database.CreateInboxMessage(msg); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := database.ListInboxMessages("muse", false, 10)
	if err != nil || len(pending) != 2 || pending[0].ID != "m_1" || pending[1].ID != "m_2" {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	totalPending, err := database.CountPendingInbox("")
	if err != nil || totalPending != 3 {
		t.Fatalf("totalPending=%d err=%v", totalPending, err)
	}
	acked, err := database.AckInboxMessages("muse", []string{"m_1", "m_3"}, 30)
	if err != nil || acked != 1 {
		t.Fatalf("acked=%d err=%v", acked, err)
	}
	ackedAgain, err := database.AckInboxMessages("muse", []string{"m_1"}, 40)
	if err != nil || ackedAgain != 0 {
		t.Fatalf("ackedAgain=%d err=%v", ackedAgain, err)
	}
	allMuse, err := database.ListInboxMessages("muse", true, 10)
	if err != nil || len(allMuse) != 2 || allMuse[0].ID != "m_2" || allMuse[1].Status != "acked" {
		t.Fatalf("allMuse=%+v err=%v", allMuse, err)
	}
	cleared, err := database.ClearPendingInbox("muse", 50)
	if err != nil || cleared != 1 {
		t.Fatalf("cleared=%d err=%v", cleared, err)
	}
	musePending, err := database.CountPendingInbox("muse")
	if err != nil || musePending != 0 {
		t.Fatalf("musePending=%d err=%v", musePending, err)
	}
	otherPending, err := database.CountPendingInbox("other")
	if err != nil || otherPending != 1 {
		t.Fatalf("otherPending=%d err=%v", otherPending, err)
	}
}
