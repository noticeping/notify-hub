package api

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/hub"
	"notify-hub/internal/store"

	_ "modernc.org/sqlite"
)

func TestServerAuthNotificationsAndAsks(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	core := hub.New(config.Config{}, database, &channel.NoopChannel{})
	handler := NewServer(core, "test-token")
	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if health.Code != http.StatusOK {
		t.Fatalf("health status %d", health.Code)
	}
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status %d", unauthorized.Code)
	}
	missingPrefixReq := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	missingPrefixReq.Header.Set("Authorization", "test-token")
	missingPrefix := httptest.NewRecorder()
	handler.ServeHTTP(missingPrefix, missingPrefixReq)
	if missingPrefix.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer prefix status %d", missingPrefix.Code)
	}
	post := func(path, body string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response.Result()
	}
	resp := post("/api/v1/notifications", `{"title":"build","body":"passed"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("notification status %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = post("/api/v1/asks", `{"prompt":"review?","options":["yes"],"wait":false}`)
	var ask store.Ask
	if err := json.NewDecoder(resp.Body).Decode(&ask); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || ask.ID == "" || ask.Status != "pending" {
		t.Fatalf("ask response status=%d value=%+v", resp.StatusCode, ask)
	}
	resp = post("/api/v1/asks/"+ask.ID+"/cancel", "{}")
	var canceled store.Ask
	err = json.NewDecoder(resp.Body).Decode(&canceled)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || canceled.Status != "canceled" || canceled.ResponseKind != "system" || canceled.ChoiceIndex != -1 {
		t.Fatalf("cancel status=%d ask=%+v err=%v", resp.StatusCode, canceled, err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/asks/"+ask.ID, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	get := httptest.NewRecorder()
	handler.ServeHTTP(get, req)
	if get.Code != http.StatusOK {
		t.Fatalf("get ask status %d", get.Code)
	}
}

func TestLoopbackAskAndInbox(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	core := hub.New(config.Config{MCP: config.MCPConfig{DefaultAgent: "local"}}, db, &channel.NoopChannel{})
	server := httptest.NewServer(NewServer(core, "test-token"))
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	request := func(method, path, body string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+"/api/v1/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: status=%d body=%s err=%v", method, path, resp.StatusCode, raw, err)
		}
		return raw
	}
	var a store.Ask
	raw := request("POST", "asks", `{"prompt":"approve?","options":["yes"],"wait":false}`, 201)
	if err := json.Unmarshal(raw, &a); err != nil || a.ID == "" || a.ChoiceIndex != -1 {
		t.Fatalf("pending=%s err=%v", raw, err)
	}
	path := "asks/" + a.ID + "?wait_sec="
	for _, bad := range []string{"-1", "26", "1.5", "bad", ""} {
		request("GET", path+bad, "", 400)
	}
	request("GET", path+"0", "", 200)
	request("GET", "asks/absent?wait_sec=25", "", 404)
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(100 * time.Millisecond)
		core.HandleInbound(t.Context(), channel.InboundEvent{Channel: "noop", UserID: "user", CallbackID: "cb", CallbackMsgID: a.ExternalMsgID, CallbackData: "ask:" + a.ID + ":0"})
	}()
	raw = request("GET", path+"25", "", 200)
	<-done
	var answer store.Ask
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Status != "answered" || answer.ResponseKind != "button" || answer.ActorID != "user" || answer.ChoiceIndex != 0 {
		t.Fatalf("wait result=%s err=%v", raw, err)
	}

	for _, bad := range []string{"include_acked=yes", "include_acked=TRUE", "include_acked=", "limit=0", "limit=101", "limit=bad", "limit="} {
		request("GET", "inbox?"+bad, "", 400)
	}
	request("POST", "inbox/ack", `{"ids":[]}`, 400)
	request("POST", "inbox/ack", `{`, 400)
	var n store.Notification
	raw = request("POST", "notifications", `{"title":"note","source":"ci","reply_to_inbox":true,"inbox_agent":"planner"}`, 201)
	if err := json.Unmarshal(raw, &n); err != nil || n.ExternalMsgID == "" {
		t.Fatalf("notification=%s err=%v", raw, err)
	}
	ev := channel.InboundEvent{Channel: "noop", ChatID: "room", UserID: "user", Username: "alice", MessageID: "msg", ReplyToMsgID: n.ExternalMsgID, Text: "feedback"}
	core.HandleInbound(t.Context(), ev)
	core.HandleInbound(t.Context(), ev)
	list := func(query string) []store.InboxMessage {
		t.Helper()
		raw := request("GET", "inbox"+query, "", 200)
		var messages []store.InboxMessage
		if err := json.Unmarshal(raw, &messages); err != nil || messages == nil {
			t.Fatalf("inbox=%s err=%v", raw, err)
		}
		return messages
	}
	items := list("?agent=planner&include_acked=0&limit=100")
	if len(items) != 1 || items[0].SenderID != "user" || items[0].ExternalMsgID != "msg" || items[0].Sender != "alice" || items[0].ReplyToMsgID != n.ExternalMsgID || items[0].Text != "feedback" {
		t.Fatalf("planner inbox=%+v", items)
	}
	core.HandleInbound(t.Context(), channel.InboundEvent{Channel: "noop", ChatID: "room", UserID: "user", MessageID: "second", Text: "/inbox hello"})
	messages := list("")
	if len(messages) != 1 || messages[0].Agent != "local" || messages[0].Text != "hello" {
		t.Fatalf("default inbox=%+v", messages)
	}
	ack := `{"ids":["` + messages[0].ID + `","` + items[0].ID + `"]}`
	for _, want := range []string{`{"acked":1}`, `{"acked":0}`} {
		if got := strings.TrimSpace(string(request("POST", "inbox/ack", ack, 200))); got != want {
			t.Fatalf("ack=%s want=%s", got, want)
		}
	}
	if len(list("?include_acked=false")) != 0 || len(list("?agent=planner")) != 1 {
		t.Fatal("ack affected wrong agent")
	}
	for _, flag := range []string{"1", "true"} {
		got := list("?limit=1&include_acked=" + flag)
		if len(got) != 1 || got[0].Status != "acked" {
			t.Fatalf("acked messages=%+v", got)
		}
	}
	request("POST", "inbox/ack", `{"agent":"planner","ids":["`+items[0].ID+`"]}`, 200)
	if len(list("?agent=planner")) != 0 {
		t.Fatal("explicit agent ack failed")
	}
}

func TestCreateNotificationKeeps201WhenReplyLinkFails(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "api-link.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`CREATE TRIGGER block_inbox_link BEFORE INSERT ON message_links WHEN NEW.kind='inbox' BEGIN SELECT RAISE(ABORT, 'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	core := hub.New(config.Config{}, db, &channel.NoopChannel{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"title":"hi","reply_to_inbox":true,"inbox_agent":"muse"}`))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	NewServer(core, "test-token").ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"status":"sent"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
