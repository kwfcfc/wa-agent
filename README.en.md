# waagent

[中文](README.md) | **English**

A Go package for connecting any LLM agent to WhatsApp via Meta's **WhatsApp Agent Platform** (`https://api.whatsapp.com/agent/v1`). Zero external dependencies (standard library only), Go 1.22+.

```
WhatsApp (phone) ──► Agent Platform ──GET /updates (long poll)──► Bridge ──► Your LLM
                 ◄──                ◄──POST /messages───────────        ◄── Reply
```

> Protocol details (endpoints, fields, error codes, rate limits) come from community SDKs citing the official Developer Manual v1 (2026-08-25); I was not able to read the original manual directly. Before deploying to production, verify the constants in `types.go` and `errors.go` against the [official manual][manual].

[manual]:
https://www.whatsapp.com/developer/WhatsApp-Agent-Platform-Developer-Manual.pdf

## Quick Start

```sh
go get github.com/kwfcfc/wa-agent
```

The import path is `github.com/kwfcfc/wa-agent` and the package name is `waagent`. The OpenAI-compatible adapter and ACP adapter live in `.../llm/openai` and `.../llm/acp`, respectively.

1. In WhatsApp → Settings → Agents → Add agent, open its chat → Chat info → API key, and copy it.
2. Implement `waagent.LLM`, or use the built-in OpenAI-compatible adapter:

```go
llm := openai.New(openai.Config{
    BaseURL: "https://api.deepseek.com/v1", APIKey: os.Getenv("LLM_API_KEY"),
    Model: "deepseek-chat", SystemPrompt: "You are my personal assistant",
})
store, _ := waagent.NewFileStore("state.json")
b, _ := waagent.New(waagent.Options{LLM: llm, Store: store},
    waagent.ChatConfig{Name: "assistant", APIKey: os.Getenv("WA_API_KEY")})
b.Run(ctx)
```

Wiring up your own LLM only takes a single function:

```go
waagent.LLMFunc(func(ctx context.Context,
    t *waagent.Turn) (*waagent.Reply, error) {
    // Use (t.ChatID, t.SessionID) as the session/conversation ID on your side
    answer := callMyAgent(t.ChatID+"/"+t.SessionID, t.Parts)
    return waagent.TextReply(answer), nil
})
```

Examples: `examples/simple` (single chat), `examples/multichat` (multiple chats + local `/notify` push endpoint).

## How Sessions Map to WhatsApp Chats

On this platform, **one agent = one API key = one separate chat on your phone**, up to 5 per WhatsApp account, and an agent can only talk to its creator. The package therefore provides a two-level mapping (LLM side on the left, WhatsApp side on the right):

* **Different agents / models / personas** ↔ different chats: one API key per `ChatConfig`, each optionally with its own `LLM`.
* **Multiple conversation sessions for the same agent** ↔ multiple sessions inside the same chat: `/new`, `/list`, `/switch`, `/rename`, `/clear`, `/stop`, `/delete`.
* **Returning to an older session** ↔ long-press "Reply" on an older bot message: automatically routes back to the session that sent that message without changing the active session (configurable via `SwitchOnQuote`).

- Every outbound message records `wamid → session`, so quoted replies resolve back to the original session.
- When a chat has multiple sessions, replies are prefixed with a label such as `〔#2 work〕` (can be disabled via `Labels`).
- `Turn.SessionID` passed to the LLM is a stable ID. If your backend manages server-side sessions (OpenAI conversations, Claude Agent SDK session, etc.), use it as your mapping key.
- See the next section for `/clear` and other ways to end a context.
- `ChatConfig.ID` defaults to a hash of the API key. Set `ID` explicitly if you ever regenerate the key, or sessions and cursors will be lost.

## Ending Turns and Restarting Context

Distinguish between two concepts: a **turn** (one or more user messages → one reply) and a **context** (continuous history within a session).

- **End of a turn**: a turn ends only after all reply parts have been sent and acknowledged (ack). Within a single chat, turns are processed strictly sequentially.
- **Stopping an in-progress reply**: send `/stop`. It cancels the running turn immediately during polling (without queueing behind it): the model request is canceled, unsent reply chunks are dropped, and no error message is sent. Adapters append to history only on success, so a stopped turn never pollutes the context. `/clear` also stops any in-progress reply first.
- **Ending a context and starting fresh**: four triggers follow the same flow (each prefixed by its `EndReason`):
  - `clear`: user sends `/clear`.
  - `delete`: user sends `/delete` to remove the session.
  - `model`: the model sets `Reply.EndSession` (with the OpenAI adapter you can use `EndMarker`, e.g. instruct the model to append `[[END]]` after saying goodbye).
  - `idle`: a new message arrives after `IdleTimeout` of inactivity (the bot notifies the user before replying that it has started a new context due to inactivity).

The flow notifies the upstream LLM first (implement `SessionEnder` to receive the reason, or `SessionResetter` if you don't need it), then **always assigns a new `SessionID`** while keeping the session number and name unchanged. Even if the upstream reset fails, the next turn starts with a clean context, and quoting a message from before the reset will not pull old history back in. The first turn of a new context sets `Turn.FirstTurn = true`; backends with server-side sessions (OpenAI conversations, Dify `conversation_id`, Claude Agent SDK session, etc.) can create a new session at this point and map `SessionID` to it.

`IdleTimeout` does not affect quoted replies or an older session you just switched back to with `/switch`.

## Supported Content Types

Inbound messages:

* text → `PartText`: known `/`-prefixed commands are handled by the package; unknown `/xxx` commands are passed through to the LLM.
* image / sticker → `PartImage` / `PartSticker`, with bytes and MIME type: requires `Capabilities{Image: true}` on the LLM.
* audio (including voice notes) → `PartAudio`, with `Voice` flagging voice notes: requires `Audio: true`; otherwise converted to a text notice saying the user sent a voice note/audio.
* video → `PartVideo`: same as above.
* document → `PartDocument`, with filename: the OpenAI adapter inlines text-based files into the prompt.
* reaction → ignored by default; passed as a text notice when `ForwardReactions` is enabled.
* other / future types → text notice; raw JSON is available in `InboundMessage.Raw`.

- Media not supported by the LLM is **never downloaded**; the model only gets a text description so it can respond naturally.
- Rapid messages sent within 1.5 seconds (e.g. an image followed by text) are merged into a single turn (`BatchWindow`).
- Downloads enforce a size limit (default 16 MiB), only trust Meta media domains, and verify `sha256`. `DeleteInboundMedia` removes the copy on Meta after downloading.

Outbound replies:

- Text: Markdown is automatically converted to WhatsApp formatting (`**bold**` → `*bold*`, bolded headings, expanded links, stripped horizontal rules, code blocks untouched). Messages over 4000 characters are split on paragraph boundaries, automatically closing and reopening code fences across chunks.
- Media: `Part{Kind: PartImage, Data: ..., Text: "caption"}` is uploaded and sent. Images larger than 5 MB or not JPEG/PNG are sent as documents; non-WebP stickers fall back to images; captions longer than 1024 characters have the overflow sent as a separate text message.
- The first reply quotes the user's message; a "typing" indicator is refreshed every 20 seconds while generating a reply.

## Connecting an ACP Agent (using dsh as an example)

`llm/acp` treats any stdio [Agent Client Protocol](https://agentclientprotocol.com) agent as an LLM: dsh (`dsh --profile acp`), `claude-agent-acp`, `pi-acp`, etc. The agent manages its own sessions, tools, and context; the bridge sends one `session/prompt` per turn and forwards only the agent's **last message** of the turn back to WhatsApp. Tool calls, reasoning traces, and narration between tool calls never appear in the chat.

- One `waagent` session maps to one agent session, persisted in `AGENT_STATE`. After a restart, `session/resume` reconnects to the existing session.
- `/stop` sends `session/cancel`; `/clear`, `/delete`, and idle resets send `session/close` for the old session and start a new one on the next turn.
- ACP has no system prompt, so `AGENT_INSTRUCTIONS` is prepended to the first prompt of every new session.
- Agent permission requests are **denied** by default; set `AGENT_ALLOW_TOOLS=1` only when the agent runs inside a sandbox (container). Note that this only governs operations the agent explicitly asks about: inside its own `workspace-write` sandbox, dsh runs `bash` without asking (and has network access). What truly restricts what the manager agent can do is its toolset — see `dsh/manager.patch.yml` below.
- The agent process **does not inherit** `waagent`'s environment: it only receives `PATH`, `HOME`, locale, `TZ`, CA certificates, and proxy variables (`acp.BaseEnv`), plus variables explicitly named in `AGENT_ENV`, e.g. `AGENT_ENV="DEEPSEEK_API_KEY DSH_*"`. `WA_API_KEY` is never passed to the agent.
- `AGENT_CMD` is split on spaces; quote arguments containing spaces: `--patch '/my dir/x.yml'`.

### Manager Profile

`dsh/manager.patch.yml` overlays dsh's built-in `acp` profile (`dsh --profile acp --patch dsh/manager.patch.yml`), disabling shell, file, background task, subagent, workflow, goal, skill, and working-directory-change tools. Only `web_search` and `web_fetch` remain, and the persona is replaced with a WhatsApp personal assistant. Measured on the same conversation (recording requests sent by dsh to the model): tools drop from 24 to 2, tool definitions per request drop from 19,787 chars to 609, and the system prompt drops from 2,622 chars to 626.

Inspect the merged config with:
`dsh --profile acp --patch dsh/manager.patch.yml --dump-config`.

Note that `web_fetch` can reach internal, loopback, and cloud metadata addresses (a known limitation in `dsh-web-fetch-http`'s README), so deploy the manager container on a network that cannot reach the broker, Vaultwarden, or metadata services.

### Container Image

`Dockerfile` builds the `waagent` + `dsh` image (`make image`, or multi-arch `make image-multiarch` for `linux/amd64` and `linux/arm64`). `compose.yaml` is the matching deployment file.

- Base image: `node:24-trixie-slim` (exact tag pinned in `Dockerfile`), running as user `node` (1000). All writable data (bridge state, `DSH_HOME`, agent workspace) lives under `/data` with a read-only root filesystem.
- The `dsh` version is locked by `dsh/package.json` + `dsh/package-lock.json`, matching the `dsh` version in the Nix dev environment (after bumping, run `npm install --package-lock-only --ignore-scripts` inside the dev shell).
- Trimming: a full Linux install of `dsh` is 903 MB. About 350 MB of that is 57 duplicate copies of `zod` (`dsh` packages pin `zod` 4.4.3 while npm hoists a newer 4.x to the top level); unifying them with `overrides` reduces it to one copy. Removing `libreoffice-kit` (145 MB) and `sherpa-onnx` (only used by the web UI and voice features) brings it down to ~360 MB. Do not use `--omit=optional`: native modules required to start `dsh` are listed as optional dependencies.
- At startup, `dsh` uses a native module that parses V8 machine code to load Node internals, which only recognizes specific Node builds (nixpkgs' Node does not work). Like numtide's Nix package, the image replaces it with plain `require` plus `--expose-internals` (see `dsh/dsh.sh`), removing dependence on a specific Node binary.
- Both build stages run natively on the builder's architecture (npm fetches target-platform packages via `--os/--cpu`, and Go cross-compiles). The final stage only runs `COPY`, so multi-arch builds need no QEMU.
- CI runs on Crow. The code stays on GitHub, and Crow builds via its GitHub forge webhook:
  - Every push/PR runs `gofmt`, `vet`, and `go test -race`; PRs additionally test-build the dual-arch image without pushing. Pushes to `main` do not build images.
  - Pushing a `v*` tag publishes semver image tags to `ghcr.io/<owner>/<repo>` with an SBOM and a cosign signature, verifiable with `cosign verify --key cosign.pub <image>`. Stable releases (without `-` prerelease or `+` metadata) also update `latest`, so `latest` tracks the newest release rather than `main`. Triggered by tags instead of GitHub releases because Crow's GitHub webhook does not subscribe to release events.
  - The image path is derived from Crow's `CI_REPO` in lowercase; the `org.opencontainers.image.source` label links the package to the repository.
  - Image layers use maximum zstd compression: BuildKit's zstd only has four tiers, and `compression_level` 10+ are identical. The `dsh` layer shrinks from 322 MB to 50 MB (vs. 73 MB with gzip).
  - Image builds do not use Crow's cache: Crow isolates caches by the ref that saved them, and only tags build images, so a new tag cannot read the previous tag's cache. Go test caches are saved on pushes to `main` and restored by tags and PRs.
  - Local validation:
    ```
    jsonnet .crow/test-and-build.jsonnet
    docker run --rm -v "$PWD/.crow:/repo/.crow:ro" -w /repo \
      codefloe.com/crowci/crow-cli:v7.0 lint --strict .crow/
    ```

The development environment is provided by `nix/flake.nix`: Go from `nixos-26.05`, and `dsh` from [numtide/llm-agents.nix](https://github.com/numtide/llm-agents.nix).
After running `direnv allow` once, entering the directory loads it automatically (or use `nix develop path:./nix`).
The repository uses the SHA-256 git object format, so the flake is loaded via `path:`.

Minimal local test commands:

```
# Test the agent only, without WhatsApp (agent inherits DEEPSEEK_* and DSH_*)
ACP_LIVE_CMD="dsh --profile acp --patch $PWD/dsh/manager.patch.yml" \
DEEPSEEK_API_KEY=... go test ./llm/acp -run TestLive -v

# Connect to WhatsApp
WA_API_KEY=... DEEPSEEK_API_KEY=... DSH_HOME=$PWD/.local/dsh \
WA_STATE=$PWD/.local/state.json AGENT_CWD=$PWD/.local/workspace \
AGENT_CMD="dsh --profile acp --patch '$PWD/dsh/manager.patch.yml'" \
AGENT_ENV="DEEPSEEK_API_KEY DSH_HOME" LOG_FORMAT=text go run ./cmd/waagent
```

## Platform Limits and Reliability

- **Creator-only chat**: incoming messages verify the sender by sending a read receipt (Meta only accepts receipts for the creator's messages and returns `403/131005` otherwise); non-creator messages are dropped immediately.
- **Rate limits**: each agent is limited to 12 sends, 12 receipts, and 15 polls per minute. The client uses sliding-window pacing to queue requests proactively and backs off according to `Retry-After` on HTTP 429.
- **One poller per key**: if another client polls the same key, Meta returns 409. The package pauses for 1 minute; after 3 conflicts in 10 minutes it stops that chat and returns `ErrPollConflict`. Create a separate agent for development.
- **No duplicate sends**: 429/503 definitely never delivered and are retried automatically. 500 or disconnects after writing have unknown outcome and are not retried (`IsAmbiguous`) to avoid duplicate messages.
- **At-least-once delivery**: the cursor and unprocessed messages are persisted atomically and acknowledged only after processing. On restart after a crash, unfinished messages are replayed (possibly producing one duplicate reply) and deduplicated by message ID.
- The platform does not support editing messages, buttons, or lists, so streaming output is not implemented.
- Agent chats are **not end-to-end encrypted**; messages pass through Meta. Do not send passwords or secrets through them.

## Proactive Push

```go
err := bridge.Send(ctx, "assistant", waagent.TextReply("Build complete ✅"))
```

Sends to the chat's current active session. Requires the creator to have sent at least one message to the agent first (otherwise returns `ErrCreatorUnknown`).

## Main Configuration (`Options`)

* `Store` (default: in-memory): `NewFileStore(path)` persists to JSON; implement your own `Store` for larger deployments.
* `Texts` (default: Chinese): command replies and prompts; empty fields fall back to defaults.
* `BatchWindow` (default: `1.5s`): merges rapid consecutive messages; negative values disable it.
* `ReplyTimeout` (default: 5 minutes): timeout for a single LLM call.
* `IdleTimeout` (default: disabled): duration of inactivity before starting a new context automatically (the container uses `WA_IDLE_TIMEOUT=6h`).
* `StartFrom` (default: `StartNew`): `StartBacklog` replays history retained by Meta on first start (up to 30 days).
* `DisableCommands` / `DisableTyping` / `DisableMarkdown` (default: `false`): disable the corresponding feature.
* `OnStatus` (default: `nil`): receives delivery statuses for sent messages.

## Deployment

There is a single image — the `waagent` + `dsh` image described above. It presets `AGENT_CMD` to run the `dsh` manager by default; add an empty `AGENT_CMD=` line in `.env` to switch to an OpenAI-compatible model configured with `LLM_*`.

Building:

* `make image`: local image `wa-agent:<version>`.
* `make image-multiarch IMAGE=ghcr.io/you/wa-agent`: `amd64` + `arm64` pushed to a registry (requires Docker buildx).
* `make oci`: `build/wa-agent-<version>.oci.tar` (OCI image layout), ready to push with `skopeo`, `crane`, or `podman`, or copy and load directly on a host.
* CI publishes automatically to `ghcr.io`; see "Container Image" above.

Running:

On the server you only need `compose.yaml` and `.env`. The image is pulled from `ghcr.io` at the latest stable release (`amd64`/`arm64` selected automatically):

```
cp .env.example .env   # fill in WA_API_KEY and DEEPSEEK_API_KEY
docker compose pull && docker compose up -d   # same command to upgrade
```

If the package is private, run `docker login ghcr.io -u <username>` first using a token with `read:packages`. For a locally built image: `make image && WA_IMAGE=wa-agent:latest docker compose up -d`.

Environment variables:

* `WA_API_KEY`: agent API key (single-chat mode).
* `WA_CONFIG`: path to multi-chat config file (format in `examples/multichat`).
* `AGENT_CMD` / `AGENT_ENV` / `AGENT_CWD` / `AGENT_INSTRUCTIONS` / `AGENT_ALLOW_TOOLS`: ACP agent settings; see "Connecting an ACP Agent".
* `LLM_BASE_URL` / `LLM_API_KEY` / `LLM_MODEL` / `LLM_VISION` / `LLM_SYSTEM_PROMPT`: OpenAI-compatible model settings.
* `WA_STATE`: state file path, default `/data/state.json`.
* `WA_LISTEN`: e.g. `:8088`, enables `GET /healthz` and `POST /notify`.
* `WA_NOTIFY_TOKEN`: when set, `/notify` requires `Authorization: Bearer <token>`.
* `WA_BASE_URL`: overrides the API base URL (for proxies or testing).
* `WA_IDLE_TIMEOUT` / `WA_REPLY_TIMEOUT` / `LLM_END_MARKER`: idle auto-reset, per-turn timeout, and end-of-conversation marker from the model.
* `LOG_LEVEL` / `LOG_FORMAT` / `TZ`: log level, `json`/`text`, and timezone.

Notes:
- **Run only one replica per API key** — an extra poller triggers 409. Do not scale horizontally, and do not share the same key between a dev machine and a server.
- Pass keys via environment variables or secrets only; never bake them into the image.
- Mount a volume on `/data`, or sessions, cursors, and unprocessed messages will be lost on restart.
- `compose.yaml` leaves `WA_LISTEN` disabled by default. To use `/healthz` or `/notify`, set it along with `WA_NOTIFY_TOKEN` and bind the port to `127.0.0.1` only.

## Testing

```
go test -race ./...
```

The tests use a fake `/agent/v1` server covering: sending and receiving text, dropping non-creator messages, image+text batching, text-only models receiving voice notices without downloading media, session commands and quoted-reply routing, long-text splitting and image replies, proactive push, crash replay, retries and ambiguous errors, error code classification, media upload/download and domain validation, rate-limit windows, and state persistence.

## Files

```
client.go     /agent/v1 client (polling, sending, receipts, media)
errors.go     error codes and classification
ratelimit.go  sliding-window rate limiter
types.go      wire data structures
bridge.go     polling, batching, sender verification, session routing, proactive push
content.go    inbound content conversion, outbound reply sending
commands.go   session commands
lifecycle.go  context ending, /stop, idle reset
store.go      Store interface, memory/file implementations
format.go     Markdown → WhatsApp, long-text splitting
texts.go      customizable UI strings
llm.go        LLM interface
llm/openai    OpenAI-compatible adapter
llm/acp       ACP agent adapter (dsh, claude-agent-acp, pi-acp)
cmd/waagent   deployable main binary (env vars / config file)
nix/          dev environment flake (Go, gopls, dsh, Node)
dsh/          manager profile (manager.patch.yml) and pinned dsh version for the image
Dockerfile, compose.yaml   waagent + dsh image and deployment
.crow/        Crow CI: test, build, and push images to ghcr.io
cosign.pub    image signing public key
```

## License

[MIT + NO CLAUDE License (`MITNC-1.0`)](https://github.com/the-shop/mitnc) (SPDX identifier: `LicenseRef-MITNC-1.0`) — see [`LICENSE`](LICENSE) (a copy is also placed at `/usr/share/doc/waagent/` inside the image). This is a **source-available** license, not strictly OSI-approved open source. Third-party components such as `dsh` retain their own licenses (`dsh` is MIT).
