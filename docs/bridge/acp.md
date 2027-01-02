# Generic ACP Bridge — Design Document

> **Status**: ✅ Active (with model/usage fix landed)
> **Scope**: `internal/bridge/acp/` — Agent Client Protocol通用 client端实现
> **适用**: 任何原生支持 ACP JSON-RPC 2.0 over stdio/PTY 的 CLI（opencode、cursor、copilot、mcode、grok）

---

## 1. 设计基线

### 1.1 职责划分原则

bridge 设计的**单一原则**：

> **ACP 协议与其常见 vendor 扩展能覆盖的一切，统一由 generic fallback 接管；只有 vendor 私有、非 ACP spec 的协议层定制才走 UpdateHandler / MethodHandler 扩展点。**

这避免了历史上"每个新 vendor 都要写 400 行 translator"的重复劳动 —— opencode 1.18.x 的实测 wire 表明，常见 vendor 扩展（`usage_update`、`session.status:idle`、`session_info_update` 等）已经在 ACP 协议约定的"vendor 扩展空间"内，没有 vendor-private 私有层。opencode 因此**不需要**装任何 UpdateHandler，直接走 generic 即可（参见 §2.3 反例规则）。

### 1.2 文件结构

```
internal/bridge/acp/
├── acp.go              # 包级常量（protocolVersion、clientName/version）+ Transport 接口
├── agent.go            # driver + 全部 generic fallback handler + deliver/emit
├── auth.go             # opt-in reactive authenticate 握手（WithAuthSelector）
├── config_option.go    # session/set_config_option（bridge 主动设置 session 配置）
├── rpc.go              # JSON-RPC 2.0 client（pending request 池 + 写锁）
├── starter.go          # acp.NewStarter + RunOnce
├── emit_contract_test.go   # deliver() / emitConnected() 阻塞语义回归测试
├── deliver_stamp_test.go   # deliver() 盖章 + 新 handler 测试
├── turn_text_test.go   # per-turn 原文累加器 + one-shot turn 集成测试
└── *_test.go           # 其它测试（handshake / parse / RFC decode 等）
```

### 1.3 与其他 bridge 的关系

```text
internal/bridge/
├── acp/           # ★ 本文档：通用 ACP client 端（JSON-RPC 2.0 over PTY）
├── claudecode/    # 自有 JSON-IO bridge（不走 ACP）
├── codex/         # 自有 app-server JSON-RPC bridge（不走 ACP；用 acp 是独立 SDK）
├── dsh/           # 自有 HTTP+SSE bridge
├── pi/            # 自有 pi --mode rpc bridge
├── opencode/      # 走 acp/ 的 CLI 包装层（spawn recipe）
├── cursor/        # 走 acp/ 的 CLI 包装层（spawn recipe）
├── copilot/       # 走 acp/ 的 CLI 包装层（spawn recipe）
├── grok/          # 走 acp/ 的 CLI 包装层（spawn recipe）
└── mcode/         # 走 acp/ 的 CLI 包装层（spawn recipe）
```

claudecode / codex / dsh / pi 是**独立的 transport 实现**，不走 acp bridge；opencode / cursor / copilot / mcode / grok 走 acp bridge 并在其包内提供 spawn recipe。

### 1.4 Handshake timeout

`handshake()` 按阶段各自计时（`internal/bridge/acp/agent.go`），父 ctx 仍可提前取消：

| 阶段 | 预算 | 覆盖什么 |
|---|---|---|
| `initialize` | 60s (`initializeTimeout`) | spawn + server boot + protocolVersion 握手。与 `session/new` 的预算同级；cursor-agent 的 Node 冷启动、opencode 在低配机器上的首启经常要 20–30s。 |
| `session/new` | 45s (`newSessionTimeout`) | ACP server 真正干活（opencode 内部 HTTP backend + loadDirectorySnapshot 等）。 |

超时错误带阶段名和预算，例如 `bridge/acp: initialize (timeout=60s): context deadline exceeded`。

### 1.5 Telemetry

acp bridge 自己不带 telemetry 策略——它是通用 transport，knob 归各个 CLI wrapper
（`opencode/` / `copilot/` / `cursor/` / `grok/`）所有，因为只有它们知道自己的 CLI 用什么开关：

| CLI wrapper | Knob | 位置 |
|---|---|---|
| opencode | `DO_NOT_TRACK=1` | child 环境 |
| copilot | `--disable-client-telemetry` | child argv（parent-level flag，在 `--acp --stdio` 之前） |
| cursor | — | cursor CLI 没有 telemetry 开关，bridge 不加任何东西 |
| grok | `DISABLE_TELEMETRY=1` | child 环境 |

`DO_NOT_TRACK` 是通用的 do-not-track 开关。opencode v2.0.12 本身没有 analytics endpoint
（binary 里找不到，源码树里也没有 analytics 模块），所以在 opencode 上这个 knob 目前是
best-effort：CLI 忽略它也不影响别的行为。

knob 只作用于 nightme spawn 的 child；用户把 `agent_telemetry: true` 写进
`~/.nightme/config.yaml`（或设 `NIGHTME_AGENT_TELEMETRY=1`）时所有 wrapper 都不再加 knob，
CLI 保持自己的默认行为。

---

## 2. 协议支持矩阵

### 2.1 Generic fallback 识别的 sessionUpdate kind

| `sessionUpdate` | Wire 字段 | 处理 | 出处 |
|---|---|---|---|
| `agent_message_chunk` | `content.text` | 缓冲到 textBuf；**滑动空闲** `flushDebounce`(1500ms)：每个 token 重置计时。静默后分别检查 text/thought，ready 的一侧独立 flush（互不阻塞）。真断句：≥160 rune + 中文 `。！？` / ASCII `.?!`+空白（排除 `e.g.`/`Mr.` 等缩写与 `session.idle_timeout`）；列表 `"4."` 不断。tool / turn-end / Close **立即** drain | ACP spec |
| `agent_thought_chunk` | `content.text` | 同 textBuf 规则，flush 时发 `EventAgentThinking`（正文不带前缀标记） | ACP spec |
| `tool_call` | `toolCallId / title / rawInput` | EventAgentToolStart | ACP spec |
| `tool_call_update` | `toolCallId / status / rawOutput` | EventAgentToolEnd | ACP spec |
| `message_chunk` | `content.text` | legacy，同 textBuf 规则 | legacy |
| `usage_update` | 见下表（两种 shape 都认）| stash 到 `d.lastUsage`；`model` 字段写 `d.model` | ACP spec + opencode vendor |
| `session.status` | `{status: "idle"}` | turn-end：flush buffer + EventAgentDone{Usage: lastUsage} | opencode turn-end signal |
| `session_info_update` | `model` 等 vendor 字段 | 写 `d.model` | vendor 扩展 |
| **default** | — | 忽略（不 flush 缓冲，避免 vendor 扩展插在 token 之间时打散回复） | 兜底 |

#### `usage_update` 的两种 wire shape

| 来源 | 字段 | 映射 |
|---|---|---|
| **opencode vendor** | `used` / `size` / `cost` | `used → InputTokens`，`size → ContextWindow + pct`，`cost → CostUSD` |
| **ACP spec** | `inputTokens` / `outputTokens` / `cacheReadInputTokens` / `cacheCreationInputTokens` / `totalTokens` / `costUSD` | 直接对应 agent.UsageInfo 同名字段 |

两者都解析；任一非零即写入 `d.lastUsage`（标准 shape 优先，因粒度更细）。All-zero payload 不清空已有 stash —— 防止 server 用零值做"stream end"标记时误清。

### 2.2 Generic fallback 识别的 JSON-RPC method

| method | 方向 | 处理 |
|---|---|---|
| `session/update` | A→C | 走 §2.1 表 |
| `session/request_permission` / `permission_request` | A→C | EventAgentPermission（option 的回传值与文案分开承载）|
| `message_chunk`（top-level） | A→C | legacy EventAgentText |
| `tool_start` / `tool_end` | A→C | legacy EventAgentTool{Start,End} |
| `session_end` | A→C | EventAgentDone{ExitCode:0} |
| `initialize` / `session/new` / `session/prompt` / `authenticate` | C→A echo | 忽略（PTY echo 兜底）|

`elicitation/create` 不在上表里：通用层不认这个 method，声明了 elicitation 能力的 bridge 自己装 `MethodHandler` 应答（见 §6.2）。

### 2.3 vendor-private → UpdateHandler / MethodHandler 扩展点

只有**vendor 私有协议**（ACP spec + 通用 vendor 扩展**之外**的）才走扩展点。例如：

- **cursor 的 `cursor/update_todos` JSON-RPC method** → 走 `SetMethodHandler()`
- **cursor 的 `cursor/create_plan` JSON-RPC method** → 同上
- 假设性的 vendor-private slash-command 通知 → 走 `SetUpdateHandler()`

**反例**（不应走扩展点）：
- opencode 的 `usage_update`（opencode 1.18.x wire 实测）→ 已在 §2.1 通用 fallback
- 任何 ACP spec 已定义或常见 vendor 扩展已覆盖的 kind → 走 fallback

扩展点 API：

```go
// UpdateHandler：vendor-private sessionUpdate kind
driver.SetUpdateHandler(opencodeSessionDecorator)

// MethodHandler：vendor-private JSON-RPC method
driver.SetMethodHandler(cursorMethodDecorator)

// FlushHandler：bridge-specific text buffer 兜底
driver.SetFlushHandler(myFlushHook)
```

**All-or-nothing 语义**：装了 UpdateHandler 就 100% 接管 sessionUpdate 流（防止双发）；装了 MethodHandler 仅接管**未识别的**method，已识别的（§2.2）继续走 fallback。

### 2.4 权限请求的 option 映射

`session/request_permission` 的每个 option 同时带两个字段：`optionId` 是回传值（点击后必须原样还给 agent），`name` 是给人看的文案。

| wire 字段 | 承载 | 用途 |
|---|---|---|
| `optionId` | `AgentPermissionRequest.OptionIDs[i]` | 点击回传值；`SendPermission` 把它写进 `{"outcome":{"outcome":"selected","optionId":…}}` |
| `name` | `AgentPermissionRequest.Options[i]` | 权限卡按钮上显示的文案 |

两者下标对齐。`name` 为空时回落到 `optionId`；`optionId` 为空时按钮的回传值等于文案。`OptionIDs` 为 nil 的 bridge（claudecode / codex / dsh / cursor / pi / omp）每个选项只有一条文案，回传值等于文案。

应答帧的形状不随映射改变：`{"outcome":{"outcome":"selected","optionId":<回传值>}}`。

回传值不在该请求的选项对应的答案里时（选项的 `optionId`，没有 id 的选项则是它的文案），`SendPermission` 仍然原样转发 —— 拒答会让 agent 一直挂起 —— 并记一条 warn。

### 2.5 挂起请求的载荷与"没人作答"

driver 的挂起队列带着请求的载荷：`PendingRequests()[i].Request` 是原始的 `AgentPermissionRequest` 快照（题目、选项、`OptionIDs`，`ResponseCh` 置 nil）。chat 层据此重建应答卡片 —— 卡片是挂起请求的投影，bridge 不知道卡片有没有送到。

`AgentPermissionRequest.Decline` 是这个请求"没人作答"时的应答编码器：线格式属于提出请求的那一侧，所以由 bridge 提供（mcode 的问卷给 `{"action":"decline"}`），通用 driver 只负责调用它。

`SendPermissionFor(key, "")` 表示"没人作答"：请求带 `Decline` 编码器就用它应答，没有就用 JSON-RPC error 作废该请求。空答案**不会**变成任何一个选项 —— 超时对审批是"取消"，不是"同意"。

`session/request_permission` 的审批自带 `Decline`，编码的是 ACP 自己的取消结果 `{"outcome":{"outcome":"cancelled"}}` —— agent 拿到的是一个被关掉的问题，而不是一个协议错误。

---

## 3. bridge-local 状态与 per-event 盖章

### 3.1 driver 状态字段

| 字段 | 来源 | 何时变化 | 用途 |
|---|---|---|---|
| `sessionID` | `session/new` 响应 | handshake + `New()` 时更新 | per-event 盖章 |
| `agentName` | NewStarter 注入 | 不可变 | per-event 盖章 |
| `workspace` | `cfg.Workspace` | 不可变 | per-event 盖章 |
| `model` | `usage_update.model` / `session_info_update.model` | vendor 报就更新 | per-event 盖章 |
| `lastUsage` | `usage_update` | 每个 turn 写入、turn-end 清零 | 落到 Done.Usage |
| `turnSettled` | local | turn-end set；**`SendBlocks` 顶部 reset** | 防止 turn-end 双发 |
| `turnText` | `agent_message_chunk` / `message_chunk` 的原文 | 每块追加；**`SendBlocks` 顶部 reset** | one-shot turn 的原样正文（见 §3.5） |

### 3.2 `deliver()` — 唯一 producer-side 发送路径

每次发送前盖：

```go
if ev.SessionID == "" { ev.SessionID = d.sessionID }
if ev.AgentName == "" { ev.AgentName = d.agentName }
if ev.Workspace == "" { ev.Workspace = d.workspace }
if ev.Model == ""    { ev.Model = d.model }
```

**已设不覆盖、空才填** —— caller 显式给的值（如 `flushBuffer` 已经塞了 `SessionID`）不会被覆盖。发送阻塞语义：通道满 → block；ctx.Done → drop；**没有 default: 分支**（`TestDeliver_NoInstantDrop` 锁定此契约）。

### 3.3 model 字段的并发安全

`d.model` 是**多写少读**状态：

- **写**：`handleUsageUpdate` / `handleSessionInfoUpdate` 在 readPump goroutine 上写
- **读**：`deliver()` 在任何 goroutine 上读（handshake、SendBlocks via `translatePromptResponse`、`flushBuffer`、`emitConnected` 都可能调）

读端最危险的路径是 `translatePromptResponse` —— 它在 SendBlocks goroutine 上跑（SendBlocks 调用 `d.rpc.request` 然后同步 `d.translatePromptResponse(result)`），同时 readPump 也在跑、可能在写 `d.model`。**没有 mutex 的话 race detector 会抓到 torn string read**（P1）。

修复：`modelMu sync.Mutex`。读端快速 path：

```go
d.modelMu.Lock()
ev.Model = d.model
d.modelMu.Unlock()
```

写端对称。Mutex 开销可以忽略 —— 写端每个 turn 只发生几次，读端虽然频繁但锁持续时间是纳秒级。

### 3.4 runtime 端的配合

`internal/runtime/handler.go` 已放开 SetModel 捕获条件：

```go
if ev.Model != "" {
    s.SetModel(ev.Model)
}
```

（之前只 `EventAgentReady && ev.Model != ""`，对 ACP 不够 —— wire 不在 handshake 报 model）

意味着 bridge 通过 `deliver()` 盖在后续 Text / Tool / Result 事件上的 Model 会被 runtime 写进 `s.Model()`，footer 跨整个 session 都能显示。ACP 之前 footer 全空的问题由此修复。

### 3.5 `turnText` — one-shot turn 的原样正文

`textBuf` 是**流式**缓冲：按句 flush，每个 flush 的块被 trim。共享的 one-shot drain
从事件流里拼回来的正文因此会丢掉块之间的空白 —— 落在 flush 边界上的段落空行就没了。
`/gtw pr` 的 PR body 正是按行解析的，于是正文被静默地改写。

bridge 手里有原文，所以它自己回答。driver 维护一份 per-turn 的累加器 `turnText`：
每个 `agent_message_chunk` / `message_chunk` 在写进 `textBuf` **之前**原样追加进去，
`SendBlocks` 顶部（和 `turnSettled` 一起）清零。

driver 实现 `agent.TurnText`（`TurnText() string`）这个可选能力，one-shot drain
优先取它；只有它为空时才回退到事件流拼出来的正文。ACP family 之外的其他 bridge
不实现这个能力 —— 它们的流式拼装本来就是无损的。

**装 `UpdateHandler` 的 bridge 要自己喂累加器**：内置 fallback 才是往
`turnText` 里追加的那一方；handler 接管整条 sessionUpdate 流之后，累加器就是空的，
one-shot drain 会回退到事件流拼装，段落空行可能丢。handler 自己发
`agent_message_chunk` / `message_chunk` 时，必须也往累加器里追加。

chat 通道看到的仍然是 trim 过的分句文本（一直如此），`RunResult.Text` 拿到的是
agent 的原样正文（首尾空白被 trim，内部空行保留）。

---

## 4. turn-end 信号的去重

ACP turn-end 有**多个**可能来源，bridge 必须去重：

| 来源 | 路径 | 触发条件 |
|---|---|---|
| `session/prompt` 同步响应 | `translatePromptResponse`（success / cancelled / max_tokens / refusal 各路径）| opencode 同步模式 |
| `session.status:{status:"idle"}` sessionUpdate | `handleSessionStatus` | opencode 流式 turn-end |

`turnSettled` 标志保证同 turn 内只发一次 `EventAgentDone`（含 error 路径，因为 cancelled/max_tokens/refusal 也 bump）。**首个信号 wins；handleSessionStatus 见到 turnSettled=true 时跳过**。

**关键：`turnSettled` 在每次 `SendBlocks` 顶部重置为 false**（在 busy-guard 之后、defer 之前）。如果忘了重置，多 turn 场景下第一个 turn 把它设为 true 后，第二个 turn 的两个 terminal 路径都会 silent skip `EventAgentDone` —— busy guard 永远不清，spinner 永远转（P0）。

成功路径发送 `EventAgentDone{Reason:"settled", Usage: usage}`；错误路径只发 `EventAgentError`（不附带 Done，匹配 pre-fix 行为）。

---

## 5. 设计约束 / 已知限制

### 5.1 Model

ACP 的 `session/new`、`session/load`、`session/resume` 响应都可以带 Session Config Options。当前模型取 `configOptions` 里 `id` 或 `category` 为 `model` 的选项（优先展示名）。Cursor 还会在同一响应里放非标准的 `models.currentModelId`，`configOptions` 没有模型项时用它兜底。

之后的变更走：

- `config_option_update`（ACP 标准，整表快照）
- `usage_update.model` / `session_info_update.model`（vendor 扩展）
- `session/set_config_option`（bridge 主动设置，见 §5.1.1）

`deliver()` 把 `d.model` 盖到后续每个事件上。handshake 响应里已经有模型时，`EventAgentReady.Model` 直接带上；没有则留空，runtime 的 `SetModel` 对空值 no-op，等后续事件再捕获。

有 `cfg.SessionID` 时 handshake 不发 `session/new`：agent 声明了 `sessionCapabilities.resume` 就走 `session/resume`，否则在声明了 `loadSession` 时走 `session/load`（回放的 `session/update` 不转发到聊天）。两者都没有，或调用失败，返回 `agent.ErrResumeUnhealthy`，不静默新开 session。

#### 5.1.1 `SetConfigOption` — bridge 主动设置 session 配置

`driver.SetConfigOption(id, value)` 发 `session/set_config_option`，参数名是 **`configId`**（`optionId` 会被 server 以 `-32602 Invalid params` 拒绝），返回值是 server 回的整份 config option 列表。回包里的 model 选项写回 `d.model`，因此 bridge 报告的是**实际生效**的模型。

option value 的格式是 `provider/model`，带 variant 时 variant 是最后一段路径（`provider/model/variant`）—— server 按这个格式解析，`#variant` 会被判成 "model not found"。

opencode bridge 用它在 session 打开后、`EventAgentReady` 之前，把**用户自己在 opencode 里配置的模型**放到 session 上（`internal/bridge/opencode/model.go`）：模型取自 `opencode debug config`，优先级由 opencode 决定，nightme 只转发、不挑选。

### 5.2 opencode 的 `used` 字段语义模糊

opencode `usage_update.used` 是**模型上下文累计用量**（不是单 turn 的 input tokens）。bridge 把它映射到 `agent.UsageInfo.InputTokens`，channel footer 会显示。**这是 best-effort 映射，不是精确语义**；更精确的实现要等 opencode 1.19+ 改 wire。

### 5.3 turn-end 双发的最坏情况

opencode 同时发 prompt 响应 + session.status:idle 时，`turnSettled` 保证只发一次。但若 server 实现有 bug 导致 cancelled 之后还发 status:idle，bridge 会 silently 丢弃 status:idle 的 Done（`turnSettled` 已 bump）—— 这是正确行为，因为 turn 已经以 Error 终态结束。

---

## 6. 扩展点 API 摘要

```go
// UpdateHandler：vendor-private sessionUpdate kind
type UpdateHandler func(view *SessionView, raw json.RawMessage) error
driver.SetUpdateHandler(h UpdateHandler) // nil = revert to fallback

// MethodHandler：vendor-private JSON-RPC method
type MethodHandler func(method string, params json.RawMessage,
    respond func(id json.RawMessage, result any, err error) bool) bool
driver.SetMethodHandler(h MethodHandler)

// FlushHandler：bridge-specific text buffer 兜底（turn-end 时调用）
type FlushHandler func(view *SessionView)
driver.SetFlushHandler(h FlushHandler)

// SessionView：通过 View() 拿到，只暴露 driver 的有限表面
type SessionView struct {
    Emit         func(ev agent.AgentEvent)
    AskUser      func(req *agent.AgentPermissionRequest,
                       encode func(answer string) (any, error)) bool
    SessionID    func() string
    AgentName    string
    Workspace    string
    FlushPending func()
}

// SetConfigOption：设置 session 的 config option（如 "model"），
// 返回 server 回的整份 option 列表
driver.SetConfigOption(id, value string) (json.RawMessage, error)

// StarterOpt：构造时的行为开关
acp.WithSessionIDHook(fn OnSessionID) StarterOpt
acp.WithCancelAsNotification() StarterOpt
acp.WithElicitation() StarterOpt
acp.WithAuthSelector(selector AuthMethodSelector) StarterOpt

// Starter：声明该 starter 会 announce 的能力集
starter.Capabilities() map[string]any
```

**Lifetime 约束**：`SetXxxHandler` 必须在 readPump 观察到第一个相关事件**之前**调用；调用之后改 handler 仍然 race-safe（atomic.Pointer），但事件已经 race 过了。建议在 `Starter.Start()` 返回后立即 set。

`SetConfigOption` 需要一个已存在的 session —— 最早可用的时机是 `OnSessionID` hook（`session/new` 之后、`EventAgentReady` 之前），也可以在 `Starter.Start()` 返回后调用。

### 6.1 cancel-as-notification opt-in

`Stop()` 默认把 `session/cancel` 作为 **request** 发出（有 `id`），并把 `-32601` 读作"这个 agent 早于 session/cancel"，回退到 SIGINT。

ACP spec 把 `session/cancel` 定义为 notification。有些 agent 严格按 spec 注册该方法，于是 request 形态的 cancel 只会得到一句"method not found"，而 SIGINT 在它们那里是"整个进程停止" —— `/stop` 会连带杀掉 session。

`WithCancelAsNotification()` 让 `Stop()` 改发 notification（帧里没有 `id`）：没有应答可等，也够不到 SIGINT 兜底。opt-in **默认关闭**，其他 agent 的 `Stop()` 行为不变。

用它的包装层：`internal/bridge/mcode`（mcode 把 `session/cancel` 注册为 notification）。

### 6.2 elicitation opt-in

`initialize` 的 `clientCapabilities` 里有一项 `elicitation`：

```json
{"clientCapabilities":{"fs":{...},"terminal":false,"elicitation":{"form":{}}}}
```

声明了 `elicitation.form` 的 agent 会改用 **elicitation/create** 通道发问卷：一次请求带全部字段（多选、自由文本、required 都在 `requestedSchema` 里）。没声明的 agent 走自己的降级通道（通常是每个字段一次权限请求）。

opt-in 是 **每个 bridge 自己决定** 的：

```go
acp.WithElicitation() StarterOpt
```

opt-in **默认关闭**，不打开的 bridge 的 `initialize` 负载与打开之前完全一致。打开它的 bridge 必须自己应答 `elicitation/create` —— 通用层不认识这个 method，它会落到 `SetMethodHandler` 装的那个 handler（见 §2.3），handler 答不了的请求要让 mcode 这类 agent 退回自己的降级通道（用 JSON-RPC error 应答，不是 decline）。

`Starter.Capabilities()` 返回该 starter 会声明的能力集，便于断言某个包装层有没有打开这个 opt-in。

用它的包装层：`internal/bridge/mcode`（mcode 的问卷走这条通道）。

### 6.3 reactive auth opt-in

某些 ACP agent（Grok CLI）在未认证或需要刷新凭据时，会让打开会话的请求
（`session/new` / `session/resume` / `session/load`）返回 auth-required 的 JSON-RPC
错误（`code == -32000` 或 message 不区分大小写包含 `authentication required`）。
默认握手不处理这个错误，原样返回；打开 `WithAuthSelector` 的 bridge 才会：

1. `initialize` 后保存服务端通告的 `authMethods` 与 `_meta.defaultAuthMethodId`（仅在选择器已配置时解析）。
2. 先按原超时发会话打开请求；收到 auth-required 且本次握手尚未认证时，调用选择器拿到 `methodId`。
3. 用 `newSessionTimeout`（45s）预算发 `authenticate {"methodId": "..."}`；成功后以全新超时重试原请求一次。
4. 每次握手最多发一次 `authenticate`；选择器报错直接返回（不发 `authenticate`），`authenticate`
   失败返回 `bridge/acp: authenticate <methodId>: ...` 并附带原来打开会话失败的原因，重试仍失败返回原方法的 `rpcPhaseError`。

`session/load` 的第一次失败尝试通过 `defer` 清除 `loadingSession`，重试时重新注册新的请求 id 并重新武装 replay 抑制，重放内容不会进入聊天层。未配置选择器的 ACP bridge 不解析认证字段、不发 `authenticate`，握手的负载与错误行为保持不变。

`New()`（运行中会话的 `/new` 重置）在配置了选择器时走同一套 reactive auth 流程，每个请求最多发一次
`authenticate`（不占用握手的认证预算）；未配置选择器时请求与错误形状保持原样。

`WithAuthSelector` 的 selector 由 bridge 自己提供：`internal/bridge/grok` 只选择非交互方法
（默认 `cached_token`，或环境已设置 `XAI_API_KEY` 时的 `xai.api_key`；浏览器/OIDC 方法不选）。

---

## 7. 迁移 / 未来工作

### 7.1 已完成（v0.x）

- ✅ generic fallback 接管 `usage_update` / `session.status` / `session_info_update` / `config_option_update`
- ✅ `session/new` / `session/load` / `session/resume` 的 `configOptions`（及 Cursor `models`）写入 `d.model`
- ✅ `cfg.SessionID`：声明了 `sessionCapabilities.resume` 走 `session/resume`，否则声明了 `loadSession` 走 `session/load`（历史回放不转发）；两者都没有或调用失败返回 `ErrResumeUnhealthy`
- ✅ `deliver()` 自动盖 SessionID / Model / AgentName / Workspace
- ✅ runtime `SetModel` 捕获条件放开
- ✅ `SetConfigOption`（`session/set_config_option`）：opencode bridge 把用户配置的模型转发到 session
- ✅ 27 个单元测试（`deliver_stamp_test.go`）

### 7.2 v2+ 留待 issue

- ACP image / file block（目前 `@<path>` 兜底）
- `/model` slash command（走 `session/set_config_option`）
- `available_commands_update` → runtime slash command 路由（等 slash-command-reactions 落地）
- `current_mode_update` / `config_option_update` 路由（等 opencode 1.19+ 稳定）
- `Plan` → `EventAgentTaskCreate/Update` 路由
- ACP spec v2 兼容（用 negotiated `protocolVersion` 分支）

---

## 8. Liveness probe

`driver.Ping` asks the agent for a method it does not implement:

```json
{"jsonrpc":"2.0","id":7,"method":"__nightme_probe__","params":{}}
```

The agent answers with a JSON-RPC error — that error IS the answer:

```json
{"jsonrpc":"2.0","id":7,"error":{"code":-32601,"message":"\"Method not found\": __nightme_probe__"}}
```

The probe answers the question "is the agent still responsive", and
only the absence of a reply means "not responding". An error response
means the agent received the request, dispatched it and replied.

The answer is resolved from the bridge's own pending-request map and
is not published as an event: the probe does not wait for the event
pipeline to deliver anything. The protocol loop that reads the answer
also reads the events, so a fully blocked event channel can still
delay it. The answer never reaches the model's context.

cursor, copilot, opencode, mcode, kiro and grok share this driver and inherit the
probe unchanged. Measured against the real CLIs:

| CLI | Probe answer | Round trip |
|---|---|---|
| `cursor-agent --force acp` | `-32601 "Method not found": __nightme_probe__` | 3 ms |
| `copilot --allow-all-tools --acp --stdio` | `-32601 "Method not found": __nightme_probe__` | 1 ms |
| `opencode acp` | `-32601 "Method not found": __nightme_probe__` | 1 ms |
| `mcode acp` | `-32601 "Method not found": __nightme_probe__` | 5 ms |

Tests: `internal/bridge/acp/ping_test.go` (fake agent over a pipe),
`internal/bridge/{copilot,opencode,cursor,mcode}/ping_real_unix_test.go`
and `internal/bridge/grok/grok_real_unix_test.go` (real CLIs, opt-in).

---

## 9. 投递失败的恢复

`session/prompt` 可以在 bridge 本身健康的情况下失败：agent 答得动控制通道，却把每一轮
prompt 都用同一个错误退回来。这种 bridge 永远不死，death → respawn 链路自己不会响。

判定只看一件事：**同一个 bridge 上连续同文案的失败次数**。错误文案每次都不同，说明是
消息本身有问题（bridge 没事）；文案每次都一样，说明这个 bridge 坏了。判定不依赖错误
文案本身，也不依赖任何 agent 专属的错误分类。

失败状态挂在 `AgentSession` 上（它知道 bridge 的代际），队列与调度归 `ChatSession`：

| 状态 | 含义 |
|---|---|
| `turnFailures` | 当前 bridge 上连续同文案的失败次数；错误文本不同则归一为一 |
| `turnFailureText` | 上一次失败的错误文本 |
| `retryDelay` / `retryNotBefore` | 投递退避间隔与下一次允许投递的时刻 |
| `episodeReplacements` | 当前失败 episode 内已替换的 bridge 数 |

一次成功的投递把计数与退避一起归零，失败 episode 随之结束。

**替换**：同一个 bridge 上攒够 3 次同文案失败就换掉它。换法是**只关 bridge 句柄**
（`agent.Agent.Close()`），不调 `AgentSession.Close()` —— 后者会置 `closedByUser`，从而
抑制 respawn。句柄关闭之后走既有的 readpump → `KindLifecycle{StatusExited}` →
`RestartFromDeath`（保留 `--resume`）链路，新 bridge 落地后 `ChatSession` 补一次 flush，
队列里的消息随之投给新 bridge。新 bridge 是新的一代，失败计数从零开始；退避**不**跟着
归零 —— episode 还在失败，归零会让替换以几秒一次的频率反复重生 bridge。

**退避**：投递失败后重投间隔依次是 1s、2s、4s、8s、16s、32s、60s，之后封顶在 60s。
退避到期前 `ChatSession.TryFlush` 跳过投递（原因码 `as_backoff`），到期后由 chat 层自己
再触发一次 flush —— 不需要用户再发消息。`/close`、`/new` 清空队列时退避状态一并清零。

**上限与告知**：一个失败 episode 最多替换 3 个 bridge；达到上限后不再替换，只继续退避。
episode 内第 2 次替换说明自动恢复没起作用，聊天里收到一条说明（英文 ASCII，写清 agent
反复失败、已经尝试重启、用户能做什么）；respawn 本身失败同样发一条。一个 episode 只发
一次，恢复之后重新计。

失败计数与替换状态在 `internal/agentsession`，退避与唤醒在 `internal/chatsession`。
