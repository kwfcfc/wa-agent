// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kwfcfc/wa-agent"
)

// The test binary doubles as a fake ACP agent (see fakeAgent).
func TestMain(m *testing.M) {
	if os.Getenv("ACP_FAKE_AGENT") == "1" {
		fakeAgent()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func newTestAdapter(t *testing.T, mod func(*Config)) (*Adapter, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "agent.log")
	cfg := Config{
		Command:      []string{os.Args[0]},
		Dir:          dir,
		Env:          []string{"ACP_FAKE_AGENT=1", "ACP_FAKE_LOG=" + logPath},
		Instructions: "INSTRUCTIONS",
		Stderr:       io.Discard,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		StartTimeout: 10 * time.Second,
	}
	if mod != nil {
		mod(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, logPath
}

func turn(session, text string, first bool) *waagent.Turn {
	return &waagent.Turn{ChatID: "chat", SessionID: session, FirstTurn: first,
		Parts: []waagent.Part{waagent.TextPart(text)}}
}

type logEntry struct {
	PID    int             `json:"pid"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func readLog(t *testing.T, path string) []logEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []logEntry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e logEntry
		if json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

func methods(entries []logEntry, method string) []logEntry {
	var out []logEntry
	for _, e := range entries {
		if e.Method == method {
			out = append(out, e)
		}
	}
	return out
}

func promptText(e logEntry) string {
	var p struct {
		Prompt []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(e.Params, &p)
	var s []string
	for _, b := range p.Prompt {
		s = append(s, b.Text)
	}
	return strings.Join(s, "|")
}

func TestReplyReturnsOnlyTheFinalMessage(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"with message ids", "你好"},
		{"without message ids", "NOID 你好"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, logPath := newTestAdapter(t, nil)
			r, err := a.Reply(context.Background(), turn("s1", tc.text, true))
			if err != nil {
				t.Fatal(err)
			}
			got := r.Parts[0].Text
			if got != "answer to "+tc.text+" (perm=reject)" {
				t.Fatalf("reply = %q; narration or tool output leaked, "+
					"or permission was not rejected", got)
			}
			prompts := methods(readLog(t, logPath), "session/prompt")
			if len(prompts) != 1 ||
				!strings.HasPrefix(promptText(prompts[0]), "INSTRUCTIONS\n") {
				t.Fatalf(
					"first prompt should carry the instructions: %+v",
					prompts,
				)
			}
		})
	}
}

func TestAllowTools(t *testing.T) {
	a, _ := newTestAdapter(t, func(c *Config) { c.AllowTools = true })
	r, err := a.Reply(context.Background(), turn("s1", "hi", true))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(r.Parts[0].Text, "(perm=allow)") {
		t.Fatalf("reply = %q, want the allow option", r.Parts[0].Text)
	}
}

func TestSameSessionReusesAgentSessionWithoutInstructions(t *testing.T) {
	a, logPath := newTestAdapter(t, nil)
	ctx := context.Background()
	for i, text := range []string{"one", "two"} {
		if _, err := a.Reply(ctx, turn("s1", text, i == 0)); err != nil {
			t.Fatal(err)
		}
	}
	entries := readLog(t, logPath)
	if n := len(methods(entries, "session/new")); n != 1 {
		t.Fatalf("session/new called %d times, want 1", n)
	}
	prompts := methods(entries, "session/prompt")
	if strings.Contains(promptText(prompts[1]), "INSTRUCTIONS") {
		t.Fatal("instructions repeated on the second turn")
	}
}

func TestStopCancelsThePrompt(t *testing.T) {
	a, logPath := newTestAdapter(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, err := a.Reply(ctx, turn("s1", "SLOW", true))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancel did not settle promptly")
	}
	if len(methods(readLog(t, logPath), "session/cancel")) != 1 {
		t.Fatal("session/cancel not sent")
	}
	// The session is still usable afterwards.
	if _, err := a.Reply(
		context.Background(),
		turn("s1", "again", false),
	); err != nil {
		t.Fatalf("after cancel: %v", err)
	}
}

func TestRestartResumesSessionFromState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "sessions.json")
	a, logPath := newTestAdapter(t, func(c *Config) { c.StatePath = state })
	if _, err := a.Reply(
		context.Background(),
		turn("s1", "one", true),
	); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()

	b, err := New(a.cfg) // same config, new process
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.Reply(
		context.Background(),
		turn("s1", "two", false),
	); err != nil {
		t.Fatal(err)
	}
	entries := readLog(t, logPath)
	news := methods(entries, "session/new")
	resumes := methods(entries, "session/resume")
	if len(news) != 1 || len(resumes) != 1 {
		t.Fatalf("session/new=%d session/resume=%d, want 1 and 1",
			len(news), len(resumes))
	}
	if resumes[0].PID == news[0].PID {
		t.Fatal("resume should happen in the second process")
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(resumes[0].Params, &p)
	if !strings.HasPrefix(p.SessionID, fmt.Sprintf("s-%d-", news[0].PID)) {
		t.Fatalf(
			"resumed %q, not the session created before the restart",
			p.SessionID,
		)
	}
	if strings.Contains(
		promptText(methods(entries, "session/prompt")[1]),
		"INSTRUCTIONS",
	) {
		t.Fatal("instructions repeated after resume")
	}
}

func TestResetSessionClosesAgentSession(t *testing.T) {
	a, logPath := newTestAdapter(t, nil)
	ctx := context.Background()
	if _, err := a.Reply(ctx, turn("s1", "one", true)); err != nil {
		t.Fatal(err)
	}
	if err := a.ResetSession(ctx, "chat", "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reply(ctx, turn("s2", "two", true)); err != nil {
		t.Fatal(err)
	}
	entries := readLog(t, logPath)
	if len(methods(entries, "session/close")) != 1 ||
		len(methods(entries, "session/new")) != 2 {
		t.Fatal("reset should close the old agent session and the " +
			"next turn should open a new one")
	}
}

func TestAgentCrashRestartsOnNextTurn(t *testing.T) {
	a, _ := newTestAdapter(t, nil)
	ctx := context.Background()
	if _, err := a.Reply(ctx, turn("s1", "CRASH", true)); err == nil {
		t.Fatal("want an error when the agent dies mid-turn")
	}
	r, err := a.Reply(ctx, turn("s1", "after crash", false))
	if err != nil {
		t.Fatalf("restart failed: %v", err)
	}
	if !strings.HasPrefix(r.Parts[0].Text, "answer to after crash") {
		t.Fatalf("reply = %q", r.Parts[0].Text)
	}
}

func TestAgentGetsOnlyAllowlistedEnvironment(t *testing.T) {
	t.Setenv("WA_API_KEY", "bridge-secret")
	t.Setenv("ACP_TEST_NAMED", "1")
	t.Setenv("ACP_PFX_ONE", "1")
	t.Setenv("ACP_OTHER", "1")
	a, _ := newTestAdapter(t, func(c *Config) {
		c.PassEnv = []string{"ACP_TEST_NAMED", "ACP_PFX_*"}
	})
	r, err := a.Reply(context.Background(), turn("s1", "ENV", true))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, name := range strings.Split(r.Parts[0].Text, ",") {
		got[name] = true
	}
	for _, name := range []string{
		"PATH", "ACP_TEST_NAMED", "ACP_PFX_ONE", "ACP_FAKE_AGENT",
		"ACP_FAKE_LOG",
	} {
		if !got[name] {
			t.Errorf("agent is missing %s; got %s", name, r.Parts[0].Text)
		}
	}
	for _, name := range []string{"WA_API_KEY", "ACP_OTHER"} {
		if got[name] {
			t.Errorf("agent inherited %s", name)
		}
	}
}

// TestLive talks to a real agent, e.g.
//
//	ACP_LIVE_CMD="dsh --profile acp" DEEPSEEK_API_KEY=... \
//	  go test ./llm/acp -run TestLive -v
//
// The agent inherits DEEPSEEK_* and DSH_*; ACP_LIVE_ENV names more.
func TestLive(t *testing.T) {
	cmdline := os.Getenv("ACP_LIVE_CMD")
	if cmdline == "" {
		t.Skip("set ACP_LIVE_CMD to run against a real ACP agent")
	}
	pass := append([]string{"DEEPSEEK_*", "DSH_*"},
		strings.Fields(os.Getenv("ACP_LIVE_ENV"))...)
	a, err := New(
		Config{
			Command:      strings.Fields(cmdline),
			Dir:          t.TempDir(),
			PassEnv:      pass,
			Instructions: "你在 WhatsApp 上和用户聊天，回复要简短。",
			StartTimeout: 2 * time.Minute,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	questions := []string{
		"记住这个数字：42。只回复“好的”。",
		"我刚才让你记住的数字是多少？只回复数字。",
	}
	for i, q := range questions {
		r, err := a.Reply(ctx, turn("live", q, i == 0))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("Q: %s\nA: %s", q, r.Parts[0].Text)
	}
}

// ------------------------------------------------------------- fake agent

// fakeAgent speaks just enough ACP for the tests. Every request it gets
// is appended to $ACP_FAKE_LOG. Prompt text selects the behaviour:
// "SLOW" waits for session/cancel, "CRASH" exits mid-turn, "NOID" sends
// messages without messageId; anything else narrates, calls a tool that
// needs permission, then answers.
func fakeAgent() {
	logf, _ := os.OpenFile(
		os.Getenv("ACP_FAKE_LOG"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY,
		0o600,
	)
	var wmu sync.Mutex
	write := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		os.Stdout.Write(append(b, '\n'))
		wmu.Unlock()
	}
	pid := os.Getpid()
	nextSession := 0
	cancels := map[string]chan struct{}{}
	permReplies := map[string]chan string{}
	var mu sync.Mutex

	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		if m.Method == "" { // a response to our permission request
			var r struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			_ = json.Unmarshal(m.Result, &r)
			choice := r.Outcome.OptionID
			if choice == "" {
				choice = r.Outcome.Outcome
			}
			mu.Lock()
			ch := permReplies[string(m.ID)]
			mu.Unlock()
			if ch != nil {
				ch <- choice
			}
			continue
		}
		b, _ := json.Marshal(
			map[string]any{"pid": pid, "method": m.Method, "params": m.Params},
		)
		logf.Write(append(b, '\n'))

		reply := func(result any) {
			write(map[string]any{
				"jsonrpc": "2.0", "id": m.ID, "result": result,
			})
		}
		var p struct {
			SessionID string `json:"sessionId"`
			Prompt    []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		_ = json.Unmarshal(m.Params, &p)

		switch m.Method {
		case "initialize":
			reply(
				map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]string{"name": "fake"},
					"agentCapabilities": map[string]any{
						"promptCapabilities": map[string]bool{"image": false},
						"sessionCapabilities": map[string]any{
							"resume": map[string]any{},
							"close":  map[string]any{},
						},
					},
				},
			)
		case "session/new":
			nextSession++
			reply(
				map[string]string{
					"sessionId": fmt.Sprintf("s-%d-%d", pid, nextSession),
				},
			)
		case "session/resume":
			if strings.HasPrefix(p.SessionID, "s-") {
				reply(map[string]any{})
			} else {
				write(
					map[string]any{
						"jsonrpc": "2.0",
						"id":      m.ID,
						"error": map[string]any{
							"code":    -32002,
							"message": "unknown session",
						},
					},
				)
			}
		case "session/close":
			reply(map[string]any{})
		case "session/cancel":
			mu.Lock()
			if ch := cancels[p.SessionID]; ch != nil {
				close(ch)
				delete(cancels, p.SessionID)
			}
			mu.Unlock()
		case "session/prompt":
			text := ""
			if n := len(p.Prompt); n > 0 {
				text = p.Prompt[n-1].Text
				if i := strings.LastIndex(text, "\n"); i >= 0 {
					text = text[i+1:]
				}
			}
			id, sid := m.ID, p.SessionID
			update := func(u map[string]any) {
				write(
					map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    u,
						},
					},
				)
			}
			chunk := func(msgID, s string) map[string]any {
				u := map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content": map[string]string{
						"type": "text",
						"text": s,
					},
				}
				if msgID != "" {
					u["messageId"] = msgID
				}
				return u
			}
			done := func(stop string) {
				write(
					map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result":  map[string]string{"stopReason": stop},
					},
				)
			}
			go func() {
				switch {
				case strings.Contains(text, "SLOW"):
					ch := make(chan struct{})
					mu.Lock()
					cancels[sid] = ch
					mu.Unlock()
					update(chunk("m1", "working…"))
					<-ch
					done("cancelled")
				case strings.Contains(text, "CRASH"):
					update(chunk("m1", "about to crash"))
					os.Exit(3)
				case strings.Contains(text, "ENV"):
					update(
						chunk("m1", strings.Join(envNames(os.Environ()), ",")),
					)
					done("end_turn")
				default:
					ids := [2]string{"m1", "m2"}
					if strings.Contains(text, "NOID") {
						ids = [2]string{"", ""}
					}
					update(chunk(ids[0], "Let me "))
					update(chunk(ids[0], "check."))
					update(
						map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "t1",
							"title":         "run tests",
							"kind":          "execute",
							"status":        "pending",
						},
					)
					permID := fmt.Sprintf(`"perm-%s"`, sid)
					ch := make(chan string, 1)
					mu.Lock()
					permReplies[permID] = ch
					mu.Unlock()
					write(
						map[string]any{
							"jsonrpc": "2.0",
							"id":      json.RawMessage(permID),
							"method":  "session/request_permission",
							"params": map[string]any{
								"sessionId": sid,
								"toolCall": map[string]string{
									"toolCallId": "t1",
									"title":      "run tests",
								},
								"options": []map[string]string{
									{
										"optionId": "allow",
										"name":     "Allow",
										"kind":     "allow_once",
									},
									{
										"optionId": "reject",
										"name":     "Reject",
										"kind":     "reject_once",
									},
								},
							},
						},
					)
					choice := <-ch
					update(
						map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    "t1",
							"status":        "completed",
						},
					)
					update(chunk(ids[1], "answer to "+text))
					update(chunk(ids[1], " (perm="+choice+")"))
					done("end_turn")
				}
			}()
		default:
			write(
				map[string]any{
					"jsonrpc": "2.0",
					"id":      m.ID,
					"error": map[string]any{
						"code":    -32601,
						"message": "method not found",
					},
				},
			)
		}
	}
}
