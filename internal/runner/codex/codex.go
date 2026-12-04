package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"notify-hub/internal/config"
	"notify-hub/internal/runner"
)

type Runner struct{ cfg config.CodexConfig }

func New(cfg config.CodexConfig) *Runner { return &Runner{cfg: cfg} }
func (*Runner) Name() string             { return "codex" }

func (r *Runner) buildArgs(req runner.RunRequest) []string {
	sandbox := req.Sandbox
	if sandbox == "" {
		sandbox = runner.Sandbox(r.cfg.DefaultSandbox)
	}
	profile := req.Profile
	if profile == "" {
		profile = r.cfg.Profile
	}
	if profile == "none" {
		profile = ""
	}
	model := req.Model
	if model == "" {
		model = r.cfg.Model
	}
	effort := req.Effort
	if effort == "" {
		effort = r.cfg.ReasoningEffort
	}
	fastMode := r.cfg.FastMode
	switch req.FastMode {
	case "on":
		fastMode = true
	case "off":
		fastMode = false
	}
	args := []string{"exec"}
	if req.Mode == runner.ModeNew {
		args = append(args, "--json")
	}
	args = append(args, "-C", req.WorkDir, "-s", string(sandbox))
	if profile != "" {
		args = append(args, "-p", profile)
	}
	if req.Mode == runner.ModeResume || req.Mode == runner.ModeResumeLast {
		args = append(args, "resume", "--json")
		if req.Mode == runner.ModeResumeLast {
			args = append(args, "--last")
		}
	}
	if model != "" {
		args = append(args, "-m", model)
	}
	if effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+effort)
	}
	if fastMode {
		tier := req.ServiceTier
		if tier == "" {
			tier = r.cfg.ServiceTier
		}
		if tier == "" {
			tier = "fast"
		}
		args = append(args, "--enable", "fast_mode", "-c", "service_tier="+tier)
	}
	if req.Mode == runner.ModeResume {
		args = append(args, req.SessionID)
	}
	return append(args, "-")
}

type stderrTail struct{ data []byte }

func (tail *stderrTail) Write(p []byte) (int, error) {
	tail.data = append(tail.data, p...)
	if len(tail.data) > 4096 {
		tail.data = append([]byte(nil), tail.data[len(tail.data)-4096:]...)
	}
	return len(p), nil
}

type eventError struct {
	Message string `json:"message"`
}
type eventItem struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Command string `json:"command"`
}
type jsonEvent struct {
	Type     string     `json:"type"`
	ThreadID string     `json:"thread_id"`
	Message  string     `json:"message"`
	Error    eventError `json:"error"`
	Item     eventItem  `json:"item"`
}

func (r *Runner) Run(ctx context.Context, req runner.RunRequest, onEvent func(runner.Event), _ runner.PermissionHandler) (runner.RunResult, error) {
	binary := r.cfg.Binary
	if binary == "" {
		binary = "codex"
	}
	cmd := exec.Command(binary, r.buildArgs(req)...)
	cmd.Dir = req.WorkDir
	cmd.Stdin = strings.NewReader(req.Prompt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return runner.RunResult{}, err
	}
	tail := &stderrTail{}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return runner.RunResult{}, err
	}
	waitDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			select {
			case <-waitDone:
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		case <-waitDone:
		}
	}()
	result := runner.RunResult{}
	lastErr := ""
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var ev jsonEvent
		if json.Unmarshal(scanner.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			result.SessionID = ev.ThreadID
			if onEvent != nil {
				onEvent(runner.Event{Kind: runner.EventSessionBound, SessionID: ev.ThreadID})
			}
		case "item.started", "item.completed":
			switch ev.Item.Type {
			case "agent_message":
				if ev.Type == "item.completed" && ev.Item.Text != "" {
					result.FinalText = ev.Item.Text
					if onEvent != nil {
						onEvent(runner.Event{Kind: runner.EventMessage, Text: ev.Item.Text})
					}
				}
			case "command_execution":
				text := "执行命令"
				if ev.Item.Command != "" {
					text += ": " + ev.Item.Command
				}
				if onEvent != nil {
					onEvent(runner.Event{Kind: runner.EventProgress, Text: text})
				}
			case "file_change":
				if onEvent != nil {
					onEvent(runner.Event{Kind: runner.EventProgress, Text: "修改文件"})
				}
			case "reasoning":
				if onEvent != nil {
					onEvent(runner.Event{Kind: runner.EventProgress, Text: "思考中..."})
				}
			}
		case "turn.failed", "error":
			lastErr = ev.Error.Message
			if lastErr == "" {
				lastErr = ev.Message
			}
			if onEvent != nil {
				onEvent(runner.Event{Kind: runner.EventError, Text: lastErr})
			}
		case "turn.completed":
			if onEvent != nil {
				onEvent(runner.Event{Kind: runner.EventCompleted})
			}
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	close(waitDone)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if scanErr != nil {
		return result, scanErr
	}
	if waitErr != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
		detail := lastErr
		if detail == "" {
			detail = strings.TrimSpace(string(tail.data))
		}
		return result, fmt.Errorf("codex exited with code %d: %s", result.ExitCode, detail)
	}
	if waitErr == nil {
		result.ExitCode = 0
	}
	if lastErr != "" {
		return result, fmt.Errorf("codex: %s", lastErr)
	}
	return result, nil
}

var _ io.Writer = (*stderrTail)(nil)
