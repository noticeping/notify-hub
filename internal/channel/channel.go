package channel

import (
	"context"
	"strconv"
	"sync/atomic"
)

type Button struct {
	Text string
	Data string
}

type OutboundMessage struct {
	ChatID  string
	Text    string
	HTML    string
	Buttons [][]Button
	ReplyTo string
}

type Document struct {
	ChatID   string
	Filename string
	Caption  string
	Content  []byte
}

type InboundEvent struct {
	Channel       string
	ChatID        string
	UserID        string
	Username      string
	MessageID     string
	ReplyToMsgID  string
	Text          string
	CallbackID    string
	CallbackMsgID string
	CallbackData  string
}

type Channel interface {
	Name() string
	DefaultChatID() string
	Send(ctx context.Context, msg OutboundMessage) (string, error)
	Edit(ctx context.Context, chatID, msgID string, msg OutboundMessage) error
	SendDocument(ctx context.Context, doc Document) (string, error)
	AnswerCallback(ctx context.Context, callbackID, text string) error
	Start(ctx context.Context, onInbound func(InboundEvent)) error
}

type NoopChannel struct {
	next atomic.Uint64
}

func (*NoopChannel) Name() string { return "noop" }

func (*NoopChannel) DefaultChatID() string { return "" }

func (ch *NoopChannel) Send(context.Context, OutboundMessage) (string, error) {
	return strconv.FormatUint(ch.next.Add(1), 10), nil
}

func (*NoopChannel) Edit(context.Context, string, string, OutboundMessage) error {
	return nil
}

func (ch *NoopChannel) SendDocument(context.Context, Document) (string, error) {
	return strconv.FormatUint(ch.next.Add(1), 10), nil
}

func (*NoopChannel) AnswerCallback(context.Context, string, string) error { return nil }

func (*NoopChannel) Start(ctx context.Context, _ func(InboundEvent)) error {
	<-ctx.Done()
	return nil
}
