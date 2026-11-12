// SPDX-License-Identifier: LGPL-3.0-or-later

// Command simple connects one WhatsApp agent chat to an OpenAI-compatible model.
//
//	WA_API_KEY=...      # WhatsApp → Settings → Agents → your agent → Chat info → API key
//	LLM_BASE_URL=https://api.openai.com/v1
//	LLM_API_KEY=...
//	LLM_MODEL=gpt-4o-mini
//	LLM_VISION=1        # optional, if the model accepts images
//	go run ./examples/simple
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/example/waagent"
	"github.com/example/waagent/llm/openai"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	llm := openai.New(openai.Config{
		BaseURL:      os.Getenv("LLM_BASE_URL"),
		APIKey:       os.Getenv("LLM_API_KEY"),
		Model:        envOr("LLM_MODEL", "gpt-4o-mini"),
		Vision:       os.Getenv("LLM_VISION") == "1",
		SystemPrompt: "你是用户在 WhatsApp 上的私人助理。回答简洁，适合在手机上阅读。",
	})

	store, err := waagent.NewFileStore(envOr("WA_STATE", "waagent-state.json"))
	if err != nil {
		log.Error("open store", "err", err)
		os.Exit(1)
	}

	bridge, err := waagent.New(waagent.Options{
		LLM:                llm,
		Store:              store,
		Logger:             log,
		DeleteInboundMedia: true,
	}, waagent.ChatConfig{Name: "assistant", APIKey: os.Getenv("WA_API_KEY")})
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := bridge.Run(ctx); err != nil {
		log.Error("bridge stopped", "err", err)
		os.Exit(1)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
