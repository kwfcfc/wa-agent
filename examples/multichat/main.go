// SPDX-License-Identifier: LicenseRef-MITNC-1.0

// Command multichat runs several WhatsApp agent chats (one per API key)
// from a JSON config, each with its own model and persona, and exposes a
// small local HTTP endpoint for proactive messages.
//
//	{
//	  "llm": {
//	    "base_url": "https://api.openai.com/v1",
//	    "api_key_env": "LLM_API_KEY"
//	  },
//	  "chats": [
//	    {"name": "work", "key_env": "WA_KEY_WORK", "model": "gpt-4o",
//	     "vision": true, "system": "You are my work assistant."},
//	    {"name": "coder", "key_env": "WA_KEY_CODER",
//	     "model": "deepseek-chat", "base_url": "https://api.deepseek.com/v1",
//	     "api_key_env": "DEEPSEEK_KEY"}
//	  ]
//	}
//
//	go run ./examples/multichat -config chats.json
//	curl -d 'build finished' 'http://127.0.0.1:8088/notify?chat=work'
package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/kwfcfc/wa-agent"
	"github.com/kwfcfc/wa-agent/llm/openai"
)

type llmConfig struct {
	BaseURL   string `json:"base_url"`
	APIKeyEnv string `json:"api_key_env"`
}

type chatConfig struct {
	llmConfig
	Name   string `json:"name"`
	KeyEnv string `json:"key_env"`
	Model  string `json:"model"`
	Vision bool   `json:"vision"`
	System string `json:"system"`
}

type config struct {
	LLM   llmConfig    `json:"llm"`
	Chats []chatConfig `json:"chats"`
}

func main() {
	path := flag.String("config", "chats.json", "config file")
	state := flag.String("state", "waagent-state.json", "state file")
	listen := flag.String(
		"listen",
		"127.0.0.1:8088",
		"notify endpoint (empty to disable)",
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	raw, err := os.ReadFile(*path)
	must(log, err)
	var cfg config
	must(log, json.Unmarshal(raw, &cfg))

	var chats []waagent.ChatConfig
	for _, c := range cfg.Chats {
		base, keyEnv := c.BaseURL, c.APIKeyEnv
		if base == "" {
			base = cfg.LLM.BaseURL
		}
		if keyEnv == "" {
			keyEnv = cfg.LLM.APIKeyEnv
		}
		chats = append(chats, waagent.ChatConfig{
			Name:   c.Name,
			APIKey: os.Getenv(c.KeyEnv),
			LLM: openai.New(openai.Config{
				BaseURL: base, APIKey: os.Getenv(keyEnv),
				Model: c.Model, Vision: c.Vision, SystemPrompt: c.System,
			}),
		})
	}

	store, err := waagent.NewFileStore(*state)
	must(log, err)
	bridge, err := waagent.New(
		waagent.Options{Store: store, Logger: log, DeleteInboundMedia: true},
		chats...)
	must(log, err)

	ctx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	if *listen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc(
			"POST /notify",
			func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
				err := bridge.Send(
					r.Context(),
					r.URL.Query().Get("chat"),
					waagent.TextReply(string(body)),
				)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			},
		)
		srv := &http.Server{Addr: *listen, Handler: mux}
		go func() { <-ctx.Done(); _ = srv.Close() }()
		go func() {
			if err := srv.ListenAndServe(); err != nil &&
				err != http.ErrServerClosed {
				log.Error("notify endpoint", "err", err)
			}
		}()
	}

	if err := bridge.Run(ctx); err != nil {
		log.Error("bridge stopped", "err", err)
		os.Exit(1)
	}
}

func must(log *slog.Logger, err error) {
	if err != nil {
		log.Error("startup", "err", err)
		os.Exit(1)
	}
}
