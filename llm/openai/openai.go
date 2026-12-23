// SPDX-License-Identifier: LicenseRef-MITNC-1.0

// Package openai is a waagent.LLM backed by any OpenAI-compatible
// /chat/completions endpoint (OpenAI, DeepSeek, Qwen, Moonshot, Ollama,
// vLLM, OpenRouter, ...). History is kept in memory per (chat, session).
package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/kwfcfc/wa-agent"
)

// Config configures the adapter.
type Config struct {
	BaseURL      string // default https://api.openai.com/v1
	APIKey       string
	Model        string
	SystemPrompt string
	// Vision sends images as image_url parts. Enable only for vision models.
	Vision bool
	// MaxHistory caps stored messages per session (default 40).
	MaxHistory int
	// MaxDocumentChars caps inlined document text (default 20000).
	MaxDocumentChars int
	HTTPClient       *http.Client
	// ExtraBody is merged into every request (temperature, ...).
	ExtraBody map[string]any
	// EndMarker lets the model end the conversation itself: when its answer
	// contains this marker (for example "[[END]]"), the marker is removed and
	// the reply sets EndSession. Tell the model about it in SystemPrompt.
	EndMarker string
}

// Adapter implements waagent.LLM, CapabilityReporter and SessionResetter.
type Adapter struct {
	cfg     Config
	mu      sync.Mutex
	history map[string][]message
}

type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// New creates an adapter.
func New(cfg Config) *Adapter {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com/v1"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.MaxHistory <= 0 {
		cfg.MaxHistory = 40
	}
	if cfg.MaxDocumentChars <= 0 {
		cfg.MaxDocumentChars = 20000
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	return &Adapter{cfg: cfg, history: map[string][]message{}}
}

func key(chatID, sessionID string) string { return chatID + "/" + sessionID }

// Capabilities: images only with Vision; documents are read when text-like.
func (a *Adapter) Capabilities() waagent.Capabilities {
	return waagent.Capabilities{
		Image:    a.cfg.Vision,
		Sticker:  a.cfg.Vision,
		Document: true,
	}
}

// ResetSession forgets a session's history.
func (a *Adapter) ResetSession(
	_ context.Context,
	chatID, sessionID string,
) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.history, key(chatID, sessionID))
	return nil
}

// Reply sends the session history plus this turn and stores the exchange.
func (a *Adapter) Reply(
	ctx context.Context,
	turn *waagent.Turn,
) (*waagent.Reply, error) {
	k := key(turn.ChatID, turn.SessionID)
	content, stored := a.userContent(turn)
	if turn.FirstTurn { // a fresh context never inherits history
		a.mu.Lock()
		delete(a.history, k)
		a.mu.Unlock()
	}

	a.mu.Lock()
	past := append([]message(nil), a.history[k]...)
	a.mu.Unlock()

	var msgs []message
	if a.cfg.SystemPrompt != "" {
		msgs = append(
			msgs,
			message{Role: "system", Content: a.cfg.SystemPrompt},
		)
	}
	msgs = append(msgs, past...)
	msgs = append(msgs, message{Role: "user", Content: content})

	answer, err := a.complete(ctx, msgs)
	if err != nil {
		return nil, err
	}
	end := false
	if a.cfg.EndMarker != "" && strings.Contains(answer, a.cfg.EndMarker) {
		end = true
		answer = strings.TrimSpace(
			strings.ReplaceAll(answer, a.cfg.EndMarker, ""),
		)
	}

	a.mu.Lock()
	h := append(
		a.history[k],
		message{Role: "user", Content: stored},
		message{Role: "assistant", Content: answer},
	)
	if n := len(h); n > a.cfg.MaxHistory {
		h = h[n-a.cfg.MaxHistory:]
	}
	a.history[k] = h
	a.mu.Unlock()

	if end && answer == "" {
		return &waagent.Reply{NoReply: true, EndSession: true}, nil
	}
	reply := waagent.TextReply(answer)
	reply.EndSession = end
	return reply, nil
}

// userContent builds the request content and a lighter version for history
// (images are replaced by a marker so history stays small).
func (a *Adapter) userContent(t *waagent.Turn) (any, string) {
	var parts []map[string]any
	var stored []string
	if t.QuotedText != "" {
		q := fmt.Sprintf("（回复你之前的消息：“%s”）", t.QuotedText)
		parts = append(parts, map[string]any{"type": "text", "text": q})
		stored = append(stored, q)
	}
	for _, p := range t.Parts {
		switch p.Kind {
		case waagent.PartText:
			parts = append(
				parts,
				map[string]any{"type": "text", "text": p.Text},
			)
			stored = append(stored, p.Text)
		case waagent.PartImage, waagent.PartSticker:
			enc := base64.StdEncoding.EncodeToString(p.Data)
			url := "data:" + p.MIMEType + ";base64," + enc
			parts = append(
				parts,
				map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": url},
				},
			)
			stored = append(stored, "[图片]")
			if p.Text != "" {
				parts = append(
					parts,
					map[string]any{"type": "text", "text": p.Text},
				)
				stored = append(stored, p.Text)
			}
		case waagent.PartDocument:
			s := a.documentText(p)
			parts = append(parts, map[string]any{"type": "text", "text": s})
			stored = append(stored, s)
		default:
			s := fmt.Sprintf(
				"[用户发送了 %s 附件，无法读取] %s",
				p.Kind,
				p.Text,
			)
			parts = append(parts, map[string]any{"type": "text", "text": s})
			stored = append(stored, s)
		}
	}
	joined := strings.Join(stored, "\n")
	for _, p := range parts {
		if p["type"] != "text" {
			return parts, joined // multimodal: send the parts array
		}
	}
	return joined, joined // text only: plain string works with every server
}

func (a *Adapter) documentText(p waagent.Part) string {
	name := p.Filename
	if name == "" {
		name = "未命名文件"
	}
	if !isTextLike(p.MIMEType, name) || !utf8.Valid(p.Data) {
		return fmt.Sprintf(
			"[用户发送了文件 %s（%s），当前无法读取内容] %s",
			name,
			p.MIMEType,
			p.Text,
		)
	}
	body := string(p.Data)
	if r := []rune(body); len(r) > a.cfg.MaxDocumentChars {
		body = string(r[:a.cfg.MaxDocumentChars]) + "\n…（已截断）"
	}
	s := fmt.Sprintf("用户发送了文件 %s：\n<<<\n%s\n>>>", name, body)
	if p.Text != "" {
		s += "\n附言：" + p.Text
	}
	return s
}

func isTextLike(mt, name string) bool {
	mt = strings.ToLower(mt)
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	for _, s := range []string{
		"json", "xml", "yaml", "csv", "javascript", "x-sh", "markdown", "toml",
	} {
		if strings.Contains(mt, s) {
			return true
		}
	}
	lower := strings.ToLower(name)
	for _, ext := range []string{
		".txt", ".md", ".csv", ".json", ".log", ".go", ".py", ".js", ".ts",
		".yaml", ".yml", ".toml", ".sql", ".sh",
	} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func (a *Adapter) complete(
	ctx context.Context,
	msgs []message,
) (string, error) {
	body := map[string]any{}
	for k, v := range a.cfg.ExtraBody {
		body[k] = v
	}
	body["model"] = a.cfg.Model
	body["messages"] = msgs
	buf, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		a.cfg.BaseURL+"/chat/completions",
		bytes.NewReader(buf),
	)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	}
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf(
			"openai: HTTP %d: %s",
			resp.StatusCode,
			truncate(string(data), 300),
		)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("openai: bad response: %w", err)
	}
	if len(out.Choices) == 0 ||
		strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("openai: empty completion")
	}
	return out.Choices[0].Message.Content, nil
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
