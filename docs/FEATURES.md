# nightme — Feature Index

> **关联文档**：
> - 产品定位 → [`PRD.md`](./PRD.md)
> - 技术架构 → [`SPEC.md`](./SPEC.md)
> - 多 channel 架构 → [`CHANNEL.md`](./CHANNEL.md)

本文档是 nightme 的**功能索引**。每项功能的设计细节见对应文档。

---

## 1. 运行时与核心架构

| 功能 | 设计文档 |
|------|----------|
| Session 生命周期（`/cwd` 设 workspace；CLI 进程可重启）| [feat/F-chat-session.md](./feat/F-chat-session.md) |
| 进程注册 / 清理 / Workspace 绑定 / Session 列表命令 | [feat/F-chat-session.md](./feat/F-chat-session.md) |
| PTY 模拟 + CLI Transport + Agent Communication Modes | [bridge/cli-transport.md](./bridge/cli-transport.md) |
| 消息透传（Channel → AgentSession via Gateway）| [feat/F-53-message-prompt-lifecycle.md](./feat/F-53-message-prompt-lifecycle.md) |
| 输出推送（AgentSession Events → Channel）| [feat/F-53-message-prompt-lifecycle.md](./feat/F-53-message-prompt-lifecycle.md) |
| Command Gateway + Binding 表 + 职责隔离 | [SPEC.md](./SPEC.md) |
| **多 channel 并行接入**（feishu + telegram + slack + discord）| [**CHANNEL.md**](./CHANNEL.md) |
| Channel interface 抽象 + Channel Registry（OCP 接入点）| [feat/F-08-channel-abstraction.md](./feat/F-08-channel-abstraction.md) + [CHANNEL.md](./CHANNEL.md) §4.1 |

## 2. ChatSession 会话模型

| 功能 | 设计文档 |
|------|----------|
| ChatSession 模型（per chat 持久化会话上下文）| [feat/F-chat-session.md](./feat/F-chat-session.md) |
| chatstore 抽象 + 修 lost-update race | [**F-CHATSTORE-001**](./feat/F-CHATSTORE-001-chat-session-persistence.md) |
| `/use <agent>` 命令 | [feat/F-chat-session.md](./feat/F-chat-session.md) |
| AgentSession 池（`(agent, cwd)` 1:1 池化）| [feat/F-chat-session.md](./feat/F-chat-session.md) |
| `/new` slash command | [feat/F-chat-session.md](./feat/F-chat-session.md) |
| `/close` graceful + per-entry list reply | [feat/F-chat-session.md](./feat/F-chat-session.md) |
| Message / Prompt 生命周期模型（`Prompt` 一等公民）| [feat/F-53-message-prompt-lifecycle.md](./feat/F-53-message-prompt-lifecycle.md) |
| 消息结算信号（每条 inbound 消息一条 settled + 结构化 `Outcome`）| [**me.md**](./me.md) |

## 3. Bridge / Agent 集成层

| 功能 | 设计文档 |
|------|----------|
| Claude Code Bridge | [bridge/claude.md](./bridge/claude.md) |
| Codex App-Server Bridge | [bridge/codex.md](./bridge/codex.md) |
| Generic ACP Bridge（ACP 协议通用 client 端）| [bridge/acp.md](./bridge/acp.md) |
| OpenCode Bridge (ACP `opencode acp`) | [feat/F-OPENCODE-ACP-MIGRATION.md](./feat/F-OPENCODE-ACP-MIGRATION.md) |
| OpenCode session 跑在用户配置的模型上（转发 opencode 自己选的模型）| [feat/F-OPENCODE-ACP-MIGRATION.md](./feat/F-OPENCODE-ACP-MIGRATION.md) |
| Cursor CLI Bridge（ACP `cursor-agent acp`）| [bridge/cursor.md](./bridge/cursor.md) |
| GitHub Copilot CLI Bridge（ACP `copilot --acp --stdio`）| [bridge/copilot.md](./bridge/copilot.md) |
| MiniMax Code CLI Bridge（ACP `mcode acp`）| [bridge/mcode.md](./bridge/mcode.md) |
| Kiro CLI Bridge（ACP `kiro-cli acp --agent-engine v3`）| [bridge/kiro.md](./bridge/kiro.md) |
| Grok CLI Bridge（ACP `grok agent stdio`）| [bridge/acp.md](./bridge/acp.md) |
| Pi Coding Agent Bridge（传输 + 流式事件 + contextWindow）| [bridge/pi.md](./bridge/pi.md) |
| omp Bridge（`omp --mode rpc` NDJSON）| [bridge/omp.md](./bridge/omp.md) |
| dsh (DeepSeek Harness) Bridge | [bridge/dsh.md](./bridge/dsh.md) |
| dsh Chat-Session Event Translation 重构（To-dos / Tool 列表修复）| [feat/F-DSH-CHAT-001-event-state.md](./feat/F-DSH-CHAT-001-event-state.md) |
| Channel interface 抽象 | [feat/F-08-channel-abstraction.md](./feat/F-08-channel-abstraction.md) |
| Agent 抽象（`AgentSpec` / `Starter` interface + `Agent` runtime handle）| [feat/F-09-agent-abstraction.md](./feat/F-09-agent-abstraction.md) |
| One-shot turn 走 session transport（`Starter.RunOnce` → `agent.RunSession`）| [feat/F-09-agent-abstraction.md](./feat/F-09-agent-abstraction.md) |

## 4. Channel 渲染

### 4.1 飞书 IM

| 功能 | 设计文档 |
|------|----------|
| Feishu 渲染策略总览（Receipt / Thread / Footer / Card）| [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Rolling-Log Receipt UX | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| MessageState 进度反应（⏳ / 🔄 / ✅ / ❌）| [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Tool/Thinking → Thread Reply + 类型感知摘要 | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Task Checklist in Receipt | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| `/tools on\|off` + 合并渲染 | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| OutReply 超限改独立 Reply | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Lazy Receipt Creation | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| OutReply 拆出 Receipt + Task Receipt 瘦身 | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Main-Chat 卡片 Footer (per-turn snapshot) | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Interactive Decision Cards | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Feishu 交互卡设计与踩坑（form / callback / AskUserQuestion）| [channel/feishu-cards.md](./channel/feishu-cards.md) |
| Compaction Counter | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Footer Context Window 显示 | [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| OutResult 独立 Reply（不再 fold receipt）| [channel/feishu-rendering.md](./channel/feishu-rendering.md) |
| Feishu 限速 / 重试 / WS 重连（可靠性）| [channel/feishu-reliability.md](./channel/feishu-reliability.md) |
| Feishu Onboarding（附件透传 / App QR 注册）| [channel/feishu-onboarding.md](./channel/feishu-onboarding.md) |

### 4.2 Telegram IM

| 功能 | 设计文档 |
|------|----------|
| Telegram Forum Supergroup Topic 方案（每个 chat → 一个 Topic）| [channel/telegram.md](./channel/telegram.md) |
| Telegram Bot API 限速（per-chat / global QPS）| [channel/telegram.md](./channel/telegram.md) |
| Telegram Polling / Webhook 双模式 | [channel/telegram.md](./channel/telegram.md) |
| Telegram Inline Keyboard / CallbackQuery → Choice 归一化 | [channel/telegram.md](./channel/telegram.md) |

### 4.3 Slack IM

| 功能 | 设计文档 |
|------|----------|
| Slack 占位体（stream）生命周期承载 rolling-log | [channel/slack.md](./channel/slack.md) §3 |
| Slack OutboundKind → Block Kit 映射 | [channel/slack.md](./channel/slack.md) §4 |
| Slack Thread 与群聊（`assistant.threads`）| [channel/slack.md](./channel/slack.md) §5 |
| Slack 接入 wiring 清单 / 权限与机器人开通 | [channel/slack.md](./channel/slack.md) §6 / §7 |

### 4.4 Discord IM

| 功能 | 设计文档 |
|------|----------|
| Discord per-turn message flow（入站 + 出站）| [channel/discord.md](./channel/discord.md) §1 |
| Discord chatID namespace（`dc_<channel_id>`）| [channel/discord.md](./channel/discord.md) §3 |
| Discord Onboarding（`nightme login discord`）| [channel/discord.md](./channel/discord.md) §4 |
| Discord Gateway 生命周期（Hello / Heartbeat / Identify / Resume）+ 重连策略 | [channel/discord.md](./channel/discord.md) §5 / §7 |
| Discord OutboundKind → wire 映射 + 附件（CDN）+ reactions | [channel/discord.md](./channel/discord.md) §8 / §9 / §10 |

### 4.5 Run 追踪（旁听出站消息）

| 功能 | 设计文档 |
|------|----------|
| Tracker：按 `ReplyTo` 关联已登记的入站消息，跟踪 sent / queued / running / settled + 结构化 `Outcome` | [WFE.md](./WFE.md) §8.1 + [me.md](./me.md) |
| Tap：包住 outbound emitter，先原样转发再观测 | [WFE.md](./WFE.md) §8.1 |

## 5. 配置 / 数据模型

| 功能 | 设计文档 |
|------|----------|
| Interactive Config（`nightme config` 交互菜单）| [feat/F-30-interactive-config.md](./feat/F-30-interactive-config.md) |
| ChatID 数据模型简化 | [feat/F-33-simplify-chatid-data-model.md](./feat/F-33-simplify-chatid-data-model.md) |

## 6. Git Worktree 自动化（`/gtw`）

| 功能 | 设计文档 |
|------|----------|
| `/gtw` 子命令集：`plan` / `new` / `fix` / `assign` / `close` / `back` / `commit` / `push` / `pr` / `pr view` / `config` / `sync` / `abort` | [feat/F-gtw.md](./feat/F-gtw.md) |
| `/gtw fix` Assess-first dispatch + `-y` 直接执行 | [feat/F-gtw-fix.md](./feat/F-gtw-fix.md) |
| `/gtw assign` 贴上 / 摘掉队列标记 `nightme/assigned` | [feat/F-gtw-fix.md](./feat/F-gtw-fix.md) |
| `/gtw push` 三分支流 | [feat/F-gtw.md](./feat/F-gtw.md) |
| `/gtw push` + `/gtw pr` 联动 Readiness Gate | [feat/F-gtw.md](./feat/F-gtw.md) |
| GitProvider 抽象 + 两阶段 Provider 探测 | [feat/F-gtw.md](./feat/F-gtw.md) |

## 7. per-chat 行为开关

- **`/watch on|off`**：群聊是否接收所有消息（默认只 @ 收）— 见 [channel/feishu-rendering.md](./channel/feishu-rendering.md)
- **`/think on|off`**：是否在 thread reply 显示 agent 思考内容 — 见 [channel/feishu-rendering.md](./channel/feishu-rendering.md)
- **`/tools on|off`**：是否显示工具调用的 thread reply — 见 [channel/feishu-rendering.md](./channel/feishu-rendering.md)

三个 toggle 模式一致：ChatSession 上挂 mode 字段 + Gateway dispatcher 入口 gate + Channel 自治渲染。

## 8. Workflow 引擎 / 个人 Agent

| 功能 | 设计文档 |
|------|----------|
| Workflow YAML + 引擎运行时架构（schema / 触发器 / 步骤 / 表达式 / wfe↔runtime 边界）| [WFE.md](./WFE.md) |
| 5 类触发器：`schedule` / `pull_request` / `branch` / `issue` / `mention`（`schedule` 触发 `/me start` 起的 run，其余解析并展示）| [WFE.md](./WFE.md) §3 |
| 五种 step：`message`（chat）/ `shell`（shell）/ `wait`（等待）/ `use`（action）/ `cmd`（builtin command）| [WFE.md](./WFE.md) §5 |
| 顶层字段（`title` / `args` / `instruct` / `workspaces` / `on` / `jobs`）| [WFE.md](./WFE.md) §2 |
| `${{ ... }}` 表达式（`args.*` / `steps.*.outputs.*` / `needs.*.*` / `env.*` / `now`）| [WFE.md](./WFE.md) §6 |
| `use` 步骤 = 扩展点（注册的 action；内置 + `~/.nightme/workflows/actions/*.sh`）| [WFE.md](./WFE.md) §5.3 |
| `wfe` 库 = 纯库（无 I/O / 无 clock / 无 secrets；引擎算就绪集和判断点）| [WFE.md](./WFE.md) §8.2 |
| 结构化诊断 + 校验面（`Diagnostic` / `Validate` / `ValidateFile` / `ValidateDir` / `ValidationError`）| [WFE.md](./WFE.md) §1.1 |
| `nightme workflow validate`（逐条报告问题：文件 / 行 / 列 / 消息；退出码 0 / 8 / 9）| [WFE.md](./WFE.md) §1.1 |
| Action 注入模型（ActionRegistry + ShellAction 包装用户脚本）| [WFE.md](./WFE.md) §5.3 + [feat/F-workflow-engine.md](./feat/F-workflow-engine.md) |
| 就绪集与快路径（唯一就绪步骤 + 上一步 ok/noop → 不问模型）| [WFE.md](./WFE.md) §8.2 |
| 判断点（就绪集为空 / 分叉 / 上一步不是 ok/noop / 步骤失败 / 命令还在等）| [WFE.md](./WFE.md) §8.3 |
| Run 只活在内存里（不落盘；daemon 重启即失去这次运行）| [WFE.md](./WFE.md) §8.11 |

### 8.1 个人 Agent（`me`）

| 功能 | 设计文档 |
|------|----------|
| 个人 agent 分层（channel 传输 / observe 旁听 / 决策模型 / 聊天模型 / 策略）| [WFE.md](./WFE.md) §8.1 |
| Workflow schema（`title` / `args` / `instruct` / `workspaces` / `on` / `jobs`）| [WFE.md](./WFE.md) §2 |
| 约束策略 `wfe.Policy`（CheckRun / CheckStep / CheckInstruct / CheckFinish / Remaining / Render）| [WFE.md](./WFE.md) §8.4 |
| 工具（`resume` / `next` / `ntm_<command>` / `agent` / `instruct` / `answer_choice` / `ask_human` / `repo_status` / `wait` / `end_round` / `finish`）| [WFE.md](./WFE.md) §8.5 |
| 两种模型能力：System 1 决策模型 + System 2 聊天模型 | [WFE.md](./WFE.md) §8.6 |
| 三种模式（仅 `me.llm` / 仅 `me.decider` / 两者都有）| [WFE.md](./WFE.md) §8.7 |
| `me.llm` / `me.decider` 配置（模型与凭据由用户指定）| [WFE.md](./WFE.md) §8.8 |
| `/me start` / `/me reply` / `/me pause` / `/me resume` / `/me next` / `/me stop` / `/me status` | [WFE.md](./WFE.md) §8.9 |
| Outcome 词汇表与 settled 协议 | [me.md](./me.md) |
| Guardrails 与恢复（迭代 / token 预算 / 超时 / stall）| [WFE.md](./WFE.md) §8.11 |

Workflow 文件位置：`~/.nightme/workflows/<name>/workflow.yml`，一个 bundle 目录就是 workflow，目录在 workflows 目录下的路径就是 workflow 的名字，被问到时才读取。Engine 入口：`pkg/wfe/`；个人 agent：`internal/me`。

## 9. 范围外（明确不做）

| ❌ 不做 | 原因 |
|---------|------|
| 多 AgentSession 并行协作 | ChatSession active 单一原则 |
| 跨 chat 共享 ChatSession | Channel 隔离 |
| LLM 编排 / Code review / 提示词改写 | 透传原则 |
| 接管用户已有的 shell / terminal multiplexer | 进程归属原则 |
| Multi-user RBAC / 云端 SaaS | 单用户独占假设 |

## 9. 多 channel 架构（v1.3+）

详细设计见 [`CHANNEL.md`](./CHANNEL.md)。

**核心能力**：
- 所有有凭据的 channel（feishu / telegram / slack / discord）自动并行启动，无需 `--channel` flag
- 每个 channel 一个 `chatsession.Manager`（per-channel session 隔离，chatID 天然 namespaced）
- 每个 channel 一个 `outbound.Emitter`（= 该 channel 自己，无 router 无 multi 概念）
- ChatSession 不知道 channel（无 `channelName` 字段，持久化 schema 零变更）
- Restore 懒加载：首次 `GetOrCreate(chatID)` 时 `chatstore.Store.Bootstrap(chatID, primaryAgent)` create-or-load，命中即 hydrate
- 入站 partition 隐式由 pump goroutine 闭包决定
- 共享 components（`inbound.Router` / `command.SlashCommandFactory` / `shell.Dispatcher` / `gtw.Manager`）持 mgr per call
- OCP：接入新 channel = 1 个 adapter 文件 + 1 个 `init()` 注册到 `channel.Registry`

**已实现的 channel**：
- feishu（[channel/feishu-rendering.md](./channel/feishu-rendering.md)）
- telegram（[channel/telegram.md](./channel/telegram.md)）
- slack（[channel/slack.md](./channel/slack.md)）
- discord（[channel/discord.md](./channel/discord.md)）

**未来接入的 channel**（roadmap）：
- web (browser UI)
- 任何符合 `channel.Channel` 接口的 IM 协议