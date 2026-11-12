// SPDX-License-Identifier: LGPL-3.0-or-later

// Command waagent is the deployable bridge: one container, one or more
// WhatsApp agent chats, any OpenAI-compatible model.
//
// Single chat, configured only by environment:
//
//	WA_API_KEY         agent API key (WhatsApp → Settings → Agents → Chat info)
//	LLM_BASE_URL       default https://api.openai.com/v1
//	LLM_API_KEY
//	LLM_MODEL          default gpt-4o-mini
//	LLM_VISION=1       model accepts images
//	LLM_SYSTEM_PROMPT
//	LLM_END_MARKER     e.g. [[END]]: the model ends the conversation by writing it
//
// Or drive an ACP agent (dsh, claude-agent-acp, pi-acp, ...) instead of a model:
//
//	AGENT_CMD          e.g. "dsh --profile acp"; replaces the LLM_* settings.
//	                   Quote arguments with spaces: --patch '/my dir/x.yml'
//	AGENT_ENV          variables the agent may inherit, e.g. "DEEPSEEK_API_KEY DSH_*";
//	                   besides these it gets only PATH, HOME, locale, TZ, CA and
//	                   proxy settings (acp.BaseEnv), never WA_API_KEY
//	AGENT_CWD          workspace of the agent's sessions, default /data/workspace
//	AGENT_STATE        agent session mapping, default agent-sessions.json next to WA_STATE
//	AGENT_ALLOW_TOOLS=1  approve the agent's permission requests (only in a sandbox)
//	AGENT_INSTRUCTIONS   prepended to every new agent session (default: a WhatsApp brevity note)
//	WA_REPLY_TIMEOUT   longest turn, default 5m (30m with AGENT_CMD)
//
// Several chats: WA_CONFIG=/config/chats.json (see examples/multichat).
//
// Common:
//
//	WA_STATE   state file, default /data/state.json (mount a volume)
//	WA_IDLE_TIMEOUT  e.g. 6h: a message after this long starts a fresh context
//	WA_BASE_URL  override https://api.whatsapp.com/agent/v1 (proxy, tests)
//	WA_LISTEN  e.g. :8088 enables GET /healthz and POST /notify?chat=<name>
//	WA_NOTIFY_TOKEN  if set, /notify requires "Authorization: Bearer <token>"
//	LOG_LEVEL  debug|info|warn|error, LOG_FORMAT text|json (default json)
//	TZ         time zone for /list timestamps
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in a scratch image

	"github.com/example/waagent"
	"github.com/example/waagent/llm/acp"
	"github.com/example/waagent/llm/openai"
)

var version = "dev"

type llmConfig struct {
	BaseURL   string `json:"base_url"`
	APIKeyEnv string `json:"api_key_env"`
}

type chatConfig struct {
	llmConfig
	ID        string `json:"id"`
	Name      string `json:"name"`
	KeyEnv    string `json:"key_env"`
	Model     string `json:"model"`
	Vision    bool   `json:"vision"`
	System    string `json:"system"`
	EndMarker string `json:"end_marker"`
}

type fileConfig struct {
	LLM   llmConfig    `json:"llm"`
	Chats []chatConfig `json:"chats"`
}

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	log := newLogger()
	if err := run(log); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	chats, cleanup, err := loadChats(log)
	if err != nil {
		return err
	}
	defer cleanup()
	store, err := waagent.NewFileStore(env("WA_STATE", "/data/state.json"))
	if err != nil {
		return fmt.Errorf("state file: %w", err)
	}
	var clientOpts []waagent.ClientOption
	if u := os.Getenv("WA_BASE_URL"); u != "" { // proxies and tests
		clientOpts = append(clientOpts, waagent.WithBaseURL(u))
	}
	var idle time.Duration
	if v := os.Getenv("WA_IDLE_TIMEOUT"); v != "" {
		if idle, err = time.ParseDuration(v); err != nil {
			return fmt.Errorf("WA_IDLE_TIMEOUT: %w", err)
		}
	}
	replyTimeout := 5 * time.Minute
	if os.Getenv("AGENT_CMD") != "" {
		replyTimeout = 30 * time.Minute // agents run tools; a turn can take a while
	}
	if v := os.Getenv("WA_REPLY_TIMEOUT"); v != "" {
		if replyTimeout, err = time.ParseDuration(v); err != nil {
			return fmt.Errorf("WA_REPLY_TIMEOUT: %w", err)
		}
	}
	bridge, err := waagent.New(waagent.Options{
		IdleTimeout:        idle,
		ReplyTimeout:       replyTimeout,
		Store:              store,
		Logger:             log,
		DeleteInboundMedia: true,
		ClientOptions:      clientOpts,
	}, chats...)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if addr := os.Getenv("WA_LISTEN"); addr != "" {
		srv := &http.Server{Addr: addr, Handler: handler(bridge), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("http endpoint", "err", err)
			}
		}()
	}

	log.Info("waagent starting", "version", version, "chats", len(chats))
	return bridge.Run(ctx)
}

func loadChats(log *slog.Logger) ([]waagent.ChatConfig, func(), error) {
	noop := func() {}
	if path := os.Getenv("WA_CONFIG"); path != "" {
		chats, err := loadFileChats(path)
		return chats, noop, err
	}

	key := os.Getenv("WA_API_KEY")
	if key == "" {
		return nil, noop, errors.New("set WA_API_KEY (single chat) or WA_CONFIG (several chats)")
	}
	chat := waagent.ChatConfig{
		ID:     os.Getenv("WA_CHAT_ID"),
		Name:   env("WA_CHAT_NAME", "assistant"),
		APIKey: key,
	}
	if cmdline := os.Getenv("AGENT_CMD"); cmdline != "" {
		agent, err := newAgent(cmdline, log)
		if err != nil {
			return nil, noop, err
		}
		chat.LLM = agent
		return []waagent.ChatConfig{chat}, func() { _ = agent.Close() }, nil
	}
	chat.LLM = openai.New(openai.Config{
		BaseURL:      os.Getenv("LLM_BASE_URL"),
		APIKey:       os.Getenv("LLM_API_KEY"),
		Model:        env("LLM_MODEL", "gpt-4o-mini"),
		Vision:       os.Getenv("LLM_VISION") == "1",
		SystemPrompt: os.Getenv("LLM_SYSTEM_PROMPT"),
		EndMarker:    os.Getenv("LLM_END_MARKER"),
	})
	return []waagent.ChatConfig{chat}, noop, nil
}

const defaultAgentInstructions = "你正在通过 WhatsApp 和用户对话，对方在手机上阅读。" +
	"回复要简短，先给结论；不要贴大段代码、日志或文件内容，需要时先给摘要。" +
	"这条对话不是端到端加密的，不要在回复里写出密码、密钥等敏感信息。"

// newAgent starts nothing yet: the ACP agent process is spawned on the first message.
func newAgent(cmdline string, log *slog.Logger) (*acp.Adapter, error) {
	cwd := env("AGENT_CWD", "/data/workspace")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		return nil, fmt.Errorf("AGENT_CWD: %w", err)
	}
	state := os.Getenv("AGENT_STATE")
	if state == "" {
		state = filepath.Join(filepath.Dir(env("WA_STATE", "/data/state.json")), "agent-sessions.json")
	}
	command, err := splitCommand(cmdline)
	if err != nil {
		return nil, fmt.Errorf("AGENT_CMD: %w", err)
	}
	pass := strings.Fields(os.Getenv("AGENT_ENV"))
	log.Info("agent configured", "cmd", command[0], "env", pass)
	return acp.New(acp.Config{
		Command:      command,
		PassEnv:      pass,
		Dir:          cwd,
		StatePath:    state,
		Instructions: env("AGENT_INSTRUCTIONS", defaultAgentInstructions),
		AllowTools:   os.Getenv("AGENT_ALLOW_TOOLS") == "1",
		Logger:       log,
	})
}

// splitCommand splits a command line on spaces, keeping '...' and "..."
// together and honouring backslash escapes outside single quotes. It does
// no expansion: no variables, globs or tildes.
func splitCommand(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inArg, quote, escaped := false, rune(0), false
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped, inArg = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inArg = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("unterminated quote or escape")
	}
	if inArg {
		args = append(args, cur.String())
	}
	if len(args) == 0 {
		return nil, errors.New("empty command")
	}
	return args, nil
}

func loadFileChats(path string) ([]waagent.ChatConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg fileConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var out []waagent.ChatConfig
	for _, c := range cfg.Chats {
		base, keyEnv := c.BaseURL, c.APIKeyEnv
		if base == "" {
			base = cfg.LLM.BaseURL
		}
		if keyEnv == "" {
			keyEnv = cfg.LLM.APIKeyEnv
		}
		key := os.Getenv(c.KeyEnv)
		if key == "" {
			return nil, fmt.Errorf("chat %q: environment variable %s is empty", c.Name, c.KeyEnv)
		}
		out = append(out, waagent.ChatConfig{
			ID: c.ID, Name: c.Name, APIKey: key,
			LLM: openai.New(openai.Config{
				BaseURL: base, APIKey: os.Getenv(keyEnv),
				Model: c.Model, Vision: c.Vision, SystemPrompt: c.System,
				EndMarker: c.EndMarker,
			}),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no chats", path)
	}
	return out, nil
}

func handler(b *waagent.Bridge) http.Handler {
	token := os.Getenv("WA_NOTIFY_TOKEN")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("POST /notify", func(w http.ResponseWriter, r *http.Request) {
		if token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if strings.TrimSpace(string(body)) == "" {
			http.Error(w, "empty message", http.StatusBadRequest)
			return
		}
		if err := b.Send(r.Context(), r.URL.Query().Get("chat"), waagent.TextReply(string(body))); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func newLogger() *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(env("LOG_LEVEL", "info")))
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(os.Getenv("LOG_FORMAT"), "text") {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
