package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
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
	updated, err := database.ResolveAsk(ResolveAskParams{
		ID: task.ID, Status: "answered", ResponseKind: "button", ChoiceIndex: 0, Choice: "yes", RepliedBy: "user", ActorID: "u1", AnsweredAt: 20, EnforceDeadline: true,
	})
	if err != nil || !updated {
		t.Fatalf("first resolve: updated=%v err=%v", updated, err)
	}
	updated, err = database.ResolveAsk(ResolveAskParams{ID: task.ID, Status: "canceled", AnsweredAt: 30})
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
	if err != nil || got.Status != "timeout" || got.ResponseKind != "system" || got.ChoiceIndex != -1 {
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
			updated, err := database.ResolveAsk(ResolveAskParams{ID: "a_race", Status: status, ResponseKind: "text", ChoiceIndex: -1, AnsweredAt: 2, EnforceDeadline: status == "answered"})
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
	gotLink, err := database.GetMessageLink(link.Channel, link.ChatID, link.ExternalMsgID)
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
		if _, created, err := database.CreateInboxMessage(msg); err != nil || !created {
			t.Fatalf("create inbox: created=%v err=%v", created, err)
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

func TestOpenMigratesAskLinksAndInbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
 CREATE TABLE asks (
 id TEXT PRIMARY KEY, source TEXT, prompt TEXT, options_json TEXT, timeout_sec INTEGER,
 channel TEXT, external_msg_id TEXT, status TEXT, reply_choice TEXT, reply_text TEXT,
 replied_by TEXT, created_at INTEGER, answered_at INTEGER);
 INSERT INTO asks (id, source, prompt, options_json, timeout_sec, channel, external_msg_id,
 status, reply_choice, reply_text, replied_by, created_at, answered_at)
 VALUES ('a_old', 'test', 'continue?', '["yes"]', 60, 'telegram', 'msg', 'pending', '', '', '', 10, 0);
 CREATE TABLE message_links (channel TEXT, external_msg_id TEXT, kind TEXT, target_id TEXT,
 created_at INTEGER, PRIMARY KEY(channel, external_msg_id));
 INSERT INTO message_links VALUES ('telegram','msg','ask','a_old',10);
 CREATE TABLE inbox_messages (id TEXT PRIMARY KEY, agent TEXT, channel TEXT, chat_id TEXT,
 sender TEXT, text TEXT, reply_to_msg_id TEXT, status TEXT, created_at INTEGER, acked_at INTEGER);
 INSERT INTO inbox_messages VALUES ('m_old','test','telegram','chat','name','hello','','pending',10,0);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{"one", "two"} {
		if err := database.PutMessageLink(MessageLink{Channel: "telegram", ChatID: chat, ExternalMsgID: "msg", Kind: "ask", TargetID: "a_" + chat}); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	a, err := database.GetAsk("a_old")
	if err != nil || a.ChatID != "" || a.ActorID != "" || a.OwnerClientID != "" || a.ResponseKind != "" || a.ChoiceIndex != -1 || len(a.Options) != 1 || a.Options[0] != "yes" {
		t.Fatalf("legacy ask=%+v err=%v", a, err)
	}
	for chat, want := range map[string]string{"one": "a_one", "two": "a_two", "other": "a_old", "": "a_old"} {
		link, err := database.GetMessageLink("telegram", chat, "msg")
		if err != nil || link.TargetID != want {
			t.Fatalf("chat=%q link=%+v err=%v", chat, link, err)
		}
	}
	messages, err := database.ListInboxMessages("test", false, 10)
	if err != nil || len(messages) != 1 || messages[0].SenderID != "" || messages[0].ExternalMsgID != "" || messages[0].Text != "hello" {
		t.Fatalf("legacy messages=%+v err=%v", messages, err)
	}
}

func TestAskDeadlineIsExclusive(t *testing.T) {
	db := openTestStore(t)
	if err := db.CreateAsk(Ask{ID: "a", Status: "pending", CreatedAt: 10, TimeoutSec: 2}); err != nil {
		t.Fatal(err)
	}
	p := ResolveAskParams{ID: "a", Status: "answered", ResponseKind: "text", ChoiceIndex: -1, Text: "late", AnsweredAt: 12, EnforceDeadline: true}
	if updated, err := db.ResolveAsk(p); err != nil || updated {
		t.Fatalf("deadline: updated=%v err=%v", updated, err)
	}
	if updated, err := db.ResolveAsk(ResolveAskParams{ID: "a", Status: "timeout", AnsweredAt: 13}); err != nil || !updated {
		t.Fatalf("timeout: updated=%v err=%v", updated, err)
	}
	got, err := db.GetAsk("a")
	if err != nil || got.ResponseKind != "system" || got.ChoiceIndex != -1 || got.ReplyText != "" {
		t.Fatalf("system ask=%+v err=%v", got, err)
	}
}

func TestConcurrentInboxRedelivery(t *testing.T) {
	db := openTestStore(t)
	original := InboxMessage{Agent: "test", Channel: "telegram", ChatID: "room", ExternalMsgID: "msg", SenderID: "user", Status: "pending"}
	type result struct {
		msg     InboxMessage
		created bool
		err     error
	}
	results := make(chan result, 2)
	for _, id := range []string{"m_a", "m_b"} {
		go func() {
			m := original
			m.ID = id
			got, created, err := db.CreateInboxMessage(m)
			results <- result{got, created, err}
		}()
	}
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.created == b.created || a.msg != b.msg || a.msg.SenderID != "user" {
		t.Fatalf("results: %+v %+v", a, b)
	}
	if _, err := db.AckInboxMessages("test", []string{a.msg.ID}, 20); err != nil {
		t.Fatal(err)
	}
	original.ID = "m_c"
	if got, created, err := db.CreateInboxMessage(original); err != nil || created || got.ID != a.msg.ID || got.Status != "acked" {
		t.Fatalf("duplicate=%+v created=%v err=%v", got, created, err)
	}
	original.ChatID = "other"
	if _, created, err := db.CreateInboxMessage(original); err != nil || !created {
		t.Fatalf("other chat created=%v err=%v", created, err)
	}
}

func TestAskOwnerCountAndConcurrentPendingLimit(t *testing.T) {
	db := openTestStore(t)
	var idxName string
	if err := db.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_asks_owner_status'`).Scan(&idxName); err != nil {
		t.Fatalf("missing idx_asks_owner_status: %v", err)
	}
	if err := db.CreateAsk(Ask{ID: "a_local", Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	const limit = 3
	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- db.CreateAskIfUnderLimit(Ask{
				ID:            fmt.Sprintf("a_c_%d", i),
				OwnerClientID: "muse",
				Status:        "pending",
			}, limit)
		}(i)
	}
	wg.Wait()
	close(errs)
	created := 0
	rejected := 0
	for err := range errs {
		if err == nil {
			created++
			continue
		}
		if errors.Is(err, ErrPendingLimit) {
			rejected++
			continue
		}
		t.Fatalf("unexpected error: %v", err)
	}
	if created != limit || rejected != workers-limit {
		t.Fatalf("created=%d rejected=%d want %d/%d", created, rejected, limit, workers-limit)
	}
	if n, err := db.CountPendingAsksByOwner("muse"); err != nil || n != limit {
		t.Fatalf("muse pending=%d err=%v", n, err)
	}
	if n, err := db.CountPendingAsksByOwner("other"); err != nil || n != 0 {
		t.Fatalf("other pending=%d err=%v", n, err)
	}
	if err := db.CreateAskIfUnderLimit(Ask{ID: "a_other", OwnerClientID: "other", Status: "pending"}, 1); err != nil {
		t.Fatalf("other owner affected by muse limit: %v", err)
	}
}
