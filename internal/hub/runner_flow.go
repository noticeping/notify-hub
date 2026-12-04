package hub

import (
	"context"
	"errors"
	"fmt"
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
}

func (h *Hub) AttachRunner(agent runner.Runner) {
	h.runner = agent
	h.SetPromptHandler(h.handlePrompt)
	h.SetStopHandler(h.stopRun)
}

func (h *Hub) SetProgressInterval(d time.Duration) { h.progressInterval = d }

func (h *Hub) handlePrompt(ctx context.Context, req PromptRequest) {
	active := &activeRun{
		chatID:    req.ChatID,
		sessionID: req.SessionID,
		workdir:   req.Workdir,
		sandbox:   req.Sandbox,
		started:   time.Now(),
	}
	h.mu.Lock()
	for _, existing := range h.activeRuns {
		sameSession := req.SessionID != "" && existing.sessionID == req.SessionID
		writeConflict := existing.workdir == req.Workdir && (req.Sandbox == "workspace-write" || existing.sandbox == "workspace-write")
		if sameSession || writeConflict {
			h.mu.Unlock()
			h.reply(ctx, req.ChatID, "当前项目或会话已有任务运行中，可发送 /status 查看或 /stop 中止")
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

	var lastProgress string
	var lastUpdate time.Time
	result, runErr := h.runner.Run(runCtx, runner.RunRequest{
		Mode:      runner.Mode(req.Mode),
		SessionID: req.ExternalID,
		WorkDir:   req.Workdir,
		Prompt:    req.Prompt,
		Sandbox:   runner.Sandbox(req.Sandbox),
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
			now := time.Now()
			if event.Text == lastProgress || (!lastUpdate.IsZero() && now.Sub(lastUpdate) < h.progressInterval) {
				return
			}
			lastProgress, lastUpdate = event.Text, now
			text := fmt.Sprintf("⏳ Codex 运行中 [%s] (%ds)\n当前：%s", req.Project, int(now.Sub(active.started).Seconds()), event.Text)
			_ = h.ch.Edit(runCtx, req.ChatID, statusMsgID, channel.OutboundMessage{
				ChatID:  req.ChatID,
				Text:    text,
				Buttons: [][]channel.Button{{{Text: "🛑 停止", Data: "stop:" + runID}}},
			})
		}
	}, nil)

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
	}
	if finalText == "" && status == "succeeded" {
		finalText = "任务已完成（无文本输出）"
	}
	messageID, sendErr := h.ch.Send(ctx, channel.OutboundMessage{ChatID: req.ChatID, Text: finalText})
	if sendErr == nil && session != nil {
		_ = h.store.PutMessageLink(store.MessageLink{
			Channel:       h.ch.Name(),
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
