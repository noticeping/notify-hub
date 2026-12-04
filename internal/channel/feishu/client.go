package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
)

type Client struct {
	appID        string
	appSecret    string
	baseURL      string
	chatID       string
	allowedChats map[string]struct{}
	allowedOpens map[string]struct{}
	api          *lark.Client

	cbSeq     atomic.Uint64
	mu        sync.Mutex
	callbacks map[string]chan string
	seenOrder []string
	seenSet   map[string]struct{}
}

func New(cfg config.FeishuConfig) *Client {
	chats := make(map[string]struct{}, len(cfg.AllowedChatIDs))
	for _, id := range cfg.AllowedChatIDs {
		chats[id] = struct{}{}
	}
	opens := make(map[string]struct{}, len(cfg.AllowedOpenIDs))
	for _, id := range cfg.AllowedOpenIDs {
		opens[id] = struct{}{}
	}
	baseURL := strings.TrimRight(cfg.APIBaseURL, "/")
	defaultChat := ""
	if len(cfg.AllowedChatIDs) > 0 {
		defaultChat = cfg.AllowedChatIDs[0]
	}
	apiClient := lark.NewClient(
		cfg.AppID,
		cfg.AppSecret,
		lark.WithOpenBaseUrl(baseURL),
		lark.WithLogLevel(larkcore.LogLevelError),
	)
	return &Client{
		appID:        cfg.AppID,
		appSecret:    cfg.AppSecret,
		baseURL:      baseURL,
		chatID:       defaultChat,
		allowedChats: chats,
		allowedOpens: opens,
		api:          apiClient,
		callbacks:    make(map[string]chan string),
		seenSet:      make(map[string]struct{}),
	}
}

func (*Client) Name() string            { return "feishu" }
func (c *Client) DefaultChatID() string { return c.chatID }

func (c *Client) redact(text string) string {
	if c.appSecret == "" {
		return text
	}
	return strings.ReplaceAll(text, c.appSecret, "[redacted]")
}

func (c *Client) sendCard(ctx context.Context, chatID, replyTo, text string, buttons [][]channel.Button) (string, error) {
	content, err := buildCardJSON(text, buttons)
	if err != nil {
		return "", fmt.Errorf("feishu card encode failed")
	}
	if replyTo != "" {
		req := larkim.NewReplyMessageReqBuilder().
			MessageId(replyTo).
			Body(larkim.NewReplyMessageReqBodyBuilder().
				MsgType(larkim.MsgTypeInteractive).
				Content(content).
				Build()).
			Build()
		resp, err := c.api.Im.V1.Message.Reply(ctx, req)
		if err != nil {
			return "", fmt.Errorf("feishu reply message failed: %s", c.redact(err.Error()))
		}
		if !resp.Success() {
			return "", fmt.Errorf("feishu reply message failed: %d %s", resp.Code, c.redact(resp.Msg))
		}
		if resp.Data == nil || resp.Data.MessageId == nil {
			return "", nil
		}
		return *resp.Data.MessageId, nil
	}
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType(larkim.MsgTypeInteractive).
			Content(content).
			Build()).
		Build()
	resp, err := c.api.Im.V1.Message.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu create message failed: %s", c.redact(err.Error()))
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu create message failed: %d %s", resp.Code, c.redact(resp.Msg))
	}
	if resp.Data == nil || resp.Data.MessageId == nil {
		return "", nil
	}
	return *resp.Data.MessageId, nil
}

func (c *Client) Send(ctx context.Context, msg channel.OutboundMessage) (string, error) {
	text := msg.Text
	if text == "" {
		text = msg.HTML
	}
	if utf8.RuneCountInString(text) > maxSplitLen {
		summary := truncateRunes(text, summaryLen) + "\n\n[完整内容已作为附件发送]"
		id, err := c.sendCard(ctx, msg.ChatID, msg.ReplyTo, summary, msg.Buttons)
		if err != nil {
			return "", err
		}
		_, err = c.SendDocument(ctx, channel.Document{
			ChatID:   msg.ChatID,
			Filename: "output.md",
			Content:  []byte(text),
		})
		return id, err
	}
	if utf8.RuneCountInString(text) > maxSingleLen {
		parts := splitText(text, maxSingleLen)
		var id string
		for i, part := range parts {
			var buttons [][]channel.Button
			if i == len(parts)-1 {
				buttons = msg.Buttons
			}
			replyTo := ""
			if i == 0 {
				replyTo = msg.ReplyTo
			}
			var err error
			id, err = c.sendCard(ctx, msg.ChatID, replyTo, part, buttons)
			if err != nil {
				return "", err
			}
		}
		return id, nil
	}
	return c.sendCard(ctx, msg.ChatID, msg.ReplyTo, text, msg.Buttons)
}

func (c *Client) Edit(ctx context.Context, _, msgID string, msg channel.OutboundMessage) error {
	text := msg.Text
	if text == "" {
		text = msg.HTML
	}
	content, err := buildCardJSON(text, msg.Buttons)
	if err != nil {
		return fmt.Errorf("feishu patch card encode failed")
	}
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(msgID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(content).
			Build()).
		Build()
	resp, err := c.api.Im.V1.Message.Patch(ctx, req)
	if err != nil {
		return fmt.Errorf("feishu patch message failed: %s", c.redact(err.Error()))
	}
	if !resp.Success() {
		return fmt.Errorf("feishu patch message failed: %d %s", resp.Code, c.redact(resp.Msg))
	}
	return nil
}

type fileContentPayload struct {
	FileKey string `json:"file_key"`
}

func (c *Client) SendDocument(ctx context.Context, doc channel.Document) (string, error) {
	uploadReq := larkim.NewCreateFileReqBuilder().
		Body(larkim.NewCreateFileReqBodyBuilder().
			FileType("stream").
			FileName(doc.Filename).
			File(bytes.NewReader(doc.Content)).
			Build()).
		Build()
	uploadResp, err := c.api.Im.V1.File.Create(ctx, uploadReq)
	if err != nil {
		return "", fmt.Errorf("feishu file upload failed: %s", c.redact(err.Error()))
	}
	if !uploadResp.Success() || uploadResp.Data == nil || uploadResp.Data.FileKey == nil {
		return "", fmt.Errorf("feishu file upload failed: %d %s", uploadResp.Code, c.redact(uploadResp.Msg))
	}
	rawContent, _ := json.Marshal(fileContentPayload{FileKey: *uploadResp.Data.FileKey})
	msgReq := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(doc.ChatID).
			MsgType(larkim.MsgTypeFile).
			Content(string(rawContent)).
			Build()).
		Build()
	msgResp, err := c.api.Im.V1.Message.Create(ctx, msgReq)
	if err != nil {
		return "", fmt.Errorf("feishu file message failed: %s", c.redact(err.Error()))
	}
	if !msgResp.Success() {
		return "", fmt.Errorf("feishu file message failed: %d %s", msgResp.Code, c.redact(msgResp.Msg))
	}
	if msgResp.Data == nil || msgResp.Data.MessageId == nil {
		return "", nil
	}
	return *msgResp.Data.MessageId, nil
}

func (c *Client) AnswerCallback(_ context.Context, callbackID, text string) error {
	c.mu.Lock()
	ch := c.callbacks[callbackID]
	delete(c.callbacks, callbackID)
	c.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case ch <- text:
	default:
	}
	return nil
}

func (c *Client) Start(ctx context.Context, onInbound func(channel.InboundEvent)) error {
	eventHandler := dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(_ context.Context, event *larkim.P2MessageReceiveV1) error {
			c.handleMessageEvent(event, onInbound)
			return nil
		}).
		OnP2CardActionTrigger(func(cbCtx context.Context, event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
			return c.handleCardAction(cbCtx, event, onInbound), nil
		}).
		OnP2BotMenuV6(func(_ context.Context, event *larkapplication.P2BotMenuV6) error {
			c.handleBotMenuEvent(event, onInbound)
			return nil
		})

	wsClient := larkws.NewClient(
		c.appID,
		c.appSecret,
		larkws.WithDomain(c.baseURL),
		larkws.WithEventHandler(eventHandler),
		larkws.WithLogLevel(larkcore.LogLevelError),
	)
	err := wsClient.Start(ctx)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("feishu ws failed: %s", c.redact(err.Error()))
	}
	return nil
}

type textMessageContent struct {
	Text string `json:"text"`
}

func (c *Client) handleMessageEvent(event *larkim.P2MessageReceiveV1, onInbound func(channel.InboundEvent)) {
	if event == nil || event.Event == nil || event.Event.Message == nil {
		return
	}
	if event.Event.Sender != nil && deref(event.Event.Sender.SenderType) == "bot" {
		return
	}
	msg := event.Event.Message
	if deref(msg.MessageType) != "text" {
		return
	}
	chatID := deref(msg.ChatId)
	openID := ""
	if event.Event.Sender != nil && event.Event.Sender.SenderId != nil {
		openID = deref(event.Event.Sender.SenderId.OpenId)
	}
	if !c.isAllowed(chatID, openID) {
		return
	}
	msgID := deref(msg.MessageId)
	if c.markSeen(msgID) {
		return
	}
	var parsed textMessageContent
	if json.Unmarshal([]byte(deref(msg.Content)), &parsed) != nil {
		return
	}
	text := strings.TrimSpace(parsed.Text)
	if text == "" {
		return
	}
	onInbound(channel.InboundEvent{
		Channel:      c.Name(),
		ChatID:       chatID,
		UserID:       openID,
		Username:     openID,
		MessageID:    msgID,
		ReplyToMsgID: deref(msg.ParentId),
		Text:         text,
	})
}

func (c *Client) handleCardAction(ctx context.Context, event *callback.CardActionTriggerEvent, onInbound func(channel.InboundEvent)) *callback.CardActionTriggerResponse {
	if event == nil || event.Event == nil || event.Event.Context == nil || event.Event.Action == nil {
		return nil
	}
	chatID := event.Event.Context.OpenChatID
	openID := ""
	if event.Event.Operator != nil {
		openID = event.Event.Operator.OpenID
	}
	if !c.isAllowed(chatID, openID) {
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "warning", Content: "未授权操作"},
		}
	}
	rawData, ok := event.Event.Action.Value["data"]
	data, isString := rawData.(string)
	if !ok || !isString || data == "" {
		return nil
	}
	callbackID := "fs_" + strconv.FormatUint(c.cbSeq.Add(1), 10)
	toastCh := make(chan string, 1)
	c.mu.Lock()
	c.callbacks[callbackID] = toastCh
	c.mu.Unlock()

	onInbound(channel.InboundEvent{
		Channel:       c.Name(),
		ChatID:        chatID,
		UserID:        openID,
		Username:      openID,
		CallbackID:    callbackID,
		CallbackMsgID: event.Event.Context.OpenMessageID,
		CallbackData:  data,
	})

	timer := time.NewTimer(2500 * time.Millisecond)
	defer timer.Stop()
	toastText := "已接收"
	select {
	case text := <-toastCh:
		if text != "" {
			toastText = text
		}
	case <-timer.C:
		c.mu.Lock()
		delete(c.callbacks, callbackID)
		c.mu.Unlock()
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.callbacks, callbackID)
		c.mu.Unlock()
	}
	return &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{Type: "info", Content: toastText},
	}
}

func (c *Client) handleBotMenuEvent(event *larkapplication.P2BotMenuV6, onInbound func(channel.InboundEvent)) {
	if event == nil || event.Event == nil {
		return
	}
	openID := ""
	if event.Event.Operator != nil && event.Event.Operator.OperatorId != nil {
		openID = deref(event.Event.Operator.OperatorId.OpenId)
	}
	chatID := c.DefaultChatID()
	if !c.isAllowed(chatID, openID) {
		return
	}
	if event.EventV2Base != nil && event.EventV2Base.Header != nil && c.markSeen("menu:"+event.EventV2Base.Header.EventID) {
		return
	}
	cmd := normalizeMenuCommand(deref(event.Event.EventKey))
	if cmd == "" {
		return
	}
	onInbound(channel.InboundEvent{
		Channel:  c.Name(),
		ChatID:   chatID,
		UserID:   openID,
		Username: openID,
		Text:     cmd,
	})
}

func normalizeMenuCommand(eventKey string) string {
	key := strings.TrimSpace(eventKey)
	if key == "" {
		return ""
	}
	if strings.HasPrefix(key, "/") {
		return key
	}
	switch key {
	case "sandbox_ro":
		return "/sandbox read-only"
	case "sandbox_rw":
		return "/sandbox workspace-write"
	case "effort_low":
		return "/effort low"
	case "effort_medium":
		return "/effort medium"
	case "effort_high":
		return "/effort high"
	case "effort_xhigh":
		return "/effort xhigh"
	case "fast_on":
		return "/fast on"
	case "fast_off":
		return "/fast off"
	case "profile_none":
		return "/profile none"
	case "profile_default":
		return "/profile default"
	default:
		return "/" + key
	}
}

func (c *Client) isAllowed(chatID, openID string) bool {
	if chatID == "" {
		return false
	}
	if _, ok := c.allowedChats[chatID]; !ok {
		return false
	}
	if len(c.allowedOpens) == 0 {
		return true
	}
	_, ok := c.allowedOpens[openID]
	return ok
}

func (c *Client) markSeen(msgID string) bool {
	if msgID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.seenSet[msgID]; exists {
		return true
	}
	c.seenSet[msgID] = struct{}{}
	c.seenOrder = append(c.seenOrder, msgID)
	if len(c.seenOrder) > 256 {
		oldest := c.seenOrder[0]
		c.seenOrder = c.seenOrder[1:]
		delete(c.seenSet, oldest)
	}
	return false
}

func deref(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

var _ channel.Channel = (*Client)(nil)
