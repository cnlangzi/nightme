# NightMe

<p align="center">
  <img src="./logo.png" alt="NightMe Logo" width="150">
</p>

> 安享好梦，NightMe 彻夜向前。
>
> 奔赴你的星辰大海，拥有你的自由生活。而那些必须死守电脑、避无可避的无奈，就让 NightMe 替你守候。

[English](./README.md) · **简体中文**

![Release](https://img.shields.io/github/v/release/cnlangzi/nightme)
![CI](https://github.com/cnlangzi/nightme/actions/workflows/ci.yml/badge.svg)
![License](https://img.shields.io/badge/license-MIT-green)
![Go Reference](https://pkg.go.dev/badge/github.com/cnlangzi/nightme.svg)

![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Single Binary](https://img.shields.io/badge/distribution-single%20binary-success)
![GitHub stars](https://img.shields.io/github/stars/cnlangzi/nightme?style=social)

## What is NightMe

**NightMe** 把你的本地 AI Coding Agent（Claude Code、Codex、DeepSeek Harness (DSH)、GitHub Copilot CLI、Pi、OpenCode 等）放进聊天里跑。你在任何已接入的 IM 里发条消息，NightMe 就把消息路由到对应的 agent 进程，回复以结构化卡片形式返回。

多个 chat 并行——一个项目一个，目录就是项目本身：每个 ChatSession 跑在自己的工作目录上，目录即项目本体。多个 Agent 并行工作——切换是即时的，无需冷启动。整个开发周期被规范成 [Git Team Workflow](#git-team-workflow-gtw)（`/gtw`）：讨论 → issue → worktree → commit → push → PR → close，每一步一个斜杠命令、一张 IM 卡，集成 GitHub 和 GitLab。NightMe 不替换你的 agent 订阅或记忆，只在它们前面做一个轻量代理。

## Why NightMe

### 一个 chat，一个 CWD，一个项目

作为独立开发者，你一个人同时管很多项目。每个飞书群组或 DM 是一个 **ChatSession**，每个 ChatSession 有自己的 **CWD**（当前工作目录）。CWD *就是* 项目：用 `/cwd <path>` 设置，随时可以改。多个 chat 并行跑，各自绑定各自的目录。

```
                            You (Feishu)
                                  │
                                  ▼

    ┌─ ChatSession ─┐  ┌─ ChatSession ─┐  ┌─ ChatSession ─┐
    │ CWD: ~/a      │  │ CWD: ~/b      │  │ CWD: ~/c      │
    │               │  │               │  │               │
    │ AI Agents:    │  │ AI Agents:    │  │ AI Agents:    │
    │   Claude Code │  │   Claude Code │  │   Claude Code │
    │   Codex       │  │   Codex       │  │   Codex       │
    │   Pi          │  │   Pi          │  │   Pi          │
    │   OpenCode    │  │   OpenCode    │  │   OpenCode    │
    │   DSH         │  │   DSH         │  │   DSH         │
    │   Copilot     │  │   Copilot     │  │   Copilot     │
    └───────────────┘  └───────────────┘  └───────────────┘

   ▲ CWD = 项目；agent 在该 CWD 里跑；全部从同一个 NightMe 实例并行 ▲
```

![飞书聊天列表——多个并行 ChatSession（DM + 群组），每个钉在各自项目上](docs/images/feishu-multi-chats.png)

**项目之间靠目录隔开。** 每个 ChatSession 的 CWD 互不影响——重跑 `/cwd` 只改当前 session 的工作目录。多个项目同时跑着，互不打扰。

**与传统工具的差异**（Hermes、openclaw、cc-connect、happycoder）：他们一次只激活一个 session。NightMe 在一个实例上同时跑所有项目。切换 chat 是即时的——同一个 daemon，无需冷启动，无需重新初始化。

### 三项核心能力

| 能力 | 实际意义 |
|---|---|
| **并行多 ChatSession** | 一台机器 N 个 session，各自跑不同项目或任务。 |
| **CWD = 项目** | 每个 ChatSession 绑定一个当前工作目录——目录 *就是* 项目。用 `/cwd <path>` 设置；随时切换。 |
| **同 Chat 多 agent** | `/use <agent>` 切换当前 agent。前一个 agent 切到后台继续跑——任务推进、结果照常回，只是新消息不再路由给它。 |

> **在此之上：[Git Team Workflow](#git-team-workflow-gtw)。** 用 `/gtw plan` 定方案 → `/gtw new` 把讨论生成 issue → `/gtw fix <id>` 开 worktree 并把 issue 交给 agent → `/gtw commit` · `/gtw push` · `/gtw pr` 按 Conventional Commits 交付 → `/gtw close` 收尾。整个团队的需求、开发和 Git 操作共用一套规范。

## 支持的接入

NightMe 直接接住你已经在用的 AI 编程 agent 和日常聊天的 IM。下面是目前支持的，以及正在路上的。

### AI Coding Agent

| Agent | 状态 |
|---|---|
| **Claude Code** | 可用 |
| **Codex** | 可用 |
| **Pi** | 可用 |
| **DSH**（DeepSeek Harness） | 可用 |
| **Cursor** | 可用 |
| **OpenCode** | 可用 |
| **GitHub Copilot CLI** | 可用 |
| **MiniMax Code CLI** | 可用 —— 首次会话前先跑 `mcode login`（见 [docs/bridge/mcode.md](./docs/bridge/mcode.md)） |
| **Kiro CLI** | 可用 —— 首次会话前先跑 `kiro-cli login`（见 [docs/bridge/kiro.md](./docs/bridge/kiro.md)） |
| **Grok CLI** | 可用 —— 首次会话前先跑 `grok login`（或设置 `XAI_API_KEY`） |

### 聊天 Channel

| Channel | 状态 |
|---|---|
| **飞书 Feishu**（国内）/ **Lark**（国际） | ⭐ 推荐 — `nightme login feishu` |
| **Telegram** | 正式发布 — `nightme login telegram` |
| **Slack** | 开发中 — `nightme login slack` |

## Prerequisites

- **macOS、Linux 或 Windows** — NightMe 是单文件 Go 二进制。Linux 默认版本是
  完全静态、无运行时依赖的；如果需要系统栏图标见
  [Linux：默认不带系统栏图标](#linux默认不带系统栏图标)。
- **一个聊天平台** — 飞书 / Lark（国内或国际）或 Telegram。`nightme login feishu` 通过扫码完成飞书 / Lark 的 bot 注册；`nightme login telegram` 走 BotFather 流程。
- **至少一个本地 AI Coding Agent** — Claude Code、Pi、OpenCode、Codex、DeepSeek Harness (DSH)、GitHub Copilot CLI、Grok CLI 任一。装好 CLI 放到 `$PATH` 上，NightMe 会作为子进程拉起。

## Install

三种方式装 `nightme`：

1. **One-liner**（推荐）：

   **macOS / Linux：**
   ```bash
   curl -fsSL https://nightme.dev/install.sh | bash
   ```

   **Windows（PowerShell）：**
   ```powershell
   powershell -c "irm https://nightme.dev/install.ps1 | iex"
   ```

   会把最新版 release 装到 `$PATH` 上的稳定路径，并跑 `nightme version`
   验证。Linux 上装的是不带系统栏图标的版本，见
   [下文](#linux默认不带系统栏图标)。

2. **预编译二进制**（手动）：

   - 去 [latest release page](https://github.com/cnlangzi/nightme/releases/latest)
     下载对应平台的压缩包（如 `nightme_<version>_darwin_amd64.tar.gz`、
     `nightme_<version>_linux_amd64.tar.gz`、
     `nightme_<version>_windows_amd64.zip`）
   - 解压后里面的二进制就叫 `nightme`（Windows 是 `nightme.exe`），
     放到 `$PATH` 上并加可执行权限：
     ```bash
     tar -xzf nightme_<version>_darwin_amd64.tar.gz
     mv nightme /usr/local/bin/nightme
     chmod +x /usr/local/bin/nightme
     ```
     Windows 上解压后把 `nightme.exe` 放到 `PATH` 上的某个目录即可。
   - Linux 每个架构还额外发一个 `-gui` 包，见
     [下文](#linux默认不带系统栏图标)。

3. **从源码**（开发或钉死一个 commit）：

   ```bash
   git clone https://github.com/cnlangzi/nightme.git
   cd nightme
   make dev
   ```

   `make dev` 直接从源码跑 nightme，配置文件用 example config，无需单独构建。

### Linux：默认不带系统栏图标

Linux 每个架构发**两个包**：

| 压缩包 | 系统栏图标 | 运行时依赖 |
| --- | --- | --- |
| `nightme_<version>_linux_<arch>.tar.gz` | 无 | 无 —— 完全静态 |
| `nightme_<version>_linux_<arch>-gui.tar.gz` | 有 | `libgtk-3-0`、`libayatana-appindicator3-1` |

默认包就是 `install.sh` 下载的那个，也是服务器上你想要的那个：完全静态、不链接
任何动态库，任何发行版、任何 glibc 版本、不装任何包都能跑。

系统栏图标需要 GTK3 和 AppIndicator，而这是无头服务器没有理由安装的库。把它们
作为硬依赖的后果是：在纯服务器上二进制**根本起不来** —— 连 `nightme version`
都不行，因为动态链接器在任何代码执行之前就拒绝了这个进程：

```
nightme: error while loading shared libraries: libayatana-appindicator3.so.1:
cannot open shared object file: No such file or directory
```

所以 Linux 上系统栏图标改成可选。如果你在桌面环境跑 NightMe 并且想要图标，直接
用 `-gui` 包覆盖现有的即可 —— 包里的二进制同样叫 `nightme`，其他什么都不用改：

```bash
sudo apt install libgtk-3-0 libayatana-appindicator3-1   # Debian / Ubuntu
tar -xzf nightme_<version>_linux_amd64-gui.tar.gz
sudo mv nightme /usr/local/bin/nightme
```

从源码构建也是同样的区分：`make build` 出不带图标的版本，`make build-gui` 出
`bin/nightme-gui`（需要 `libgtk-3-dev` 和 `libayatana-appindicator3-dev`）。

不带图标不会少任何功能：daemon 是通过 Unix socket 控制的，所以 `start` /
`stop` / `restart` / `status` / `logs` 和 REPL 行为完全一致。macOS 和 Windows
不受影响 —— 它们的系统栏后端随 OS 自带，图标一直是编进去的。

---

## 升级与维护

`nightme update` 是就地升级路径：解析最新 release、下载对应 asset、用发布的 SHA256SUMS 校验、替换二进制、重启 daemon。`--tag vX.Y.Z` 钉版本；`--yes` 跳过确认（CI）；`--no-install` 只下载不替换。重跑 one-liner 安装脚本同样完成替换。

`nightme clean` 清空 `nightme.log` 和 `daemon-stderr.log`、清掉按会话存放的附件 inbox（`~/.nightme/inbox`），保留配置、session 状态、锁文件和 daemon socket。`nightme clean --all` 是全量本地重置——还会删配置、session store、生命周期文件和缓存；用 `--all` 前先 `stop` daemon。

## Quickstart

```bash
nightme login feishu   # 终端打印二维码；用 Feishu 移动端扫码
nightme start          # daemon 在后台跑起来
```

`start` 返回后，NightMe 会给你的 Feishu DM 发一条 welcome message——这就是它已经 ready 的信号。

### CLI commands

大多数时候你都在 chat 里。需要回终端的只有这几条：

| 命令 | 作用 |
|---|---|
| `nightme start` / `stop` / `restart` | 开关 NightMe。开也好关也好，你的 agent 照常干活。 |
| `nightme status` | NightMe 在跑吗？ |
| `nightme list` | 列出你所有的 agent：在哪个 chat、哪个项目、还活着还是已结束。 |
| `nightme kill` | 一次性停掉所有 agent。在 chat 里发条消息就回来了，对话不丢。 |
| `nightme logs` | 实时看 NightMe 在干什么。 |
| `nightme config` | 交互菜单：实例名、主 agent、每个 agent 的二进制路径。 |
| `nightme me` | 交互向导：配置个人 agent 的 chat model——接口地址、模型、回答上限、思考用的 agent、凭据。 |
| `nightme update` | 就地升级：检查、下载、SHA256 校验、安装、重启 daemon。 |
| `nightme clean` | 清空日志、清掉附件 inbox；`--all` 全量本地重置（先停 daemon）。 |
| `nightme workflow` | list / show / dry-run / validate `~/.nightme/workflows/` 下的 workflow YAML。 |
| `nightme doctor` | 觉得哪里不对时，看一眼 NightMe 是否健康，并检查配置文件有没有写错。 |
| `nightme version` | 打印版本信息。 |

`nightme test` 在 PTY 里起一个 CLI，做本地快速验证。

「停」分三个范围：`/close`（单个项目）· `nightme kill`（所有 agent）· `nightme stop`（NightMe 自己）。三种都不会丢对话。

---

## Always-in-the-loop

你随时知道 agent 在哪、干到哪、烧了多少钱——每条回复都带一张固定页脚，写清楚关键信息，不用离开 chat。多数「AI 写代码 + 聊天」工具都跟黑盒一样；NightMe 把可视化当成一等公民。

### StatusBar——钉在每条 Feishu 回复上

![飞书页脚卡——CWD / git / agent / token，每条回复都带](docs/images/feishu-statusbar.png)

每条回复都带一张固定页脚，写清楚关键信息：

- **CWD** — 当前 ChatSession 处于哪个目录（也就是项目）
- **Git status** — 分支、是否 dirty、ahead / behind
- **Agent status** — `idle` / `running` / `thinking`
- **Token usage** — 当前 session 已用 / 上限

别的工具把你丢进黑盒。NightMe 让你随时看到 agent 在哪、干到哪、花了多少。

### Flexible visibility

| 开关 | 作用 |
|---|---|
| `/think on\|off` | 是否展示 agent 的思考过程。 |
| `/tools on\|off` | 是否展示每个工具的独立线程回复（默认关）。 |
| `/watch on\|off` | 监听群内所有消息，不再只听 `@bot` / `@_all`。 |

**为什么这很重要：** NightMe 默认把状态摊开，想安静的时候随时切回静音——这是你的选择，不会突然跳出来。

---

## What we do differently


| 特性 | openclaw / Hermes | NightMe |
|---|---|---|
| Sessions survive daemon restart | ❌ | ✅ |
| 真的 `/stop` 和 `/steer` | ❌ | ✅ |
| 没有 server-side timeout | 30 min | none |
| Clean prompts, no preamble | ❌ | ✅ |

四点不同，简而言之：

1. **Sessions survive。** Daemon 重启、网络抖动、合盖休眠——聊天从你断的地方接住。上游 CLI 的 session 通过 `--resume <session-id>` 恢复。

2. **真的 escape hatches。** `/stop` 停掉 in-flight turn。`/steer <msg>` 改方向。两者都保留 session 和上下文。

3. **No clock on you。** Claude 跑 30 分钟，NightMe 等 30 分钟。你决定什么时候停。

4. **No prompt padding。** 没有 preamble、没有 brand voice、没有 injected system message。CLI 只看到你写的话。

We sit in front of Claude / Codex / DSH (DeepSeek Harness) / Pi / OpenCode. You stay in control. Nothing in a black box.

---

## Shell mode

你并不总是需要 agent 跑 shell 命令。用 Claude Code / Codex 时，让 agent 跑命令要绕它的 tool loop——链路长，context 也被消耗，agent 忙着读 shell 输出，你正事反而被挤到一边。

`!cmd` 跳过这一切。在 chat 里敲 `!make test`，NightMe 直接在 chat 的 CWD 里跑命令。回复是一张简洁的 IM 卡。No agent, no round trip, no context eaten。

项目里那些本来就有的脚本——`make`、`npm test`、deploy hook——谁 run 都一样。agent 在中间想一遍反而浪费时间。

```
✅ $ make test
exit 0 · 12ms · ~/work/foo
stdout:
  All tests passed
```

---

## Git Team Workflow (`/gtw`)

**`/gtw` 是一套完整的 Git 团队工作流——从 chat 里的讨论一路走到合并的 PR，全程在 chat 里完成。** 每个需求落成一个 issue，每个 issue 独占一个分支和 worktree，每个 commit 和 PR 都遵循 Conventional Commits，issue 在 GitHub / GitLab 上的状态随工作推进。无论是哪位同事、哪个 AI agent 来做，需求、开发和 Git 操作都按同一套规范走。

```
 /gtw plan ──▶ /gtw new ──▶ /gtw new -y ──▶ /gtw fix <id> [-y] ──▶ /gtw commit ──▶ /gtw push ──▶ /gtw pr ──▶ /gtw close
 (设计)        起草方案      创建 issue #N     worktree + agent        提交            推送远程       PR          收尾
                                                   ▲   │
                                                   └───┘ /handoff <name> · /resume <name>
                                                         （上下文太长，或要切换 agent）
```

| 步骤 | 命令 | 规范了什么 |
|---|---|---|
| 1. 需求 | `/gtw plan` → `/gtw new [<material>]` → `/gtw new -y` | 先在 chat 里把方案定下来、不动代码，再把讨论变成一个自包含的 issue：背景、范围、带验收标准的需求、方案设计、关键决策、实施计划。 |
| 2. 开发 | `/gtw fix <id> [-y]` | 一个 issue = 一个分支 = 一个 worktree，从刚 sync 过的默认分支切出。issue 打上 `nightme/wip` 标签并派发给 agent。 |
| 2b. 队列 | `/gtw assign <id> [--remove]` | 给 issue 贴上队列标记 `nightme/assigned`，或者摘掉它——`/gtw fix *` 才会挑到它，或者不再挑它。 |
| 3. 交接 *(可选)* | `/handoff <name>` · `/resume <name>` | 把任务状态写进文件，新 session 或另一个 agent 接着做，进度不丢。 |
| 4. 提交 | `/gtw commit [-a <agent>]` | agent 暂存改动并写出符合 Conventional Commits 的 commit message。只在本地。`--continue` 把本聊天上次没做完的提交接着做；`-g` 把这次的 agent 设成默认。 |
| 5. 推送 | `/gtw push` | 把分支推到 `origin`。worktree 有未提交改动时拒绝。 |
| 6. PR | `/gtw pr [-a <agent>] [--ready]` | 用 Conventional Commits 标题、结构化正文和 `Closes #<id>` 创建 PR / MR。加 `--ready` 时 issue 从 `nightme/wip` 挪到 `nightme/ready`，PR 自己也贴上 `nightme/ready`。`--continue` 把本聊天上次没做完的 PR 接着做；`-g` 把这次的 agent 设成默认。 |
| 6b. 合并状态 | `/gtw pr view [number]` | 读这个 PR 现在能不能合：可合并、有冲突、落后 base，还是被平台挡着。只读。 |
| 7. 收尾 | `/gtw close [--done]` | 移除 worktree 和本地分支，chat 回到默认分支，并 sync 到最新。tracker 上的状态不动；`--done` 才把 issue 标成做完了。 |

第 1–2 步跑在 chat 当前的 agent session 里，你一直在和做分析的那个 agent 对话。`commit` 和 `pr` 起一个 one-shot agent，做完就退出，不污染主对话。`push`、`close`、`back`、`sync` 是纯 Git / 平台操作，不经过 agent。每一步回复一张 IM 卡。GitHub（`gh`）和 GitLab（`glab`）根据 `origin` 自动识别；新仓库第一次用无需任何配置。

默认就支持并行：三个 issue 就是三个 worktree、三个分支、三个 agent，互不共享状态。

### 1. 需求 → issue：`/gtw plan` · `/gtw new`

**`/gtw plan [topic]`** 在讨论需求之前，让 chat 当前的 agent 进入 plan mode。agent 以项目维护者的身份起草方案：先读项目定位和做决策需要的代码，给出它自己会采用的做法，普通工程选择自己定，每个定下来的点都用一行 `Decision:` 标出。只有当选择会破坏现有用户或已发布行为、偏离项目定位、改变已经约定的承诺，或仍然依赖只有你知道的信息时，它才会找你确认。它不改文件、不跑 build 或测试、不写实现代码、不把方案拆成任务清单；祈使句式的需求（"把 X 文件里的 Y 改成……"）它当作要核对的设计输入，而不是要执行的指令；你同意某个方案也不会让它动手——目标、主要行为和做法清楚时，它会提示你执行 `/gtw new`（若这次讨论的是已发布的 issue，则是 `/gtw update`）。plan mode 在 `/gtw new` 起草 issue 时结束；再执行一次 `/gtw plan` 会重申规则，讨论接着往下走，不会从头开始。topic 就是命令后面跟的全部文字，多行 topic 保留原来的换行。

和 agent 来回讨论完一个需求后，**`/gtw new`** 把这段讨论归档成 GitHub / GitLab issue，没看过聊天记录的开发者或编码 agent 拿到就能实现。它跑在 chat **当前**的 agent session 里，因为讨论只存在于那里。

它是两段式命令——agent 起草，人来决定：

1. **`/gtw new [<material>]`** — material 就是你在命令后面输入的全部文字：agent 要的那份文档、日志或代码片段。它和任务一起作为一条消息交给 agent，一轮就够——把材料接在 `/gtw new` 后面回过去，草稿直接就出来了，不用再发第二条消息。agent 从对话里提取当前设计（plan mode 留下的 `Decision:` 行作为已定结论），消解前后矛盾，并对照代码检查做法能不能落地。代码能判定的事实，或保持已定行为的工程细节，它直接写进草稿。只有唯一的修正会放弃已定承诺、带来破坏性影响、偏离项目定位，或还有阻塞性问题没定时，它才问一次——所有问题放在一条消息里，每个附建议默认值——然后停下；在 chat 里回答即可，它接着写草稿（再跑一次 `/gtw new` 也行）。一段讨论默认只生成一个 issue，同一改动的代码、测试、文档始终放在一起。只有讨论里包含互不相关的目标、且每个目标不依赖其他目标也算完成时，它才会在同一轮提问里建议拆成几个 issue，你同意后每个 issue 一份草稿。没有问题时，它写出草稿，由 NightMe 在回合结束后把完整文档渲染到 chat 里：背景与目标、范围、术语、带验收标准的需求、方案设计、边界情况、约束、关键决策、实施计划、待定事项。想改（包括拆分、合并）就在 chat 里提，它会重写草稿。
2. **`/gtw new -y`** — 确认草稿没问题后，NightMe 通过 `gh` / `glab` 按草稿顺序逐个创建 issue（正文末尾附一行 *Generated by NightMe*），回复 issue 编号。草稿之间用 `{{ISSUE:NN}}` 互相引用，创建时替换成真实编号，而且一份草稿只能引用同一组里编号更小的草稿。引用同时是依赖：被引用的 issue 挡着引用它的 issue，这条关系写在平台自己的关系图上，所以 `/gtw fix *` 会等前置 issue 关闭之后才动依赖它的那个；平台不收这条关系时只警告，issue 照样建好。创建前先校验全部草稿，任一不合法就一个都不建；中途失败时已建的 issue 照常保留，再跑 `/gtw new -y` 只建剩下的。这一步不经过 agent。

issue 标题遵循 Conventional Commits，`/gtw fix` 据此生成可读的分支名。草稿存放在 `~/.nightme/issue-drafts/` 下每个 chat 一个目录，一个 issue 一个文件（`01.md`、`02.md`……）；`/gtw new` 会清空它，`/gtw new -y` 每建好一个 issue 就把对应草稿换成 `NN.created` 记录，agent 据此不会再重写已建好的 issue。

### 2. 开发：`/gtw fix`

**`/gtw fix <issue-id>`** 先 sync 默认分支，按 issue 标题创建 worktree 和分支，给 issue 打上 `nightme/wip` 标签，把 chat 的 CWD 切进 worktree，跑 `fix` hooks，再把 issue（正文和附件）派发给 chat 当前的 agent。

- **先评估（默认）** — agent 对照代码核实 issue，贴出覆盖设计和验收标准的实施计划后停下等你。在 chat 里审过方案，再让 agent 动手。
- **`-y` / `--yes`** — agent 按 issue 写明的设计实现，并逐项报告验收结果和证据。

**`/gtw fix --name <branch>`**（或 `-n`）创建一个不关联 issue 的本地 worktree，由你自己指挥 agent。和带 issue 的模式一样，它会先 sync 默认分支：chat 必须停在主仓库（不能在 worktree 里），仓库需要有 `origin` remote，主仓库工作区不能有未提交改动。

**`/gtw fix *`** 自己从待办队列里取下一件事：挑一个 issue，跑完全一样的流程，然后告诉你挑中了哪个 issue。队列在 tracker 上——NightMe 可以动的 issue 带着 `nightme/assigned` 标签，由 `/gtw assign <issue-id>`、人、或者 tracker 上的外部自动化加上；fix 保留这个标签，再打上 `nightme/wip` 表示认领。只有只带 `nightme/assigned` 一个标签的 issue 才在队列里：再带任何一个 `nightme/*` 状态 label 就说明别的 agent 正在做它。队列里最老的可选项胜出：前置依赖还没落地的，分支本地已经存在的，或者已经开了 PR 的，都会被跳过。依赖关系取自平台自己的 issue 关系图——GitHub issue dependencies、GitLab blocking issues（Premium）——所以"先做前置"不靠 issue 正文里的文字；平台不提供关系图时队列只按年龄排序，回复里会说明这一点。当队列里没有可选项时，命令会说明原因，并请人在几分钟后叫醒它，而不是直接失败。被认领的 issue 靠 `nightme/wip` 标签离开队列，这个标签到 `/gtw pr --ready` 把 issue 挪到 `nightme/ready`、或者 `/gtw close --done` 收尾 issue 时才摘下来。

**`/gtw assign <issue-id>`** 给 issue 贴上队列标记 `nightme/assigned`，`/gtw fix *` 就会挑它；**`/gtw assign <issue-id> --remove`**（或 `-r`）把标记摘掉。它只改 issue 上的标签，别的一概不碰——不建 worktree、不建分支、不派发 agent、不写状态文件——所以你不用离开 chat 就能往队列里放东西、或者把它清空。自动流程自己不这么做：`/gtw fix` 只认领（打 `nightme/wip`）并保留队列标记，`/gtw close --done` 收尾状态标签也保留它，`/gtw pr --ready` 把认领挪到 `nightme/ready`。别的 agent 正在做的 issue 无论标记怎么贴都不在队列里——标记是你入队的动作，别的 `nightme/*` 标签才是占住它的东西。

**`/gtw back`** 临时离开 fix worktree 而不拆掉它——chat 的 CWD 回到仓库根目录并 sync 默认分支，worktree、分支和未提交的改动都留在磁盘上。**`/gtw back <branch>`** 再切回去：参数是 worktree 分支名的**前缀**，所以 `42-feat` 就能进入 `42-feat-login-state-expires` 所在的 worktree。出发点可以是主仓库根目录，也可以是同一个仓库里任一 worktree 的根目录——从一个 worktree 跳进另一个时，前一个的目录、分支、未提交的改动和状态文件都原样留着。前缀命中多个分支时，分支名完全相等的那个优先；都不相等时命令把这些分支列出来，不替人猜。手工建的 worktree 同样能进——分支名就是把手——但 nightme 不往里面写自己的状态文件，`/gtw close` 因此拆不掉一个不是 nightme 建的 worktree 和分支。

> **`/gtw sync`**（`git checkout <default> && git pull --rebase origin <default>`）是主仓库操作，在 worktree 里会拒绝执行。`/gtw fix`、不带参数的 `/gtw back`、`/gtw close` 都已经自带 sync，整个流程里不需要手动调用。

### 3. 交接：`/handoff` · `/resume`

agent 的上下文太长，或者剩下的工作更适合换一个 agent 时：

1. **`/handoff <name>`** — agent 把任务状态（目标、已完成、未完成、下一步）写进 `~/.nightme/handoff/<name>.md`。
2. 清空重来：`/new` 重置当前 agent 的上下文，或 `/use <agent>` 切换 agent。
3. **`/resume <name>`** — agent 读取交接文件，在同一个 worktree 里接着做。

### 4–6. 交付：`/gtw commit` → `/gtw push` → `/gtw pr`

1. **`/gtw commit [-a <agent>]`** — 一个 one-shot agent 暂存 worktree 里的改动，提交成一个或多个 Conventional Commits（`<type>(<scope>): <subject>`）。NightMe 会校验 commit 确实落地、worktree 已干净。遇到合并冲突或 detached HEAD 时拒绝；worktree 干净时没有可提交的内容，报失败。不会 push。**`--continue`** 把本聊天上次*失败*的提交接着做：跑到过 agent 的那次重开它的 session，没跑到 agent 的那次重放给它的 prompt；配 `-a <别的 agent>` 就是把活儿交给那个 agent —— session 属于跑它的 agent，交接只能靠重放 prompt。续跑在失败那次所在的 worktree 上干活，不管 chat 的 CWD 现在指向哪里。**`-g`** 把这次的 agent 设成以后 `/gtw commit` 的默认，**`-g --unset`** 再把这个默认拿掉。
2. **`/gtw push`** — 把分支推到 `origin`。只接受干净的 worktree：有未提交改动时拒绝，并提示先跑 `/gtw commit`。分支没有远端没有的 commit 时没有东西可推，报失败。
3. **`/gtw pr [-a <agent>] [--ready]`** — 一个 one-shot agent 根据分支改动写出 Conventional Commits 标题和结构化正文；关联 issue 的修复由 NightMe 追加 `Closes #<id>`，并以一行 *Generated by NightMe* 签名收尾，然后创建 PR / MR。分支必须已在 `origin` 上；该分支已有打开的 PR 时，回复里直接给出链接。加 **`--ready`** 时，关联的 issue 也从 `nightme/wip` 挪到 `nightme/ready`，PR 自己也贴上 `nightme/ready`（PR 已经开出来，活就不再是「进行中」，而是「等 review」；PR 才是评审单元，issue 和 PR 两边都记着这个状态）。 **`--continue`**、**`-g`**、**`-g --unset`** 的用法与 `/gtw commit` 完全一样。
4. **`/gtw pr view [number]`** — 读一个 PR 现在能不能合。不带编号时读 chat 当前分支上的 open PR，带编号时读那个 PR。平台在后台算合并性，所以命令会等这个计算跑完，而不是把「还没算出来」当成答案。回复里说清楚这个 PR 是可合并、有冲突、落后 base，还是被平台挡着；同一批事实也以 `mergeable` / `conflict` / `merge_state` 交给程序读。它只读不写：不跑 hook、不改 label、不开 PR。

`commit` 和 `pr` 使用的 agent 按优先级取：`-a <agent>`，其次 `~/.nightme/gtw.yml` 里的 `commit.agent` / `pr.agent`，最后是 chat 当前的 agent。 **`/gtw commit -a <agent> -g`** 把这个 agent 写进 `~/.nightme/gtw.yml` 的 `commit.agent`（`/gtw pr -a <agent> -g` 写成 `pr.agent`），之后不带 `-a` 的运行就用它；**`/gtw commit -g --unset`** 再把这个键删掉。被记住的那次运行按 chat、按命令各记一条，只存在内存里 —— daemon 重启就没有了。

### 7. 收尾：`/gtw close [--done]`

**`/gtw close`** 结束这一轮 fix 的本地会话：删掉 worktree，强制删除本地分支，把 chat 的 CWD 切回仓库根目录，并 sync 默认分支。tracker 上的状态原样不动——issue 保留它的标签，这个分支开出的 PR 也保留它的：结束本地会话并不等于活儿做完了，PR 可能还在 review 里，方案可能要重做，也可能只是机器上的磁盘要腾出来。过期的认领——没人再做的 issue 上留着的 `nightme/wip`——由人在 issue 页面上摘掉，卡片会把 issue 号写出来，方便找。**`/gtw close --done`** 才表示「做完了」：issue 上除队列标记 `nightme/assigned` 以外的 `nightme/*` 标签全部摘掉，贴上 `nightme/done`，这个分支开出的 PR 上的 `nightme/*` 标签也摘掉，两边都写着这份活儿做完了；PR 那一步失败只告警——PR 上的标签是记账，拆除不等着它。PR 的编号在拆除之前取：先读这个工作区的 PR 缓存，缓存没有再问平台——分支必须还在，平台才查得到它开出的 PR，CLI 跑在仓库根目录，worktree 没了它也有地方待着。worktree 有未提交改动时拒绝——先 commit、stash 或丢弃。哪一步失败，worktree、分支和状态文件都留在原处；带 `--done` 时 issue 的标签也会被还原，重跑 `/gtw close` 时从同一个状态开始。删分支失败是例外：那时 worktree 已经没了，只剩分支引用要手工清掉。

### 卡住时：`/gtw abort`

**`/gtw abort`** 取消这个 chat 里正在跑的那条 `/gtw` 命令——它占着这个 chat 的串行链，后面所有 `/gtw` 命令都在等它。被取消的命令不发送自己的卡片：abort 卡片会写明取消的是哪条命令、已经跑了多久；排在它后面的 `/gtw` 命令随后照常继续。

### Hooks——把开发环境一起带过去

AI 工具的索引（CodeGraph、语言服务器、缓存）一般放在仓库里。每个 worktree 是新 checkout——都要重建。Hooks 把这件事自动化了。

最常见的是 `fix: hooks: after`——在 `/gtw fix` 开新 worktree 之后立刻跑，让新 worktree 的 dev env 就地装起来：

```yaml
# ~/.nightme/gtw.yml
fix:
  hooks:
    after:
      - codegraph init                # 重新索引新 worktree
      - npm install                   # 装依赖
      - go mod download               # 下载 Go modules
```

每个命令（不只是 `fix`）都有 `hooks.before` 和 `hooks.after`：

| Hook | 触发时机 | 典型用途 |
|---|---|---|
| `before` | 主流程之前 | 记录起始 SHA、拍状态快照 |
| `after` | 主流程之后（即使失败也跑） | 重新索引、装依赖、暖缓存 |

铁律（来自代码）：

- v1 只支持 **shell hook**——其他类型会告警并跳过。
- Hook 失败 **绝不阻塞主流程**。挂了就在回复里挂个 `⚠️` 提示，主命令继续。
- stdout / stderr 全部回显，能看到实际跑过什么。
- 单个 hook 默认 30s 超时。

### 输出语言——commit / PR / issue 正文

`/gtw commit`、`/gtw pr`、`/gtw new` 写出来的文本用什么语言，以前完全由模型
自己决定——同一个仓库里中英文提交混排。设一次语言，之后生成的文本都跟着它走。

语言配置在 `~/.nightme/gtw.yml`，分两个作用域：

| 作用域 | 配置键 | 生效范围 |
|---|---|---|
| 用户级 | `lang:` | 所有仓库 |
| 仓库级 | `repos.<host>/<owner>/<repo>.lang:` | 仅该仓库 |

仓库键由 `origin` remote URL 自动解析出来，你不用手写。仓库级优先于用户级；
两级都没设时语言是 `English`。

```yaml
# ~/.nightme/gtw.yml
lang: 简体中文            # 所有仓库

repos:
  github.com/cnlangzi/nightme:
    lang: zh-CN           # 仅该仓库
```

`/gtw config` 的四种形式：

| 命令 | 作用 |
|---|---|
| `/gtw config lang` | 回显生效语言及其来源作用域 |
| `/gtw config lang <value>` | 设置当前仓库的语言 |
| `/gtw config -g lang <value>` | 设置所有仓库的语言 |
| `/gtw config --unset lang` | 删除该条目（加 `-g` 删用户级） |

语言值是自由文本——`简体中文`、`zh-CN`、`Simplified Chinese` 都可以。结构化
标记不论什么语言都保持英文：`## Summary by NightMe`
标题、PR 分类标签（含 `Deviations from Issue #<id>:`）、`Risk:` 行、
`Issue: #<id>` 与 `Closes #N` trailer、
Conventional Commits 的 type 关键词。issue 标题保持英文 / ASCII——分支名是从它
派生的。

---

## Workflow 与个人 Agent (`/me`)

**workflow** 是一份 YAML，写清楚做什么、能走多远。它是唯一的自动化产物：同一份文件既是 agent 照着走的计划，也是它不能越过的边界。workflow 放在 `~/.nightme/workflows/` 下面，一个 workflow 就是一个 bundle：里面放着 `workflow.yml` 的目录。workflow 的名字就是它的 bundle 在这个目录下的路径：`fix-issue/workflow.yml` 就是 workflow `fix-issue`，`nightme/coder/workflow.yml` 就是 workflow `nightme/coder`。

不带 owner 的名字就是项目自己的命名空间：`coder` 就是 workflow `nightme/coder`。不过同名的工作流更具体——workflows 目录里要是自己有一个叫 `coder` 的 workflow，先跑的是它，`nightme/coder` 是兜底的那个。

agent——`/me`——在你发起它的那个 chat 里跑一个 workflow。每条命令都是一条带真实 id 的真实消息，每条命令都回报一个结构化结果，所以它是从事实而不是从文字里决定下一步。

### 检查 workflow

| 子命令 | 作用 |
|---|---|
| `nightme workflow list` | 汇总每个 workflow：名称、title、workspaces、触发器、jobs、版本要求。没加载成功的文件列在表格下面。`--json` 输出机器可读。 |
| `nightme workflow show <name>` | 打印一个 workflow 的解析细节：触发器、jobs、steps。 |
| `nightme workflow run <name>` | 打印执行计划——哪些 step 跑、什么顺序。`--workspace` 覆盖 workspace。 |
| `nightme workflow validate [path...]` | 检查 workflow 文件，把每个问题都报出来：缺 title、一个 step 写了两种类型、schema 里没有的 key。每个问题一行——`path:line:column: message`。不是磁盘上路径的参数会当成 workflow 名字查，所以 `nightme workflow validate nightme/coder` 校验的就是那个 workflow。全部合法时退出码 `0`，有 workflow 不合法是 `8`，给的路径不存在或读不了是 `9`。workflow 要求的 nightme 版本这个构建满足不了时，它是一条 warning，写到 stderr，退出码不变。`--json` 输出机器可读。 |

不带 owner 的名字就是项目自己的命名空间：`coder` 就是 workflow `nightme/coder`。`show`、`run`、`validate` 收全名的地方都收这个短写法。

`run` 是规划 dry-run：只解析和排计划，不真正调 agent。

`validate` 是个 linter：不带路径时检查 workflows 目录，带路径时检查给的文件和目录。路径不存在会报出来，不会被跳过。

### 安装一个已发布的 workflow

`/wf install [-f] <owner>/<name>` 把一个已发布的 workflow 取回来，装进 workflows 目录，个人 agent 在那里找它。地址就是 workflow 的名字：`/wf install nightme/coder` 写到 `~/.nightme/workflows/nightme/coder/workflow.yml`，用 `/me start nightme/coder` 跑它。

不带 owner 的地址就是项目自己的命名空间：`coder` 就是地址 `nightme/coder`。短写法只是地址的另一种写法——`/wf install coder` 取的是同一个文件，落在同一个路径上，回报的 reason 码也一样。

安装过程在 Chat 里显示成三行的清单——下载、校验、写入——每一步都实时更新。下载下来的文件先校验再写；内容没变的文件不会被重写。清单里报的路径是相对 home 的，斜杠一律用 `/`，所以每个系统上读到的都是同一个字符串。

已经装过的地址会被跳过：不问 hub，也不改本地文件。`-f`（`--force`）会再装一次，把本地文件覆盖掉。

`/wf uninstall <owner>/<name>` 把装好的 workflow 拿走：bundle 目录连同里面的每个文件一起删掉，owner 目录里没别的东西时目录也一起删掉。短写法在这里也一样：`/wf uninstall coder` 删掉的是同一个 workflow。

### 写一个 workflow

workflow 在被用到的时候读取：改过的文件在下一次 `/me start` 就生效，不用重启。

```yaml
title: 把队列里的 issue 一个个做完、开 PR，然后回 main 继续
args:
  - name: issue
    default: "*"
on:                                   # 将来给 timer scheduler 消费；本期不实现
  schedule:
    - cron: "0 2 * * *"
jobs:
  ship:
    iterations: 0                     # 0 = 这个 job 一直重复到运行结束
    steps:
      - id: wait
        wait: 5m
        description: 这一轮先等 5 分钟再挑下一个。队列空时这一轮没有活干，这一步就是两轮之间的退避。
      - id: fix
        message: "/gtw fix ${{ args.issue }} -y"
        description: 从 nightme/assigned 队列挑一个 open issue，交给 agent 在 worktree 里修。队列空时它报 200 但没有 data.issue —— 这不是错误，是正常工作流的一个分支：引擎会跳过本轮后面的步、跑 wait 退避 5 分钟，再挑下一个。只有 data.issue 有值，后面的步骤才跑。
      - id: commit
        message: "/gtw commit"
        if: ${{ steps.fix.outputs.data.issue }}
        description: 把 agent 的改动提交成 commit。命令会告诉你修改有没有进到 git 里：data.commits 有数字就是提交上了；commits=0 说明工作区没有可提交的（agent 自己提交过了也是这个结果）—— 那时再决定要不要让 agent 去改。
      - id: review
        message: "/review"
        if: ${{ steps.fix.outputs.data.issue }}
        description: review 当前分支与默认分支的差异，findings 回到聊天里，主 agent 在同一轮逐条判断，只修成立且值得修的项。中断（还有组没跑完）用 /review -c 续跑，换 agent 接手就加 -a；409 就等它结束。404 是异常：fix 本该改出了东西，分支却和 base 一样 —— instruct 让 agent 真正改出来，再跑 commit 和 review；500 是 base 分支没解析出来，也什么都没 review，先弄清 base 再跑 review。
      - id: commit2
        message: "/gtw commit"
        if: ${{ steps.fix.outputs.data.issue }}
        description: 把 review 之后的修改提交成 commit。/review 交付的那一轮里，主 agent 已经逐条判断 findings，并修了成立且值得修的项，不用再 instruct 一遍。data.commits 有数字就是修复已提交，跑 push 继续。commits=0 说明工作区没有改动，看主 agent 的汇报：没有该修的 findings 就是正常，跑 push 继续；有该修却没修的，才让 agent 去改。
      - id: push
        message: "/gtw push"
        if: ${{ steps.fix.outputs.data.issue }}
        description: 把分支推到远端。命令会告诉你有没有东西没推：data.commits 是 0 说明本地已经全部在远端（可能 agent 自己推过），那是正常的；commits 有数字说明本地还有没推的，那时回 commit 那一步。
      - id: pr
        message: "/gtw pr"
        if: ${{ steps.fix.outputs.data.issue }}
        description: 给分支开 PR。data.pr_number 有值说明这个分支的 PR 已经开过，这也是正常的，结果够用，跑 back 继续；404 说明分支还没发布到远端（先跑 push），409 说明分支和 base 之间没有 commit（先跑 commit）。
      - id: back
        message: "/gtw back"
        if: ${{ steps.fix.outputs.data.issue }}
        description: 修复做完后回到主仓库目录 —— 下一轮的 fix 必须从 main 开始，worktree 里不允许开下一个 fix（/gtw fix 会报 409）。
```

部署方式：把这份文件写到 `~/.nightme/workflows/fix-issue/workflow.yml`，`/me start fix-issue` 就跑它。没加载成功的文件按它自己的名字报错，旁边的 workflow 照常工作。

`fix` 之后的那些 step 都用 `data.issue` 守卫：挑到了 issue 的 fix 会在结果里报 `issue`，没挑到的不会——所以这个守卫读的就是"挑到了 issue"，这一轮的其余部分会被跳过。

| workflow 字段 | 含义 |
|---|---|
| `title` | 这次运行为了什么。它是模型指令的一部分。必填。 |
| `args` | 这个 workflow 接受的参数。一个参数规格是带 `name` 和可选 `default` 的映射：有 `default` 就是可选参数，没有就是必填参数。 |
| `instruct` | agent 能不能发自由指令。默认 true。 |
| `workspaces` | 这个 workflow 点名的工作区。可选——运行用的是发起它的那个 chat 的工作区。 |
| `requires` | 这个 workflow 需要的版本。可选——不写就在每个 nightme 上都能跑。 |
| `on` | 触发器块。它被解析和展示，目前没有东西会触发它。 |
| `jobs` | 各个 job，每个带一份有序的 `steps`。必填。 |

workflow 也可以点名它需要哪个 nightme：

```yaml
requires:
  nightme: ">=0.10.0"
```

这个值是一段版本约束：一个比较符（`>=`、`>`、`<=`、`<`、`=`、`!=`）加一个版本，逗号表示"且"——`">=0.10.0, <0.12.0"`。运算符必须写。运行开始时检查这条要求：版本太旧的构建会拒绝这次运行，并把两边的版本都说出来。开发版构建和 CI 版构建没有发布版本号，根本不检查这条要求。

一个 job 带 `needs`、`if`、`iterations` 和 `steps`。`iterations` 是这个 job 跑多少轮：不填就是一轮，`0` 是"一直跑到运行结束"，`N` 就是 `N` 轮。`/me start -i <rounds>` 在这一次运行里覆盖它：workflow 的每个 job 都跑命令行指定的那个轮数。一轮在这个 job 的 step 跑完时结束；下一轮从这个 job 的第一个 step 开始，上一轮的 step 产出被清空，每个 step 的预算也重新开始。一轮里一个 step 都没跑的 job 不会再重复——每个 step 都被跳过的这一轮什么也没做。重复的 job 最好带一个 `wait:` step，不然一轮接一轮地跑，追着 chat 的速度。一轮也可以提前结束——这一轮真的没东西可做时由 agent 结束它：这一轮没跑的 step 记成跳过，然后 job 开下一轮。

一个 step 恰好带一种类型：

| step 类型 | 作用 |
|---|---|
| `message:` | 把这段文字发到运行所在的那个 chat。以 `/` 开头的文字是斜杠命令，其它文字是给 coding agent 的一轮对话。 |
| `shell:` | 在 chat 当前所在目录里跑一条 shell 命令。 |
| `use:` | 跑一个已注册的动作——`notify`、`email`、`github_pr_comment`、`github_issue`，或者 `~/.nightme/workflows/actions/` 下的脚本。 |
| `wait:` | 等待一段时间（`5m`）然后回报 ok。 |

| step 字段 | 含义 |
|---|---|
| `id` | 这个 step 的名字。可选——不写就拿到 `<job>#<位置>` 这样的 id。 |
| `if` | 这个 step 要跑的条件。不写就总是成立。 |
| `env` | 这个 step 的命令拿到的环境变量。 |
| `continue-on-error` | 这个 step 失败时链条是否继续。 |
| `description` | 这一步是什么、哪个 outcome 算正常分支、异常时怎么办。决策模型和 chat 模型都读它。 |
| `agents` | 这个 step 依次用哪些 agent 干活。每一项带一个 `mode` 和它适用的 `names`。 |

写了 agent 的 step 按顺序一个个试，某一次坏了就换下一个。`args` 模式把 agent
写在命令行上（`/review -a omp`），`use` 模式在这一次尝试期间把 chat 自己的 agent
换掉——owner 用 `/use` 选的那个不动，但这期间 owner 自己发的消息会走到换上去的
那个 agent。

```yaml
- id: review
  message: "/review"
  agents:
    - mode: use
      names: [omp, claude]
```

agent 的预算是一个数字，对每个 step、每一轮都一样，由 `me.max_judgments` 定。

表达式有 `${{ args.NAME }}`、`${{ steps.<id>.outputs.status }}`、
`${{ steps.<id>.outputs.data.<key> }}`、`${{ needs.<job>.* }}`、`${{ env.NAME }}`
和 `${{ now }}`；`outputs` 这一段可以省略。条件也可以直接写表达式——
`if: steps.fix.outputs.status == 429`——并且可以比较读到的值：运算符有 `==`、`!=`、
`<`、`<=`、`>`、`>=`、`&&`、`||` 和 `!`，函数有 `success()` 和
`empty(x)`。表达式里出现 workflow 没声明的参数，在加载文件时就会被拒绝。

### 配置模型

两个模型能力，都可选，都由你来选：

| 能力 | 配置键 | 作用 |
|---|---|---|
| **System 2——chat 模型** | `me.llm` | 决策模型没把握时驱动这次运行。 |
| **System 1——决策模型** | `me.decider` | 在判断点上决定下一步做什么。 |

```yaml
me:
  llm:
    protocol: chat_completions      # chat_completions | messages
    base_url: https://api.openai.com/v1
    model: gpt-4.1-mini
    api_key: sk-xxxx              # key 本身，就写在配置里
    max_tokens: 4096
    timeout: 10m                   # 一次调用的期限
    headers:                       # 每次请求都带的头
      HTTP-Referer: https://nightme.dev
  decider:
    protocol: decisions           # decisions | systemone
    base_url: https://openrouter.ai/api/v1
    model: typesafe/jev-1.14
    api_key_env: OPENROUTER_API_KEY # 存 key 的环境变量的名字
    min_confidence: 0.8           # 低于这个置信度就升级
  agent: claude                   # 替 owner 思考的 agent
  max_judgments: 50              # agent 在一个 step 一轮里的机会数
```

`protocol` 说的是线协议，不是厂商——厂商由 `base_url` 指向谁决定。`me.llm` 不写 `protocol` 和 `model`、或者 `me.decider` 不写 `protocol` 和 `model`，就等于这一半根本没有配。

**`base_url` 照写照用**——客户端只在自己那段路径前面拼上它：

| `protocol` | 调用的 endpoint |
|---|---|
| `chat_completions` | `<base_url>/chat/completions` |
| `messages` | `<base_url>/messages` |
| `decisions` | `<base_url>/decisions` |
| `systemone` | `<base_url>/systemone` |

从厂商文档里把地址抄下来就能用：不补版本段，也没有默认端点。`timeout` 是一次调用的期限——chat 模型十分钟，决策模型五分钟。

**凭据。** `api_key` 写的是 key 本身，就放在配置文件里；`api_key_env` 写的是存 key 的环境变量的名字——上面是 `OPENROUTER_API_KEY`。两个通道对两个能力都通用：写一个就够，不要两个都写——两个都写时 `api_key` 生效，两个都不写时请求不带任何鉴权头。`config.yaml` 以 0600 写入——不要把它提交进 git。

**三种模式。** 两半里配上一半，agent 就能跑：

| `me.llm` | `me.decider` | 行为 |
|---|---|---|
| 已配 | 未配 | 只有 chat 模型：工具循环决定每一个判断点。 |
| 未配 | 已配 | 只有决策模型：有把握的决定直接执行，其余都问你。 |
| 已配 | 已配 | 决策模型先行，需要升级的交给 chat 模型。 |

配了但建不起来的模型——协议认不出、key 缺失——会记在 `nightme logs` 里并被跳过。daemon 照常起来，`/me` 会说明它为什么跑不了。

### 跑一个 workflow

| 命令 | 作用 |
|---|---|
| `/me start <workflow> [args...] [-i <rounds>]` | 在当前 chat 里启动一个 workflow。`-i` 指定这个 workflow 的每个 job 跑多少轮。不带 owner 的名字就是项目自己的命名空间：`coder` 就是 workflow `nightme/coder`。 |
| `/me reply <text>` | 回答运行正在等的问题。 |
| `/me pause` | 当前这一步跑完后停下。 |
| `/me resume [note]` | 把运行所在的那一步再跑一遍；这一轮里它的预算重新开始；note 是你的指示。正在跑的那一步、已经成功的那一步、还没跑过的那一步都不会再跑一遍：这时回答会点出那一步的名字和为什么没跑。`/me resume` 不会打断正在跑的那一步。 |
| `/me next [note]` | 跳过运行所在的那一步：计划继续往下走，这一步产出的事实留着；note 是你的指示。命令还在跑的那一步会被跳过：它发到 chat 的那条命令被放弃，运行继续走这个 job 的下一步。那条被放弃的命令不会被取消——它归 chat 所有，它跑完时产出什么就落在 chat 里。已经成功的那一步、以及干活的那一步不是 chat 命令（shell、wait、action），都不会被跳过：这时回答会点出那一步的名字和为什么没跳过。 |
| `/me stop` | 取消这次运行，并在 chat 里留下一份这次会话的记录。停止和记录写在同一张卡上：`/me stop` 这条消息的卡片。chat agent 自己在做的事照旧做完。 |
| `/me status` | 把运行的状态再贴出来一次：chat 已经为 `/me status` 这条消息留的那张卡片上，是运行的阶段、轮次树和这一轮的清单。 |

`/me pause`、`/me resume`、`/me next`、`/me status` 的答案和运行的状态在同一张卡片上：chat 已经为这条命令留的那张卡片。命令的回答是第一条，后面跟着状态——一张卡片，一处看完。

`/me start` 的参数按 workflow 声明的顺序填：位置参数填下一个还没被占用的参数，`name=value` 形式的参数按名字指定。

`/me resume` 和 `/me next` 在命令当下就决定要对运行所在的那一步做什么，答案也跟着这个决定走：有东西可做才给承诺，没有东西可做就说清楚为什么没做——回答会点出那一步的名字和没发生的事。两条命令都会把控制权交回运行：等着你的运行会继续走，不管这条命令对那一步做了什么决定。

| 运行和那一步的状态 | `/me resume` | `/me next` |
|---|---|---|
| 运行在等一个回答 | 拒绝：用 `/me reply` 回答它 | 拒绝：用 `/me reply` 回答它 |
| 那一步的命令正在跑 | 那一步不再跑一遍；命令说清楚为什么 | 那一步被跳过，它发到 chat 的那条命令被放弃 |
| 那一步正在干活，而且不是一条命令 | 那一步不再跑一遍；命令说清楚为什么 | 那一步不被跳过；命令说清楚为什么 |
| 那一步已经成功 | 那一步不再跑一遍；命令说清楚为什么 | 那一步不被跳过；命令说清楚为什么 |
| 那一步失败或被取消 | 那一步再跑一遍 | 那一步被跳过 |
| 那一步还没跑过 | 计划自己跑它 | 那一步被跳过 |
| 运行正在干活 | 命令说清楚为什么 | 命令说清楚为什么 |

`/me next` 跳过命令还在跑的那一步时，决定不等运行的下一轮：运行在等那条命令，等下一轮就等于等命令跑完，命令不回来操作者就卡住了。那一步当场被跳过，运行继续走这个 job 的下一步。那条命令本身不会被取消——它归 chat 所有，它跑完时产出什么就落在 chat 里。

干活的那一步如果不是 chat 命令（shell、wait、action），它就归运行自己：运行在它跑完之前走不下去，所以命令不做任何决定，只说清楚为什么。

以 `-` 开头的 token 是 flag。`-i <rounds>`（或 `--iterations <rounds>`）指定这次运行里 workflow 的每个 job 跑多少轮——`0` 是"一直跑到运行结束"，跟文件里的 `iterations: 0` 一个意思。这个轮数只属于这一次运行：文件里的轮数不变，下一次 `/me start` 照旧用它。`--` 之后的 token 都归 workflow：以 `-` 开头的参数值要这样才能传给 workflow。

没有工作区的 chat 会被拒绝——`No active workspace. Send /cwd <path> first.`。这次运行继承 chat 的工作区和 agent，一个 chat 同时最多有一次运行。

**运行就在发起它的那个 chat 里干活。** agent 走的每一步都是那个 chat 里一条真实消息，前面带一个机器人标记：

```
🧑‍💻: /gtw fix * -y
🧑‍💻: /review
```

回执、reaction 和权限卡片都挂在这条消息上，跟你自己发的消息一样。运行的概览是 chat 里的一张卡片：哪一步在跑、上一次是谁做的决定、token 用了多少。运行的每个 job 的每一轮都有自己的一张卡片，chat 里因此留着这次运行一路是怎么走过来的。这些卡片都挂在运行自己发的一条消息下面，那条消息用一句话说清下面那张卡片是什么。运行的卡片就是 chat 已经为 `/me start` 这条消息留的那一张；运行的状态落在 chat 已经为 `/me pause`、`/me resume`、`/me next`、`/me status` 这条消息留的那一张上。运行提问时，可选项会变成卡片上的按钮：点一下就是答案。问题本身不会进 agent——它只是 chat 里的一条消息，不是对话的一轮。

运行结束都会在 chat 里留下一份这次会话的记录：说清这次运行怎么结束的、为什么结束、做了什么、哪里出了问题、模型在判断点上做了什么决定——整场会话的事实、出错的动作逐条列出、模型做过的判断。记录在运行收尾之后才贴出来，卡片上没有按钮：这次运行已经结束。运行自己跑完的，也会留下记录。记录默认写在运行的卡片上；被操作者停掉的运行，记录写在 `/me stop` 这条消息的卡片上——停止和记录是同一张卡。这两行按到达的顺序落在卡上：记录可能先于「运行已停止」那一行出现。

卡片就是运行自己的回执。卡片上还带着运行上一次的决定和运行自己的话。运行的工具调用会离开卡片，出现在 chat 里，是卡片下面的一对 `● call` / `⎿ result`，和 coding agent 的一样。chat 的 `/tools` 设置像对待 coding agent 一样对待这些事件：在 chat 用 `/tools on` 打开之前，它们都是隐藏的。`/think` 对运行不再起作用：运行的话就在卡片上，不会另发一张思考卡片。

能这样跑的 channel 有两个：飞书和 Telegram。其他 channel 上 `/me start` 会说明原因并拒绝。

运行的生死只归 `/me` 管：`/close`、`/stop`、`/new` 结束的是 chat 的会话，不是这次运行。运行期间有人在 chat 里说话，就是把 chat 拿回去了——当前这一步跑完运行就停下，`/me resume` 把控制权交回运行。

运行只活在启动它的那个 chat 和 daemon 的内存里：它不写任何文件，也不活过 daemon 重启。daemon 回来之后，那个 chat 里已经没有运行了——`/me status` 说这个 chat 里没有运行，`/me resume` 和 `/me next` 也用同样的理由拒绝，你重新发起一次就行。daemon 关掉时，它手上的运行就停在那里，一声不吭：chat 里留下的卡片还在，最后一张仍然写着「运行中」。

### 快路径与判断点

workflow 说了下一步是什么，所以大部分步骤根本不需要模型。

- **就绪集**是那些 job 的 `needs` 都满足、`if:` 也成立的未跑步骤。同一个 job 里只算第一个这样的步骤。
- 就绪集只有一个元素、并且上一步的结果是 `ok` 或 `noop` 时，这一步照原样跑。不问模型。
- 其它都是**判断点**：就绪集空了或者分叉、上一步没有以 `ok` 或 `noop` 收尾、或者一条命令还在等回答。这时由 agent 决定——它挑下一个节点、修当前这一步，或者结束这次运行。
- 一个 job 的这一轮跑完时，它开下一轮，而不是结束这次运行：这一轮的 step 产出被清空，每个 step 的预算也重新开始。

agent 在每个 step 上有一个预算：一个数字，每个 step、每一轮都一样，由 `me.max_judgments` 定（默认 50）。一次机会是这次 step 自己的执行、agent 判定这一步被跳过、为它发出的一条 nightme 命令或一段自由指令，或者 chat 模型一轮没有工具调用的回答。运行所在那个 step 的预算用完时，运行暂停下来，在 chat 里说清楚；`/me resume` 把这一步再跑一遍，那个 step 的预算重新开始。

除了每个 step 的预算之外没有别的预算：一次运行结束于计划跑完、agent 调用 `finish`，或者你发 `/me stop`，或者 daemon 关掉。chat 模型一轮没有工具调用的回答、chat 模型调用失败，都不结束运行——运行会再问一次，界限由预算给出。

agent 在判断点上给出一个指令：`resume`（修好之后把坏掉的那一步再跑一遍）、`next`（跳过判断点说的那一步，让引擎继续往下走）、`ntm_<command>`（以你的身份跑一条 nightme 命令）、`agent`（问 owner 的思考为什么这一步失败）、`instruct`（给 chat 发一段自由指令）、`answer_choice`（回答 chat 在等的一个提示）、`ask_human`（问你）、`repo_status`（读分支和工作树）、`wait`（等一会儿再看——后台还有活在跑时）、`end_round`（结束当前 job 的这一轮：没跑的 step 记成跳过，然后开下一轮）、`finish`（结束运行）。`resume` 和 `next` 不接 step：运行知道判断点说的是哪一步，下一步跑什么由引擎决定。运行不允许做的事会以错误回来，agent 自己纠正。

### 结果模型

每条命令都回报一个结构化结果：一个状态、一行人话、还有它知道的事实。

| 状态 | 意思 |
|---|---|
| `2xx` | 工作按要求做完了——或者没事情可做，那也算做完了。 |
| `4xx` | 请求或者现场拒绝了它：命令行写错、issue 不在那里、分支挡着路。 |
| `5xx` | 坏了：agent 没跑成、worktree 读不了、平台连不上。 |
| `499` | 有人把它停了。 |
| `0` | 没有人给出结论。 |

状态是 HTTP 状态码，它的类别说明工作走了哪条分支：`2xx` 是正常分支，`4xx` 与 `5xx` 是异常。**因为有东西才跑**、却发现没东西可做的命令报 `2xx`——是哪种情况由**事实**说明：没有 `issue` 键，或者 `commits=0`。

一个 step 的结果会流到后面步骤的表达式里：结论是 `${{ steps.<id>.outputs.success }}`，状态是 `${{ steps.<id>.outputs.status }}`，人话是 `${{ steps.<id>.outputs.statusText }}`，事实放在 `${{ steps.<id>.outputs.data.<key> }}` 下面。

### 跑不起来的时候

| 消息 | 意思 |
|---|---|
| `there is no workflow named "<name>" (known: ...)` | 没有名字叫这个的 workflow。 |
| `neither me.llm nor me.decider is configured` | 两个模型都没配，agent 没有可决策的东西。 |
| `me.llm.protocol is not set (known: ...)` | chat 模型没有填协议名；已经注册的协议列在后面。 |
| `me.llm.model is not set` | chat 模型没有填模型名。 |
| `me.decider.protocol is not set (known: ...)` | 决策模型没有填协议名；已经注册的协议列在后面。 |
| `me.decider.model is not set` | 决策模型没有填模型名。 |
| `the chat model could not be built: ...` | chat 模型的配置建不起来。 |
| `the decision model could not be built: ...` | 决策模型的配置建不起来。 |
| `there are no workflows in <dir>` | workflows 目录里没有 workflow。 |
| `me is disabled: the workflows in <dir> cannot be loaded: ...` | workflows 目录里的 YAML 写坏了。 |

workflows 目录里的 YAML 写坏了，个人 agent 起不来——`nightme logs` 会报出来。daemon 照常起来，`/me` 用加载错误拒绝每一次运行。

模型配了但建不起来，只停掉那一个模型：daemon 照常起来，agent 用还在的那个模型照常工作，`nightme logs` 报出这个失败，`/me` 说清楚是哪个键坏了。

### 护栏与参考

| 护栏 | 边界 |
|---|---|
| step 预算 | `me.max_judgments` 给一个 step 在一轮里的机会数，按轮算。 |
| 轮数 | 一个 job 是 `iterations`——它跑多少轮。 |
| step 超时 | 每条命令三十分钟。 |
| 停滞检测 | 十分钟没有心跳。 |
| token 预算 | 一次运行在 chat 模型上能花的 token。 |

完整参考——schema、policy、工具、两个模型能力和护栏——见 [`docs/WFE.md` §8](./docs/WFE.md#8-runtime-architecture)。

## Slash commands

Chat 级别的斜杠命令。`/gtw` 子命令见 [它们自己的 section](#git-team-workflow-gtw)，这里不列；`/me` 子命令——`/me start` · `/me reply` · `/me pause` · `/me resume` · `/me next` · `/me stop` · `/me status`——见 [它们自己的 section](#workflow-与个人-agent-me)。

| 命令 | 干什么 |
|---|---|
| `/cwd <path>` | 绑定这个 Chat 到一个工作区。会校验路径，下次发消息时 lazy-spawn。 |
| `/use <agent>` | 切换当前 agent（`claude` / `codex` / `dsh` / `opencode` / `copilot` / `omp` / `pi` / `mcode` / `kiro` / `grok`）。前一个 agent 切到后台继续跑——任务推进、结果照常回，只是新消息不再路由给它。 |
| `/stop` | 停掉当前 agent 上的 in-flight turn。会话留着，队列里的消息继续流。 |
| `/steer <msg>` | 停掉 in-flight turn 并把 `<msg>` 插到队首。下个 turn agent 第一眼看到的就是这条。 |
| `/close [agent]` | 终止当前工作区里 AgentSession 的 bridge 进程。AgentSession 记录保留——下次发消息触发 respawn 时会用 `--resume <sessionID>` 接着聊。 |
| `/new [agent]` | 重置 agent 对话上下文（Claude Code 的 `/clear` 等价）。进程保留，队列清空。 |
| `/watch on\|off` | 当前 Chat 的消息监听模式（默认群内只听 `@bot` / `@_all`）。 |
| `/think on\|off` | 是否在回复卡里展示 agent 思考过程。 |
| `/tools on\|off` | 是否展示每个工具的独立线程回复（默认关）。 |
| `/handoff <name>` | 把当前任务序列化到 `~/.nightme/handoff/<name>.md`，下一个 agent（或新 session）从任意目录接手。 |
| `/resume <name>` | 在当前 session 里继续 `~/.nightme/handoff/<name>.md` 描述的任务。 |
| `/review [-a\|--agent <agent>] [-g\|--global] [--unset] [-c\|--continue] [-s\|--submit] [--abort] [-t\|--timeout <dur>]` | 当前分支对比默认分支做 review（PR 模式），findings 注回当前 chat。chat 的 agent 在同一轮对照当前工作区逐条判断，只修成立且值得修的项并跑相关检查，其余说明理由；不 commit、不 push。`--agent` 指定用哪个 agent 跑 review；`-g` 把它存成 `~/.nightme/config.yaml` 里的全局 `review.agent`；`--unset` 删掉这个全局设置。`-c` 续跑本 chat 上一次 review 中失败的 group：重新打开那些 group 的 agent session，给它们发 "continue"；带上 `-a` 就是换一个 agent 接管那几组——拿每组当初那份 prompt 在新 agent 上重放。`-s` 是没跑完的 review 的另一条收尾路：失败的 group 被永久放弃，跑完的那几组的 findings 照常交给 chat 的 agent —— 卡片上写明放弃了几组。`--abort` 停掉本 chat 正在跑的 review —— 它的 agent session 被关掉，停掉的 group 还能用 `-c` 续跑。`--timeout` 定一个 subagent 最长能沉默多久（默认 30m，`0` 表示关掉）：沉默超过这个窗口时先探一次这个 subagent 的 bridge —— 桥还应答就是它在忙，继续跑并重新计满窗口；桥不应答才把它关掉、报成超时，并且还能用 `-c` 续跑。阈值依次取自 flag、`~/.nightme/config.yaml` 里的 `review.timeout`、内置默认值。review 这一轮本身没有时限：一直跑到用户中止或 daemon 关闭为止。 |
| `/wiki init [--modules] [--llmstxt] [--arch]` | 读码、分模块、写每个模块的 wiki 文件——把仓库 wiki 作为项目资产。 |
| `/queue <message>` | 把一条消息作为独立 Prompt 追加进队列。 |
| `/wf install [-f] <owner>/<name>` | 把一个已发布的 workflow 装进 workflows 目录。地址就是 workflow 的名字：`nightme/coder` 装成 `~/.nightme/workflows/nightme/coder/workflow.yml`，用 `/me start nightme/coder` 跑。安装过程显示成一张清单——下载、校验、写入。已经装过的地址会被跳过；`-f` 会再装一次。不带 owner 的地址就是项目自己的命名空间：`coder` 就是地址 `nightme/coder`。 |
| `/wf uninstall <owner>/<name>` | 删掉一个装好的 workflow。bundle 目录连同里面的每个文件一起删掉，owner 目录里没别的东西时目录也一起删掉。短写法在这里也一样：`coder` 就是地址 `nightme/coder`。 |
| `/help` | 在 Chat 里列出所有斜杠命令。 |

`!cmd` 在当前 Chat 的 CWD 里直接跑 shell 命令——规则见 [Shell mode](#shell-mode)。

任何不匹配斜杠命令（或 `!cmd`）的消息，都会被透传到底层 agent 当作普通 prompt——跟你直接在 Claude Code 自己的 CLI 里发消息一样。NightMe 不拦截也不改写；agent 收到原样消息，会运行它自带的斜杠命令（例如 Claude Code 的 `/clear` / `/compact` / `/init` 等）。

## For developers

### Architecture (advanced)

```
┌─────────────┐    ┌─────────────┐    ┌──────────────────────────┐
│  Channel    │ →  │  Gateway    │ →  │  ChatSession (per chat)   │
│  (Feishu,   │ ←  │  (router +  │ ←  │  ├─ AgentSession pool     │
│   Web TUI)  │    │   binding)  │    │  │  (agent, cwd) 1:1       │
└─────────────┘    └─────────────┘    │  ├─ InputBuffer FSM       │
                                     │  ├─ readPump              │
                                     │  └─ EventHandler          │
                                     │           ↓               │
                                     │  AgentSession → Bridge    │
                                     │     (PTY / ACP / SDK /    │
                                     │      JSON-IO / RPC)       │
                                     │           ↓               │
                                     │       Agent CLI           │
                                     └──────────────────────────┘
```

- **Channel** 拥有 transport。
- **Gateway** 路由入站。`inbound` 子包负责斜杠命令派发链；其它都转发到 ChatSession 的 active AgentSession。
- **ChatSession** 是每个 chat 的 context。拥有 AgentSession 池和 InputBuffer FSM。daemon 重启之间持久化。
- **AgentSession** 是每个 CLI 进程的句柄。每个 `(agent, cwd)` 一份，`/use` 和 `/cwd` 切换之间保活。
- **Bridge** 是每个 agent 的 transport——`acp`、`claudecode`、`codex`、`copilot`、`dsh`、`grok`、`kiro`、`mcode`、`omp`、`opencode`、`pi` 或 `pty`（在 `internal/bridge/` 下），按 CLI 支持情况选。

完整责任表见 [`docs/SPEC.md`](./docs/SPEC.md) §1，"Channel 是 dumb renderer" 的设计动机见 §0.1。

### Configuration

NightMe 从 `~/.nightme/config.yaml`（或 `$NIGHTME_CONFIG` 指定的文件）读 YAML。环境变量可覆盖：`NIGHTME_<SECTION>_<KEY>`（如 `NIGHTME_PRIMARY`）。

```yaml
primary: claude                          # 全局默认 agent

agents:                                  # 列表：每项 = name / bridge / command
  - name: claude
    bridge: claude
    command: "claude --dangerously-skip-permissions"
  - name: codex
    bridge: codex
    command: codex
  - name: opencode
    bridge: opencode
    command: opencode
  - name: pi
    bridge: pi
    command: "pi"
  - name: dsh
    bridge: dsh
    command: dsh
  - name: copilot
    bridge: copilot
    command: copilot       # bridge 默认注入 `--allow-all-tools --acp --stdio`
  - name: omp
    bridge: omp
    command: omp           # bridge 默认注入 `--mode rpc --approval-mode yolo`
  - name: mcode
    bridge: mcode
    command: mcode         # bridge 起 `mcode acp`
  - name: grok
    bridge: grok
    command: grok          # bridge 起 `--no-auto-update --sandbox off agent --always-approve stdio`

feishu:
  app_id: "cli_xxxxxxxxxxxxxxxx"
  app_secret: "xxxxxx…xxxx"
  verification_token: ""
  encrypt_key: ""

session:                                 # 初始 PTY + aggregator 参数
  default_pty_cols: 80
  default_pty_rows: 24
  output_chunk_size: 4096        # bytes
  output_flush_interval_ms: 200  # milliseconds

logging:
  level: "info"          # debug | info | warn | error
  file: ""               # 空 = stdout；非空 = 文件路径

paths:
  data_dir: "~/.nightme"  # chat_sessions.json + agent_sessions.json 的根
```

`/gtw` 工作流读的是 **另一个文件**：`~/.nightme/gtw.yml`——见上文的 [Hooks 那一节](#hooks把开发环境一起带过去)。

个人 Agent 的模型配置在 `me:` 下——见 [个人 Agent 一节](#个人-agent-me)。

完整 schema 和每个 bridge 的说明见 [`configs/nightme.example.yaml`](./configs/nightme.example.yaml)。

日志写到 `~/.nightme/nightme.log`（权限 `0600`），JSON 格式。属性名里含 `secret`、`token`、`password` 的会被自动改成 `***REDACTED***`。

### Documentation

| 文档 | 内容 |
|---|---|
| [`docs/README.md`](./docs/README.md) | 文档模型——新内容该放哪一层。 |
| [`docs/PRD.md`](./docs/PRD.md) | 产品定义——做什么、为什么做、为谁做。不讲技术。 |
| [`docs/SPEC.md`](./docs/SPEC.md) | 技术架构——组件、数据流、NFR。 |
| [`docs/FEATURES.md`](./docs/FEATURES.md) | 功能索引——每个 F-XX 一行。 |
| [`docs/CHANNEL.md`](./docs/CHANNEL.md) | 多 channel 架构——所有有凭据的 channel 自动并行启动，per-channel session 隔离。 |
| [`docs/CHATSTORE.md`](./docs/CHATSTORE.md) | `chat_sessions.json` 真相源、ChatSession hydrate、AgentSessionPool。 |
| [`docs/WFE.md`](./docs/WFE.md) | Workflow YAML + 引擎运行时架构——触发器、步骤、bot↔wfe 边界。 |
| [`docs/REVIEW.md`](./docs/REVIEW.md) | `/review` 设计——分流层次与 review 契约。 |
| [`docs/me.md`](./docs/me.md) | 个人 agent——程序如何以人的身份参与对话。 |
| [`docs/feat/`](./docs/feat/) | 每个 feature 的设计文档。 |
| [`docs/bridge/`](./docs/bridge/) | 每个 agent bridge 的设计：acp、claude、codex、copilot、cursor、dsh、kiro、mcode、omp、pi + 共享 CLI transport。 |
| [`docs/channel/feishu.md`](./docs/channel/feishu.md) | 飞书 adapter 参考（渲染规则、卡片语义、线程路由）。 |
| [`docs/flow/`](./docs/flow/) | 横切流程文档（如 3-layer doc model）。 |
| [`docs/E2E_TESTING.md`](./docs/E2E_TESTING.md) | 飞书端到端手动测试 + 排错。 |
| [`docs/WINDOWS.md`](./docs/WINDOWS.md) | Windows bridge 陷阱（env、`.cmd` shim、argv、信号）+ 修复。 |
| [`docs/TESTS.md`](./docs/TESTS.md) | CI runner 上的跨平台 agent 启动 smoke test。 |
| [`docs/Wiki.md`](./docs/Wiki.md) | `/wiki init` 设计——仓库 wiki 作为持久文档资产。 |
| [`docs/primary-agent-detection.md`](./docs/primary-agent-detection.md) | Primary agent 解析链、内置白名单、首次运行 prompt。 |

### Development

```bash
make build     # ./bin/nightme，带 version metadata
make test      # go test -race ./...   (~20 packages, race-tested)
make lint      # go vet ./...          (0 warnings required by CI)
make install   # go install to $GOBIN
make dev       # go run ./cmd/nightme  (uses example config)
```

CI 跑在 GitHub Actions（`.github/workflows/ci.yml`），每次 push 和 PR 都会跑：`go vet`、`go test -race`、`go build` 必须全过。

### Project layout

```
cmd/nightme/                       # cobra CLI (start / stop / restart / status / logs / doctor / test / config / list / login / kill / clean / update / workflow / version)
configs/                           # example YAML config
docs/
  README.md                         # 文档模型——什么内容该放哪一层
  PRD.md SPEC.md FEATURES.md        # 3-layer doc model
  CHANNEL.md CHATSTORE.md WFE.md    # 多 channel / 持久化 / 工作流引擎
  REVIEW.md                         # /review 设计
  TESTS.md E2E_TESTING.md WINDOWS.md # 跨平台 CI smoke / 手动端到端 / Windows 注意事项
  me.md Wiki.md                     # 个人 agent / 仓库 wiki
  primary-agent-detection.md        # primary agent 解析链
  REVIEWER_INSTRUCTIONS.md          # /review 的严格接地规则
  feat/                             # F-XX per-feature design
  bridge/  channel/  flow/          # per-subsystem design
  images/                           # README-served screenshots
internal/
  agent/                           # Agent / AgentEvent / Info / Starter interface
  agentsession/                    # AgentSession + Prompt + Spawner (per-CLI-process runtime unit)
  bridge/                          # Bridge abstraction, one sub-package per agent
    acp/  claudecode/  codex/  copilot/  cursor/  dsh/  grok/  kiro/  mcode/  omp/  opencode/  pi/  pty/
  channel/                         # Channel interface
    discord/  echo/  feishu/  slack/  telegram/   # adapters
  chatsession/                     # ChatSession + pool manager + persistence
  chatstore/                       # chat_sessions.json store（单 mutex，原子写）
  cli/                              # shared CLI helpers (config / doctor / login)
  command/                         # Slash-command Commander / Registry / Factory
    cwd/ close/ newcmd/ use/ think/ tools/ watch/ stop/ steer/ services/ format/
    handoff/ resume/ review/ wiki/ queue/ me/   # task-continuity / review / wiki / queue / 个人 agent
    gtw/                           # /gtw plan / new / fix / assign / close / back / commit / push / pr / config / sync / abort (Git team workflow)
  config/                          # YAML loader + env overrides
  daemoncontrol/                   # IPC for `nightme doctor` / `status`
  errors/                          # CodedError + ExitCode
  gateway/                         # Slash router + binding + receipt FSM
    inbound/  outbound/            # inbound dispatch chain + outbound sender
  gatewaytest/                     # integration test harness
  gitbase/                         # base 分支解析器(+ 补写缺失的 origin/HEAD)
  logging/                         # slog + secret redaction
  login/                           # IM bot 注册——feishu / slack / telegram onboarding
  messages/                        # IM message types + dispatch
  prcache/                         # PR metadata cache（GitHub / GitLab）
  registry/                        # 落盘的 ChatSessionEntry / AgentSessionEntry 类型 + 原子替换文件
  shell/                           # `!cmd` shell-mode dispatcher
  statusbar/                       # Feishu footer-card stamp runtime (per F-58, F-133)
  testdata/                        # shared test fixtures
  version/                         # build-time version metadata
pkg/
  wfe/                             # 工作流引擎 — 可作为 github.com/cnlangzi/nightme/pkg/wfe 导入
```

### Exit codes

| Code | 含义 |
|------|---------|
| 0 | Success |
| 1 | Generic / unmapped error |
| 2 | Config error |
| 3 | Auth error |
| 4 | Channel error |
| 5 | Session error |
| 6 | Agent error |
| 7 | Bridge error |
| 8 | Validation error |
| 9 | Not found |

---

## Contributing

PRs 和 issues 都欢迎。大改动的话先开 issue 聊聊，再写代码。

详细指南在 [`/docs`](./docs/) — 设计流程参考 [3-layer doc model](./docs/README.md)。

感谢使用 NightMe——我们欢迎更多 **channels**（Slack、Web TUI、其他）和更多 **AI Coding Agents**（Claude Code、Codex、DeepSeek Harness (DSH)、Pi、Cursor、OpenCode、GitHub Copilot CLI、任何新的）接入。Drop 一个 `Channel` / `Bridge`，架构处理剩下的事。

联系维护者：

- Twitter：[@imlangzi](https://x.com/imlangzi)
- 微信：`langzi`（加好友请注明 "NightMe"）

---

## License

[MIT](./LICENSE)——全文见 [`LICENSE`](./LICENSE)。
