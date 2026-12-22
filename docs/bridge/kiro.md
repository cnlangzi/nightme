# Kiro CLI Bridge — 集成方案

> **Status**: ✅ Active
> **Scope**: `internal/bridge/kiro/` — AWS Kiro CLI（可执行文件 `kiro-cli`）的 ACP 包装层
> **协议**: Agent Client Protocol over stdio（`kiro-cli acp --agent-engine v3`）

---

## 1. 设计基线

### 1.1 传输选型

Kiro CLI 带一个 `acp` 子命令，在 stdin/stdout 上跑 ACP server：

```
$ kiro-cli acp --help
Start Agent Client Protocol (ACP) agent

Usage: kiro-cli acp [OPTIONS]

Options:
      --agent <AGENT>              v2 engine only
      --model <MODEL>              v2 engine only
      --effort <EFFORT>            v2 engine only
  -a, --trust-all-tools            v2 engine only
      --trust-tools <TOOL_NAMES>   v2 engine only
      --agent-engine <ENGINE>      "v2" 或 "v3"（"v1" 跑 v2）
      --auth-method <METHOD>       "cli"（默认，读 CLI 凭证库）或 "client"
      --workspace-trust <TRUST>    "trusted" 或 "untrusted"（v3 engine only）
      --login                      交互式登录后退出
  -v, --verbose...
```

v3 引擎的 wire 符合 ACP spec，因此 nightme 侧的协议层**不需要新写** —— 直接复用 `internal/bridge/acp` 的通用 client 端，`internal/bridge/kiro` 只提供 spawn recipe 与 agent 特有的行为（见「实现方案」）。

nightme **只传** `--agent-engine v3`：

- 不传时 kiro 自己决定引擎：给了 v2-only flag 就落到 v2，而 v2 的 wire 是 `_kiro.dev/*` 私有方法，不是 ACP。
- v2-only flag（`--trust-all-tools` / `--trust-tools` / `--agent` / `--model` / `--effort`）与 `--agent-engine v3` 互斥，CLI 直接拒启：

```
error: the following arguments are not supported with --agent-engine=v3: --trust-all-tools
```

### 1.2 与其他 bridge 的关系

```
internal/bridge/
├── acp/           # 通用 ACP client 端（JSON-RPC 2.0 over PTY）
├── kiro/          # ★ 本文档：Kiro CLI 的 ACP 包装层（spawn recipe）
├── copilot/       # 走 acp/ 的 CLI 包装层（spawn recipe）
├── cursor/        # 走 acp/ 的 CLI 包装层（spawn recipe）
├── mcode/         # 走 acp/ 的 CLI 包装层（spawn recipe）
└── opencode/      # 走 acp/ 的 CLI 包装层（spawn recipe）
```

kiro 与 copilot / cursor / mcode / opencode 同属 acp 系：协议处理全部由 generic fallback 负责，包装层只提供 spawn recipe 与自身特有的行为。

### 1.3 安装与版本约束

| 项 | 值 |
|---|---|
| 安装 | `curl -fsSL https://download.crew.kiro.dev/cli.sh \| bash`（厂商安装脚本，见 [kiro.dev/docs/cli/installation](https://kiro.dev/docs/cli/installation/)） |
| 可执行文件 | `kiro-cli`（agent 名为 `kiro`，与 `cursor` → `cursor-agent` 同款命名惯例） |
| 实测版本 | 3.13.0 |
| 登录 | `kiro-cli login`（用户侧前置条件，nightme 不做登录流程） |

### 1.4 权限姿态

v3 引擎在 ACP 这条路上**没有**自动放行开关：`--trust-all-tools` 与 v3 互斥，CLI 直接拒启。审批是否发出由 session 配置项 `autopilot` 决定：

| 值 | 行为 |
|---|---|
| `on` | Agent 直接执行工具，不询问 |
| `off` | 文件改动前询问，走 `session/request_permission` |

bridge 在 session 打开后发 `session/set_config_option`，把 `autopilot` 写成 `on`。这与 mcode 把 `permissionMode` 写成 `bypassPermissions` 同型：协议请求，不写用户的 `~/.kiro/`。写入失败是软失败：session 落到用户自己的姿态上，agent 仍会问权限；无人值守的一次性路径由共享 drain 应答第一个 option。

---

## 2. kiro 侧实测的协议事实

以下是实现与测试的依据（`kiro-cli` 3.13.0，裸 stdio 抓的 wire）。

### 2.1 `initialize`

```json
{"jsonrpc":"2.0","id":1,"result":{
  "protocolVersion":1,
  "agentCapabilities":{
    "loadSession":true,
    "promptCapabilities":{"image":true,"embeddedContext":true},
    "mcpCapabilities":{"http":true,"sse":true},
    "sessionCapabilities":{"list":{},"close":{},"delete":{},"fork":{"_meta":{"kiro":{"messageId":true}}}}},
  "authMethods":[{"id":"aws-builder-id","name":"AWS Builder ID"},
                 {"id":"aws-iam-identity-center","name":"AWS IAM Identity Center"}]}}
```

`sessionCapabilities` 里**没有** `resume`，只有 `list` / `close` / `delete` / `fork` → 通用 bridge 的恢复路径落到 `session/load`。

未登录时能力集缩水：`loadSession:false`、`promptCapabilities` 全 false、`authMethods` 变成 `[{"id":"kiro-login","name":"Kiro Login"}]`。握手本身仍然成功。

`agentCapabilities._meta.kiro` 里有一长串 `_kiro/*` 扩展方法名（`_kiro/memory/*`、`_kiro/codeReview/*`、`_kiro/workflow/*` …），kiro 自己会发其中若干个作为**通知**。

### 2.2 `session/new`

```json
{"jsonrpc":"2.0","id":2,"result":{
  "sessionId":"sess_d6cf3010-f498-4242-a670-4e02ec0f0ad8",
  "modes":{"availableModes":[{"id":"vibe","name":"Default"},
                             {"id":"spec","name":"Spec"},
                             {"id":"quick-spec","name":"Quick Spec"},
                             {"id":"bug-fix","name":"Bug Fix"},
                             {"id":"plan","name":"Plan"},
                             {"id":"autonomous","name":"Autonomous"},
                             {"id":"semantic_reviewer","name":"semantic_reviewer"}],
            "currentModeId":"vibe"},
  "configOptions":[
    {"type":"select","id":"mode","name":"Mode","category":"mode","currentValue":"vibe","options":[...]},
    {"type":"select","id":"model","name":"Model","category":"model","currentValue":"auto",
     "options":[{"value":"auto","name":"auto","_meta":{"kiro":{"rateMultiplier":1,"rateUnit":"Credit"}}},
                {"value":"claude-sonnet-4.5", ...},
                {"value":"claude-haiku-4.5", ...},
                {"value":"deepseek-3.2", ...},
                {"value":"minimax-m2.5", ...},
                {"value":"minimax-m2.1", ...},
                {"value":"glm-5", ...},
                {"value":"qwen3-coder-next", ...}]},
    {"type":"select","id":"autopilot","name":"Autopilot","currentValue":"on", ...},
    {"type":"select","id":"contentCollection","name":"Content Collection","currentValue":"enabled", ...}]}}
```

model 选项不一定出现在 `session/new` 的 `configOptions` 里，也可能随后由 `config_option_update` 帧补上。通用 driver 两条路都收，所以聊天 footer 的模型名可能晚一点出现。

模型的计价单位是 **Credit**（每个模型选项带 `_meta.kiro.rateUnit: "Credit"` 与 `rateMultiplier`），不是 token。

### 2.3 `session/prompt`

请求与通用 bridge 发出的完全一致：

```json
{"jsonrpc":"2.0","id":3,"method":"session/prompt",
 "params":{"sessionId":"sess_…","prompt":[{"type":"text","text":"…"}]}}
```

响应同步到达，形状是 ACP spec 的：

```json
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
```

### 2.4 `session/update`

观察到的 kind：

| kind | 内容 |
|---|---|
| `agent_message_chunk` | 助手正文 |
| `tool_call` / `tool_call_update` | 工具调用与结果 |
| `config_option_update` | 完整的 configOptions 列表（含 model） |
| `session_info_update` | 标题、focus、`_meta.kiro` 里的 contextUsage / turn 边界 / credits |
| `available_commands_update` | kiro 的 slash 命令列表（`general-task-execution` 等） |

全部命中通用 fallback。`available_commands_update` 走 fallback 的 default 分支被忽略（不打散回复缓冲）。

kiro 还发大量 `_kiro/*` 通知（`_kiro/mcp/status`、`_kiro/memory/syncStatus`、`_kiro/tools/didChange`、`_kiro/sessions/changed` …）。它们**没有 `id`**，通用 driver 的 default 分支只对带 `id` 的帧回错误，因此被静默忽略。

### 2.5 `session/request_permission`

```json
{"jsonrpc":"2.0","id":2,"method":"session/request_permission",
 "params":{"sessionId":"sess_…",
           "toolCall":{"toolCallId":"tooluse_0pAw…","status":"pending","title":"Write File"},
           "options":[{"optionId":"accept","name":"Allow","kind":"allow_once"},
                      {"optionId":"always-accept","name":"Always allow","kind":"allow_always"},
                      {"optionId":"reject","name":"Deny","kind":"reject_once"},
                      {"optionId":"always-reject","name":"Always deny","kind":"reject_always"}],
           "_meta":{"kiro":{"toolId":"fs_write","consent":{"capability":"fs_write","resource":"…"},
                           "askKind":"tool_call_approval"}}}}
```

`optionId` 是回传值，`name` 是文案：权限卡的按钮显示 `name`，点击回传 `optionId`。通用 acp 层的 optionId/name 映射直接可用（见 `docs/bridge/acp.md` 的「权限请求的 option 映射」）。

nightme 的应答体 `{"outcome":{"outcome":"selected","optionId":…}}` 与 kiro 匹配。

点 "Always allow" 时信任决定由 **kiro 自己**写进 `~/.kiro/settings/permissions.yaml`，不是 nightme 写。session 处于 `autopilot=on` 时这一帧不会出现。

### 2.6 `session/resume`

kiro 没有这个方法：

```
{"code":-32601,"message":"\"Method not found\": session/resume","data":{"method":"session/resume"}}
```

### 2.7 `session/load`

可用，且是 kiro 唯一的恢复路径。历史回放帧（`user_message_chunk` + 上一轮 assistant 正文）**全部排在 load 响应之前**到达，`_meta.kiro.replay` 标为 `true`。

通用 driver 的 `loadingSession` 抑制机制正是"发请求前置位、收到 load 响应才解位"，因此回放被完整吃掉，聊天层看不到重复消息。跨进程 load 后模型上下文完整保留。

### 2.8 `session/cancel`

| 形态 | 结果 |
|---|---|
| request（有 `id`） | server 回 `-32603 Internal error`：`[PersistenceClassification] Ext method "session/cancel" has no persistence classification. Add it to KnownExtMethod in persistence-classification.ts.` |
| notification（无 `id`） | 无错误帧；回合以 `stopReason: "cancelled"` 收尾 |

注意 request 形态的回错码是 **-32603**，不是 -32601。通用 driver 的 SIGINT 兜底只认 -32601，所以默认路径不会兜底，而是把 wire 错误当成 "stop failed" 抛给聊天层。详见「`/stop` — cancel as notification」。

### 2.9 DSML —— 模型侧的工具调用标记

deepseek 系模型把工具调用编码成 DSML 语法，kiro **原样转发成一个 `agent_message_chunk`**。实测形态恒为「合法散文 + `\n\n` + 标记」：

```
I'll create the file `probe.txt` with the word "x" inside it.\n\n<｜DSML｜function_calls
```

标记里的竖线是 **U+FF5C FULLWIDTH VERTICAL LINE（｜）**，不是 ASCII `|`。`strings` 扫 kiro 二进制找不到 `DSML` 串（`grep -c DSML` = 0），确认是模型侧产出，不是 CLI 生成。

正文是**流式**分块到达的，标记落在最后一块：

```
chunk 0: "I'll create the"
chunk 1: " file `probe.txt` with the word \"x\" inside it.\n\n<｜DSML｜function_calls"
```

kiro 随后把工具调用作为标准 `tool_call` sessionUpdate 发出来，DSML 的 body 不再出现在正文里。

### 2.10 usage

kiro 不发 `usage_update`。用量在 `session_info_update` 的 `_meta.kiro` 里：

```json
{"sessionUpdate":"session_info_update","_meta":{"kiro":{"promptTurnSummaries":[{"unit":"credit","unitPlural":"credits","usage":0.0214}]}}}
```

计费单位是 credit，通用层不把它映射成 token 数 —— 聊天 footer 只显示 model。

### 2.11 进程模型与 stderr

一个 kiro ACP 进程接受一个 client 连接，与 nightme 每 session 一进程的模型一致。

### 2.12 `session/set_config_option`

通用 acp 层已实现该调用：参数是 `{sessionId, configId, value}`（server 对 `optionId` 回 -32602 Invalid params），单次往返超时 15s，响应带着刷新后的 `configOptions` 列表。

kiro 的 full access 写入是：

```json
{"jsonrpc":"2.0","id":3,"method":"session/set_config_option",
 "params":{"sessionId":"sess_…","configId":"autopilot","value":"on"}}
```

---

## 3. 实现方案

### 3.1 文件结构

```
internal/bridge/kiro/
├── kiro.go        # 包注释、DefaultACPArgs、DSML 过滤器
├── permission.go  # autopilot=on 的 full access 写入
├── starter.go     # Starter（Info / Detect / Init / Command / Start / RunOnce / Review）
├── kiro_test.go   # DSML 过滤器的单元测试
├── permission_test.go  # autopilot=on 写入、软失败、回读校验
├── starter_test.go
├── fake_server_unix_test.go   # fake ACP server 行为测试
└── kiro_real_unix_test.go     # opt-in 真实二进制探针（NIGHTME_REAL_KIRO=1）
```

### 3.2 `starter.go` — Starter 表面

与其它 ACP 包装层一致：`Info` / `Detect` / `Init` / `Command` / `Start` / `RunOnce` / `Review`。

- `Info()` 报 `agent.ModeACP`、`Command == "kiro-cli"`、`Args == ["acp", "--agent-engine", "v3"]`、**空 env**（bridge 不注入任何环境变量）。
- `Init(command)` 覆盖可执行文件路径（供 `cfg.Agents` 的路径覆盖使用），`Init("")` 恢复默认命令。
- `Start` 在 `cfg.Workspace` 为空时直接返回错误，不发起 spawn —— nightme 的 CWD 就是 project，缺了它子进程会落在 daemon 恰好所在的目录里。
- `RunOnce` 用 `agent.RunSession`，`Review` 用 `agent.ReviewDispatch`：prompt 走协议管道，不经 argv。

### 3.3 `/stop` — cancel as notification

通用 acp 层的 `Stop()` 默认发 **request**，并把 `-32601` 读作"这个 agent 早于 session/cancel"，回退到 SIGINT。kiro 的 request 形态回的是 -32603，兜底路径走不到，于是 `/stop` 报 "stop failed"，回合继续跑。

因此 kiro 走通用 acp 层已有的**显式 opt-in**：

```go
func (s *Starter) acpStarter() *acp.Starter {
	return acp.NewStarter(s.name, s.command, s.args, nil, 0, 0,
		acp.WithCancelAsNotification(),
	)
}
```

打开后 `Stop()` 走 `rpc.notify("session/cancel", {sessionId})`：帧里没有 `id` 字段，没有应答可等，也够不到 SIGINT 兜底。kiro 收到后回合以 `cancelled` 收尾。

opt-in 默认关闭 —— cursor / opencode / copilot / mcode 的 `Stop()` 行为**不变**。

### 3.4 DSML 过滤器

DSML 是**模型侧**产出的正文杂质（kiro 二进制里没有这个串），必须在它进入 reply 缓冲与 per-turn 累加器之前剥掉；而把 kiro 的模型语法知识放进通用层会污染其它 bridge。因此通用 acp 层加了一个窄扩展点：

```go
// internal/bridge/acp/text_filter.go
type TextFilter func(text string) (keep string, ok bool)

func (d *driver) SetTextFilter(f TextFilter)
```

过滤器跑在 `handleSessionUpdate` 的 `agent_message_chunk` 与 `message_chunk` 两个分支里，位置在 `appendTurnText` 与 `appendAndMaybeFlush` **之前**。`agent_thought_chunk`（思维流）不过滤。

kiro 包用通用 acp 层已有的 session hook 装过滤器 —— session 打开后、`EventAgentReady` 之前：

```go
func (s *Starter) acpStarter() *acp.Starter {
	return acp.NewStarter(s.name, s.command, s.args, nil, 0, 0,
		acp.WithCancelAsNotification(),
		acp.WithSessionIDHook(func(d *acp.DriverHandle, _ string) error {
			d.SetTextFilter(newDSMLFilter().filter)
			return applyFullAccess(d)
		}),
	)
}
```

装 filter 的时机安全 —— 第一个 `agent_message_chunk` 只可能出现在第一次 prompt 之后，而 prompt 一定晚于 session 打开。session 被重开（`session/load`）时装的是一个**全新**的过滤器实例，上一个 session 留下的状态不会跟过来。

过滤规则：

1. 在 chunk 文本里找**第一个** `<｜DSML｜` 出现位置
2. 保留该位置**之前**的文本作为 `keep`
3. 若 `strings.TrimSpace(keep) == ""`，整块丢弃（返回 `ok=false`）

**标记被 chunk 边界切开的情况**：server 自己决定在哪切 chunk，标记可能跨在两块的接缝上 —— 那样任何一块都不含完整标记，整块标记都会漏进聊天。过滤器因此把结尾处**可能是标记前缀**的片段扣下来（`<`、`<｜`、`<｜D` …），下一块到达时与它拼起来再判一次。扣下的片段若最终不是标记，就随下一块一起送达（晚一块，不丢）。

前缀按**整字符**比对：chunk 的正文是 JSON 字符串，永远是合法 UTF-8，切口不会落在全角竖线的三个字节中间。

过滤器按会话工作，不跨块记忆状态以外的任何东西。

### 3.5 full access — `autopilot=on`

session hook 在装过滤器之后调用 `applyFullAccess`：发 `session/set_config_option`，`configId="autopilot"`、`value="on"`。hook 在 `bindSession` 里触发，覆盖 `session/new`、`session/load`、`session/resume`，因此 `Start`、`RunOnce`、`Review` 都在第一个 prompt 之前拿到这个姿态。session 被 load 重开时写入再执行一次。

写入成功后从返回的刷新列表读回 `autopilot` 的 `currentValue`；不是 `on` 就记一条 warn。写入被 server 拒绝或写不进去时记一条 warn 并继续，session 落到用户自己的姿态上。

---

## 4. 差异清单（与通用 ACP 层的差异）

| 项 | 通用 ACP 层 | kiro |
|---|---|---|
| `session/cancel` | request（有 `id`），回 `-32601` 时回退 SIGINT | **notification**（无 `id`）；request 形态回 `-32603`。kiro 走 opt-in 的 notify |
| 恢复 | `session/resume`（优先）/ `session/load`（回落） | 只有 `session/load`（`session/resume` 回 -32601）；load 会回放历史，由通用层的 `loadingSession` 抑制机制吃掉 |
| 引擎 | 与引擎无关 | 显式钉 `--agent-engine v3`；v2 的 wire 是 `_kiro.dev/*` 私有方法 |
| usage | `usage_update` 或 prompt 响应；token 计数 | **credits**，只在 `session_info_update._meta.kiro` 里；不映射成 token 数 |
| vendor 扩展 | 走 generic fallback | `_kiro/*` 通知（无 `id`）被静默忽略；`available_commands_update` 也被忽略 |
| 正文 | 原样进缓冲 | deepseek 系的 DSML 块在进缓冲前被截掉（`SetTextFilter` 扩展点）；标记跨 chunk 切开时扣住前缀、下一块再判 |
| 权限模式 | 无（由各 CLI 的 spawn flag 承担） | `session/set_config_option{configId: "autopilot", value: "on"}`；v3 无 spawn flag；写入失败软降级 |

---

## 5. 注册与配置

### 5.1 注册代码

```go
// cmd/nightme/agents.go
agent.Builtins.Register(kiro.NewStarter("kiro", "kiro-cli", kiro.DefaultACPArgs))
```

注册在列表**末尾** —— 注册顺序即 primary-agent 自动探测的优先级链。

### 5.2 用户配置覆盖

```yaml
agents:
  - name: kiro
    bridge: kiro
    command: /opt/kiro/bin/kiro-cli   # 绝对路径
```

`bridge` 由 nightme 从 `name` 自动填好，用户不需要写。

### 5.3 登录

`kiro-cli login` 是用户侧前置条件。未登录时 CLI 在启动阶段打印：

```
Not logged in. Set the KIRO_API_KEY environment variable or run `kiro-cli login` first.
```

然后退出，bridge 的 `initialize` 收到 EOF，报 `agent kiro: spawn: bridge/acp: initialize: EOF`。

---

## 6. 边界情况与错误处理

| 场景 | 行为 |
|---|---|
| `kiro-cli` 不在 PATH | `Detect()` 返回错误；spawn 时报 "not found in PATH"，不 panic |
| 未登录 | CLI 启动即退出，`initialize` 收到 EOF；`Start` 的错误原样上抛（README 的 agent 行提示先跑 `kiro-cli login`） |
| 未登录时的 `initialize` | 能力集缩水（`loadSession:false`、`promptCapabilities` 全 false）→ 恢复路径不可用，但握手本身不失败 |
| 选了 `deepseek-3.2` 等 DSML 模型 | 正文里出现 `<｜DSML｜…>` 标记 → 过滤器在标记处截断，标记不进入聊天回复 |
| 选了 `auto` / `claude-*` / `qwen3-coder-next` 等 | 正文不含 DSML 标记 → 过滤器原样放行，不改变任何内容 |
| model 选项不在 `session/new` 而在随后的 `config_option_update` | 通用 driver 两条路都收 → footer 的模型名稍晚出现，不影响功能 |
| kiro 发 `_kiro/*` 通知（无 id） | 通用 driver 忽略；不回错误帧 |
| kiro 发 `available_commands_update` | 通用 driver 忽略（default 分支不 flush 缓冲，避免打散回复） |
| `cfg.SessionID` 非空 | 通用 driver 走 `session/load`（kiro 无 `session/resume`）；load 失败返回 `agent.ErrResumeUnhealthy`，**不静默开新会话** |
| `session/load` 的历史回放 | 回放帧先于 load 响应到达 → 被 `loadingSession` 抑制机制吃掉，聊天层看不到重复消息 |
| `/stop` 中断进行中的回合 | `session/cancel` 以通知形态发出 → kiro 让回合以 `stopReason:"cancelled"` 收尾 → 通用 driver 发 `EventAgentError`（沿用既有 ACP 语义） |
| `autopilot` 写入被拒绝或写不进去 | 软失败：记一条 warn，session 照常打开；agent 若仍问权限，聊天路径渲染审批卡，一次性路径由共享 drain 应答第一个 option |
| `autopilot` 写入成功但回读 `currentValue` 不是 `on` | 记一条 warn（姿态可能没生效） |
| 用户回答审批卡 | 通用 driver 回 `{"outcome":{"outcome":"selected","optionId":"<optionId>"}}`；optionId 不在选项里也照发（拒绝应答会让 agent 一直挂起），并记一条 warn |
| 回合被内容过滤拒绝 | kiro 回 `stopReason: "refusal"` → 通用 driver 发 `EventAgentError`（沿用既有语义） |
| kiro 只报 credits 不报 token | 聊天 footer 不显示 token 用量；只显示 model |
| 同一 session 被两个进程同时 load | ACP 的 `session/load` 不检查租约，能成功；租约只约束 CLI 的 `chat --resume-id` |
| 引擎不是 v3 | 不可用。v2 的 wire 是 `_kiro.dev/*` 私有方法，`session/prompt` 返回 dispatch failure |

---

## 7. 遥测

nightme 的策略是"默认关闭：每个 bridge 知道自家 CLI 的遥测 knob 就加上"。kiro-cli 没有可用的 knob：

- `kiro-cli acp --help` 里没有任何遥测 flag
- `kiro-cli settings list --format json` 里没有相关键
- 二进制里存在 `KIRO_DISABLE_TELEMETRY` / `KIRO_DISABLE_TOOLKIT_TELEMETRY` 两个环境变量名，但实测四种组合（基线 / 单个 / 两个）下 CLI 的完整日志逐行结构一致，`agent.telemetry.startup {"mode":"standalone","outcome":"started"}` 那行一致，governance state 一致 —— 没有任何可观测差异

因此 kiro bridge **不注入任何环境变量**，README 遥测表记 `—`。

---

## 8. 测试

| 测试 | 位置 | 说明 |
|---|---|---|
| Starter 表面 | `internal/bridge/kiro/starter_test.go` | Info / Detect / Init / Command / Start 需要 workspace / argv 钉住 v3 引擎 |
| DSML 过滤器 | `internal/bridge/kiro/kiro_test.go` | 标记码点、散文保留、纯标记块丢弃、无标记原样放行、流式分块形态 |
| full access 写入 | `internal/bridge/kiro/permission_test.go` | `autopilot=on`、写入被拒软失败、回读不符 warn |
| 正文过滤扩展点 | `internal/bridge/acp/text_filter_test.go` | 装上过滤器后标记不进 `textBuf` / `turnText`；不装过滤器时行为不变；思维流不过滤 |
| fake ACP server | `internal/bridge/kiro/fake_server_unix_test.go` | 完整 spawn → handshake → prompt → cancel 路径：DSML 剥离、`autopilot=on` 写入排在 prompt 之前、写入被拒仍能跑完、load 路径重写一次、autopilot 生效时不问权限、mock 仍问时一次性 drain 应答 `accept`、审批 optionId/name 映射（`NIGHTME_KIRO_MOCK_ASK=1`）、`Stop()` 发出无 `id` 的 `session/cancel` 通知 |
| 真实二进制 | `internal/bridge/kiro/kiro_real_unix_test.go` | opt-in（`NIGHTME_REAL_KIRO=1`）：liveness probe + 裸 stdio 握手探针 |

fake ACP server 是 `internal/testdata/kiro_acp_mock.py` —— 一个用 `os/exec` 起的子进程，在 PTY 上跑 JSON-RPC over stdio，把每个收到的帧记进日志文件供断言。

真实二进制探针在 kiro 未登录时 skip（提示 `kiro-cli login`），未设 `NIGHTME_REAL_KIRO` 或 `kiro-cli` 不在 PATH 时同样 skip。
