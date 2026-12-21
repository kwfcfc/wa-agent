# waagent

**中文** | [English](README.en.md)

把任意 LLM agent 接进 WhatsApp 的 Go 包，基于 Meta 的 **WhatsApp Agent
Platform**（`https://api.whatsapp.com/agent/v1`）。只依赖标准库，Go 1.22+。

```
手机 WhatsApp ──► Agent Platform ──GET /updates（长轮询）──► Bridge ──► 你的 LLM
             ◄──                ◄──POST /messages──────────        ◄── Reply
```

> 协议细节（端点、字段、错误码、限额）来自引用官方开发者手册 v1（2026-08-25）
> 的社区 SDK，我没能直接读到手册原文。上线前请对照[官方手册][manual]核对
> `types.go` 和 `errors.go` 里的常量。

[manual]:
https://www.whatsapp.com/developer/WhatsApp-Agent-Platform-Developer-Manual.pdf

## 快速开始

```sh
go get github.com/kwfcfc/wa-agent
```

导入路径是 `github.com/kwfcfc/wa-agent`，包名是 `waagent`；OpenAI 兼容适配器
和 ACP 适配器分别在 `.../llm/openai`、`.../llm/acp`。

1. WhatsApp → 设置 → Agents → 添加 agent，打开它的聊天 → 聊天信息 → API key，
   复制。
2. 实现 `waagent.LLM`，或直接用自带的 OpenAI 兼容适配器：

```go
llm := openai.New(openai.Config{
    BaseURL: "https://api.deepseek.com/v1", APIKey: os.Getenv("LLM_API_KEY"),
    Model: "deepseek-chat", SystemPrompt: "你是我的私人助理",
})
store, _ := waagent.NewFileStore("state.json")
b, _ := waagent.New(waagent.Options{LLM: llm, Store: store},
    waagent.ChatConfig{Name: "assistant", APIKey: os.Getenv("WA_API_KEY")})
b.Run(ctx)
```

自己接 LLM 只需要一个函数：

```go
waagent.LLMFunc(func(ctx context.Context,
    t *waagent.Turn) (*waagent.Reply, error) {
    // 用 (t.ChatID, t.SessionID) 作为你那边的会话/对话 ID
    answer := callMyAgent(t.ChatID+"/"+t.SessionID, t.Parts)
    return waagent.TextReply(answer), nil
})
```

示例程序：`examples/simple`（单个聊天）、`examples/multichat`（多个聊天 + 本地
`/notify` 主动推送接口）。

## 会话怎么映射到 WhatsApp 聊天框

这个平台里，**一个 agent = 一个 API key = 手机上一个独立聊天框**，每个 WhatsApp
账号最多 5 个，而且 agent 只能和创建它的人对话。所以包里有两层映射（左边是 LLM
侧，右边是 WhatsApp 侧）：

* **不同的 agent / 模型 / 人设** ↔ 不同的聊天框：每个 `ChatConfig` 一个 API
  key，可以各配一个 `LLM`。
* **同一个 agent 的多个会话窗口** ↔ 同一个聊天框里的多个会话：`/new` `/list`
  `/switch` `/rename` `/clear` `/stop` `/delete`。
* **回到某个旧会话** ↔ 长按“回复”bot 的某条旧消息：自动路由回写那条消息的会话，
  不改变当前会话（`SwitchOnQuote` 可改）。

- 每条发出的消息都会记下 `wamid → 会话`，所以引用回复能找到原会话。
- 聊天里有多个会话时，回复开头会带 `〔#2 工作〕` 标签（`Labels` 可关）。
- 传给 LLM 的 `Turn.SessionID` 是稳定 ID。如果你的后端有服务端会话（OpenAI
  conversations、Claude Agent SDK session 等），用它做映射键即可。
- `/clear` 和其它结束上下文的方式见下一节。
- `ChatConfig.ID` 默认是 API key 的哈希。如果会重新生成 key，请显式设置 ID，
  否则会话和游标会丢。

## 一轮对话的结束和重新开始

区分两件事：**一轮**（用户的一条或几条消息 → 一次回复）和**一段上下文**（同一个
会话里连续的历史）。

- **一轮的结束**：回复全部发出，并且消息被确认（ack）之后，这一轮才算结束。
  同一个聊天框里，各轮严格按顺序一个接一个处理。
- **停止正在生成的回复**：发 `/stop`。它在轮询时就会取消正在进行的那一轮（不用排
  在它后面）：模型请求被取消，还没发出的回复分段也不再发送，不会补发错误提示。
  适配器只在成功后才写历史，所以被停掉的这一轮不会留在上下文里。`/clear`
  也会先停掉正在生成的回复。
- **结束上下文、重新开始**：有四种触发方式，走同一套流程（每条前面是对应的
  `EndReason`）：
  - `clear`：用户发 `/clear`。
  - `delete`：用户发 `/delete` 删掉会话。
  - `model`：模型在回复里设置 `Reply.EndSession`（OpenAI 适配器可用
    `EndMarker`，比如让模型说完再见后写 `[[END]]`）。
  - `idle`：超过 `IdleTimeout` 没对话后又来新消息（回复前会提示“已经
    6 小时没有对话，已开始新的上下文”）。

流程是：先通知上游 LLM（实现 `SessionEnder` 能拿到原因，只实现 `SessionResetter`
也行），然后**一定换一个新的 SessionID**，会话编号和名字不变。
所以即使上游清空失败，下一轮也是空上下文；引用清空前的旧消息，
也不会把旧内容带回来。新上下文的第一轮 `Turn.FirstTurn = true`，
用服务端会话（OpenAI conversations、Dify `conversation_id`、Claude Agent SDK
session 等）的后端可以在这时新建一个会话，把 SessionID 映射过去。

`IdleTimeout` 不会影响引用回复，也不会影响刚用 `/switch` 切回去的旧会话。

## 支持的内容类型

收到的消息：

* text → `PartText`：以 `/` 开头的已知命令由包自己处理，未知的 `/xxx` 照常交给
  LLM。
* image / sticker → `PartImage` / `PartSticker`，带字节和 MIME：需 LLM 声明
  `Capabilities{Image: true}`。
* audio（含语音） → `PartAudio`，`Voice` 标记语音：需 `Audio: true`，
  否则变成“用户发送了一条语音”的文字说明。
* video → `PartVideo`：同上。
* document → `PartDocument`，带文件名：OpenAI 适配器会把文本类文件内联进提示。
* reaction → 默认忽略：`ForwardReactions` 打开后作为文字说明传入。
* 其它/未来类型 → 文字说明：原始 JSON 在 `InboundMessage.Raw`。

- LLM 不支持的媒体**不会下载**，只给模型一句说明，让它自然地回应。
- 1.5 秒内连发的多条消息（比如先发图、再打字）合并成一轮（`BatchWindow`）。
- 下载有大小上限（默认 16 MiB），只信任 Meta 的媒体域名，并校验 sha256；
  `DeleteInboundMedia` 可在下载后删除 Meta 上的副本。

发出的回复：

- 文本：Markdown 自动转 WhatsApp 格式（`**粗**`→`*粗*`、标题加粗、链接展开、
  去掉分隔线，代码块保持不变），超过 4000 字符按段落拆分，
  代码块跨段时自动闭合/重开。
- 媒体：`Part{Kind: PartImage, Data: ..., Text: "说明"}` 会先上传再发送。大于
  5 MB 或非 JPEG/PNG 的图片改用文件发送，非 WebP 贴纸降级为图片，说明超过
  1024 字符的部分另发文字。
- 第一条回复会引用用户的消息；回复期间每 20 秒刷新“正在输入”。

## 接入 ACP agent（以 dsh 为例）

`llm/acp` 把任何走 [Agent Client Protocol](https://agentclientprotocol.com)
stdio 的 agent 当作 LLM 用：dsh（`dsh --profile acp`）、claude-agent-acp、pi-acp
等。agent 自己管理 session、工具和上下文；bridge 每轮发一个 `session/prompt`，
只把这一轮 agent 的**最后一条消息**发回 WhatsApp，工具调用、
思考和工具之间的旁白都不会出现在聊天里。

- 一个 waagent 会话对应一个 agent session，映射存在 `AGENT_STATE`，重启后用
  `session/resume` 接回原来的 session。
- `/stop` 发 `session/cancel`；`/clear`、`/delete` 和闲置重置会 `session/close`
  旧 session，下一轮新建。
- ACP 没有 system prompt，`AGENT_INSTRUCTIONS` 会加在每个新 session 的第一条
  prompt 前面。
- agent 的权限请求默认**拒绝**；只有 agent 跑在沙箱（容器）里时才设
  `AGENT_ALLOW_TOOLS=1`。但这只管 agent 主动来问的操作：dsh 在自己的
  workspace-write 沙箱里跑 `bash` 根本不问（还能联网）。
  所以真正限制总管能做什么的是它的工具集，见下面的 `dsh/manager.patch.yml`。
- agent 进程**不继承** waagent 的环境：只拿到 `PATH`、`HOME`、语言、`TZ`、CA
  证书和代理变量（`acp.BaseEnv`），外加 `AGENT_ENV` 点名的变量，例如
  `AGENT_ENV="DEEPSEEK_API_KEY DSH_*"`。`WA_API_KEY` 永远不会进 agent。
- `AGENT_CMD` 按空格切分，带空格的参数用引号：`--patch '/my dir/x.yml'`。

### 总管 profile

`dsh/manager.patch.yml` 叠加在 dsh 自带的 `acp` profile
上（`dsh --profile acp --patch dsh/manager.patch.yml`），关掉 shell、文件、
后台任务、子 agent、workflow、goal、skill 和切换工作目录，只留 `web_search` 和
`web_fetch`，并把 persona 换成 WhatsApp 私人助理。效果（同一段对话，录下 dsh
发给模型的请求）：工具从 24 个降到 2 个，每次请求的工具定义从 19,787 字符降到
609，系统提示从 2,622 降到 626。

查看组合后的配置：
`dsh --profile acp --patch dsh/manager.patch.yml --dump-config`。

注意 `web_fetch` 能访问内网、回环和云元数据地址（dsh-web-fetch-http README
的已知限制），所以部署时总管容器所在的网络不能通到 broker、Vaultwarden
或元数据服务。

### 容器镜像

`Dockerfile` 打出 waagent + dsh 的镜像（`make image`，多架构
`make image-multiarch`，linux/amd64 和 linux/arm64），`compose.yaml`
是对应的部署文件。

- 基础镜像 `node:24-trixie-slim`（精确版本写在 `Dockerfile`），以 `node`
  用户（1000）运行，
  所有可写数据（bridge 状态、`DSH_HOME`、agent workspace）在 `/data`，
  根文件系统只读。
- dsh 版本由 `dsh/package.json` + `dsh/package-lock.json` 锁定，和开发环境里 nix
  的 dsh 保持同一版本（改版本后在 dev shell 里
  `npm install --package-lock-only --ignore-scripts`）。
- 裁剪：dsh 在 Linux 上完整安装是 903 MB。其中约 350 MB 是 57 份重复的 zod（dsh
  各包精确锁定 zod 4.4.3，npm 却把更新的 4.x 提到顶层），`overrides`
  统一后变成一份；再删掉只给网页版和语音用的 libreoffice-kit（145 MB）和
  sherpa-onnx，剩约 360 MB。不能用 `--omit=optional`：dsh
  启动必需的原生模块也是可选依赖。
- dsh 启动时用一个解析 V8 机器码的原生模块来加载 Node 内部模块，只认它认识的
  Node 构建（nixpkgs 的 Node 就不行）。镜像和 numtide 的 nix 包一样，
  把它换成普通 `require` 加 `--expose-internals`（见 `dsh/dsh.sh`），
  不依赖具体的 Node 二进制。
- 两个构建阶段都在构建机自己的架构上跑（npm 用 `--os/--cpu` 取目标平台的包，Go
  交叉编译），最终阶段只有 COPY，多架构构建不需要 QEMU。
- CI 是 Crow。代码仍在 GitHub，Crow
  通过它的 GitHub forge 接收 webhook 并构建：
  - 每次 push/PR 跑 gofmt、vet、`go test -race`；PR 额外试构建双架构镜像，
    不推送。push 到 main 不构建镜像。
  - 推送 `v*` 标签时发布 `ghcr.io/<所有者>/<仓库名>` 的 semver 镜像标签，附
    SBOM 和 cosign 签名，用 `cosign verify --key cosign.pub <image>` 验证。
    正式版（不含 `-` 预发布或 `+` 元数据）同时更新 `latest`，所以 `latest`
    跟随最新的正式版，而不是 main。由标签而非 GitHub release 触发：Crow 的
    GitHub webhook 不订阅 release 事件。
  - 镜像路径取自 Crow 的 `CI_REPO` 并转小写；`org.opencontainers.image.source`
    label 把包关联到仓库。
  - 镜像层用 zstd 最高档压缩：BuildKit 的 zstd 只分四档，
    `compression_level` 10 及以上相同；dsh 那一层 322 MB → 50 MB，gzip 是
    73 MB。
  - 镜像构建不用 Crow 的缓存：Crow 的缓存按保存它的 ref 隔离，只有标签
    构建镜像，新标签读不到上一个标签存的缓存。Go 测试的缓存由 main 的 push
    保存，标签和 PR 也能恢复。
  - 本地检查：
    ```
    jsonnet .crow/test-and-build.jsonnet
    docker run --rm -v "$PWD/.crow:/repo/.crow:ro" -w /repo \
      codefloe.com/crowci/crow-cli:v7.0 lint --strict .crow/
    ```

开发环境由 `nix/flake.nix` 提供：Go 来自 nixos-26.05，dsh 来自
[numtide/llm-agents.nix](https://github.com/numtide/llm-agents.nix)。
`direnv allow` 一次之后进入目录就会自动加载（或者 `nix develop path:./nix`）。
仓库是 SHA-256 git 对象格式，所以 flake 按 `path:` 加载。

本机最简单的测试：

```
# 只测 agent，不经过 WhatsApp（agent 继承 DEEPSEEK_* 和 DSH_*）
ACP_LIVE_CMD="dsh --profile acp --patch $PWD/dsh/manager.patch.yml" \
DEEPSEEK_API_KEY=... go test ./llm/acp -run TestLive -v

# 接上 WhatsApp
WA_API_KEY=... DEEPSEEK_API_KEY=... DSH_HOME=$PWD/.local/dsh \
WA_STATE=$PWD/.local/state.json AGENT_CWD=$PWD/.local/workspace \
AGENT_CMD="dsh --profile acp --patch '$PWD/dsh/manager.patch.yml'" \
AGENT_ENV="DEEPSEEK_API_KEY DSH_HOME" LOG_FORMAT=text go run ./cmd/waagent
```

## 平台限制和可靠性

- **只能和创建者聊天**：收到消息时用已读回执验证发送者（Meta
  只接受创建者消息的回执，否则返回 403/131005），不是创建者的消息直接丢弃。
- **限额**：每个 agent 每分钟 12 次发送、12 次回执、15 次轮询，
  客户端用滑动窗口提前排队，429 时按 `Retry-After` 退避。
- **一个 key 只能有一个轮询端**：另一处在轮询同一个 key 时 Meta 返回 409。
  包会暂停 1 分钟，10 分钟内 3 次就停止该聊天并返回 `ErrPollConflict`。
  开发时请另建一个 agent。
- **不重复发送**：429/503 一定没发出，会自动重试；500 或写出后断线结果未知，
  不重试（`IsAmbiguous`），避免重复消息。
- **至少送达一次**：游标和未处理消息一起原子保存，处理完才确认。
  进程崩溃后重启会重放未完成的消息（可能重复回复一次），并按消息 ID 去重。
- 平台不能编辑消息、没有按钮/列表，所以不做流式输出。
- agent 聊天**不是端到端加密**的，消息会经过 Meta。不要通过它传密码和密钥。

## 主动推送

```go
err := bridge.Send(ctx, "assistant", waagent.TextReply("构建完成 ✅"))
```

发到该聊天当前的会话。创建者至少给 agent 发过一条消息之后才能用（否则
`ErrCreatorUnknown`）。

## 主要配置（`Options`）

* `Store`（默认：内存）：`NewFileStore(path)` 持久化到 JSON；大规模请自己实现
  `Store`。
* `Texts`（默认：中文）：命令回复、提示语，空字段用默认值。
* `BatchWindow`（默认：1.5s）：合并连发消息，负数关闭。
* `ReplyTimeout`（默认：5 分钟）：单次 LLM 调用超时。
* `IdleTimeout`（默认：关闭）：多久没对话后自动开始新上下文（容器里用
  `WA_IDLE_TIMEOUT=6h`）。
* `StartFrom`（默认：`StartNew`）：`StartBacklog` 首次启动时重放 Meta
  保留的历史（最多 30 天）。
* `DisableCommands` / `DisableTyping` / `DisableMarkdown`（默认：false）：
  关闭对应功能。
* `OnStatus`（默认：nil）：接收已发消息的送达状态。

## 部署

只有一个镜像，就是上面的 waagent + dsh 镜像。镜像里预设了 `AGENT_CMD`，默认跑
dsh 总管；在 `.env` 里写一行 `AGENT_CMD=` 清空它，就改用 `LLM_*` 配置的 OpenAI
兼容模型。

构建：

* `make image`：本地镜像 `wa-agent:<版本>`。
* `make image-multiarch IMAGE=ghcr.io/you/wa-agent`：amd64 + arm64，
  推到仓库，需要 Docker buildx。
* `make oci`：`build/wa-agent-<版本>.oci.tar`（OCI 镜像布局），可以用
  skopeo、crane、podman 推送，或者直接拷到主机上加载。
* CI 会自动发布到 ghcr.io，见上面的“容器镜像”。

运行：

服务器上只需要 `compose.yaml` 和 `.env`，镜像从 ghcr.io 拉最新的正式版
（amd64/arm64 自动选）：

```
cp .env.example .env   # 填 WA_API_KEY 和 DEEPSEEK_API_KEY
docker compose pull && docker compose up -d   # 升级也是这一行
```

包是私有的话先 `docker login ghcr.io -u <用户名>`，密码用有 `read:packages` 的
token。本地构建的镜像：`make image && WA_IMAGE=wa-agent:latest docker compose up -d`。

环境变量：

* `WA_API_KEY`：agent 的 API key（单聊天模式）。
* `WA_CONFIG`：多聊天配置文件路径，格式见 `examples/multichat`。
* `AGENT_CMD` / `AGENT_ENV` / `AGENT_CWD` / `AGENT_INSTRUCTIONS` /
  `AGENT_ALLOW_TOOLS`：ACP agent，见“接入 ACP agent”。
* `LLM_BASE_URL` / `LLM_API_KEY` / `LLM_MODEL` / `LLM_VISION` /
  `LLM_SYSTEM_PROMPT`：OpenAI 兼容模型。
* `WA_STATE`：状态文件，默认 `/data/state.json`。
* `WA_LISTEN`：例如 `:8088`，开启 `GET /healthz` 和 `POST /notify`。
* `WA_NOTIFY_TOKEN`：设置后 `/notify` 需要 `Authorization: Bearer <token>`。
* `WA_BASE_URL`：覆盖 API 地址（代理或测试用）。
* `WA_IDLE_TIMEOUT` / `WA_REPLY_TIMEOUT` / `LLM_END_MARKER`：闲置自动重置；
  单轮最长时间；模型主动结束对话的标记。
* `LOG_LEVEL` / `LOG_FORMAT` / `TZ`：日志级别、`json`/`text`、时区。

注意：
- **每个 API key 只能跑一个副本**，多一个轮询端会触发 409。不要水平扩容，
  也不要让开发机和服务器同时用同一个 key。
- key 只通过环境变量或 secret 传入，不要写进镜像。
- `/data` 要挂卷，否则重启后会话、游标和未处理消息都会丢。
- compose 默认不开 `WA_LISTEN`。要用 `/healthz` 或 `/notify` 就设上它和
  `WA_NOTIFY_TOKEN`，端口只映射到 `127.0.0.1`。

## 测试

```
go test -race ./...
```

测试用一个模拟 `/agent/v1` 的假服务器，覆盖：收发文本、非创建者丢弃、
图片+文字合并、纯文本模型收到语音说明且不下载、会话命令和引用路由、
长文本拆分和图片回复、主动推送、崩溃后重放、重试与歧义错误、错误码分类、
媒体上传下载和域名校验、限流窗口、状态持久化。

## 文件

```
client.go     /agent/v1 客户端（轮询、发送、回执、媒体）
errors.go     错误码和分类
ratelimit.go  滑动窗口限流
types.go      线上数据结构
bridge.go     轮询、合并、发送者验证、会话路由、主动推送
content.go    入站内容转换、出站回复发送
commands.go   会话命令
lifecycle.go  结束上下文、/stop、闲置重置
store.go      Store 接口、内存/文件实现
format.go     Markdown → WhatsApp，长文本拆分
texts.go      可替换的提示语
llm.go        LLM 接口
llm/openai    OpenAI 兼容适配器
llm/acp       ACP agent 适配器（dsh、claude-agent-acp、pi-acp）
cmd/waagent   可部署的主程序（环境变量 / 配置文件）
nix/          开发环境 flake（Go、gopls、dsh、Node）
dsh/          总管 profile（manager.patch.yml）和镜像里的 dsh 锁定版本
Dockerfile, compose.yaml   waagent + dsh 镜像和部署
.crow/        Crow CI：测试、构建并推送镜像到 ghcr.io
cosign.pub    镜像签名公钥
```

## 许可证

[MIT + NO CLAUDE License (`MITNC-1.0`)](https://github.com/the-shop/mitnc)，SPDX 标识为 `LicenseRef-MITNC-1.0`，见 [`LICENSE`](LICENSE)；镜像里的副本在 `/usr/share/doc/waagent/`。这是一个 **source-available**（源代码可用）协议，并非完全符合 OSI 开源定义的协议。dsh 等第三方组件保留各自的许可证（dsh 为 MIT）。
