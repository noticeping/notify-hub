package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"notify-hub/internal/api"
	"notify-hub/internal/channel"
	"notify-hub/internal/channel/feishu"
	"notify-hub/internal/channel/telegram"
	"notify-hub/internal/config"
	"notify-hub/internal/hub"
	"notify-hub/internal/mailer"
	"notify-hub/internal/mcp"
	"notify-hub/internal/runner/codex"
	"notify-hub/internal/store"
)

func main() { os.Exit(runWithStdin(os.Args[1:], os.Stdin)) }

func run(args []string) int { return runWithStdin(args, os.Stdin) }

func runWithStdin(args []string, stdin io.Reader) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: notify-hub <serve|send|ask|status|hash-token>")
		return 1
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "send":
		return send(args[1:], stdin)
	case "ask":
		return ask(args[1:], stdin)
	case "status":
		return status(args[1:])
	case "hash-token":
		return hashToken(args[1:], stdin)
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", args[0])
		return 1
	}
}

func serve(args []string) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "config.json", "config file")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return 1
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	database, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer database.Close()
	if err := database.RecoverInterrupted(time.Now().Unix()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var ch channel.Channel = &channel.NoopChannel{}
	switch cfg.Channel {
	case "telegram":
		ch = telegram.New(cfg.Telegram)
	case "feishu":
		ch = feishu.New(cfg.Feishu)
	}
	core := hub.New(cfg, database, ch)
	if err := core.SchedulePendingAsks(time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	core.AttachRunner(codex.New(cfg.Codex))
	if cfg.MCP.WakeEmail.Enabled {
		core.AttachWakeEmail(mailer.New(cfg.MCP.WakeEmail))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		stop()
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var inbound sync.WaitGroup
	startDone := make(chan struct{})
	defer func() {
		stop()
		<-startDone
		inbound.Wait()
	}()
	go func() {
		defer close(startDone)
		_ = ch.Start(ctx, func(ev channel.InboundEvent) {
			inbound.Add(1)
			go func() { defer inbound.Done(); core.HandleInbound(ctx, ev) }()
		})
	}()
	handler, err := buildHTTPHandler(core, cfg)
	if err != nil {
		listener.Close()
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	case err := <-serveErr:
		if err == http.ErrServerClosed {
			return 0
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
}

func buildHTTPHandler(core *hub.Hub, cfg config.Config) (http.Handler, error) {
	apiHandler := api.NewServer(core, cfg.APIToken)
	if !cfg.MCP.Enabled {
		return apiHandler, nil
	}
	mcpHandler, err := mcp.NewServer(core, cfg.MCP)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)
	mux.Handle("/", apiHandler)
	return mux, nil
}

type clientFlags struct {
	config   string
	endpoint string
	token    string
}

func addClientFlags(flags *flag.FlagSet) *clientFlags {
	c := &clientFlags{}
	flags.StringVar(&c.config, "config", "config.json", "config file")
	flags.StringVar(&c.endpoint, "endpoint", os.Getenv("NOTIFY_HUB_ENDPOINT"), "service endpoint")
	flags.StringVar(&c.token, "token", os.Getenv("NOTIFY_HUB_API_TOKEN"), "API token")
	return c
}

func (c *clientFlags) resolve() (string, string, error) {
	if c.token == "" || c.endpoint == "" {
		listen, token, err := config.LoadClientConfig(c.config)
		if err != nil {
			return "", "", err
		}
		if c.endpoint == "" {
			host, port, _ := net.SplitHostPort(listen)
			c.endpoint = "http://" + net.JoinHostPort(host, port)
		}
		if c.token == "" {
			c.token = token
		}
	}
	return strings.TrimRight(c.endpoint, "/"), c.token, nil
}

func send(args []string, stdin io.Reader) int {
	flags := flag.NewFlagSet("send", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	client := addClientFlags(flags)
	title := flags.String("title", "", "notification title")
	body := flags.String("body", "", "notification body (use '-' to read from stdin)")
	level := flags.String("level", "info", "notification level")
	source := flags.String("source", "cli", "notification source")
	session := flags.String("session", "", "session ID")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return 1
	}
	bodyText := *body
	if bodyText == "-" {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		bodyText = strings.TrimRight(string(raw), "\r\n")
	}
	if strings.TrimSpace(*title) == "" && strings.TrimSpace(bodyText) == "" {
		return 1
	}
	endpoint, token, err := client.resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	payload, _ := json.Marshal(map[string]string{
		"title": *title, "body": bodyText, "level": *level, "source": *source, "session_id": *session,
	})
	response, err := request(http.MethodPost, endpoint+"/api/v1/notifications", token, payload)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		io.Copy(os.Stderr, response.Body)
		return 1
	}
	io.Copy(os.Stdout, response.Body)
	return 0
}

func ask(args []string, stdin io.Reader) int {
	flags := flag.NewFlagSet("ask", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	client := addClientFlags(flags)
	prompt := flags.String("prompt", "", "question prompt (use '-' to read from stdin)")
	options := flags.String("options", "", "comma-separated choices")
	timeout := flags.Duration("timeout", 10*time.Minute, "ask timeout")
	source := flags.String("source", "cli", "ask source")
	jsonOutput := flags.Bool("json", false, "print JSON response")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *timeout <= 0 {
		return 1
	}
	promptText := *prompt
	if promptText == "-" {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		promptText = strings.TrimSpace(string(raw))
	}
	if strings.TrimSpace(promptText) == "" {
		return 1
	}
	endpoint, token, err := client.resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var choices []string
	if *options != "" {
		for _, option := range strings.Split(*options, ",") {
			trimmed := strings.TrimSpace(option)
			if trimmed != "" {
				choices = append(choices, trimmed)
			}
		}
	}
	timeoutSeconds := int64(*timeout / time.Second)
	if *timeout%time.Second != 0 {
		timeoutSeconds++
	}
	payload, _ := json.Marshal(struct {
		Source     string   `json:"source"`
		Prompt     string   `json:"prompt"`
		Options    []string `json:"options"`
		TimeoutSec int64    `json:"timeout_sec"`
		Wait       bool     `json:"wait"`
	}{
		Source: *source, Prompt: promptText, Options: choices, TimeoutSec: timeoutSeconds, Wait: true,
	})
	response, err := request(http.MethodPost, endpoint+"/api/v1/asks", token, payload)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		io.Copy(os.Stderr, response.Body)
		return 1
	}
	var result store.Ask
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *jsonOutput {
		json.NewEncoder(os.Stdout).Encode(result)
	}
	if !*jsonOutput {
		fmt.Fprintf(os.Stdout, "%s\n", result.Status)
		if result.ReplyChoice != "" {
			fmt.Fprintln(os.Stdout, result.ReplyChoice)
		}
		if result.ReplyText != "" {
			fmt.Fprintln(os.Stdout, result.ReplyText)
		}
	}
	switch result.Status {
	case "answered":
		return 0
	case "timeout":
		return 2
	case "canceled":
		return 3
	default:
		return 1
	}
}

func status(args []string) int {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	client := addClientFlags(flags)
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return 1
	}
	endpoint, token, err := client.resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	response, err := request(http.MethodGet, endpoint+"/api/v1/status", token, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		io.Copy(os.Stderr, response.Body)
		return 1
	}
	io.Copy(os.Stdout, response.Body)
	return 0
}

func request(method, endpoint, token string, payload []byte) (*http.Response, error) {
	req, err := http.NewRequest(method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return http.DefaultClient.Do(req)
}

func hashToken(args []string, stdin io.Reader) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: notify-hub hash-token")
		return 1
	}
	const maxTokenBytes = 4096
	raw, err := io.ReadAll(io.LimitReader(stdin, maxTokenBytes+1))
	if err != nil {
		fmt.Fprintln(os.Stderr, "read token failed")
		return 1
	}
	if len(raw) > maxTokenBytes {
		fmt.Fprintf(os.Stderr, "token exceeds maximum length of %d bytes\n", maxTokenBytes)
		return 1
	}
	token := trimSingleLineEnding(string(raw))
	if len(token) < 16 {
		fmt.Fprintln(os.Stderr, "token must be at least 16 bytes")
		return 1
	}
	for _, r := range token {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			fmt.Fprintln(os.Stderr, "token must not contain whitespace or control characters")
			return 1
		}
	}
	sum := sha256.Sum256([]byte(token))
	fmt.Printf("%x\n", sum)
	return 0
}

func trimSingleLineEnding(s string) string {
	if trimmed, ok := strings.CutSuffix(s, "\r\n"); ok {
		return trimmed
	}
	return strings.TrimSuffix(s, "\n")
}
