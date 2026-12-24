# MiniMax Code CLI Bridge — 集成方案

> **Status**: ✅ Active
> **Scope**: `internal/bridge/mcode/` — MiniMax Code CLI（npm 包 `@minimax-ai/code`，可执行文件 `mcode`）的 ACP 包装层
> **协议**: Agent Client Protocol over stdio（`mcode acp`）

---

## 1. 设计基线

### 1.1 传输选型

MiniMax Code CLI 原生支持 ACP：`mcode acp` 在 stdin/stdout 上跑 ACP server，stdout 只放协议消息，日志写 stderr。因此 nightme 侧的协议层**不需要新写** —— 直接复用 `internal/bridge/acp` 的通用 client 端，`internal/bridge/mcode` 只提供 spawn recipe 与两处 agent 特有的行为（见「实现方案」）。

`mcode acp` 的 argv 只有协议开关，没有权限开关：

```
$ mcode acp --help
Usage: mcode acp [options] [command]

Run MiniMax Code as an Agent Client Protocol server over stdio

Options:
  --system-prompt <text>              replace the main Agent identity prompt
  --system-prompt-file <path>         read the replacement main Agent identity prompt from a file
  --append-system-prompt <text>       append text after the main Agent identity prompt
  --append-system-prompt-file <path>  read the appended main Agent identity prompt from a file
  -h, --help                          display help for command

Commands:
  login [options]                     Sign in to use MiniMax Code Agent features
```

nightme **不使用** `--system-prompt*` / `--append-system-prompt*`：bridge 只做传输与权限，不替下游 agent 换 prompt。

### 1.2 与其他 bridge 的关系

```
internal/bridge/
├── acp/           # 通用 ACP client 端（JSON-RPC 2.0 over PTY）
├── mcode/         # ★ 本文档：MiniMax Code CLI 的 ACP 包装层（spawn recipe）
├── copilot/       # 走 acp/ 的 CLI 包装层（spawn recipe）
├── cursor/        # 走 acp/ 的 CLI 包装层（spawn recipe）
└── opencode/      # 走 acp/ 的 CLI 包装层（spawn recipe）
```

mcode 与 copilot / cursor / opencode 同属 acp 系：协议处理全部由 generic fallback 负责，包装层只提供 spawn recipe。

### 1.3 安装与版本约束

```bash
npm install -g @minimax-ai/code
```

| 项 | 值 |
|---|---|
| npm 包 | `@minimax-ai/code` |
| 可执行文件 | `mcode`（与 agent 名相同，无需 binary 映射） |
| Node | `>=22.19 <23 \|\| >=24 <27`（package.json `engines`） |
| 登录 | `mcode login`（用户侧前置条件，nightme 不做登录流程） |

`engines` 下限落在 Node 22.19 之后，CI 的 `node-version: '22'` 由 setup-node 解析到最新 22.x，满足该约束。

### 1.4 权限姿态

mcode 没有 spawn-time 的权限 flag（见「传输选型」）。唯一能在不改用户配置的前提下设权限模式的途径是协议层的 session config option：

```
session/set_config_option {sessionId, configId: "permissionMode", value: "bypassPermissions"}
```

该 option 是 **process 作用域**（server 在 `configOptions[]._meta["minimax-code/scope"]` 里标为 `process`），nightme **不写**用户的 `~/.minimax/`。

调用方通过 `agent.StartConfig.PermissionMode` 指定模式时以调用方为准（MiniMax Code 接受与 Claude Code 相同的三个值：`bypassPermissions` / `default` / `auto`）；调用方没指定时 bridge 用自己的姿态 —— 全权限，与其它 bridge 一致（Claude Code 拿 `--permission-mode bypassPermissions`，cursor 拿 `--force --trust`，copilot 拿 `--allow-all-tools`）。

---

## 2. mcode 侧实测的协议事实

以下是实现与测试的依据（`mcode` 0.8.8，裸 stdio 与 PTY 两种载体下结论一致）。

### 2.1 `initialize`

```json
{"jsonrpc":"2.0","id":1,"result":{
  "protocolVersion":1,
  "agentCapabilities":{
    "loadSession":true,
    "mcpCapabilities":{"http":true,"sse":true},
    "promptCapabilities":{"image":true,"audio":false,"embeddedContext":false},
    "sessionCapabilities":{"list":{},"fork":{},"resume":{},"close":{}}},
  "agentInfo":{"name":"minimax-code","title":"MiniMax Code","version":"0.8.8"},
  "_meta":{"minimax-code/extensions":{"version":1,
    "methods":["session/activate","mcode/session/activate","mcode/session/steer", "..."],
    "notifications":["mcode/session/current_session_update","mcode/session/queue_update",
                     "mcode/session/goal_update","mcode/session/delegation_update"]}}}}
```

`sessionCapabilities.resume` 存在 → 通用 bridge 的恢复路径走 `session/resume`；`loadSession` 存在 → `session/load` 是回落路径。

客户端未声明 `clientCapabilities.auth.terminal` 时，server 不返回 `authMethods`。

客户端声明 `clientCapabilities.elicitation.form` 时，mcode 的问卷走 `elicitation/create`；不声明则退化成权限请求（见 §2.4.1）。

### 2.2 `session/new`

```json
{"jsonrpc":"2.0","id":2,"result":{
  "sessionId":"mvs_ce297e970061468296b53ae8494fb621",
  "modes":{"currentModeId":"default","availableModes":[{"id":"default",...},{"id":"plan",...}]},
  "models":{"currentModelId":"minimax/MiniMax-M4","availableModels":[...]},
  "configOptions":[
    {"type":"select","id":"permissionMode","category":"_permission",
     "currentValue":"bypassPermissions",
     "options":[{"value":"default","name":"Ask"},{"value":"auto","name":"Auto"},
                {"value":"bypassPermissions","name":"Full access"}],
     "_meta":{"minimax-code/scope":"process"}},
    {"type":"select","id":"model","category":"model","currentValue":"minimax/MiniMax-M4", "..."},
    {"type":"select","id":"thinkingEffort","category":"thought_level","currentValue":"high", "..."}]}}
```

`additionalDirectories` 不支持：带上它会得到 `-32602 Invalid params: Additional directories are not supported by MiniMax Code ACP.`。`cwd` 传空串时 server 会接受（沿用子进程的 cwd），因此 nightme 自己要求 workspace 非空 —— 免得子进程落在 daemon 恰好所在的目录里。

### 2.3 `session/resume`

响应**不含 `sessionId`**（只有 `modes` / `models` / `configOptions`），也不回放历史。通用 bridge 的 `bindSession` 用请求里带的 id 兜底，所以恢复路径拿到的 session id 是对的。

`cwd` 必须与该 session 持久化时的 workspace 一致，否则 server 回 `-32602 Invalid params: Requested cwd does not match the persisted session workspace: …`。

### 2.4 权限请求

`session/request_permission` 的 options 固定为三项：

```json
[{"optionId":"allow-once","name":"Allow once","kind":"allow_once"},
 {"optionId":"allow-always","name":"Always allow","kind":"allow_always"},
 {"optionId":"deny","name":"Deny","kind":"reject_once"}]
```

`optionId` 是回传值，`name` 是文案：权限卡的按钮显示 `name`，点击回传 `optionId`。

nightme 的应答体 `{"outcome":{"outcome":"selected","optionId":…}}` 与 mcode 匹配。

`permissionMode` 为 `default` 时，workspace 内的 `write` 与安全的 `bash` **不发**权限请求；外网 `curl` 这类风险操作才发。

#### 2.4.1 问卷的两条通道

mcode 的问卷（`ask_user_question`）走哪条通道，由客户端在 `initialize` 里声明的 `clientCapabilities.elicitation.form` 决定。

**通道一：elicitation（nightme 走这条）**

客户端声明了 `elicitation.form` 时，mcode 发一次 `elicitation/create`：

```json
{"jsonrpc":"2.0","id":9,"method":"elicitation/create",
 "params":{"mode":"form","sessionId":"mvs_…","message":"MiniMax Code needs your input",
  "requestedSchema":{"type":"object","properties":{
    "<stepId>":{"type":"string","title":"<问句>","description":"<步骤说明>",
      "oneOf":[{"const":"<optionId>","title":"<选项文案>","description":"<选项说明>"}]},
    "<stepId>__other":{"type":"string","title":"<问句> — Other","description":"<自由输入提示>"},
    "<multiStepId>":{"type":"array","title":"<问句>","items":{"anyOf":[{"const":"<optionId>","title":"<选项文案>"}]}}},
   "required":["<stepId>"]}}}
```

- 每个**步骤**（step）对应 `properties` 里的一个属性，属性名就是步骤 id。
- 单选步骤的属性带 `oneOf`，多选步骤的属性是 `array`、选项在 `items.anyOf` 里，没有选项的纯自由文本步骤只有一个字符串属性。
- 允许自由输入的步骤多出一个 `<stepId>__other` 属性（名字与步骤 id 冲突时 mcode 追加 `_`）。属性名以 `_` 结尾的那些变体（`<stepId>__other_`）是同一个约定的产物。
- `required` 只列**必答且没有自由输入属性**的步骤。
- `message` 是问卷的标题，问句文本在每个属性的 `title` 里。

应答：

```json
{"action":"accept","content":{"<stepId>":"<optionId>","<multiStepId>":["<optionId>"],"<stepId>__other":"<自由文本>"}}
{"action":"decline"}
```

`content` 的值只放 **option id（`const`）**，不放选项文案 —— mcode 侧按 id 匹配，文案重名不会失配。单选步骤的值是字符串，多选步骤的值是字符串数组，自由文本放在该步骤的 `<stepId>__other` 属性里；没有其它属性的纯自由文本步骤，自由文本就是该步骤自己的值。

`action: "decline"` 与残缺的 `accept` 的区别很重要：必答步骤缺答案时 mcode 的问卷校验会失败，整份问卷被 dismiss，**不会**退回权限通道。decline 是明确的拒绝，语义上比半份答案干净。

**挂起请求按 id 应答**：bridge 把每个未应答的请求（`elicitation/create` 与 `session/request_permission`）连同它的 JSON-RPC id 记在挂起队列里，请求 id 的原文加 `acp:` 前缀是该请求的 key。卡片的 `RequestID` 是 `acp:<asID>:<nonce>:<key>`：key 只在一条 bridge 连接内唯一，而各 channel 按 `RequestID` 索引在飞的卡片、chat 层也要知道是哪条 AgentSession 持有这个请求，所以卡片 id 带上 AgentSession 与一个每卡唯一的 nonce，key 原样放在最后一段。点击把 `RequestID` 原样带回，chat 层据此找到那条 AgentSession，`SendPermissionFor(requestID, answer)` 只应答这一条，其余条目保持原有顺序；队列里没有这条时返回 `agent.ErrNoPendingRequest`，队列不变、不写任何帧。没有 JSON-RPC id 的 legacy 权限请求没有 key，卡片用合成的 `perm:<chatID>:<nonce>`，点击沿用 FIFO（应答队首）。

**点击命中已失效的请求**：nightme 在聊天里提示用户"这份问卷已不再等待作答"，并把"问卷原文（问句与选项文案）+ 我的选择"作为一条普通用户消息入队转给 agent —— 答案不丢，agent 也看得懂自己在问什么。转发消息走正常入队路径（`QueueUserMessage` + `TryFlush`），不进 driver。

**四个清理点**：`/stop`（driver `Stop`）、`/new`（driver `New`）、driver `Close`、prompt 响应 `stopReason == "cancelled"`。清理 = 丢弃全部挂起条目，**不**写任何应答帧。`/stop` 只在 cancel 被接受之后清理（notification 发出、request 应答、或 SIGINT 兜底成功）：cancel 没落地时 turn 与它挂起的请求都还活着，那些点击必须继续应答自己的请求。正常 `end_turn` 不清理：mcode 的 `ask_user` 会立刻返回 tool result（`waiting_for_user`），问卷可以跨 turn 存活。

**超时自愈**：chat 层每 30 秒读一次 driver 的 `PendingRequests()`。driver 的挂起队列带着载荷（题目与选项），所以卡住时 chat 层能**重发那张应答卡片**：内容与原卡一致，`RequestID` 仍是 `acp:<asID>:<nonce>:<key>`，点击照样按 key 应答原来那条挂起请求。重发由 chat 自己的 goroutine 发出，不经过 agent 事件投递路径，所以原卡没送达也能补上；同一请求最多重发一张。

某条挂起超过 `session.pending_request_timeout_min`（默认 5 分钟，env `NIGHTME_SESSION_PENDING_REQUEST_TIMEOUT_MIN`）时重发；挂起满 **2 倍阈值**（默认 10 分钟）仍无人作答，chat 层给 bridge 发一个**空答案**（`SendPermissionFor(key, "")`），表示"没人作答"：driver 用请求自带的 decline 编码器应答，mcode 收到 `{"action":"decline"}`，问卷就此结束，agent 不再无限期 park。空答案**不会**被当成任何一个选项 —— 超时对审批是"取消"，不是"同意"。重发的卡片自带一个阈值的作答窗口：watcher 第一次看到这条请求时它可能已经挂了很久，卡片不会和降级同时发出去（那样卡片到用户手里就已经是废卡）。

driver 侧没有载荷的挂起请求走 chat 级的确认卡（`RequestID` 前缀 `heal:`，选项 `Restart session` / `Not now`），同一请求最多两张。确认卡的点击由 chat 层认领，**不进入 driver 的挂起队列**。点 `Restart session` 先确认 bridge 的挂起队列里确实还有这条请求（卡片是上一轮轮询发的，题目可能已经答完），然后只关闭该 AgentSession 的 bridge 句柄（不调用 `as.Close()`，那会置 `closedByUser` 并阻止 respawn），由既有的 readpump → `KindLifecycle{StatusExited}` → `RestartFromDeath`（保留 `--resume`）链路重启会话；重启完成后 chat 层补一次 `TryFlush` —— 旧桥将死时那次 flush 写进的是一个正在死的进程，补的那次才让积压消息进到新桥。点 `Not now` 则不再发卡。

**bridge 活着、每轮投递却都失败**：bridge 的进程活着、控制通道正常（`Ping` 有应答），但每一轮 `session/prompt` 都以同一个错误失败。stall 探测盯的是 turn 的进展，看不到这种故障 —— 它测的是"agent 还在不在干活"，不是"这一轮送进去的东西被不被接受"。投递失败由另一条契约兜底（见 `docs/bridge/acp.md` 的投递失败恢复）：同一个 bridge 上连续同文案的失败攒到 3 次就换掉这个 bridge，投递重投按 1s、2s、4s、8s、16s、32s、60s 退避。

**通道二：权限（回落路径）**

`elicitation/create` 本身抛异常（bridge 答不了、答成 error）时，mcode 退回权限通道：

- option id 前缀：单步问卷是 `questionnaire:<requestId>:`，多步问卷是 `questionnaire:<requestId>:<stepId>:`
- 每个选项：`optionId` = 前缀 + 选项自身的 id，`name` = 选项文案
- 末尾追加一个取消项：`optionId` = 前缀 + `cancel`，`name` 在该步允许自由输入时是 `Reply in chat instead`，否则是 `Cancel`
- `toolCall.title` 是问句文本，params 里没有 `action`

权限通道只能处理**单步、单选、不带自由输入**的问卷：其余步骤在 mcode 侧被标记为 skipped，多选步骤或没有选项的步骤会让整份问卷被放弃。这种请求在 nightme 侧仍然是权限卡（标题 `Waiting for approval`）：权限通道每步只能回一个 optionId，问句卡的自由输入与批量应答在权限通道上回传不了。

### 2.5 `session/cancel`

| 形态 | 结果 |
|---|---|
| notification（无 `id`） | 当前 prompt 以 `stopReason: "cancelled"` 收尾；同一 session 后续 prompt 正常 |
| request（有 `id`） | server 回 `-32601 "Method not found": session/cancel`，cancel 不生效 —— turn 继续跑完。turn 还没结束时再发一条 prompt，会被 server 拒掉：`-32602 Invalid params: A prompt is already active for this session.` |

`SIGINT` / `SIGTERM` / `SIGHUP` 在 mcode 上是"整个 ACP 进程停止"，因此**不能**作为 cancel 的兜底。

### 2.6 usage

usage 只出现在 `session/prompt` 的响应里（mcode 不发 `usage_update`）：

```json
{"stopReason":"end_turn","usage":{"totalTokens":19001,"inputTokens":16077,"outputTokens":20,"cachedReadTokens":2904}}
```

`cachedReadTokens` 不是 ACP spec 的 `cacheReadInputTokens`，通用层不映射这一项。

### 2.7 stderr 与进程模型

mcode 把 console 重定向到 stderr，协议只走 stdout。实测 pipes 与 PTY（80x24，stdin/stdout/stderr 同一 tty）两种方式下 stderr 均为 0 字节，PTY 流中无非 JSON 行 —— 通用 bridge 的 readPump 对非 JSON 行是跳过的。

一个 mcode ACP 进程只接受一个 client 连接，与 nightme 每 session 一进程的模型一致。

---

## 3. 实现方案

### 3.1 文件结构

```
internal/bridge/mcode/
├── mcode.go        # 包注释、DefaultACPArgs、cLog
├── permission.go   # 全权限注入（session/set_config_option）
├── elicitation.go  # 问卷通道（elicitation/create → 问题卡 → 应答）
├── starter.go      # Starter（Info / Detect / Init / Command / Start / RunOnce / Review）
├── starter_test.go
├── permission_test.go
├── elicitation_test.go
└── mcode_real_unix_test.go  # opt-in 真实二进制探针（NIGHTME_REAL_MCODE=1）
```

### 3.2 `starter.go` — Starter 表面

与其它 ACP 包装层一致：`Info` / `Detect` / `Init` / `Command` / `Start` / `RunOnce` / `Review`。

- `Info()` 报 `agent.ModeACP`、`Command == "mcode"`、`Args == ["acp"]`、**空 env**（bridge 不注入任何环境变量）。
- `Init(command)` 覆盖可执行文件路径（供 `cfg.Agents` 的路径覆盖使用），`Init("")` 恢复默认命令。
- `Start` 在 `cfg.Workspace` 为空时直接返回错误，不发起 spawn —— nightme 的 CWD 就是 project，缺了它子进程会落在 daemon 恰好所在的目录里。`cfg.PermissionMode` 透传给权限注入（见「权限姿态」）。
- `RunOnce` 用 `agent.RunSession`，`Review` 用 `agent.ReviewDispatch`：prompt 走协议管道，不经 argv。

### 3.3 `permission.go` — 全权限注入

注入挂在 `acp.WithSessionIDHook` 上，落在 `session/new` / `session/load` / `session/resume` 三条路径之后、第一个 prompt 之前：

```go
func (s *Starter) acpStarter(permissionMode string) *acp.Starter {
	return acp.NewStarter(s.name, s.command, s.args, nil, 0, 0,
		acp.WithSessionIDHook(func(d *acp.DriverHandle, _ string) error {
			return injectPermissionMode(d, permissionMode)
		}),
		acp.WithCancelAsNotification(),
		acp.WithElicitation(),
	)
}
```

hook 的实现只依赖一个窄接口，所以可以脱离真实 agent 做单元测试：

```go
type configOptionSetter interface {
	SetConfigOption(id, value string) (json.RawMessage, error)
}
```

**注入失败是软失败**：`SetConfigOption` 报错时记一条 bridge 日志并返回 nil，session 照常启动。此时退回用户自己的 `permissionMode` —— 风险操作变成聊天里的权限卡片；无人值守的一次性 turn 由通用 `RunSession` 的 `OptionIDs[0] = allow-once` 自动放行。这与 opencode 的 `applyConfiguredModel` 是同一条策略。

注入的值是调用方指定的模式，没有指定就是 `bypassPermissions`（bridge 自己的姿态）。server 拒绝一个它不认识的模式时同样走软失败：session 留在用户自己的模式上，不会因此升级成全权限。

### 3.4 `/stop` — cancel as notification

mcode 把 `session/cancel` 注册为 notification。通用 acp 层的 `Stop()` 默认发 **request**，并把 `-32601` 读作"这个 agent 早于 session/cancel"，回退到 SIGINT —— 而 mcode 的 SIGINT 是整进程停止，`/stop` 会连带杀掉 session。

因此 acp 层加了一个**显式 opt-in**：

```go
// internal/bridge/acp/starter.go
func WithCancelAsNotification() StarterOpt {
	return func(s *Starter) { s.cancelAsNotification = true }
}
```

打开后 `Stop()` 走 `rpc.notify("session/cancel", {sessionId})`：帧里没有 `id` 字段，没有应答可等，也够不到 SIGINT 兜底。

opt-in 默认关闭 —— cursor / opencode / copilot 的 `Stop()` 行为**不变**。

### 3.5 `elicitation.go` — 问卷通道

bridge 在 `initialize` 里声明 `elicitation.form`（`acp.WithElicitation()`），并在 `Start` 之后装上 `MethodHandler`（与 cursor 的 `attachMethodHandler` 同款）：

```go
drv, ok := a.Driver().(*acp.DriverHandle)
if !ok { … }
drv.SetMethodHandler(NewMethodHandler(drv.View()))
```

handler 认领两个 method：`elicitation/create`（应答）与 `elicitation/complete`（通知，无 `id`，不应答）。其余 method 交回通用 acp 层。

**schema → 问题卡**：`requestedSchema.properties` 的每个属性（除自由输入伴随属性外）映射成一个 `agent.AgentPermissionQuestion`：

| schema | 问题卡 |
|---|---|
| 属性名 | `ID` |
| `title` | `Question`（schema 不带 header，`Header` 留空）|
| `oneOf`（单选）/ `items.anyOf`（多选）的 `title` | `Options`（文案）|
| 同一项的 `const` | 应答里回传的值（不显示给用户）|
| `type == "array"` | `Multi` |
| 属性名出现在 `required` 里 | `Required` |

问题顺序 = 属性在 JSON 里的出现顺序。自由输入伴随属性（`<stepId>__other`，名字被占用时 mcode 追加 `_`）不算独立问题，它是它那一步的伴随字段 —— 名字以 schema 里实际出现的为准，bridge 不自己拼。区分伴随属性与同名步骤靠三条规则：带选项的属性永远是步骤（mcode 的伴随属性是纯字符串）；被别的属性以它为前缀的属性永远是步骤（mcode 只以步骤 id 给伴随属性命名）；一个步骤名下有多个候选时，取**下划线最多**的那个（mcode 是在名字被占用时追加 `_`），其余是 id 恰好以 `__other` 结尾的步骤。

卡片本身：`Tool: "AskUserQuestion"`、`Kind: question`、`Action` = 请求的 `message`、`Options` = 第一题的选项文案。

**挂起请求与应答**：`askUser` 把在飞的 `elicitation/create` 请求连同它的 JSON-RPC id 记进通用 acp 层的挂起队列，并把这个 id（加 `acp:` 前缀）写进事件的 `AgentPermissionRequest.RequestID`，卡片原样带上。点击回来时走 `SendPermissionFor(requestID, answer)`：按 id 找到那一条、只应答它、其余条目保持顺序；队列里没有这条时返回 `agent.ErrNoPendingRequest` 且不写任何帧，chat 层据此提示用户并把答案作为普通消息转发（见「挂起请求按 id 应答」）。`SendPermission`（FIFO）保留给没有 id 的 legacy 请求与升级前渲染的旧卡片。无人值守的一次性 turn 也按事件里的 `RequestID` 应答。

**应答编码**：答案有两种形态。

- **批量**（聊天通道的多题向导发的 `nm-q:` 载荷）：逐题取值，选项文案映射回 option id，自由文本写进该题的伴随属性。没作答的题不进 `content`。
- **单值**：无人值守的一次性 turn 由通用 `RunSession` 自动放行，回传的是卡片第一题的第一个选项 —— 这意味着"每题取第一个选项"，因为 elicitation 的 schema 不带 `recommended` 标记，schema 顺序里的第一个选项是唯一可用的默认值。回传的若是别的选项文案，就答它所属的那一题。

**必答步骤缺答案 → decline**：残缺的 accept 会被 mcode 的问卷校验拒绝并 dismiss 整份问卷，且**不会**退回权限通道；decline 是明确的拒绝。

**答不了 → JSON-RPC error**：`mode` 不是 `form`、params 解析失败、`properties` 为空、拿不到问题卡，这四种情况用 error 应答 —— error 让 mcode 退回权限通道（与声明能力之前的行为一致），decline 则会直接结束 turn。

**挂起队列的清理点**：`/stop`（`Stop`）、`/new`（`New`）、`Close`、prompt 响应 `stopReason == "cancelled"` 四个点丢弃全部挂起条目，不写任何应答帧；正常 `end_turn` 不清理。

---

## 4. 差异清单（与通用 ACP 层的差异）

| 项 | 通用 ACP 层 | mcode |
|---|---|---|
| `session/cancel` | request（有 `id`），回 `-32601` 时回退 SIGINT | **notification**（无 `id`）；request 形态完全无效。mcode 走 opt-in 的 notify |
| SIGINT 语义 | 兜底手段 | **整个 ACP 进程停止**，不能作为 cancel 兜底 |
| 权限模式 | 无（由各 CLI 的 spawn flag 承担） | `session/set_config_option{configId: "permissionMode", value: …}`，process 作用域；默认全权限（调用方指定则从之），注入失败软降级 |
| 恢复 | `session/resume`（优先）/ `session/load`（回落） | 走 `session/resume`，**不回放历史**，响应**无 `sessionId`**（通用层用请求 id 兜底） |
| usage | `usage_update` 或 prompt 响应；`cacheReadInputTokens` | **只在 prompt 响应里**；字段名不同，`cachedReadTokens` **不被映射** |
| vendor 扩展 | 走 generic fallback | `initialize._meta["minimax-code/extensions"]` 里广告的 `mcode/session/*` 方法与通知、以及 mcode 自己发的 `available_commands_update` sessionUpdate，都被**安全忽略**（未知的 sessionUpdate kind 走 fallback 的 default 分支，未知的 JSON-RPC method 回一句 -32601） |
| 问卷（elicitation） | 通用层不认这个 method | bridge 声明 `elicitation.form` 并装 `MethodHandler` 应答 `elicitation/create`：一次请求带全部步骤，映射成一张问题卡；答不了时用 JSON-RPC error 让 mcode 退回权限通道 |
| stop 时的挂起权限请求 | 丢弃挂起条目，不写应答帧 | 同样**不应答**。实测：挂起的权限请求不答、只发 cancel notification，prompt 一样以 `cancelled` 收尾，同一 session 的下一条 prompt 正常；nightme 本地同时清空挂起队列，`/stop` 之后点旧卡片会走「答案转发」而不是应答 |
| 进程模型 | — | **一进程一连接**（与 nightme 每 session 一进程一致） |
| Node | — | `>=22.19 <23 \|\| >=24 <27` |

---

## 5. 注册与配置

### 5.1 注册代码

```go
// cmd/nightme/agents.go
agent.Builtins.Register(mcode.NewStarter("mcode", "mcode", mcode.DefaultACPArgs))
```

注册在列表**末尾** —— 注册顺序即 primary-agent 自动探测的优先级链。

### 5.2 `nightme config` 的 Agents 表

```
#  NAME      BRIDGE    COMMAND       ARGS
1  claude    json-io   claude
2  codex     json-io   codex
3  dsh       json-io   dsh
4  opencode  acp       opencode      acp
5  cursor    acp       cursor-agent  --force --trust --sandbox disabled --approve-mcps acp
6  pi        json-io   pi            --mode rpc --approve --no-themes --offline
7  copilot   acp       copilot       --allow-all-tools --acp --stdio
8  omp       json-io   omp           --mode rpc --approval-mode yolo
9  mcode     acp       mcode         acp
```

### 5.3 用户配置覆盖

```yaml
agents:
  - name: mcode
    bridge: mcode
    command: /opt/minimax/bin/mcode   # 绝对路径
```

`bridge` 由 nightme 从 `name` 自动填好，用户不需要写。

### 5.4 登录

`mcode login`（或 `mcode acp login --region cn|global`）是用户侧前置条件。未登录时 `session/new` 回：

```
-32000 Authentication required: Run `mcode login` and try again.
```

bridge 原样转述到聊天，不做登录流程 —— 与 copilot 同一先例。

---

## 6. 边界情况与错误处理

| 场景 | 行为 |
|---|---|
| `session/set_config_option` 失败（选项不存在、`-32602` 等） | 记一条 bridge 日志，session 照常启动；退回用户自己的 `permissionMode` |
| 未登录 | `session/new` 的 `-32000 Authentication required: Run \`mcode login\` and try again.` 由 `Start` 原样转述 |
| nightme 重启 / session 重生后恢复 | 通用 bridge 优先 `session/resume`；mcode 声明了 `loadSession`，resume 失败可回落 `session/load`；两者都失败返回 `agent.ErrResumeUnhealthy`，不静默新开 session |
| resume 时 cwd 与持久化 session 的 workspace 不一致 | mcode 回 `-32602 Invalid params: Requested cwd does not match the persisted session workspace: …`，bridge 归为 `ErrResumeUnhealthy` 上抛 |
| 有活跃 prompt 时再发 prompt | 通用 bridge 的 `ErrTurnBusy` 守卫拦截；mcode 侧的 `-32602 A prompt is already active for this session.` 不应被触发 |
| `/stop` 时有挂起的权限请求 | 只发 `session/cancel` notification，不应答该权限请求；prompt 以 `cancelled` 收尾，session 可继续；本地挂起队列同时清空 |
| `/stop` 之后用户点击旧的权限卡片 | 挂起队列已清空，按 id 找不到这条请求：聊天里提示用户，并把「问卷原文 + 我的选择」作为普通消息转发给 agent |
| 无活跃 turn 时发 cancel | 无害；`Stop()` 在 `sessionID` 为空时仍是 no-op |
| mcode 不再认 `session/cancel` 时 | `/stop` 在本地仍显示成功（`/stop` 先本地 `EndPrompt`），但 agent 侧 turn 会继续跑完；这是接受的代价，不加超时探测 |
| mcode 在 PTY 下往 stderr 写日志 | 通用 readPump 跳过非 JSON 行 |
| 问卷的 `mode` 不是 `form` / params 解析失败 / `properties` 为空 / 拿不到问题卡 | 用 JSON-RPC error 应答，mcode 退回权限通道；权限通道处理不了多选步骤时整份问卷被放弃（与声明能力之前的行为一致，不会更差）|
| 问卷的必答步骤缺答案 | 应答 `{"action":"decline"}`，不送残缺的 accept |
| 用户跳过非必答步骤 | 该题不进 `content` |
| 无人值守的一次性 turn 遇到问卷 | 每题取第一个选项；必答步骤既无选项也无自由文本时 decline |
| 问卷挂起时 `/stop` | 与挂起的权限请求一致：不应答该 elicitation 请求，本地丢弃这条挂起条目，mcode 侧的 cancellationSignal 会 dismiss 问卷 |

---

## 7. 测试

| 测试 | 位置 | 说明 |
|---|---|---|
| Starter 表面 | `internal/bridge/mcode/starter_test.go` | Info / Detect / Init / Command / Start 需要 workspace |
| 权限注入 | `internal/bridge/mcode/permission_test.go` | 用 fake setter 覆盖成功与软失败两条路径 |
| 问卷通道 | `internal/bridge/mcode/elicitation_test.go` | schema → 问题卡的映射、应答编码（多选 / 自由文本 / 跳过 / decline）、无人值守的默认应答、四种回落条件 |
| elicitation opt-in | `internal/bridge/acp/elicitation_test.go` | `initialize` 帧带 / 不带 `elicitation.form`；`elicitation/create` 落到 `MethodHandler` |
| cancel-as-notification | `internal/bridge/acp/cancel_notify_test.go` | 帧无 `id`、立即返回、不触发 `transport.Signal`；默认路径仍是 request |
| hook 时序 | `internal/bridge/acp/cancel_notify_test.go` | hook 在 `session/new` 之后、任何 `session/prompt` 之前 |
| 真实二进制 | `internal/bridge/mcode/mcode_real_unix_test.go` | opt-in（`NIGHTME_REAL_MCODE=1`）：liveness probe + 裸 stdio 握手探针 |

真实二进制探针在 mcode 未登录时 skip（提示 `mcode login`），未设 `NIGHTME_REAL_MCODE` 或 `mcode` 不在 PATH 时同样 skip。
