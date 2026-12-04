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
	if !card.Config.WideScreenMode || len(card.Elements) != 2 || card.Elements[0].Tag != "markdown" || len(card.Elements[1].Actions) != 2 {
		t.Fatalf("unexpected card: %+v", card)
	}
	if card.Elements[1].Actions[1].Type != "danger" || card.Elements[1].Actions[0].Value["data"] != "ask:a_1:0" {
		t.Fatalf("unexpected actions: %+v", card.Elements[1].Actions)
	}

	emptyButtons, err := buildCardJSON("done", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(emptyButtons, `"action"`) {
		t.Fatalf("expected buttons removed: %s", emptyButtons)
	}

	parts := splitText("ab\ncd\nef", 4)
	if strings.Join(parts, "") != "ab\ncd\nef" || len(parts) < 2 {
		t.Fatalf("parts: %#v", parts)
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
	if strings.Contains(recordedPatch, `"action"`) || !strings.Contains(recordedPatch, "finished") {
		t.Fatalf("unexpected patched content: %s", recordedPatch)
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
