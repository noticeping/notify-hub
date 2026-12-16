package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
)

func TestCardJSONAndSplitHelpers(t *testing.T) {
	raw, err := buildCardJSON("**hello** `code`", [][]channel.Button{
		{{Text: "批准", Data: "ask:a_1:0"}, {Text: "🛑 停止", Data: "stop:r_1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var card interactiveCard
	if err := json.Unmarshal([]byte(raw), &card); err != nil {
		t.Fatal(err)
	}
	if card.Schema != "2.0" || !card.Config.UpdateMulti || card.Config.WidthMode != "fill" {
		t.Fatalf("unexpected card header/config: %+v", card)
	}
	if len(card.Body.Elements) != 2 || card.Body.Elements[0].Tag != "markdown" || card.Body.Elements[1].Tag != "column_set" || len(card.Body.Elements[1].Columns) != 2 {
		t.Fatalf("unexpected card body: %+v", card.Body)
	}
	btn0 := card.Body.Elements[1].Columns[0].Elements[0]
	btn1 := card.Body.Elements[1].Columns[1].Elements[0]
	if btn1.Type != "danger" || len(btn0.Behaviors) != 1 || btn0.Behaviors[0].Type != "callback" || btn0.Behaviors[0].Value["data"] != "ask:a_1:0" {
		t.Fatalf("unexpected buttons: %+v %+v", btn0, btn1)
	}

	emptyButtons, err := buildCardJSON("### 标题\n\n| 列A | 列B |\n| :--- | :--- |\n| 1 | 2 |", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(emptyButtons, `"column_set"`) || !strings.Contains(emptyButtons, `"schema":"2.0"`) {
		t.Fatalf("expected v2 markdown-only card: %s", emptyButtons)
	}

	parts := splitText("ab\ncd\nef", 4)
	if strings.Join(parts, "") != "ab\ncd\nef" || len(parts) < 2 {
		t.Fatalf("parts: %#v", parts)
	}
	fenced := "intro\n\n```go\nline1\nline2\nline3\nline4\n```\n"
	fenceParts := splitText(fenced, 24)
	if len(fenceParts) < 2 || !strings.HasSuffix(fenceParts[0], "\n```") || !strings.HasPrefix(fenceParts[1], "```go\n") {
		t.Fatalf("expected balanced code fences across splits: %#v", fenceParts)
	}
	longFenced := "```go\n" + strings.Repeat("a", 80) + "\n```"
	longParts := splitText(longFenced, 24)
	if len(longParts) < 4 {
		t.Fatalf("expected long fenced line split without infinite loop: %#v", longParts)
	}
	var joined strings.Builder
	for _, p := range longParts {
		if len([]rune(p)) > 24 {
			t.Fatalf("part exceeded maxRunes=24: %d %q", len([]rune(p)), p)
		}
		for _, line := range strings.Split(p, "\n") {
			if strings.HasPrefix(line, "```") {
				continue
			}
			joined.WriteString(line)
		}
	}
	if joined.String() != strings.Repeat("a", 80) {
		t.Fatalf("long fenced content lost: len=%d", joined.Len())
	}
	blankFenced := "```go\nline1\n\n\nline2\n```"
	blankParts := splitText(blankFenced, 18)
	if len(blankParts) != 2 || len([]rune(blankParts[0])) > 18 || len([]rune(blankParts[1])) > 18 || !strings.HasSuffix(blankParts[0], "\n\n\n```") || blankParts[1] != "```go\nline2\n```" {
		t.Fatalf("expected consecutive blank lines preserved: %#v", blankParts)
	}
	unclosed := "```txt\n" + strings.Repeat("b", 50)
	if got := splitText(unclosed, 16); len(got) < 4 {
		t.Fatalf("expected unclosed fence split cleanly: %#v", got)
	}
	hugeFence := "```" + strings.Repeat("x", 30) + "\nbody"
	if got := splitText(hugeFence, 16); strings.Join(got, "") != hugeFence {
		t.Fatalf("expected huge fence header to preserve content and terminate: %#v", got)
	}
	if got := normalizeMarkdownBlocks("ℹ️ [ag] 标题\n| A | B |\n| - | - |\n| 1 | 2 |"); !strings.Contains(got, "标题\n\n| A | B |\n| - | - |") {
		t.Fatalf("expected blank line before table only: %q", got)
	}
	if got := truncateRunes("你好世界", 2); got != "你好" {
		t.Fatalf("truncate=%q", got)
	}
}

func TestSendEditReplyAndUploadDocument(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var patchedContent string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/auth/v3/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","tenant_access_token":"t-token","expire":7200}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/im/v1/files") {
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"file_key":"file_v3_1"}}`))
			return
		}
		if r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/im/v1/messages/") {
			var body struct {
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			patchedContent = body.Content
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"message_id":"om_123"}}`))
	}))
	defer server.Close()

	c := New(config.FeishuConfig{
		AppID:          "cli_test",
		AppSecret:      "secret_val",
		AllowedChatIDs: []string{"oc_1"},
		AllowedOpenIDs: []string{"ou_1"},
		APIBaseURL:     server.URL,
	})

	id, err := c.Send(context.Background(), channel.OutboundMessage{
		ChatID:  "oc_1",
		Text:    "hello card",
		Buttons: [][]channel.Button{{{Text: "ok", Data: "ask:a_1:0"}}},
	})
	if err != nil || id != "om_123" {
		t.Fatalf("send id=%q err=%v", id, err)
	}

	if _, err := c.Send(context.Background(), channel.OutboundMessage{
		ChatID:  "oc_1",
		ReplyTo: "om_parent",
		Text:    "reply text",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Send(context.Background(), channel.OutboundMessage{
		ChatID: "oc_1",
		Text:   strings.Repeat("x", maxSingleLen+1),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Send(context.Background(), channel.OutboundMessage{
		ChatID: "oc_1",
		Text:   strings.Repeat("y", maxSplitLen+1),
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.Edit(context.Background(), "oc_1", "om_123", channel.OutboundMessage{Text: "finished"}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	recordedPaths := append([]string(nil), paths...)
	recordedPatch := patchedContent
	mu.Unlock()

	joined := strings.Join(recordedPaths, "\n")
	for _, want := range []string{
		"POST /open-apis/im/v1/messages",
		"POST /open-apis/im/v1/messages/om_parent/reply",
		"POST /open-apis/im/v1/files",
		"PATCH /open-apis/im/v1/messages/om_123",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing call %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(recordedPatch, `"column_set"`) || !strings.Contains(recordedPatch, `"schema":"2.0"`) || !strings.Contains(recordedPatch, "finished") {
		t.Fatalf("unexpected patched content: %s", recordedPatch)
	}
}

func TestSingleCardAskKeepsProvenanceWithButtonsAndEdit(t *testing.T) {
	var mu sync.Mutex
	var sentContents []string
	var patchedContent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/auth/v3/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","tenant_access_token":"t-token","expire":7200}`))
			return
		}
		var body struct {
			Content string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if r.Method == http.MethodPatch {
			patchedContent = body.Content
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
			sentContents = append(sentContents, body.Content)
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"message_id":"om_single"}}`))
	}))
	defer server.Close()

	c := New(config.FeishuConfig{
		AppID:          "cli_test",
		AppSecret:      "secret_val",
		AllowedChatIDs: []string{"oc_1"},
		APIBaseURL:     server.URL,
	})
	prompt := "❓ [mcp:ext]\n" + strings.Repeat("审", 3180)
	id, err := c.Send(context.Background(), channel.OutboundMessage{
		ChatID:  "oc_1",
		Text:    prompt,
		Buttons: [][]channel.Button{{{Text: "批准", Data: "ask:a_1:0"}}},
	})
	if err != nil || id != "om_single" {
		t.Fatalf("send id=%q err=%v", id, err)
	}
	if err := c.Edit(context.Background(), "oc_1", id, channel.OutboundMessage{Text: prompt + "\n\n已处理：批准"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sentContents) != 1 || !strings.Contains(sentContents[0], "[mcp:ext]") || !strings.Contains(sentContents[0], `"column_set"`) {
		t.Fatalf("expected single card with provenance and buttons, count=%d", len(sentContents))
	}
	if !strings.Contains(patchedContent, "[mcp:ext]") || !strings.Contains(patchedContent, "已处理：批准") || strings.Contains(patchedContent, `"column_set"`) {
		t.Fatalf("unexpected edited card: %s", patchedContent)
	}
}

func TestInboundMessageWhitelistDedupAndCardActionToast(t *testing.T) {
	c := New(config.FeishuConfig{
		AppID:          "cli_test",
		AppSecret:      "secret_val",
		AllowedChatIDs: []string{"oc_1"},
		AllowedOpenIDs: []string{"ou_1"},
		APIBaseURL:     "http://127.0.0.1:1",
	})

	var received []channel.InboundEvent
	onInbound := func(ev channel.InboundEvent) {
		received = append(received, ev)
	}

	strPtr := func(s string) *string { return &s }
	makeMsgEvent := func(chatID, openID, senderType, msgID, parentID, text string) *larkim.P2MessageReceiveV1 {
		return &larkim.P2MessageReceiveV1{
			Event: &larkim.P2MessageReceiveV1Data{
				Sender: &larkim.EventSender{
					SenderType: strPtr(senderType),
					SenderId:   &larkim.UserId{OpenId: strPtr(openID)},
				},
				Message: &larkim.EventMessage{
					ChatId:      strPtr(chatID),
					MessageId:   strPtr(msgID),
					ParentId:    strPtr(parentID),
					MessageType: strPtr("text"),
					Content:     strPtr(`{"text":"` + text + `"}`),
				},
			},
		}
	}

	c.handleMessageEvent(makeMsgEvent("oc_1", "ou_1", "user", "om_1", "om_parent", "hello"), onInbound)
	c.handleMessageEvent(makeMsgEvent("oc_1", "ou_1", "user", "om_1", "om_parent", "hello"), onInbound)
	c.handleMessageEvent(makeMsgEvent("oc_1", "ou_1", "bot", "om_2", "", "bot msg"), onInbound)
	c.handleMessageEvent(makeMsgEvent("oc_other", "ou_1", "user", "om_3", "", "denied chat"), onInbound)
	c.handleMessageEvent(makeMsgEvent("oc_1", "ou_other", "user", "om_4", "", "denied user"), onInbound)

	if len(received) != 1 || received[0].Text != "hello" || received[0].ReplyToMsgID != "om_parent" || received[0].UserID != "ou_1" {
		t.Fatalf("received=%+v", received)
	}

	cardEvent := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_1"},
			Context:  &callback.Context{OpenChatID: "oc_1", OpenMessageID: "om_card"},
			Action:   &callback.CallBackAction{Value: map[string]interface{}{"data": "ask:a_1:0"}},
		},
	}
	resp := c.handleCardAction(context.Background(), cardEvent, func(ev channel.InboundEvent) {
		go func() {
			_ = c.AnswerCallback(context.Background(), ev.CallbackID, "已提交")
		}()
	})
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已提交" {
		t.Fatalf("card response=%+v", resp)
	}

	deniedEvent := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_denied"},
			Context:  &callback.Context{OpenChatID: "oc_1", OpenMessageID: "om_card"},
			Action:   &callback.CallBackAction{Value: map[string]interface{}{"data": "ask:a_1:0"}},
		},
	}
	deniedResp := c.handleCardAction(context.Background(), deniedEvent, onInbound)
	if deniedResp == nil || deniedResp.Toast == nil || deniedResp.Toast.Content != "未授权操作" {
		t.Fatalf("denied card response=%+v", deniedResp)
	}

	var menuEvents []channel.InboundEvent
	onMenu := func(ev channel.InboundEvent) { menuEvents = append(menuEvents, ev) }
	makeMenu := func(eventID, openID, key string) *larkapplication.P2BotMenuV6 {
		return &larkapplication.P2BotMenuV6{
			EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: eventID}},
			Event: &larkapplication.P2BotMenuV6Data{
				Operator: &larkapplication.Operator{OperatorId: &larkapplication.UserId{OpenId: strPtr(openID)}},
				EventKey: strPtr(key),
			},
		}
	}
	c.handleBotMenuEvent(makeMenu("ev-1", "ou_1", "status"), onMenu)
	c.handleBotMenuEvent(makeMenu("ev-1", "ou_1", "status"), onMenu)
	c.handleBotMenuEvent(makeMenu("ev-2", "ou_1", "effort_low"), onMenu)
	c.handleBotMenuEvent(makeMenu("ev-3", "ou_1", "profile_none"), onMenu)
	c.handleBotMenuEvent(makeMenu("ev-4", "ou_denied", "status"), onMenu)

	if len(menuEvents) != 3 || menuEvents[0].Text != "/status" || menuEvents[1].Text != "/effort low" || menuEvents[2].Text != "/profile none" {
		t.Fatalf("menuEvents=%+v", menuEvents)
	}
}
