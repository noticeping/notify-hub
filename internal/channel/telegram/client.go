package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
)

type Client struct {
	token        string
	baseURL      string
	chatID       string
	pollTimeout  int
	allowedChats map[int64]struct{}
	allowedUsers map[int64]struct{}
	api          *http.Client
	poll         *http.Client
}

func New(cfg config.TelegramConfig) *Client {
	chats := make(map[int64]struct{}, len(cfg.AllowedChatIDs))
	for _, id := range cfg.AllowedChatIDs {
		chats[id] = struct{}{}
	}
	users := make(map[int64]struct{}, len(cfg.AllowedUserIDs))
	for _, id := range cfg.AllowedUserIDs {
		users[id] = struct{}{}
	}
	return &Client{
		token:        cfg.BotToken,
		baseURL:      strings.TrimRight(cfg.APIBaseURL, "/"),
		chatID:       strconv.FormatInt(cfg.AllowedChatIDs[0], 10),
		pollTimeout:  cfg.PollTimeoutSec,
		allowedChats: chats,
		allowedUsers: users,
		api:          &http.Client{Timeout: 30 * time.Second},
		poll:         &http.Client{Timeout: time.Duration(cfg.PollTimeoutSec+15) * time.Second},
	}
}

func (*Client) Name() string            { return "telegram" }
func (c *Client) DefaultChatID() string { return c.chatID }

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
}

type messageResult struct {
	MessageID int64 `json:"message_id"`
}

type replyMarkup struct {
	InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
}

type inlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type sendMessagePayload struct {
	ChatID                string       `json:"chat_id"`
	Text                  string       `json:"text"`
	ParseMode             string       `json:"parse_mode"`
	DisableWebPagePreview bool         `json:"disable_web_page_preview"`
	ReplyToMessageID      int64        `json:"reply_to_message_id,omitempty"`
	ReplyMarkup           *replyMarkup `json:"reply_markup,omitempty"`
}

type editMessagePayload struct {
	ChatID                string      `json:"chat_id"`
	MessageID             int64       `json:"message_id"`
	Text                  string      `json:"text"`
	ParseMode             string      `json:"parse_mode"`
	DisableWebPagePreview bool        `json:"disable_web_page_preview"`
	ReplyMarkup           replyMarkup `json:"reply_markup"`
}

type answerCallbackPayload struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text,omitempty"`
}

type getUpdatesPayload struct {
	Offset         int64    `json:"offset"`
	Timeout        int      `json:"timeout"`
	AllowedUpdates []string `json:"allowed_updates"`
}

type botCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type setMyCommandsPayload struct {
	Commands []botCommand `json:"commands"`
}

func keyboard(buttons [][]channel.Button) [][]inlineButton {
	rows := make([][]inlineButton, 0, len(buttons))
	for _, row := range buttons {
		items := make([]inlineButton, 0, len(row))
		for _, button := range row {
			items = append(items, inlineButton{Text: button.Text, CallbackData: button.Data})
		}
		rows = append(rows, items)
	}
	return rows
}

func (c *Client) call(ctx context.Context, method string, body []byte, poll bool) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+url.PathEscape(c.token)+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("telegram %s request build failed", method)
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.api
	if poll {
		client = c.poll
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telegram %s request failed", method)
	}
	defer resp.Body.Close()
	var parsed apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("telegram %s response invalid", method)
	}
	if !parsed.OK {
		description := parsed.Description
		if c.token != "" {
			description = strings.ReplaceAll(description, c.token, "[redacted]")
		}
		return nil, fmt.Errorf("telegram %s failed: %s", method, description)
	}
	return parsed.Result, nil
}

func (c *Client) send(ctx context.Context, msg channel.OutboundMessage, text string, buttons [][]channel.Button) (string, error) {
	payload := sendMessagePayload{
		ChatID:                msg.ChatID,
		Text:                  text,
		ParseMode:             "HTML",
		DisableWebPagePreview: true,
	}
	if len(buttons) > 0 {
		payload.ReplyMarkup = &replyMarkup{InlineKeyboard: keyboard(buttons)}
	}
	if msg.ReplyTo != "" {
		payload.ReplyToMessageID, _ = strconv.ParseInt(msg.ReplyTo, 10, 64)
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("telegram sendMessage encode failed")
	}
	rawResult, err := c.call(ctx, "sendMessage", rawBody, false)
	if err != nil {
		return "", err
	}
	var result messageResult
	if err := json.Unmarshal(rawResult, &result); err != nil {
		return "", fmt.Errorf("telegram sendMessage result invalid")
	}
	return strconv.FormatInt(result.MessageID, 10), nil
}

func (c *Client) Send(ctx context.Context, msg channel.OutboundMessage) (string, error) {
	if msg.HTML == "" && utf8.RuneCountInString(msg.Text) > maxSplitLen {
		summary := renderMarkdownHTML(truncateRunes(msg.Text, summaryLen) + "\n\n[完整内容已作为附件发送]")
		id, err := c.send(ctx, msg, summary, msg.Buttons)
		if err != nil {
			return "", err
		}
		_, err = c.SendDocument(ctx, channel.Document{ChatID: msg.ChatID, Filename: "output.md", Content: []byte(msg.Text)})
		return id, err
	}
	if msg.HTML == "" && utf8.RuneCountInString(msg.Text) > maxSingleLen {
		parts := splitText(msg.Text, maxSingleLen)
		var id string
		for i, part := range parts {
			var buttons [][]channel.Button
			if i == len(parts)-1 {
				buttons = msg.Buttons
			}
			var err error
			id, err = c.send(ctx, msg, renderMarkdownHTML(part), buttons)
			if err != nil {
				return "", err
			}
		}
		return id, nil
	}
	return c.send(ctx, msg, renderHTML(msg), msg.Buttons)
}

func (c *Client) Edit(ctx context.Context, chatID, msgID string, msg channel.OutboundMessage) error {
	parsedMsgID, err := strconv.ParseInt(msgID, 10, 64)
	if err != nil {
		return fmt.Errorf("telegram editMessageText invalid message_id")
	}
	payload := editMessagePayload{
		ChatID:                chatID,
		MessageID:             parsedMsgID,
		Text:                  renderHTML(msg),
		ParseMode:             "HTML",
		DisableWebPagePreview: true,
		ReplyMarkup:           replyMarkup{InlineKeyboard: keyboard(msg.Buttons)},
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("telegram editMessageText encode failed")
	}
	_, err = c.call(ctx, "editMessageText", rawBody, false)
	if err != nil && strings.Contains(err.Error(), "message is not modified") {
		return nil
	}
	return err
}

func (c *Client) SendDocument(ctx context.Context, doc channel.Document) (string, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("chat_id", doc.ChatID)
	if doc.Caption != "" {
		_ = w.WriteField("caption", doc.Caption)
	}
	part, err := w.CreateFormFile("document", doc.Filename)
	if err != nil {
		return "", fmt.Errorf("telegram document encode failed")
	}
	if _, err := part.Write(doc.Content); err != nil {
		return "", fmt.Errorf("telegram document encode failed")
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("telegram document encode failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+url.PathEscape(c.token)+"/sendDocument", &body)
	if err != nil {
		return "", fmt.Errorf("telegram document request failed")
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := c.api.Do(req)
	if err != nil {
		return "", fmt.Errorf("telegram sendDocument request failed")
	}
	defer resp.Body.Close()
	var parsed apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", fmt.Errorf("telegram sendDocument response invalid")
	}
	if !parsed.OK {
		description := parsed.Description
		if c.token != "" {
			description = strings.ReplaceAll(description, c.token, "[redacted]")
		}
		return "", fmt.Errorf("telegram sendDocument failed: %s", description)
	}
	var result messageResult
	if err := json.Unmarshal(parsed.Result, &result); err != nil {
		return "", fmt.Errorf("telegram sendDocument result invalid")
	}
	return strconv.FormatInt(result.MessageID, 10), nil
}

func (c *Client) AnswerCallback(ctx context.Context, callbackID, text string) error {
	rawBody, err := json.Marshal(answerCallbackPayload{CallbackQueryID: callbackID, Text: text})
	if err != nil {
		return fmt.Errorf("telegram answerCallbackQuery encode failed")
	}
	_, err = c.call(ctx, "answerCallbackQuery", rawBody, false)
	return err
}

func (c *Client) RegisterCommands(ctx context.Context) error {
	rawBody, err := json.Marshal(setMyCommandsPayload{
		Commands: []botCommand{
			{Command: "help", Description: "查看命令清单与当前参数"},
			{Command: "projects", Description: "切换默认项目"},
			{Command: "sandbox", Description: "查看或切换默认沙箱模式"},
			{Command: "sessions", Description: "查看并切换最近会话"},
			{Command: "use", Description: "按 ID 切换活跃会话"},
			{Command: "bind", Description: "绑定桌面 Codex 会话 UUID"},
			{Command: "new", Description: "新开 Codex 任务"},
			{Command: "ro", Description: "单次只读执行"},
			{Command: "resume_last", Description: "续接本机最近 Codex 会话"},
			{Command: "profile", Description: "查看或设置 Codex -p 配置"},
			{Command: "model", Description: "查看或设置模型"},
			{Command: "effort", Description: "查看或设置思考等级"},
			{Command: "fast", Description: "查看或开关 Fast 模式"},
			{Command: "muse", Description: "投递指令到 Muse 收件箱"},
			{Command: "inbox", Description: "查看、清空或投递外部 Agent 收件箱"},
			{Command: "status", Description: "查看当前运行状态"},
			{Command: "stop", Description: "中止当前运行中的任务"},
		},
	})
	if err != nil {
		return fmt.Errorf("telegram setMyCommands encode failed")
	}
	_, err = c.call(ctx, "setMyCommands", rawBody, false)
	return err
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		MessageID int64  `json:"message_id"`
		Text      string `json:"text"`
		Chat      struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		From struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
		Reply *struct {
			MessageID int64 `json:"message_id"`
		} `json:"reply_to_message"`
	} `json:"message"`
	Callback *struct {
		ID   string `json:"id"`
		Data string `json:"data"`
		From struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
		Message struct {
			MessageID int64 `json:"message_id"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

func (c *Client) Start(ctx context.Context, onInbound func(channel.InboundEvent)) error {
	_ = c.RegisterCommands(ctx)
	offset := int64(0)
	backoffs := []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second}
	failures := 0
	for {
		rawBody, _ := json.Marshal(getUpdatesPayload{
			Offset:         offset,
			Timeout:        c.pollTimeout,
			AllowedUpdates: []string{"message", "callback_query"},
		})
		rawResult, err := c.call(ctx, "getUpdates", rawBody, true)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			delay := backoffs[failures]
			if failures < len(backoffs)-1 {
				failures++
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
			continue
		}
		var updates []update
		if err := json.Unmarshal(rawResult, &updates); err != nil {
			continue
		}
		failures = 0
		for _, u := range updates {
			offset = u.UpdateID + 1
			var ev channel.InboundEvent
			if u.Message != nil {
				ev = channel.InboundEvent{
					Channel:   c.Name(),
					ChatID:    strconv.FormatInt(u.Message.Chat.ID, 10),
					UserID:    strconv.FormatInt(u.Message.From.ID, 10),
					Username:  u.Message.From.Username,
					MessageID: strconv.FormatInt(u.Message.MessageID, 10),
					Text:      u.Message.Text,
				}
				if u.Message.Reply != nil {
					ev.ReplyToMsgID = strconv.FormatInt(u.Message.Reply.MessageID, 10)
				}
			}
			if u.Callback != nil {
				ev = channel.InboundEvent{
					Channel:       c.Name(),
					ChatID:        strconv.FormatInt(u.Callback.Message.Chat.ID, 10),
					UserID:        strconv.FormatInt(u.Callback.From.ID, 10),
					Username:      u.Callback.From.Username,
					CallbackID:    u.Callback.ID,
					CallbackData:  u.Callback.Data,
					CallbackMsgID: strconv.FormatInt(u.Callback.Message.MessageID, 10),
				}
			}
			if ev.ChatID == "" {
				continue
			}
			if _, ok := c.allowedChats[parseID(ev.ChatID)]; !ok {
				continue
			}
			if len(c.allowedUsers) > 0 {
				if _, ok := c.allowedUsers[parseID(ev.UserID)]; !ok {
					continue
				}
			}
			onInbound(ev)
		}
	}
}

func parseID(value string) int64 { id, _ := strconv.ParseInt(value, 10, 64); return id }

var _ channel.Channel = (*Client)(nil)
