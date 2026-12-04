package telegram

import (
	"context"
	"encoding/json"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
)

func TestFormatHelpers(t *testing.T) {
	if got := renderHTML(channel.OutboundMessage{Text: "<x>"}); got != html.EscapeString("<x>") {
		t.Fatal(got)
	}
	md := "说明 **加粗** 与 `a < b`\n```go\nif x < 1 && y > 0 {}\n```\n未闭合 `raw **keep"
	gotMD := renderHTML(channel.OutboundMessage{Text: md})
	wantMD := "说明 <b>加粗</b> 与 <code>a &lt; b</code>\n<pre><code>if x &lt; 1 &amp;&amp; y &gt; 0 {}</code></pre>\n未闭合 `raw **keep"
	if gotMD != wantMD {
		t.Fatalf("got:\n%s\nwant:\n%s", gotMD, wantMD)
	}
	unclosedFence := "```go\nx < 1"
	if got := renderHTML(channel.OutboundMessage{Text: unclosedFence}); got != "```go\nx &lt; 1" {
		t.Fatalf("unclosed fence got %q", got)
	}
	parts := splitText("ab\ncd\nef", 4)
	if strings.Join(parts, "") != "ab\ncd\nef" || len(parts) < 2 {
		t.Fatalf("parts: %#v", parts)
	}
	if got := truncateRunes("你好世界", 2); got != "你好" {
		t.Fatal(got)
	}
}

func TestStartCanceled(t *testing.T) {
	c := New(config.TelegramConfig{BotToken: "x", APIBaseURL: "http://127.0.0.1:1", AllowedChatIDs: []int64{1}, PollTimeoutSec: 0})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Start(ctx, func(channel.InboundEvent) {}); err != nil {
		t.Fatal(err)
	}
}

func TestSendDocumentAndCallbacks(t *testing.T) {
	calls := make(chan string, 10)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listener unavailable: %v", err)
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "editMessageText") {
			var editBody struct {
				MessageID   int64       `json:"message_id"`
				ReplyMarkup replyMarkup `json:"reply_markup"`
			}
			if err := json.NewDecoder(r.Body).Decode(&editBody); err != nil || editBody.MessageID != 12 || editBody.ReplyMarkup.InlineKeyboard == nil {
				t.Errorf("unexpected edit payload: %+v err=%v", editBody, err)
			}
			_, _ = w.Write([]byte(`{"ok":false,"description":"message is not modified"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":12}}`))
	}))
	s.Listener = listener
	s.Start()
	defer s.Close()
	c := New(config.TelegramConfig{BotToken: "secret", APIBaseURL: s.URL, AllowedChatIDs: []int64{1}})
	if _, err := c.Send(context.Background(), channel.OutboundMessage{ChatID: "1", Text: "hello", Buttons: [][]channel.Button{{{Text: "yes", Data: "ask:a:0"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(context.Background(), channel.OutboundMessage{ChatID: "1", Text: strings.Repeat("x", maxSingleLen+1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(context.Background(), channel.OutboundMessage{ChatID: "1", Text: strings.Repeat("y", maxSplitLen+1)}); err != nil {
		t.Fatal(err)
	}
	id, err := c.SendDocument(context.Background(), channel.Document{ChatID: "1", Filename: "output.md", Content: []byte("body")})
	if err != nil || id != "12" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if err := c.AnswerCallback(context.Background(), "cb", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := c.Edit(context.Background(), "1", "12", channel.OutboundMessage{Text: "done"}); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, 8)
	for range 8 {
		paths = append(paths, <-calls)
	}
	if !strings.HasSuffix(paths[3], "sendMessage") || !strings.HasSuffix(paths[4], "sendDocument") || !strings.HasSuffix(paths[5], "sendDocument") || !strings.HasSuffix(paths[6], "answerCallbackQuery") || !strings.HasSuffix(paths[7], "editMessageText") {
		t.Fatalf("request paths: %v", paths)
	}
}

func TestStartUpdatesAndWhitelist(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := make(chan int64, 2)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listener unavailable: %v", err)
	}
	commandsRegistered := make(chan []botCommand, 1)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "setMyCommands") {
			var cmdPayload setMyCommandsPayload
			_ = json.NewDecoder(r.Body).Decode(&cmdPayload)
			commandsRegistered <- cmdPayload.Commands
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		var body struct {
			Offset int64 `json:"offset"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		requests <- body.Offset
		if body.Offset == 0 {
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":10,"message":{"message_id":7,"text":"hello","chat":{"id":1},"from":{"id":2,"username":"user"},"reply_to_message":{"message_id":6}}},{"update_id":11,"message":{"message_id":8,"text":"denied","chat":{"id":1},"from":{"id":9}}},{"update_id":12,"message":{"message_id":9,"text":"denied","chat":{"id":3},"from":{"id":2}}},{"update_id":13,"callback_query":{"id":"cb","data":"proj:work","from":{"id":2,"username":"user"},"message":{"message_id":9,"chat":{"id":1}}}}]}`))
			return
		}
		cancel()
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	s.Listener = listener
	s.Start()
	defer s.Close()
	c := New(config.TelegramConfig{BotToken: "secret", APIBaseURL: s.URL, AllowedChatIDs: []int64{1}, AllowedUserIDs: []int64{2}})
	events := make(chan channel.InboundEvent, 2)
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx, func(e channel.InboundEvent) { events <- e }) }()
	first := <-events
	second := <-events
	if first.Text != "hello" || first.ReplyToMsgID != "6" || first.UserID != "2" {
		t.Fatalf("message event: %+v", first)
	}
	if second.CallbackID != "cb" || second.CallbackData != "proj:work" {
		t.Fatalf("callback event: %+v", second)
	}
	if offset := <-requests; offset != 0 {
		t.Fatalf("first offset=%d", offset)
	}
	if offset := <-requests; offset != 14 {
		t.Fatalf("next offset=%d", offset)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	registered := <-commandsRegistered
	if len(registered) == 0 {
		t.Fatal("expected setMyCommands call")
	}
	for _, item := range registered {
		if strings.Contains(item.Command, "-") || item.Command == "" {
			t.Fatalf("invalid telegram command name: %q", item.Command)
		}
	}
}
