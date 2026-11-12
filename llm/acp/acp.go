// SPDX-License-Identifier: LGPL-3.0-or-later

// Package acp is a waagent.LLM backed by an Agent Client Protocol agent
// running as a subprocess: dsh --profile acp, claude-agent-acp, pi-acp and
// so on. The agent keeps its own persistent sessions, tools and context;
// the bridge only forwards each WhatsApp turn as a prompt and sends back the
// agent's last message of the turn, so tool calls, thoughts and narration
// between tool calls never reach the chat.
//
// One waagent session maps to one agent session. The mapping can be saved
// to a file, so a restarted bridge resumes the same agent sessions
// (session/resume) instead of starting over.
package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/example/waagent"
)

const protocolVersion = 1

// Config configures the adapter. Only Command is required.
type Config struct {
	// Command starts the agent, e.g. []string{"dsh", "--profile", "acp"}.
	Command []string
	// Dir is the agent's working directory and the cwd of every session.
	// Default: the current directory. It is made absolute.
	Dir string
	// PassEnv names the variables the agent inherits from this process, on
	// top of BaseEnv; nothing else is passed, so WA_API_KEY and other bridge
	// secrets never reach the agent or the commands it runs. A trailing "*"
	// matches a prefix ("DSH_*"). Example: DEEPSEEK_API_KEY, DSH_HOME.
	PassEnv []string
	// Env sets further variables (KEY=value), overriding inherited ones.
	Env []string
	// StatePath is a JSON file remembering which agent session belongs to
	// which waagent session, so sessions survive a restart. Empty keeps the
	// mapping in memory.
	StatePath string
	// Instructions are prepended to the first prompt of every new agent
	// session (ACP has no system prompt), e.g. "this is WhatsApp: be brief".
	Instructions string
	// AllowTools approves the agent's permission requests; otherwise they
	// are rejected. Turn it on only when the agent runs in a sandbox.
	AllowTools bool
	// Stderr receives the agent's own logs. Default os.Stderr.
	Stderr io.Writer
	Logger *slog.Logger
	// StartTimeout bounds starting the process and the initialize call. Default 60s.
	StartTimeout time.Duration
}

// Adapter implements waagent.LLM, CapabilityReporter and SessionResetter.
type Adapter struct {
	cfg Config
	log *slog.Logger

	startMu sync.Mutex // one process start at a time

	mu       sync.Mutex
	conn     *conn
	caps     agentCaps
	sessions map[string]string // "chatID/sessionID" -> agent sessionId
	open     map[string]bool   // agent sessions opened on the current process
}

type agentCaps struct {
	image, resume, close bool
}

// New checks the configuration and loads the session mapping. The agent
// process starts on first use.
func New(cfg Config) (*Adapter, error) {
	if len(cfg.Command) == 0 || cfg.Command[0] == "" {
		return nil, errors.New("acp: empty agent command")
	}
	if cfg.Dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		cfg.Dir = wd
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, err
	}
	cfg.Dir = dir
	if cfg.Stderr == nil {
		cfg.Stderr = os.Stderr
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 60 * time.Second
	}
	a := &Adapter{cfg: cfg, log: cfg.Logger, sessions: map[string]string{}, open: map[string]bool{}}
	if cfg.StatePath != "" {
		data, err := os.ReadFile(cfg.StatePath)
		switch {
		case err == nil:
			if err := json.Unmarshal(data, &a.sessions); err != nil {
				return nil, fmt.Errorf("acp: %s: %w", cfg.StatePath, err)
			}
		case !errors.Is(err, os.ErrNotExist):
			return nil, err
		}
	}
	return a, nil
}

func key(chatID, sessionID string) string { return chatID + "/" + sessionID }

// Capabilities starts the agent if needed and reports whether it takes images.
func (a *Adapter) Capabilities() waagent.Capabilities {
	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.StartTimeout)
	defer cancel()
	_, caps, err := a.ensure(ctx)
	if err != nil {
		return waagent.Capabilities{} // Reply reports the error
	}
	return waagent.Capabilities{Image: caps.image}
}

// Reply sends the turn as one prompt and returns the agent's final message.
func (a *Adapter) Reply(ctx context.Context, t *waagent.Turn) (*waagent.Reply, error) {
	c, caps, err := a.ensure(ctx)
	if err != nil {
		return nil, err
	}
	sid, fresh, err := a.session(ctx, c, caps, key(t.ChatID, t.SessionID), t.FirstTurn)
	if err != nil {
		return nil, err
	}

	col := &collector{}
	c.subscribe(sid, col.add)
	defer c.unsubscribe(sid)

	id, ch, err := c.send("session/prompt", map[string]any{"sessionId": sid, "prompt": a.prompt(t, caps, fresh)})
	if err != nil {
		return nil, err
	}
	var res struct {
		StopReason string `json:"stopReason"`
	}
	select {
	case r := <-ch:
		if err := decode(r, &res); err != nil {
			return nil, err
		}
	case <-ctx.Done():
		// /stop or the reply timeout: ask the agent to stop and give it a
		// moment to settle so the next prompt is not rejected as concurrent.
		_ = c.notify("session/cancel", map[string]string{"sessionId": sid})
		select {
		case <-ch:
		case <-c.done:
		case <-time.After(15 * time.Second):
			c.forget(id)
		}
		return nil, ctx.Err()
	}

	text := col.final()
	a.log.Debug("acp: turn finished", "stop", res.StopReason, "tool_calls", col.tools, "messages", len(col.msgs))
	if text == "" {
		return nil, fmt.Errorf("acp: agent finished (%s) without a text answer", res.StopReason)
	}
	return waagent.TextReply(text), nil
}

// ResetSession closes the agent session behind a waagent session whose
// context ended (/clear, /delete, idle reset); the next turn gets a new one.
func (a *Adapter) ResetSession(ctx context.Context, chatID, sessionID string) error {
	a.mu.Lock()
	k := key(chatID, sessionID)
	sid, ok := a.sessions[k]
	delete(a.sessions, k)
	wasOpen := a.open[sid]
	delete(a.open, sid)
	c, caps := a.conn, a.caps
	err := a.saveLocked()
	a.mu.Unlock()
	if ok && wasOpen && caps.close && c != nil && c.alive() {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if cerr := c.call(cctx, "session/close", map[string]string{"sessionId": sid}, nil); cerr != nil {
			a.log.Warn("acp: session/close failed", "err", cerr)
		}
	}
	return err
}

// Close shuts the agent process down (EOF on stdin, then kill after 10s).
func (a *Adapter) Close() error {
	a.mu.Lock()
	c := a.conn
	a.conn = nil
	a.mu.Unlock()
	if c != nil {
		c.close(10 * time.Second)
	}
	return nil
}

// ensure returns a live, initialized agent process, starting one if needed.
func (a *Adapter) ensure(ctx context.Context) (*conn, agentCaps, error) {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	a.mu.Lock()
	c, caps := a.conn, a.caps
	a.mu.Unlock()
	if c != nil && c.alive() {
		return c, caps, nil
	}

	c, err := startConn(a.cfg, a.log, a.handleRequest)
	if err != nil {
		return nil, agentCaps{}, err
	}
	sctx, cancel := context.WithTimeout(ctx, a.cfg.StartTimeout)
	defer cancel()
	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
			SessionCapabilities struct {
				Resume json.RawMessage `json:"resume"`
				Close  json.RawMessage `json:"close"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
		AgentInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"agentInfo"`
	}
	err = c.call(sctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		// No client filesystem or terminal: the agent uses its own tools.
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]string{"name": "waagent", "version": "0"},
	}, &init)
	if err != nil {
		c.close(2 * time.Second)
		return nil, agentCaps{}, fmt.Errorf("acp: initialize: %w", err)
	}
	if init.ProtocolVersion != protocolVersion {
		a.log.Warn("acp: agent speaks another protocol version", "version", init.ProtocolVersion)
	}
	sc := init.AgentCapabilities.SessionCapabilities
	caps = agentCaps{
		image:  init.AgentCapabilities.PromptCapabilities.Image,
		resume: present(sc.Resume),
		close:  present(sc.Close),
	}
	a.log.Info("acp: agent started", "agent", init.AgentInfo.Name, "version", init.AgentInfo.Version,
		"image", caps.image, "resume", caps.resume)

	a.mu.Lock()
	a.conn, a.caps, a.open = c, caps, map[string]bool{}
	a.mu.Unlock()
	return c, caps, nil
}

func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// session returns the agent session for a waagent session: the open one,
// a resumed one after a restart, or a new one. fresh means it was just
// created, so the instructions go into its first prompt.
func (a *Adapter) session(ctx context.Context, c *conn, caps agentCaps, k string, firstTurn bool) (string, bool, error) {
	a.mu.Lock()
	sid, known := a.sessions[k]
	open := a.open[sid]
	a.mu.Unlock()

	if known && firstTurn { // waagent started a fresh context under a known key
		known = false
	}
	if known && open {
		return sid, false, nil
	}
	if known && caps.resume {
		err := c.call(ctx, "session/resume", map[string]any{"sessionId": sid, "cwd": a.cfg.Dir, "mcpServers": []any{}}, nil)
		if err == nil {
			a.mu.Lock()
			a.open[sid] = true
			a.mu.Unlock()
			return sid, false, nil
		}
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		a.log.Warn("acp: resume failed; starting a new agent session", "err", err)
	}

	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "session/new", map[string]any{"cwd": a.cfg.Dir, "mcpServers": []any{}}, &res); err != nil {
		return "", false, fmt.Errorf("acp: session/new: %w", err)
	}
	if res.SessionID == "" {
		return "", false, errors.New("acp: session/new returned no sessionId")
	}
	a.mu.Lock()
	a.sessions[k] = res.SessionID
	a.open[res.SessionID] = true
	err := a.saveLocked()
	a.mu.Unlock()
	if err != nil {
		a.log.Warn("acp: saving the session mapping failed", "err", err)
	}
	return res.SessionID, true, nil
}

// prompt converts a turn into ACP content blocks. Adjacent text is joined;
// images go as image blocks when the agent takes them.
func (a *Adapter) prompt(t *waagent.Turn, caps agentCaps, fresh bool) []map[string]any {
	var blocks []map[string]any
	var text []string
	flush := func() {
		if len(text) > 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": strings.Join(text, "\n")})
			text = nil
		}
	}
	if fresh && strings.TrimSpace(a.cfg.Instructions) != "" {
		text = append(text, a.cfg.Instructions, "")
	}
	if t.QuotedText != "" {
		text = append(text, fmt.Sprintf("（回复你之前的消息：“%s”）", t.QuotedText))
	}
	for _, p := range t.Parts {
		switch {
		case p.Kind == waagent.PartText:
			text = append(text, p.Text)
		case (p.Kind == waagent.PartImage || p.Kind == waagent.PartSticker) && caps.image && len(p.Data) > 0:
			flush()
			blocks = append(blocks, map[string]any{"type": "image", "mimeType": p.MIMEType,
				"data": base64.StdEncoding.EncodeToString(p.Data)})
			if p.Text != "" {
				text = append(text, p.Text)
			}
		default:
			text = append(text, strings.TrimSpace(fmt.Sprintf("[用户发送了 %s 附件，无法直接读取] %s", p.Kind, p.Text)))
		}
	}
	flush()
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": "（空消息）"})
	}
	return blocks
}

// handleRequest answers requests from the agent. Only permission requests
// are expected: the client advertises no filesystem or terminal.
func (a *Adapter) handleRequest(method string, params json.RawMessage) (any, *rpcError) {
	if method != "session/request_permission" {
		return nil, &rpcError{Code: -32601, Message: "method not found: " + method}
	}
	var p struct {
		ToolCall struct {
			Title string `json:"title"`
			Kind  string `json:"kind"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	want := []string{"reject_once", "reject_always"}
	if a.cfg.AllowTools {
		want = []string{"allow_once", "allow_always"}
	}
	a.log.Info("acp: agent asked for permission", "tool", p.ToolCall.Title, "kind", p.ToolCall.Kind, "allowed", a.cfg.AllowTools)
	for _, kind := range want {
		for _, o := range p.Options {
			if o.Kind == kind {
				return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": o.OptionID}}, nil
			}
		}
	}
	return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}, nil
}

func (a *Adapter) saveLocked() error {
	if a.cfg.StatePath == "" {
		return nil
	}
	buf, err := json.Marshal(a.sessions)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.cfg.StatePath), 0o700); err != nil {
		return err
	}
	tmp := a.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.cfg.StatePath)
}

// collector keeps the agent's messages of one turn. A message ends when
// its messageId changes or a tool call starts, so the last message is the
// answer and earlier ones are narration between tool calls.
type collector struct {
	mu        sync.Mutex
	msgs      []agentMsg
	afterTool bool
	tools     int
}

type agentMsg struct {
	id   string
	text strings.Builder
}

func (c *collector) add(raw json.RawMessage) {
	var u struct {
		SessionUpdate string `json:"sessionUpdate"`
		MessageID     string `json:"messageId"`
		Content       struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch u.SessionUpdate {
	case "agent_message_chunk":
		if u.Content.Type != "text" {
			return
		}
		n := len(c.msgs)
		if n == 0 || c.afterTool || (u.MessageID != "" && c.msgs[n-1].id != u.MessageID) {
			c.msgs = append(c.msgs, agentMsg{id: u.MessageID})
			n++
		}
		c.msgs[n-1].text.WriteString(u.Content.Text)
		c.afterTool = false
	case "tool_call":
		c.tools++
		c.afterTool = true
	case "tool_call_update":
		c.afterTool = true
	}
}

func (c *collector) final() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.msgs) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(c.msgs[i].text.String()); s != "" {
			return s
		}
	}
	return ""
}
