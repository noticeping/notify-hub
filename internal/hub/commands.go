package hub

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/store"
)

type PromptRequest struct {
	ChatID     string
	Project    string
	Workdir    string
	SessionID  string
	ExternalID string
	Prompt     string
	Sandbox    string
	Mode       string
	Profile    string
	Model      string
	Effort     string
	FastMode   string
}

func (h *Hub) SetPromptHandler(fn func(context.Context, PromptRequest)) { h.promptHandler = fn }
func (h *Hub) SetStopHandler(fn func(chatID, runID string) (string, bool)) {
	h.stopHandler = fn
}

func (h *Hub) reply(ctx context.Context, chatID, text string) {
	_, _ = h.ch.Send(ctx, channel.OutboundMessage{ChatID: chatID, Text: text})
}

func actorName(ev channel.InboundEvent) string {
	if ev.Username != "" {
		return ev.Username
	}
	return ev.UserID
}

func (h *Hub) chatState(chatID string) store.ChatState {
	state, err := h.store.GetChatState(chatID)
	if err != nil {
		state = store.ChatState{
			ChatID:         chatID,
			ActiveProject:  h.cfg.DefaultProject,
			DefaultSandbox: h.cfg.Codex.DefaultSandbox,
		}
	}
	if state.ActiveProject == "" {
		state.ActiveProject = h.cfg.DefaultProject
	}
	if state.DefaultSandbox == "" {
		state.DefaultSandbox = h.cfg.Codex.DefaultSandbox
	}
	return state
}

func (h *Hub) saveChatState(state store.ChatState) {
	state.UpdatedAt = time.Now().Unix()
	_ = h.store.UpsertChatState(state)
}

func displaySetting(override, fallback string) string {
	value, source := override, "覆盖"
	if value == "" {
		value, source = fallback, "默认"
	}
	if value == "" {
		value = "Codex 默认"
	}
	return value + "（" + source + "）"
}

func effectiveProfile(override, fallback string) string {
	if override == "none" {
		return ""
	}
	if override != "" {
		return override
	}
	return fallback
}

func displayProfile(override, fallback string) string {
	if override == "none" {
		return "无（覆盖）"
	}
	if override != "" {
		return override + "（覆盖）"
	}
	if fallback != "" {
		return fallback + "（默认）"
	}
	return "无（默认）"
}

func (h *Hub) fastStatusText(state store.ChatState) string {
	fastMode, source := h.cfg.Codex.FastMode, "默认"
	if state.FastMode == "on" {
		fastMode, source = true, "覆盖"
	}
	if state.FastMode == "off" {
		fastMode, source = false, "覆盖"
	}
	fastValue := "关闭"
	if fastMode {
		fastValue = "开启"
	}
	return fmt.Sprintf("Fast mode：%s（%s）", fastValue, source)
}

func (h *Hub) parameterStatus(state store.ChatState) string {
	return fmt.Sprintf("Profile：%s\n模型：%s\n思考等级：%s\n%s",
		displayProfile(state.Profile, h.cfg.Codex.Profile),
		displaySetting(state.Model, h.cfg.Codex.Model),
		displaySetting(state.Effort, h.cfg.Codex.ReasoningEffort),
		h.fastStatusText(state),
	)
}

func (h *Hub) HandleInbound(ctx context.Context, ev channel.InboundEvent) {
	if ev.CallbackID != "" {
		h.handleCallback(ctx, ev)
		return
	}
	text := strings.TrimSpace(ev.Text)
	if text == "" {
		return
	}
	var link store.MessageLink
	if ev.ReplyToMsgID != "" {
		link, _ = h.store.GetMessageLink(ev.Channel, ev.ChatID, ev.ReplyToMsgID)
	}
	if link.Kind == "ask" {
		ask, err := h.store.GetAsk(link.TargetID)
		if err != nil || (ask.ChatID != "" && ev.ChatID != "" && ask.ChatID != ev.ChatID) {
			h.reply(ctx, ev.ChatID, "该决策已结束")
			return
		}
		_, updated, _ := h.finishAsk(ctx, store.ResolveAskParams{
			ID: ask.ID, Status: "answered", ResponseKind: "text", ChoiceIndex: -1, Text: text,
			RepliedBy: actorName(ev), ActorID: ev.UserID, EnforceDeadline: true,
		}, "已处理")
		if !updated {
			h.reply(ctx, ev.ChatID, "该决策已结束")
			return
		}
		receipt := "已收到回复"
		matchesOption := slices.ContainsFunc(ask.Options, func(option string) bool {
			return strings.EqualFold(text, option)
		})
		if len(ask.Options) > 0 && (text == "批准" || text == "同意" || matchesOption) {
			receipt = "已作为文本反馈记录（如需确认选项请直接点击卡片按钮）"
		}
		h.reply(ctx, ev.ChatID, receipt)
		return
	}
	if strings.HasPrefix(text, "/") {
		h.handleCommand(ctx, ev, text)
		return
	}
	if link.Kind == "inbox" {
		h.enqueueAndReplyInbox(ctx, ev, link.TargetID, text, true)
		return
	}
	state := h.chatState(ev.ChatID)
	if link.Kind == "run_result" {
		session, err := h.store.GetSession(link.TargetID)
		if err == nil {
			h.dispatchSession(ctx, ev.ChatID, session, text, "resume", state.DefaultSandbox)
			return
		}
	}
	if state.ActiveSessionID != "" {
		session, err := h.store.GetSession(state.ActiveSessionID)
		if err == nil {
			h.dispatchSession(ctx, ev.ChatID, session, text, "resume", state.DefaultSandbox)
			return
		}
	}
	h.dispatchProject(ctx, ev.ChatID, state.ActiveProject, text, "new", state.DefaultSandbox)
}

func (h *Hub) handleCallback(ctx context.Context, ev channel.InboundEvent) {
	parts := strings.SplitN(ev.CallbackData, ":", 3)
	answer := "该请求已结束"
	if len(parts) > 1 {
		switch parts[0] {
		case "ask":
			if len(parts) != 3 {
				break
			}
			ask, err := h.store.GetAsk(parts[1])
			index, parseErr := strconv.Atoi(parts[2])
			if err != nil || parseErr != nil || index < 0 || index >= len(ask.Options) {
				break
			}
			if ask.ChatID != "" && ev.ChatID != "" && ask.ChatID != ev.ChatID {
				break
			}
			if ev.CallbackMsgID != "" && ask.ExternalMsgID != "" && ev.CallbackMsgID != ask.ExternalMsgID {
				break
			}
			_, updated, resolveErr := h.finishAsk(ctx, store.ResolveAskParams{
				ID: ask.ID, Status: "answered", ResponseKind: "button", ChoiceIndex: index, Choice: ask.Options[index],
				RepliedBy: actorName(ev), ActorID: ev.UserID, EnforceDeadline: true,
			}, "已处理")
			if updated && resolveErr == nil {
				answer = "已提交"
			}
		case "proj":
			if _, ok := h.cfg.Projects[parts[1]]; ok {
				state := h.chatState(ev.ChatID)
				state.ActiveProject = parts[1]
				h.saveChatState(state)
				answer = "已切换项目：" + parts[1]
			}
		case "sess":
			session, err := h.store.GetSession(parts[1])
			if err == nil {
				state := h.chatState(ev.ChatID)
				state.ActiveSessionID = session.ID
				state.ActiveProject = session.Project
				h.saveChatState(state)
				answer = "已切换会话：" + session.ID
			}
		case "stop":
			if h.stopHandler == nil {
				answer = "没有可中止的任务"
				break
			}
			if msg, ok := h.stopHandler(ev.ChatID, parts[1]); ok {
				answer = msg
				break
			}
			answer = "没有可中止的任务"
		case "replace":
			h.replaceRun(ctx, ev.ChatID, ev.CallbackID, parts[1])
			return
		}
	}
	_ = h.ch.AnswerCallback(ctx, ev.CallbackID, answer)
}

func (h *Hub) handleCommand(ctx context.Context, ev channel.InboundEvent, text string) {
	fields := strings.Fields(text)
	cmd := strings.SplitN(strings.TrimPrefix(fields[0], "/"), "@", 2)[0]
	arg := ""
	if len(fields) > 1 {
		arg = strings.TrimSpace(strings.TrimPrefix(text, fields[0]))
	}
	state := h.chatState(ev.ChatID)
	switch cmd {
	case "help":
		h.reply(ctx, ev.ChatID, h.parameterStatus(state)+"\n\n可用命令：\n/projects - 切换项目\n/sandbox [workspace-write|read-only] - 查看或设置默认沙箱\n/sessions - 查看最近会话\n/use <id> - 切换活跃会话\n/bind <session_id> [project] - 绑定桌面会话\n/new [project] <prompt> - 新开任务\n/ro <prompt> - 单次只读执行\n/resume_last <prompt> - 续接最近会话（兼容 /resume-last）\n/profile [name|none|default] - 查看或设置 Codex -p 配置\n/model [name|default] - 查看或设置模型\n/effort [low|medium|high|xhigh|default] - 查看或设置思考等级\n/fast [on|off|default] - 查看或设置 Fast mode\n/muse <内容> - 投递指令到 Muse 收件箱\n/inbox [clear|@agent <内容>|<内容>] - 查看、清空或投递外部 Agent 收件箱\n/status - 查看状态\n/stop - 中止运行中任务")
	case "projects":
		names := make([]string, 0, len(h.cfg.Projects))
		for name := range h.cfg.Projects {
			names = append(names, name)
		}
		if len(names) == 0 {
			h.reply(ctx, ev.ChatID, "暂未配置项目")
			return
		}
		sort.Strings(names)
		buttons := make([][]channel.Button, 0, len(names))
		lines := make([]string, 0, len(names))
		for _, name := range names {
			label := name
			if name == state.ActiveProject {
				label += " (默认)"
			}
			lines = append(lines, label)
			buttons = append(buttons, []channel.Button{{Text: name, Data: "proj:" + name}})
		}
		_, _ = h.ch.Send(ctx, channel.OutboundMessage{ChatID: ev.ChatID, Text: strings.Join(lines, "\n"), Buttons: buttons})
	case "sandbox":
		if arg == "" {
			h.reply(ctx, ev.ChatID, state.DefaultSandbox)
			return
		}
		if arg != "read-only" && arg != "workspace-write" {
			h.reply(ctx, ev.ChatID, "无效沙箱，仅支持 workspace-write 或 read-only")
			return
		}
		state.DefaultSandbox = arg
		h.saveChatState(state)
		h.reply(ctx, ev.ChatID, "默认沙箱已切换为："+arg)
	case "use":
		if arg == "" {
			h.reply(ctx, ev.ChatID, "用法：/use <short_id|session_id>")
			return
		}
		session, err := h.store.GetSession(arg)
		if err != nil {
			session, err = h.store.FindSessionByExternalID(arg)
		}
		if err != nil {
			h.reply(ctx, ev.ChatID, "未找到会话")
			return
		}
		state.ActiveSessionID = session.ID
		state.ActiveProject = session.Project
		h.saveChatState(state)
		h.reply(ctx, ev.ChatID, fmt.Sprintf("已切换活跃会话：%s (%s)", session.ID, session.Project))
	case "bind":
		parts := strings.Fields(arg)
		if len(parts) == 0 {
			h.reply(ctx, ev.ChatID, "用法：/bind <session_id> [project]")
			return
		}
		project := state.ActiveProject
		if len(parts) > 1 {
			project = parts[1]
		}
		workdir, ok := h.cfg.Projects[project]
		if !ok {
			h.reply(ctx, ev.ChatID, "未知项目，请先用 /projects 查看白名单")
			return
		}
		session, err := h.store.FindSessionByExternalID(parts[0])
		if err != nil {
			id, idErr := newID("s")
			if idErr != nil {
				h.reply(ctx, ev.ChatID, "绑定失败")
				return
			}
			now := time.Now().Unix()
			session = store.Session{
				ID:           id,
				Agent:        "codex",
				ExternalID:   parts[0],
				Project:      project,
				Workdir:      workdir,
				CreatedAt:    now,
				LastActiveAt: now,
			}
			if createErr := h.store.CreateSession(session); createErr != nil {
				h.reply(ctx, ev.ChatID, "绑定失败")
				return
			}
		}
		state.ActiveSessionID = session.ID
		state.ActiveProject = session.Project
		h.saveChatState(state)
		h.reply(ctx, ev.ChatID, fmt.Sprintf("已绑定会话：%s -> %s (%s)", session.ID, session.ExternalID, session.Project))
	case "sessions":
		sessions, _ := h.store.ListSessions(10)
		if len(sessions) == 0 {
			h.reply(ctx, ev.ChatID, "暂无已记录会话")
			return
		}
		lines := make([]string, 0, len(sessions))
		buttons := make([][]channel.Button, 0, len(sessions))
		for _, session := range sessions {
			title := session.Title
			if title == "" {
				title = session.ExternalID
			}
			title = shortenTitle(title, 32)
			active := ""
			if session.ID == state.ActiveSessionID {
				active = " [当前]"
			}
			lines = append(lines, fmt.Sprintf("%s %s %s%s", session.ID, session.Project, title, active))
			buttons = append(buttons, []channel.Button{{Text: session.ID, Data: "sess:" + session.ID}})
		}
		_, _ = h.ch.Send(ctx, channel.OutboundMessage{ChatID: ev.ChatID, Text: strings.Join(lines, "\n"), Buttons: buttons})
	case "status":
		asks, _ := h.store.ListPendingAsks()
		snapshot, _ := h.Status(ctx)
		inboxLine := ""
		if h.cfg.MCP.Enabled || snapshot.PendingInbox > 0 {
			inboxLine = fmt.Sprintf("\n收件箱待拉取：%d", snapshot.PendingInbox)
		}
		if h.cfg.MCP.WakeEmail.Enabled {
			inboxLine += "\n邮件唤醒：已启用"
		}
		h.reply(ctx, ev.ChatID, fmt.Sprintf("项目：%s\n会话：%s\n沙箱：%s\n待决 Ask：%d\n运行中任务：%d%s\n%s\n参数命令：/profile /model /effort /fast", state.ActiveProject, state.ActiveSessionID, state.DefaultSandbox, len(asks), snapshot.ActiveRuns, inboxLine, h.parameterStatus(state)))
	case "stop":
		if h.stopHandler == nil {
			h.reply(ctx, ev.ChatID, "没有可中止的任务")
			return
		}
		msg, ok := h.stopHandler(ev.ChatID, "")
		if !ok {
			msg = "没有可中止的任务"
		}
		h.reply(ctx, ev.ChatID, msg)
	case "new":
		project, prompt := state.ActiveProject, arg
		first, rest, _ := strings.Cut(arg, " ")
		if _, ok := h.cfg.Projects[first]; ok && strings.TrimSpace(rest) != "" {
			project, prompt = first, strings.TrimSpace(rest)
		}
		if strings.TrimSpace(prompt) == "" {
			h.reply(ctx, ev.ChatID, "用法：/new [project] <prompt>")
			return
		}
		h.dispatchProject(ctx, ev.ChatID, project, prompt, "new", state.DefaultSandbox)
	case "ro":
		if strings.TrimSpace(arg) == "" {
			h.reply(ctx, ev.ChatID, "用法：/ro <prompt>")
			return
		}
		if state.ActiveSessionID != "" {
			session, err := h.store.GetSession(state.ActiveSessionID)
			if err == nil {
				h.dispatchSession(ctx, ev.ChatID, session, arg, "resume", "read-only")
				return
			}
		}
		h.dispatchProject(ctx, ev.ChatID, state.ActiveProject, arg, "new", "read-only")
	case "resume-last":
		fallthrough
	case "resume_last":
		if strings.TrimSpace(arg) == "" {
			h.reply(ctx, ev.ChatID, "用法：/resume_last <prompt>")
			return
		}
		h.dispatchProject(ctx, ev.ChatID, state.ActiveProject, arg, "resume_last", state.DefaultSandbox)
	case "profile":
		if arg == "" {
			h.reply(ctx, ev.ChatID, "Profile："+displayProfile(state.Profile, h.cfg.Codex.Profile))
			return
		}
		if len(strings.Fields(arg)) != 1 {
			h.reply(ctx, ev.ChatID, "用法：/profile [name|none|default]")
			return
		}
		prevEffective := effectiveProfile(state.Profile, h.cfg.Codex.Profile)
		replyMsg := "Profile 已切换为：" + arg
		nextProfile := arg
		switch arg {
		case "default":
			nextProfile = ""
			replyMsg = "Profile 覆盖已清除，恢复为默认值"
		case "none":
			nextProfile = "none"
			replyMsg = "已禁用 -p 参数，将使用 Codex 默认配置"
		}
		state.Profile = nextProfile
		if effectiveProfile(nextProfile, h.cfg.Codex.Profile) != prevEffective && state.ActiveSessionID != "" {
			state.ActiveSessionID = ""
			replyMsg += "\n已自动解绑旧活跃会话，下条消息将使用新 Profile 开启新会话"
		}
		h.saveChatState(state)
		h.reply(ctx, ev.ChatID, replyMsg)
	case "model":
		if arg == "" {
			h.reply(ctx, ev.ChatID, "模型："+displaySetting(state.Model, h.cfg.Codex.Model))
			return
		}
		if arg == "default" {
			state.Model = ""
			h.saveChatState(state)
			h.reply(ctx, ev.ChatID, "模型覆盖已清除，恢复为默认值")
			return
		}
		state.Model = arg
		h.saveChatState(state)
		h.reply(ctx, ev.ChatID, "模型已切换为："+arg)
	case "effort":
		if arg == "" {
			h.reply(ctx, ev.ChatID, "思考等级："+displaySetting(state.Effort, h.cfg.Codex.ReasoningEffort))
			return
		}
		if arg == "default" {
			state.Effort = ""
			h.saveChatState(state)
			h.reply(ctx, ev.ChatID, "思考等级覆盖已清除，恢复为默认值")
			return
		}
		switch arg {
		case "low", "medium", "high", "xhigh":
			state.Effort = arg
			h.saveChatState(state)
			h.reply(ctx, ev.ChatID, "思考等级已切换为："+arg)
		default:
			h.reply(ctx, ev.ChatID, "用法：/effort [low|medium|high|xhigh|default]")
		}
	case "fast":
		if arg == "" {
			h.reply(ctx, ev.ChatID, h.fastStatusText(state))
			return
		}
		if arg == "default" {
			state.FastMode = ""
			h.saveChatState(state)
			h.reply(ctx, ev.ChatID, "Fast mode 覆盖已清除，恢复为默认值")
			return
		}
		switch arg {
		case "on", "off":
			state.FastMode = arg
			h.saveChatState(state)
			h.reply(ctx, ev.ChatID, "Fast mode 已切换为："+arg)
		default:
			h.reply(ctx, ev.ChatID, "用法：/fast [on|off|default]")
		}
	case "muse":
		if arg == "" {
			h.reply(ctx, ev.ChatID, "用法：/muse <给 Muse 的指令内容>（发 /inbox 可查看待拉取队列）")
			return
		}
		h.enqueueAndReplyInbox(ctx, ev, "muse", arg, false)
	case "inbox":
		h.handleInboxCommand(ctx, ev, arg)
	default:
		h.reply(ctx, ev.ChatID, "未知命令，发送 /help 查看可用命令")
	}
}

func (h *Hub) handleInboxCommand(ctx context.Context, ev channel.InboundEvent, arg string) {
	defaultAgent := h.DefaultInboxAgent()
	if arg == "" {
		items, err := h.store.ListInboxMessages(defaultAgent, false, 10)
		if err != nil {
			h.reply(ctx, ev.ChatID, "无法读取收件箱")
			return
		}
		if len(items) == 0 {
			h.reply(ctx, ev.ChatID, fmt.Sprintf("收件箱为空（目标：%s）", defaultAgent))
			return
		}
		lines := make([]string, 0, len(items)+2)
		lines = append(lines, fmt.Sprintf("📥 %s 待拉取收件箱（%d 条）：", defaultAgent, len(items)))
		for _, item := range items {
			lines = append(lines, fmt.Sprintf("- %s: %s", item.ID, shortenTitle(item.Text, 60)))
		}
		lines = append(lines, "发送 /inbox clear 可清空待拉取消息")
		h.reply(ctx, ev.ChatID, strings.Join(lines, "\n"))
		return
	}
	if arg == "clear" || strings.HasPrefix(arg, "clear ") {
		agent := strings.TrimSpace(strings.TrimPrefix(arg, "clear"))
		agent = strings.TrimPrefix(agent, "@")
		if agent == "" {
			agent = defaultAgent
		}
		count, err := h.store.ClearPendingInbox(agent, time.Now().Unix())
		if err != nil {
			h.reply(ctx, ev.ChatID, "清空收件箱失败")
			return
		}
		h.reply(ctx, ev.ChatID, fmt.Sprintf("已清空 %s 收件箱（%d 条）", agent, count))
		return
	}
	agent, body := defaultAgent, arg
	if strings.HasPrefix(arg, "@") {
		head, rest, found := strings.Cut(arg, " ")
		target := strings.TrimPrefix(head, "@")
		if !found || target == "" || strings.TrimSpace(rest) == "" {
			h.reply(ctx, ev.ChatID, "用法：/inbox [@agent] <内容> 或 /inbox [clear]")
			return
		}
		agent, body = target, strings.TrimSpace(rest)
	}
	h.enqueueAndReplyInbox(ctx, ev, agent, body, false)
}

func (h *Hub) enqueueAndReplyInbox(ctx context.Context, ev channel.InboundEvent, agent, text string, includeOrigTitle bool) {
	msg, created, err := h.EnqueueInbox(agent, ev.Channel, ev.ChatID, actorName(ev), ev.UserID, text, ev.ReplyToMsgID, ev.MessageID)
	if err != nil {
		h.reply(ctx, ev.ChatID, "投递收件箱失败")
		return
	}
	if !created {
		return
	}
	if h.wakeEmail == nil || msg.Agent != h.DefaultInboxAgent() {
		h.reply(ctx, ev.ChatID, fmt.Sprintf("📥 已投入 %s 收件箱（%s），待其拉取处理", msg.Agent, msg.ID))
		return
	}
	wakeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	content := msg.Text
	if includeOrigTitle && ev.ReplyToMsgID != "" {
		orig, origErr := h.store.FindNotificationByExternalMsgID(msg.Channel, ev.ReplyToMsgID)
		if origErr == nil && strings.TrimSpace(orig.Title) != "" {
			content = fmt.Sprintf("回复「%s」：\n%s", strings.TrimSpace(orig.Title), msg.Text)
		}
	}
	subject := shortenTitle(strings.Join(strings.Fields(content), " "), 40)
	hint := strings.TrimSpace(h.cfg.MCP.WakeEmail.ReplyHint)
	if hint == "" {
		hint = "回复请通过飞书 NotifyHub 发给我。"
	}
	body := content
	if hint != "none" {
		body += "\n\n" + hint
	}
	if _, err := h.wakeEmail.Send(wakeCtx, subject, body); err != nil {
		h.reply(ctx, ev.ChatID, fmt.Sprintf("📥 已投入 %s 收件箱（%s），但邮件唤醒失败：%s", msg.Agent, msg.ID, err.Error()))
		return
	}
	h.reply(ctx, ev.ChatID, fmt.Sprintf("📨 已投入 %s 收件箱并发送唤醒邮件（%s），等待回复回传", msg.Agent, msg.ID))
}

func (h *Hub) dispatchProject(ctx context.Context, chatID, project, prompt, mode, sandbox string) {
	if h.promptHandler == nil {
		h.reply(ctx, chatID, "Codex Runner 未启用")
		return
	}
	workdir, ok := h.cfg.Projects[project]
	if !ok {
		h.reply(ctx, chatID, "请先用 /projects 选择项目")
		return
	}
	state := h.chatState(chatID)
	h.promptHandler(ctx, PromptRequest{
		ChatID:   chatID,
		Project:  project,
		Workdir:  workdir,
		Prompt:   prompt,
		Sandbox:  sandbox,
		Mode:     mode,
		Profile:  state.Profile,
		Model:    state.Model,
		Effort:   state.Effort,
		FastMode: state.FastMode,
	})
}

func (h *Hub) dispatchSession(ctx context.Context, chatID string, session store.Session, prompt, mode, sandbox string) {
	if h.promptHandler == nil {
		h.reply(ctx, chatID, "Codex Runner 未启用")
		return
	}
	state := h.chatState(chatID)
	h.promptHandler(ctx, PromptRequest{
		ChatID:     chatID,
		Project:    session.Project,
		Workdir:    session.Workdir,
		SessionID:  session.ID,
		ExternalID: session.ExternalID,
		Prompt:     prompt,
		Sandbox:    sandbox,
		Mode:       mode,
		Profile:    state.Profile,
		Model:      state.Model,
		Effort:     state.Effort,
		FastMode:   state.FastMode,
	})
}

func shortenTitle(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}
