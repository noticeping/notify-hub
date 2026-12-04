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
	noProfile := agent.buildArgs(runner.RunRequest{Mode: runner.ModeNew, WorkDir: workdir, Profile: "none"})
	if strings.Contains(strings.Join(noProfile, " "), " -p ") {
		t.Fatalf("expected profile none to omit -p, got %q", noProfile)
	}
	overrideProfile := agent.buildArgs(runner.RunRequest{Mode: runner.ModeResume, SessionID: "t1", WorkDir: workdir, Profile: "alt"})
	if !strings.Contains(strings.Join(overrideProfile, " "), "-p alt resume") {
		t.Fatalf("expected override profile, got %q", overrideProfile)
	}
}

func TestBuildArgsFastModeOverrides(t *testing.T) {
	workdir := t.TempDir()
	for _, test := range []struct {
		name     string
		config   config.CodexConfig
		request  runner.RunRequest
		wantFast bool
		wantTier string
	}{
		{name: "configured new", config: config.CodexConfig{FastMode: true}, request: runner.RunRequest{Mode: runner.ModeNew, WorkDir: workdir}, wantFast: true, wantTier: "fast"},
		{name: "configured resume", config: config.CodexConfig{FastMode: true, ServiceTier: "priority"}, request: runner.RunRequest{Mode: runner.ModeResume, SessionID: "thread", WorkDir: workdir}, wantFast: true, wantTier: "priority"},
		{name: "request tier resume last", config: config.CodexConfig{FastMode: true}, request: runner.RunRequest{Mode: runner.ModeResumeLast, WorkDir: workdir, ServiceTier: "flex"}, wantFast: true, wantTier: "flex"},
		{name: "request enables", config: config.CodexConfig{}, request: runner.RunRequest{Mode: runner.ModeNew, WorkDir: workdir, FastMode: "on"}, wantFast: true, wantTier: "fast"},
		{name: "request disables", config: config.CodexConfig{FastMode: true}, request: runner.RunRequest{Mode: runner.ModeResume, SessionID: "thread", WorkDir: workdir, FastMode: "off"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := New(test.config).buildArgs(test.request)
			fastArgs := []string{"--enable", "fast_mode", "-c", "service_tier=" + test.wantTier}
			containsFastArgs := false
			for index := 0; index+len(fastArgs) <= len(args); index++ {
				if reflect.DeepEqual(args[index:index+len(fastArgs)], fastArgs) {
					containsFastArgs = true
					break
				}
			}
			if containsFastArgs != test.wantFast {
				t.Fatalf("args=%q, fast args present=%v want=%v", args, containsFastArgs, test.wantFast)
			}
			if test.wantFast {
				if test.request.Mode == runner.ModeNew && !reflect.DeepEqual(args[:2], []string{"exec", "--json"}) {
					t.Fatalf("new mode args=%q", args)
				}
				if test.request.Mode == runner.ModeResume && !strings.Contains(strings.Join(args, " "), "resume --json") {
					t.Fatalf("resume mode args=%q", args)
				}
				if test.request.Mode == runner.ModeResumeLast && !strings.Contains(strings.Join(args, " "), "resume --json --last") {
					t.Fatalf("resume-last mode args=%q", args)
				}
			}
		})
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
	reapDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(reapDeadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child still exists: %v", syscall.Kill(pid, 0))
}

func TestRunNonZeroExitReturnsStderr(t *testing.T) {
	binary := writeFake(t, "echo 'failed detail' >&2\nexit 7\n")
	result, err := New(config.CodexConfig{Binary: binary}).Run(context.Background(), runner.RunRequest{Mode: runner.ModeNew, WorkDir: t.TempDir()}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "failed detail") || result.ExitCode != 7 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
