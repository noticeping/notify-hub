package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"notify-hub/internal/config"
	"notify-hub/internal/runner"
)

func TestBuildArgs(t *testing.T) {
	agent := New(config.CodexConfig{DefaultSandbox: "read-only", Profile: "p", Model: "m", ReasoningEffort: "high"})
	workdir := t.TempDir()
	for _, test := range []struct {
		mode     runner.Mode
		session  string
		expected []string
	}{
		{runner.ModeNew, "", []string{"exec", "--json", "-C", workdir, "-s", "read-only", "-p", "p", "-m", "m", "-c", "model_reasoning_effort=high", "-"}},
		{runner.ModeResume, "thread", []string{"exec", "-C", workdir, "-s", "read-only", "-p", "p", "resume", "--json", "-m", "m", "-c", "model_reasoning_effort=high", "thread", "-"}},
		{runner.ModeResumeLast, "", []string{"exec", "-C", workdir, "-s", "read-only", "-p", "p", "resume", "--json", "--last", "-m", "m", "-c", "model_reasoning_effort=high", "-"}},
	} {
		got := agent.buildArgs(runner.RunRequest{Mode: test.mode, SessionID: test.session, WorkDir: workdir})
		if !reflect.DeepEqual(got, test.expected) {
			t.Fatalf("mode %s args=%q", test.mode, got)
		}
	}
}

func writeFake(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunStreamsEventsAndStdin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prompt")
	binary := writeFake(t, "cat > "+path+"\nprintf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"t-1\"}' '{\"type\":\"item.started\",\"item\":{\"type\":\"reasoning\"}}' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"done\"}}' '{\"type\":\"turn.completed\"}'\n")
	var events []runner.Event
	result, err := New(config.CodexConfig{Binary: binary}).Run(context.Background(), runner.RunRequest{Mode: runner.ModeNew, WorkDir: t.TempDir(), Prompt: "full prompt"}, func(event runner.Event) { events = append(events, event) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := os.ReadFile(path)
	if err != nil || string(prompt) != "full prompt" {
		t.Fatalf("prompt=%q err=%v", prompt, err)
	}
	if result.SessionID != "t-1" || result.FinalText != "done" {
		t.Fatalf("result=%+v", result)
	}
	want := []runner.Event{{Kind: runner.EventSessionBound, SessionID: "t-1"}, {Kind: runner.EventProgress, Text: "思考中..."}, {Kind: runner.EventMessage, Text: "done"}, {Kind: runner.EventCompleted}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%+v", events)
	}
}

func TestRunCancelKillsProcessGroup(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "child.pid")
	binary := writeFake(t, "sleep 30 & echo $! > "+pidPath+"; wait\n")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := New(config.CodexConfig{Binary: binary}).Run(ctx, runner.RunRequest{Mode: runner.ModeNew, WorkDir: t.TempDir()}, nil, nil)
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	var pidText []byte
	for time.Now().Before(deadline) {
		pidText, _ = os.ReadFile(pidPath)
		if len(pidText) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pidText) == 0 {
		cancel()
		t.Fatal("child did not start")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidText)))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err=%v", err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child still exists: %v", err)
	}
}

func TestRunNonZeroExitReturnsStderr(t *testing.T) {
	binary := writeFake(t, "echo 'failed detail' >&2\nexit 7\n")
	result, err := New(config.CodexConfig{Binary: binary}).Run(context.Background(), runner.RunRequest{Mode: runner.ModeNew, WorkDir: t.TempDir()}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "failed detail") || result.ExitCode != 7 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
