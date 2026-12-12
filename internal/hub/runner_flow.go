package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/runner"
	"notify-hub/internal/store"
)

type activeRun struct {
	chatID    string
	sessionID string
	workdir   string
	sandbox   string
	started   time.Time
	cancel    context.CancelFunc
	stopped   bool
	runID     string
	done      chan struct{}
}

type pendingReplace struct {
	chatID      string
	req         PromptRequest
	conflictKey string
	createdAt   time.Time
}

func (h *Hub) AttachRunner(agent runner.Runner) {
	h.runner = agent
	h.SetPromptHandler(h.handlePrompt)
	h.SetStopHandler(h.stopRun)
}

func (h *Hub) SetProgressInterval(d time.Duration)  { h.progressInterval = d }
func (h *Hub) SetHeartbeatInterval(d time.Duration) { h.heartbeatInterval = d }

func (h *Hub) handlePrompt(ctx context.Context, req PromptRequest) {
	active := &activeRun{
		chatID:    req.ChatID,
		sessionID: req.SessionID,
		workdir:   req.Workdir,
		sandbox:   req.Sandbox,
		started:   time.Now(),
		done:      make(chan struct{}),
	}
	h.mu.Lock()
	for existingKey, existing := range h.activeRuns {
		sameSession := req.SessionID != "" && existing.sessionID == req.SessionID
		writeConflict := existing.workdir == req.Workdir && (req.Sandbox == "workspace-write" || existing.sandbox == "workspace-write")
		if sameSession || writeConflict {
			replaceID := h.savePendingReplaceLocked(req.ChatID, req, existingKey)
			h.mu.Unlock()
			_, _ = h.ch.Send(ctx, channel.OutboundMessage{
				ChatID:  req.ChatID,
				Text:    "当前项目或会话已有任务运行中，可点击下方按钮中止当前任务并执行新指令，或发 /status 查看",
				Buttons: [][]channel.Button{{{Text: "🛑 中止当前并执行这条", Data: "replace:" + replaceID}}},
			})
			return
		}
	}
	reservationID, _ := newID("active")
	h.activeRuns[reservationID] = active
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.activeRuns, reservationID)
		h.mu.Unlock()
		close(active.done)
	}()

	var session *store.Session
	if req.Mode == "resume" {
		if req.ExternalID == "" {
			h.reply(ctx, req.ChatID, "当前会话尚未绑定 Codex thread_id，请使用 /new 或 /bind")
			return
		}
		if err := h.store.TouchSession(req.SessionID, time.Now().Unix()); err != nil {
			h.reply(ctx, req.ChatID, "无法更新会话")
			return
		}
		loaded, err := h.store.GetSession(req.SessionID)
		if err == nil {
			session = &loaded
		}
	}
	if req.Mode == "new" {
		sessionID, err := newID("s")
		if err != nil {
			h.reply(ctx, req.ChatID, "无法创建会话")
			return
		}
		now := time.Now().Unix()
		created := store.Session{
			ID:           sessionID,
			Agent:        h.runner.Name(),
			Project:      req.Project,
			Workdir:      req.Workdir,
			Title:        shortenTitle(req.Prompt, 60),
			CreatedAt:    now,
			LastActiveAt: now,
		}
		if err := h.store.CreateSession(created); err != nil {
			h.reply(ctx, req.ChatID, "无法创建会话")
			return
		}
		session = &created
		h.mu.Lock()
		active.sessionID = created.ID
		h.mu.Unlock()
	}

	runID, err := newID("r")
	if err != nil {
		h.reply(ctx, req.ChatID, "无法创建运行记录")
		return
	}
	timeout := time.Duration(h.cfg.Codex.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	h.mu.Lock()
	active.runID = runID
	active.cancel = cancel
	alreadyStopped := active.stopped
	h.mu.Unlock()
	if alreadyStopped {
		cancel()
		return
	}

	sessionID := ""
	if session != nil {
		sessionID = session.ID
	}
	if err := h.store.CreateRun(store.Run{
		ID:        runID,
		SessionID: sessionID,
		Prompt:    req.Prompt,
		Sandbox:   req.Sandbox,
		Status:    "running",
		StartedAt: time.Now().Unix(),
	}); err != nil {
		h.reply(ctx, req.ChatID, "无法创建运行记录")
		return
	}

	statusText := fmt.Sprintf("⏳ Codex 运行中 [%s] (%s)...", req.Project, req.Sandbox)
	statusMsgID, sendErr := h.ch.Send(runCtx, channel.OutboundMessage{
		ChatID:  req.ChatID,
		Text:    statusText,
		Buttons: [][]channel.Button{{{Text: "🛑 停止", Data: "stop:" + runID}}},
	})
	if sendErr != nil {
		_ = h.store.FinishRun(runID, "failed", "", sendErr.Error(), time.Now().Unix())
		return
	}

	var progressMu sync.Mutex
	var lastProgress string
	var lastUpdate time.Time
	stopHeartbeat := make(chan struct{})
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		if h.heartbeatInterval <= 0 {
			return
		}
		ticker := time.NewTicker(h.heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				return
			case <-runCtx.Done():
				return
			case now := <-ticker.C:
				progressMu.Lock()
				if !lastUpdate.IsZero() && now.Sub(lastUpdate) < h.heartbeatInterval {
					progressMu.Unlock()
					continue
				}
				step := lastProgress
				if step == "" {
					step = "等待模型响应..."
				}
				lastUpdate = now
				text := fmt.Sprintf("⏳ Codex 运行中 [%s] (%ds)\n当前：%s", req.Project, int(now.Sub(active.started).Seconds()), step)
				_ = h.ch.Edit(runCtx, req.ChatID, statusMsgID, channel.OutboundMessage{
					ChatID:  req.ChatID,
					Text:    text,
					Buttons: [][]channel.Button{{{Text: "🛑 停止", Data: "stop:" + runID}}},
				})
				progressMu.Unlock()
			}
		}
	}()

	result, runErr := h.runner.Run(runCtx, runner.RunRequest{
		Mode:      runner.Mode(req.Mode),
		SessionID: req.ExternalID,
		WorkDir:   req.Workdir,
		Prompt:    req.Prompt,
		Sandbox:   runner.Sandbox(req.Sandbox),
		Profile:   req.Profile,
		Model:     req.Model,
		Effort:    req.Effort,
		FastMode:  req.FastMode,
	}, func(event runner.Event) {
		switch event.Kind {
		case runner.EventSessionBound:
			if session == nil {
				found, findErr := h.store.FindSessionByExternalID(event.SessionID)
				if findErr == nil {
					session = &found
				}
				if session == nil {
					id, idErr := newID("s")
					if idErr != nil {
						return
					}
					now := time.Now().Unix()
					created := store.Session{
						ID:           id,
						Agent:        h.runner.Name(),
						ExternalID:   event.SessionID,
						Project:      req.Project,
						Workdir:      req.Workdir,
						Title:        shortenTitle(req.Prompt, 60),
						CreatedAt:    now,
						LastActiveAt: now,
					}
					if h.store.CreateSession(created) != nil {
						return
					}
					session = &created
				}
				h.mu.Lock()
				active.sessionID = session.ID
				h.mu.Unlock()
			}
			if session.ExternalID == "" {
				_ = h.store.UpdateSessionExternalID(session.ID, event.SessionID, time.Now().Unix())
				session.ExternalID = event.SessionID
			}
			state := h.chatState(req.ChatID)
			state.ActiveSessionID = session.ID
			state.ActiveProject = session.Project
			h.saveChatState(state)
		case runner.EventProgress:
			progressMu.Lock()
			now := time.Now()
			if event.Text == lastProgress || (!lastUpdate.IsZero() && now.Sub(lastUpdate) < h.progressInterval) {
				progressMu.Unlock()
				return
			}
			lastProgress, lastUpdate = event.Text, now
			text := fmt.Sprintf("⏳ Codex 运行中 [%s] (%ds)\n当前：%s", req.Project, int(now.Sub(active.started).Seconds()), event.Text)
			_ = h.ch.Edit(runCtx, req.ChatID, statusMsgID, channel.OutboundMessage{
				ChatID:  req.ChatID,
				Text:    text,
				Buttons: [][]channel.Button{{{Text: "🛑 停止", Data: "stop:" + runID}}},
			})
			progressMu.Unlock()
		}
	}, nil)
	close(stopHeartbeat)
	<-heartbeatDone

	runContextErr := runCtx.Err()
	h.mu.Lock()
	stopped := active.stopped
	h.mu.Unlock()

	status, finalText, errText := "succeeded", result.FinalText, ""
	if stopped || errors.Is(runContextErr, context.Canceled) {
		status = "canceled"
		finalText = ""
	}
	if status != "canceled" && errors.Is(runContextErr, context.DeadlineExceeded) {
		status = "failed"
		errText = "执行超时"
	}
	if status != "canceled" && errText == "" && runErr != nil {
		status = "failed"
		errText = runErr.Error()
	}

	_ = h.store.FinishRun(runID, status, result.FinalText, errText, time.Now().Unix())
	editCtx, editCancel := context.WithTimeout(context.Background(), 10*time.Second)
	marker := "✅ 完成"
	if status == "canceled" {
		marker = "⛔ 已中止"
	}
	if status == "failed" {
		marker = "❌ 失败"
	}
	_ = h.ch.Edit(editCtx, req.ChatID, statusMsgID, channel.OutboundMessage{
		ChatID: req.ChatID,
		Text:   fmt.Sprintf("%s [%s] (%ds)", marker, req.Project, int(time.Since(active.started).Seconds())),
	})
	editCancel()

	if status == "canceled" {
		return
	}
	if status == "failed" {
		finalText = "执行失败：" + errText
		if strings.Contains(errText, "modelProviderNotConfigured") {
			finalText += "\n\n提示：该历史会话绑定了其他 model provider，请发送 /new <内容> 使用当前 Profile 开启新会话，或用 /profile 切回原配置。"
		}
	}
	if finalText == "" && status == "succeeded" {
		finalText = "任务已完成（无文本输出）"
	}
	messageID, sendErr := h.ch.Send(ctx, channel.OutboundMessage{ChatID: req.ChatID, Text: finalText})
	if sendErr == nil && session != nil {
		_ = h.store.PutMessageLink(store.MessageLink{
			Channel:       h.ch.Name(),
			ChatID:        req.ChatID,
			ExternalMsgID: messageID,
			Kind:          "run_result",
			TargetID:      session.ID,
			CreatedAt:     time.Now().Unix(),
		})
	}
}

func (h *Hub) stopRun(chatID, runID string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var selected *activeRun
	for _, active := range h.activeRuns {
		if runID != "" && active.runID == runID {
			selected = active
			break
		}
		if runID == "" && active.chatID == chatID && (selected == nil || active.started.After(selected.started)) {
			selected = active
		}
	}
	if selected == nil || selected.chatID != chatID {
		return "", false
	}
	selected.stopped = true
	if selected.cancel != nil {
		selected.cancel()
	}
	return "已发送中止信号", true
}

func (h *Hub) savePendingReplaceLocked(chatID string, req PromptRequest, conflictKey string) string {
	cutoff := time.Now().Add(-5 * time.Minute)
	for id, item := range h.pendingReplaces {
		if item.createdAt.Before(cutoff) {
			delete(h.pendingReplaces, id)
		}
	}
	id, _ := newID("p")
	h.pendingReplaces[id] = pendingReplace{
		chatID:      chatID,
		req:         req,
		conflictKey: conflictKey,
		createdAt:   time.Now(),
	}
	return id
}

func (h *Hub) replaceRun(ctx context.Context, chatID, callbackID, replaceID string) {
	h.mu.Lock()
	item, ok := h.pendingReplaces[replaceID]
	if ok && item.chatID == chatID {
		delete(h.pendingReplaces, replaceID)
	}
	var conflictDone chan struct{}
	if ok && item.chatID == chatID {
		if active, exists := h.activeRuns[item.conflictKey]; exists && active.chatID == chatID {
			active.stopped = true
			if active.cancel != nil {
				active.cancel()
			}
			conflictDone = active.done
		}
	}
	h.mu.Unlock()
	if !ok || item.chatID != chatID {
		_ = h.ch.AnswerCallback(ctx, callbackID, "该替换请求已失效")
		return
	}
	_ = h.ch.AnswerCallback(ctx, callbackID, "正在中止当前任务并切换...")
	if conflictDone != nil {
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-conflictDone:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
	if h.promptHandler == nil {
		h.reply(ctx, chatID, "Codex Runner 未启用")
		return
	}
	h.promptHandler(ctx, item.req)
}
