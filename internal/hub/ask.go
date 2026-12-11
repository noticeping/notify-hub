package hub

import (
	"context"
	"fmt"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/store"
)

type AskInput struct {
	Source  string
	Prompt  string
	Options []string
	Timeout time.Duration
	Wait    bool
}

func (h *Hub) Ask(ctx context.Context, input AskInput) (store.Ask, error) {
	id, err := newID("a")
	if err != nil {
		return store.Ask{}, err
	}
	timeout := input.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	a := store.Ask{
		ID: id, Source: input.Source, Prompt: input.Prompt, Options: input.Options,
		TimeoutSec: int64(timeout.Seconds()), Channel: h.ch.Name(), Status: "pending", CreatedAt: time.Now().Unix(),
	}
	if err := h.store.CreateAsk(a); err != nil {
		return store.Ask{}, err
	}
	var resCh chan store.Ask
	if input.Wait {
		resCh = h.addAskWaiter(a.ID)
		defer h.removeAskWaiter(a.ID, resCh)
	}
	buttons := make([][]channel.Button, 0, len(a.Options))
	for i, option := range a.Options {
		buttons = append(buttons, []channel.Button{{Text: option, Data: fmt.Sprintf("ask:%s:%d", a.ID, i)}})
	}
	msgID, err := h.ch.Send(ctx, channel.OutboundMessage{ChatID: h.ch.DefaultChatID(), Text: a.Prompt, Buttons: buttons})
	if err != nil {
		h.finishAsk(context.Background(), a.ID, "failed", "", err.Error(), "")
		a.Status = "failed"
		return a, err
	}
	a.ExternalMsgID = msgID
	if err := h.store.SetAskMessage(a.ID, msgID); err != nil {
		h.finishAsk(context.Background(), a.ID, "failed", "", err.Error(), "")
		a.Status = "failed"
		return a, err
	}
	if err := h.store.PutMessageLink(store.MessageLink{
		Channel: a.Channel, ExternalMsgID: msgID, Kind: "ask", TargetID: a.ID, CreatedAt: time.Now().Unix(),
	}); err != nil {
		h.finishAsk(context.Background(), a.ID, "failed", "", err.Error(), "")
		a.Status = "failed"
		return a, err
	}
	if !input.Wait {
		time.AfterFunc(timeout, func() { h.ExpireAsk(context.Background(), a.ID) })
		return a, nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-resCh:
		return result, nil
	case <-timer.C:
		h.ExpireAsk(context.Background(), a.ID)
		return h.store.GetAsk(a.ID)
	case <-ctx.Done():
		h.CancelAsk(context.Background(), a.ID)
		return h.store.GetAsk(a.ID)
	}
}

func (h *Hub) ResolveAsk(ctx context.Context, askID, choice, text, repliedBy string) (store.Ask, bool, error) {
	a, err := h.store.GetAsk(askID)
	if err != nil {
		return store.Ask{}, false, err
	}
	answeredAt := time.Now().Unix()
	updated, err := h.store.ResolveAsk(askID, "answered", choice, text, repliedBy, answeredAt)
	if err != nil || !updated {
		return a, updated, err
	}
	a.Status, a.ReplyChoice, a.ReplyText, a.RepliedBy, a.AnsweredAt = "answered", choice, text, repliedBy, answeredAt
	h.notifyWaiter(a)
	done := "已处理"
	if choice != "" {
		done = "已处理：" + choice
	}
	chatID := h.ch.DefaultChatID()
	if err := h.ch.Edit(ctx, chatID, a.ExternalMsgID, channel.OutboundMessage{ChatID: chatID, Text: askResultText(a, done)}); err != nil {
		return a, true, err
	}
	return a, true, nil
}

func (h *Hub) CancelAsk(ctx context.Context, askID string) error {
	return h.finishAsk(ctx, askID, "canceled", "", "", "已取消")
}

func (h *Hub) ExpireAsk(ctx context.Context, askID string) error {
	return h.finishAsk(ctx, askID, "timeout", "", "", "已超时")
}

func (h *Hub) finishAsk(ctx context.Context, askID, status, choice, text, marker string) error {
	a, err := h.store.GetAsk(askID)
	if err != nil {
		return err
	}
	answeredAt := time.Now().Unix()
	updated, err := h.store.ResolveAsk(askID, status, choice, text, "", answeredAt)
	if err != nil || !updated {
		return err
	}
	a.Status, a.ReplyChoice, a.ReplyText, a.AnsweredAt = status, choice, text, answeredAt
	h.notifyWaiter(a)
	if marker == "" {
		return nil
	}
	chatID := h.ch.DefaultChatID()
	return h.ch.Edit(ctx, chatID, a.ExternalMsgID, channel.OutboundMessage{ChatID: chatID, Text: askResultText(a, marker)})
}

func (h *Hub) WaitAsk(ctx context.Context, askID string, wait time.Duration) (store.Ask, error) {
	a, err := h.store.GetAsk(askID)
	if err != nil || a.Status != "pending" || wait <= 0 {
		return a, err
	}
	ch := h.addAskWaiter(askID)
	defer h.removeAskWaiter(askID, ch)
	a, err = h.store.GetAsk(askID)
	if err != nil || a.Status != "pending" {
		return a, err
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case resolved := <-ch:
		return resolved, nil
	case <-timer.C:
		return h.store.GetAsk(askID)
	case <-ctx.Done():
		return store.Ask{}, ctx.Err()
	}
}

func (h *Hub) addAskWaiter(askID string) chan store.Ask {
	ch := make(chan store.Ask, 1)
	h.mu.Lock()
	h.askWaiters[askID] = append(h.askWaiters[askID], ch)
	h.mu.Unlock()
	return ch
}

func (h *Hub) removeAskWaiter(askID string, target chan store.Ask) {
	h.mu.Lock()
	defer h.mu.Unlock()
	waiters := h.askWaiters[askID]
	for i, ch := range waiters {
		if ch != target {
			continue
		}
		waiters = append(waiters[:i], waiters[i+1:]...)
		if len(waiters) == 0 {
			delete(h.askWaiters, askID)
			return
		}
		h.askWaiters[askID] = waiters
		return
	}
}

func (h *Hub) notifyWaiter(a store.Ask) {
	h.mu.Lock()
	waiters := h.askWaiters[a.ID]
	delete(h.askWaiters, a.ID)
	h.mu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- a:
		default:
		}
	}
}

func askResultText(a store.Ask, marker string) string {
	text := a.Prompt + "\n\n" + marker
	if a.ReplyText != "" {
		text += "\n" + a.ReplyText
	}
	return text
}
