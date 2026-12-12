package hub

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"notify-hub/internal/channel"
	"notify-hub/internal/config"
	"notify-hub/internal/runner/codex"
	"notify-hub/internal/store"
)

type flowChannel struct {
	mu       sync.Mutex
	nextID   int
	messages []recordedMessage
	edits    []recordedMessage
	answers  []string
}

type recordedMessage struct {
	id  string
	msg channel.OutboundMessage
}

func (*flowChannel) Name() string          { return "telegram" }
func (*flowChannel) DefaultChatID() string { return "1" }

func (c *flowChannel) Send(_ context.Context, msg channel.OutboundMessage) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := "m" + strconv.Itoa(c.nextID)
	c.messages = append(c.messages, recordedMessage{id: id, msg: msg})
	return id, nil
}

func (c *flowChannel) Edit(_ context.Context, _, msgID string, msg channel.OutboundMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.edits = append(c.edits, recordedMessage{id: msgID, msg: msg})
	return nil
}

func (*flowChannel) SendDocument(context.Context, channel.Document) (string, error) {
	return "d1", nil
}

func (c *flowChannel) AnswerCallback(_ context.Context, _, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers = append(c.answers, text)
	return nil
}

func (*flowChannel) Start(context.Context, func(channel.InboundEvent)) error { return nil }

func writeFakeCodex(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func newFlowHub(t *testing.T, binary, workdir string) (*Hub, *store.Store, *flowChannel) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	ch := &flowChannel{}
	cfg := config.Config{
		DefaultProject: "work",
		Projects:       map[string]string{"work": workdir},
		Codex: config.CodexConfig{
			Binary:         binary,
			DefaultSandbox: "workspace-write",
			TimeoutSec:     15,
		},
	}
	h := New(cfg, database, ch)
	h.AttachRunner(codex.New(cfg.Codex))
	h.SetProgressInterval(0)
	return h, database, ch
}

func TestRunnerFlowNewReplyResumeAndResumeLast(t *testing.T) {
	argsLog := filepath.Join(t.TempDir(), "args.log")
	binary := writeFakeCodex(t, `
echo "$*" >> `+argsLog+`
cat >/dev/null
case "$*" in
  *"--last"*)
    printf '%s\n' '{"type":"thread.started","thread_id":"thread-last"}' '{"type":"item.completed","item":{"type":"agent_message","text":"resumed last"}}' '{"type":"turn.completed"}'
    ;;
  *"resume"*)
    printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"resumed reply"}}' '{"type":"turn.completed"}'
    ;;
  *)
    printf '%s\n' '{"type":"thread.started","thread_id":"thread-new"}' '{"type":"item.started","item":{"type":"command_execution","command":"go test"}}' '{"type":"item.completed","item":{"type":"agent_message","text":"created output"}}' '{"type":"turn.completed"}'
    ;;
esac
`)
	h, database, ch := newFlowHub(t, binary, t.TempDir())
	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/new build feature"})

	sessions, err := database.ListSessions(10)
	if err != nil || len(sessions) != 1 || sessions[0].ExternalID != "thread-new" {
		t.Fatalf("sessions=%+v err=%v", sessions, err)
	}
	state, err := database.GetChatState("1")
	if err != nil || state.ActiveSessionID != sessions[0].ID {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	ch.mu.Lock()
	if len(ch.messages) != 2 || ch.messages[1].msg.Text != "created output" {
		t.Fatalf("messages=%+v", ch.messages)
	}
	resultMsgID := ch.messages[1].id
	if len(ch.edits) < 2 || len(ch.edits[len(ch.edits)-1].msg.Buttons) != 0 || !strings.Contains(ch.edits[len(ch.edits)-1].msg.Text, "✅ 完成") {
		t.Fatalf("edits=%+v", ch.edits)
	}
	ch.mu.Unlock()

	link, err := database.GetMessageLink("telegram", "1", resultMsgID)
	if err != nil || link.ChatID != "1" || link.Kind != "run_result" || link.TargetID != sessions[0].ID {
		t.Fatalf("link=%+v err=%v", link, err)
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", ReplyToMsgID: resultMsgID, Text: "follow up"})
	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/resume-last continue desktop"})

	sessions, err = database.ListSessions(10)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("sessions after resume-last=%+v err=%v", sessions, err)
	}
	state, _ = database.GetChatState("1")
	lastSession, err := database.FindSessionByExternalID("thread-last")
	if err != nil || state.ActiveSessionID != lastSession.ID {
		t.Fatalf("resume-last state=%+v session=%+v err=%v", state, lastSession, err)
	}

	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "resume --json thread-new -") || !strings.Contains(lines[2], "resume --json --last -") {
		t.Fatalf("args log:\n%s", string(rawArgs))
	}
}

func TestRunnerFlowWriteConflictAndStopCallback(t *testing.T) {
	startedFlag := filepath.Join(t.TempDir(), "started")
	binary := writeFakeCodex(t, `
cat >/dev/null
printf '%s\n' '{"type":"thread.started","thread_id":"thread-block"}'
touch `+startedFlag+`
sleep 30
`)
	h, database, ch := newFlowHub(t, binary, t.TempDir())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/new long task"})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFlag); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(startedFlag); err != nil {
		t.Fatal("first run did not start")
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/new second write"})

	ch.mu.Lock()
	conflictReplied := false
	stopData := ""
	for _, item := range ch.messages {
		if strings.Contains(item.msg.Text, "已有任务运行中") {
			conflictReplied = true
		}
		if len(item.msg.Buttons) > 0 && len(item.msg.Buttons[0]) > 0 && strings.HasPrefix(item.msg.Buttons[0][0].Data, "stop:") {
			stopData = item.msg.Buttons[0][0].Data
		}
	}
	ch.mu.Unlock()
	if !conflictReplied || !strings.HasPrefix(stopData, "stop:") {
		t.Fatalf("conflictReplied=%v stopData=%q", conflictReplied, stopData)
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", CallbackID: "cb-stop", CallbackData: stopData})

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stopped run did not finish")
	}

	running, err := database.ListRunningRuns()
	if err != nil || len(running) != 0 {
		t.Fatalf("running runs=%+v err=%v", running, err)
	}
	ch.mu.Lock()
	finalEdit := ch.edits[len(ch.edits)-1].msg
	answers := append([]string(nil), ch.answers...)
	ch.mu.Unlock()
	if !strings.Contains(finalEdit.Text, "⛔ 已中止") || len(finalEdit.Buttons) != 0 || len(answers) != 1 || answers[0] != "已发送中止信号" {
		t.Fatalf("finalEdit=%+v answers=%v", finalEdit, answers)
	}
}

func TestRunnerFlowConflictReplaceButton(t *testing.T) {
	startedFlag := filepath.Join(t.TempDir(), "started")
	binary := writeFakeCodex(t, `
prompt="$(cat)"
if [ "$prompt" = "first blocking task" ]; then
  printf '%s\n' '{"type":"thread.started","thread_id":"thread-first"}'
  touch `+startedFlag+`
  sleep 30
  exit 0
fi
printf '%s\n' '{"type":"thread.started","thread_id":"thread-replaced"}' '{"type":"item.completed","item":{"type":"agent_message","text":"replaced done"}}' '{"type":"turn.completed"}'
`)
	h, _, ch := newFlowHub(t, binary, t.TempDir())
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/new first blocking task"})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFlag); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(startedFlag); err != nil {
		t.Fatal("first blocking task did not start")
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/new replacement task"})

	ch.mu.Lock()
	replaceData := ""
	for _, item := range ch.messages {
		if len(item.msg.Buttons) > 0 && len(item.msg.Buttons[0]) > 0 && strings.HasPrefix(item.msg.Buttons[0][0].Data, "replace:") {
			replaceData = item.msg.Buttons[0][0].Data
		}
	}
	ch.mu.Unlock()
	if replaceData == "" {
		t.Fatal("expected replace button on conflict")
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", CallbackID: "cb-replace", CallbackData: replaceData})

	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first task did not stop")
	}

	ch.mu.Lock()
	foundReplaced := false
	for _, item := range ch.messages {
		if item.msg.Text == "replaced done" {
			foundReplaced = true
		}
	}
	ch.mu.Unlock()
	if !foundReplaced {
		t.Fatalf("expected replacement task output, messages=%+v", ch.messages)
	}
}

func TestRunnerFlowProgressHeartbeat(t *testing.T) {
	startedFlag := filepath.Join(t.TempDir(), "started")
	binary := writeFakeCodex(t, `
cat >/dev/null
printf '%s\n' '{"type":"thread.started","thread_id":"thread-hb"}'
touch `+startedFlag+`
sleep 30
`)
	h, _, ch := newFlowHub(t, binary, t.TempDir())
	h.SetHeartbeatInterval(25 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/new wait silently"})
	}()

	deadline := time.Now().Add(3 * time.Second)
	heartbeatSeen := false
	for time.Now().Before(deadline) {
		ch.mu.Lock()
		for _, item := range ch.edits {
			if strings.Contains(item.msg.Text, "等待模型响应...") {
				heartbeatSeen = true
			}
		}
		ch.mu.Unlock()
		if heartbeatSeen {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !heartbeatSeen {
		h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/stop"})
		<-done
		t.Fatal("expected heartbeat edit while model is silent")
	}

	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/stop"})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop after /stop")
	}

	ch.mu.Lock()
	lastEdit := ch.edits[len(ch.edits)-1].msg
	ch.mu.Unlock()
	if !strings.Contains(lastEdit.Text, "⛔ 已中止") || len(lastEdit.Buttons) != 0 {
		t.Fatalf("expected terminal edit after heartbeat stop, got %+v", lastEdit)
	}
}

func TestRunnerFlowProviderMismatchHint(t *testing.T) {
	binary := writeFakeCodex(t, `
cat >/dev/null
echo 'Error: thread/resume failed: modelProviderNotConfigured' >&2
exit 1
`)
	h, _, ch := newFlowHub(t, binary, t.TempDir())
	h.HandleInbound(context.Background(), channel.InboundEvent{Channel: "telegram", ChatID: "1", Text: "/new test"})
	ch.mu.Lock()
	last := ch.messages[len(ch.messages)-1].msg.Text
	ch.mu.Unlock()
	if !strings.Contains(last, "modelProviderNotConfigured") || !strings.Contains(last, "/new") {
		t.Fatalf("expected provider mismatch guidance, got %q", last)
	}
}
