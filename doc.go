// SPDX-License-Identifier: LicenseRef-MITNC-1.0

// Package waagent connects an LLM agent to WhatsApp through Meta's
// WhatsApp Agent Platform (https://api.whatsapp.com/agent/v1), the API
// behind Settings → Agents in personal WhatsApp.
//
// Layers:
//
//   - Client: one method per endpoint (GET /updates long poll, POST
//     /messages, POST /statuses, /media), with typed errors, rolling
//     per-minute rate limits, safe retries and media size/host checks.
//   - Bridge: polls one or more agent chats, verifies the sender is the
//     agent's creator, merges quick bursts of messages into one turn,
//     converts every content type into LLM input, keeps the typing
//     indicator alive, converts Markdown replies to WhatsApp formatting,
//     splits long text and uploads media replies.
//   - Sessions: each agent (API key) is a separate WhatsApp chat; inside a
//     chat, /new, /list, /switch, /rename, /clear and /delete manage
//     several LLM sessions, and quoting an older reply routes the message
//     back to the session that wrote it.
//
// Minimal use:
//
//	b, _ := waagent.New(waagent.Options{LLM: myLLM},
//		waagent.ChatConfig{Name: "assistant", APIKey: os.Getenv("WA_API_KEY")})
//	_ = b.Run(ctx)
package waagent
