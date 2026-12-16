package hub

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"

	"notify-hub/internal/channel"
	"notify-hub/internal/store"
)

type AskInput struct {
	Source        string
	Prompt        string
	Options       []string
	Timeout       time.Duration
	Wait          bool
	OwnerClientID string
	MaxPending    int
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
		ID: id, ChatID: h.ch.DefaultChatID(), ChoiceIndex: -1, Source: input.Source, Prompt: input.Prompt, Options: input.Options,
		TimeoutSec: int64(timeout.Seconds()), Channel: h.ch.Name(), Status: "pending", CreatedAt: time.Now().Unix(),
		OwnerClientID: input.OwnerClientID,
	}
	if err := saveAsk(h.store, a, input.MaxPending); err != nil {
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
	msgID, err := h.ch.Send(ctx, channel.OutboundMessage{ChatID: a.ChatID, Text: AskDisplayPrompt(a.OwnerClientID, a.Source, a.Prompt), Buttons: buttons})
	if err == nil {
		a.ExternalMsgID = msgID
		err = h.store.SetAskMessage(a.ID, msgID)
	}
	if err == nil {
		err = h.store.PutMessageLink(store.MessageLink{
			Channel: a.Channel, ChatID: a.ChatID, ExternalMsgID: msgID, Kind: "ask", TargetID: a.ID, CreatedAt: time.Now().Unix(),
		})
	}
	if err != nil {
		failed, _, _ := h.finishAsk(context.Background(), store.ResolveAskParams{ID: a.ID, Status: "failed", Text: err.Error()}, "")
		return failed, err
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

func (h *Hub) SchedulePendingAsks(now time.Time) error {
	pending, err := h.store.ListPendingAsks()
	if err != nil {
		return err
	}
	for _, a := range pending {
		if a.TimeoutSec <= 0 {
			continue
		}
		remaining := time.Unix(a.CreatedAt+a.TimeoutSec, 0).Sub(now)
		if remaining <= 0 {
			if err := h.ExpireAsk(context.Background(), a.ID); err != nil {
				return err
			}
			continue
		}
		time.AfterFunc(remaining, func() { h.ExpireAsk(context.Background(), a.ID) })
	}
	return nil
}

// ResolveAsk preserves legacy replies without attributing a button click to them.
func (h *Hub) ResolveAsk(ctx context.Context, askID, choice, text, repliedBy string) (store.Ask, bool, error) {
	return h.finishAsk(ctx, store.ResolveAskParams{
		ID: askID, Status: "answered", Choice: choice, Text: text, RepliedBy: repliedBy, ChoiceIndex: -1, EnforceDeadline: true,
	}, "已处理")
}

func (h *Hub) CancelAsk(ctx context.Context, askID string) error {
	_, _, err := h.finishAsk(ctx, store.ResolveAskParams{ID: askID, Status: "canceled"}, "已取消")
	return err
}

func (h *Hub) ExpireAsk(ctx context.Context, askID string) error {
	_, _, err := h.finishAsk(ctx, store.ResolveAskParams{ID: askID, Status: "timeout"}, "已超时")
	return err
}

func (h *Hub) finishAsk(ctx context.Context, p store.ResolveAskParams, marker string) (store.Ask, bool, error) {
	p.AnsweredAt = time.Now().Unix()
	updated, err := h.store.ResolveAsk(p)
	if err != nil {
		return store.Ask{}, false, err
	}
	a, err := h.store.GetAsk(p.ID)
	if err != nil || !updated {
		return a, updated, err
	}
	h.notifyWaiter(a)
	if marker == "" {
		return a, true, nil
	}
	if p.Choice != "" {
		marker += "：" + p.Choice
	}
	chatID := a.ChatID
	if chatID == "" {
		chatID = h.ch.DefaultChatID()
	}
	err = h.ch.Edit(ctx, chatID, a.ExternalMsgID, channel.OutboundMessage{ChatID: chatID, Text: askResultText(a, marker)})
	return a, true, err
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

func saveAsk(s *store.Store, a store.Ask, maxPending int) error {
	if a.OwnerClientID != "" && maxPending > 0 {
		return s.CreateAskIfUnderLimit(a, maxPending)
	}
	return s.CreateAsk(a)
}

func AskDisplayPrompt(ownerClientID, source, prompt string) string {
	if ownerClientID == "" {
		return prompt
	}
	return "❓ [mcp:" + source + "]\n" + prompt
}

const maxMCPAskResultRunes = 3800

func askResultText(a store.Ask, marker string) string {
	base := AskDisplayPrompt(a.OwnerClientID, a.Source, a.Prompt) + "\n\n" + marker
	if a.ReplyText == "" {
		return base
	}
	if a.OwnerClientID == "" {
		return base + "\n" + a.ReplyText
	}
	remaining := maxMCPAskResultRunes - utf8.RuneCountInString(base) - 1
	if remaining <= 0 {
		return base
	}
	if utf8.RuneCountInString(a.ReplyText) <= remaining {
		return base + "\n" + a.ReplyText
	}
	if remaining == 1 {
		return base + "\n…"
	}
	return base + "\n" + truncateAskRunes(a.ReplyText, remaining-1) + "…"
}

func truncateAskRunes(s string, limit int) string {
	count := 0
	for i := range s {
		if count == limit {
			return s[:i]
		}
		count++
	}
	return s
}
