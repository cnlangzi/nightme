# NightMe

<p align="center">
  <img src="./logo.png" alt="NightMe Logo" width="150">
</p>

> **Sleep tight. NightMe codes all night.**
>
> A remote-pair developer agent. No more babysitting AI—stay in the loop from your phone while it takes the wheel.

[English](./README.md) · [简体中文](./README.zh-CN.md)

![Release](https://img.shields.io/github/v/release/cnlangzi/nightme)
![CI](https://github.com/cnlangzi/nightme/actions/workflows/ci.yml/badge.svg)
![License](https://img.shields.io/badge/license-MIT-green)
![Go Reference](https://pkg.go.dev/badge/github.com/cnlangzi/nightme.svg)

![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Single Binary](https://img.shields.io/badge/distribution-single%20binary-success)
![GitHub stars](https://img.shields.io/github/stars/cnlangzi/nightme?style=social)

## What is NightMe

**NightMe** drives your local AI Coding Agents — Claude Code, Codex, DSH (DeepSeek Harness), GitHub Copilot CLI, Pi, OpenCode, etc. — from chat. Send a message in any connected chat platform; NightMe routes it to the right agent process and returns the reply as a structured card.

Multiple chats run in parallel — one per project. Multiple agents work in parallel, each on its own task — switching between them is instant, no cold restart. The whole development cycle is standardized as the [Git Team Workflow](#git-team-workflow-gtw) (`/gtw`): discussion → issue → worktree → commit → push → PR → close, each step one slash command and one IM card, integrated with GitHub and GitLab. NightMe doesn't replace your agent subscriptions or memory; it sits in front of them and keeps them warm.

## Why NightMe

### One chat, one CWD, one project

You work across multiple projects at once. Each chat in a connected chat channel — group or DM — is a **ChatSession**, and each ChatSession has a **CWD** — its current working directory. The CWD *is* the project: set it with `/cwd <path>`, change it anytime. Multiple chats run in parallel, each bound to its own directory. See [Chat Channels](#chat-channels) for the channels available today.

```
                       You (any chat channel)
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

   ▲ CWD = project; agents run inside that CWD; all parallel from one NightMe instance ▲
```

![Feishu (example chat channel) — multiple parallel ChatSessions across DMs and groups, each pinned to its own project](docs/images/feishu-multi-chats.png)

**Project isolation is by directory.** Each ChatSession's CWD is independent — re-running `/cwd` changes which directory a session operates on, without affecting the others. Multiple projects stay
live simultaneously.

**The differentiator vs traditional tools** (Hermes, openclaw, cc-connect, happycoder): they activate one session at a time. NightMe runs all your projects in parallel from a single instance. Switching chats is instant — same daemon, no cold start, no re-init.

### Three core capabilities

| Capability | What it means in practice |
|---|---|
| **Multiple Chat Sessions in parallel** | N sessions on one machine, each running a different project or task. |
| **CWD = project** | Each ChatSession is bound to one current working directory — that directory *is* the project. Set it with `/cwd <path>`; switch anytime. |
| **Multi-agent, in the same Chat** | `/use <agent>` swaps the active agent. The previous one keeps running in the background — its task continues, results still come back, but new messages route to the new active agent. |

> **Built on top: the [Git Team Workflow](#git-team-workflow-gtw).** Settle a design with `/gtw plan` → `/gtw new` turns the discussion into an issue → `/gtw fix <id>` opens a worktree and hands the issue to the agent → `/gtw commit` · `/gtw push` · `/gtw pr` ship it with Conventional Commits → `/gtw close` cleans up. One standard for requirements, development, and Git operations across the whole team.

## Supported integrations

NightMe works with the AI coding agents you already use and the chat
apps you already live in. Here's what's available today — and what's on
the way.

### AI Coding Agents

| Agent | Status |
|---|---|
| **Claude Code** | Available |
| **Codex** | Available |
| **Pi** | Available |
| **DSH** (DeepSeek Harness) | Available — requires **`dsh@0.2.0-rc.2`**, `dsh@0.1.2-rc.1` … `dsh@0.2.0-rc.2` all verified wire-compatible (see [docs/bridge/dsh.md](./docs/bridge/dsh.md)) |
| **Cursor** | Available |
| **OpenCode** | Available |
| **GitHub Copilot CLI** | Available |
| **MiniMax Code CLI** | Available — run `mcode login` before the first session (see [docs/bridge/mcode.md](./docs/bridge/mcode.md)) |
| **Kiro CLI** | Available — run `kiro-cli login` before the first session (see [docs/bridge/kiro.md](./docs/bridge/kiro.md)) |
| **Grok CLI** | Available — run `grok login` before the first session (or set `XAI_API_KEY`) |

### Chat Channels

| Channel | Status |
|---|---|
| **Feishu** (China) / **Lark** (International) | ⭐ Recommended — `nightme login feishu` |
| **Telegram** | Ready — `nightme login telegram` |
| **Slack** | In development — `nightme login slack` |

## Prerequisites

- **macOS, Linux, or Windows** — NightMe ships as a single Go binary. The
  default Linux build is fully static with no runtime dependencies; see
  [Linux: tray-less by default](#linux-tray-less-by-default) if you want the
  system-tray icon.
- **A chat channel** — see [Chat Channels](#chat-channels) for what's supported today. `nightme login feishu` registers via QR scan; `nightme login telegram` walks through the BotFather token setup.
- **At least one local AI Coding Agent** — Claude Code, Pi, OpenCode, Codex, DSH (DeepSeek Harness), GitHub Copilot CLI, or Grok CLI. Install the CLI and have it on your `$PATH`; NightMe spawns it as a subprocess. **DSH** — install with `npm i -g @deepseek-ai/dsh@0.2.0-rc.2` and verify with `dsh --version`. Versions `0.1.2-rc.1` … `0.2.0-rc.2` are wire-compatible; see [docs/bridge/dsh.md](./docs/bridge/dsh.md).

  If none is on `$PATH`, NightMe's first run detects the gap and prompts you to enter the absolute path to whichever binary you have installed (e.g. `/Users/me/.local/bin/claude`). The path is saved in `~/.nightme/config.yaml` and applied on every subsequent run — no shell re-login required. In a non-interactive session (CI, supervisor, container) NightMe exits non-zero instead of prompting; configure the path before launching, or run `nightme config` interactively.

## Install

Three ways to get `nightme` on your machine:

1. **One-liner** (recommended):

   **macOS / Linux:**
   ```bash
   curl -fsSL https://nightme.dev/install.sh | bash
   ```

   **Windows (PowerShell):**
   ```powershell
   powershell -c "irm https://nightme.dev/install.ps1 | iex"
   ```

   Drops the latest release into a stable location on your `$PATH`
   and runs `nightme version` to verify. On Linux this installs the
   tray-less build — see [below](#linux-tray-less-by-default).

2. **Prebuilt binary** (manual):

   - Grab the archive for your platform from the
     [latest release page](https://github.com/cnlangzi/nightme/releases/latest)
     (e.g. `nightme_<version>_darwin_amd64.tar.gz`,
     `nightme_<version>_linux_amd64.tar.gz`,
     `nightme_<version>_windows_amd64.zip`)
   - Extract it — the binary inside is just `nightme`
     (or `nightme.exe` on Windows):
     ```bash
     tar -xzf nightme_<version>_darwin_amd64.tar.gz
     mv nightme /usr/local/bin/nightme
     chmod +x /usr/local/bin/nightme
     ```
     On Windows, unzip and place `nightme.exe` somewhere on your `PATH`.
   - Linux also publishes a `-gui` archive per architecture — see
     [below](#linux-tray-less-by-default).

3. **From source** (for development or to pin a commit):

   ```bash
   git clone https://github.com/cnlangzi/nightme.git
   cd nightme
   make dev
   ```

   `make dev` runs nightme directly from source using the example
   config in `./configs/`. For a proper release-style build (with
   the Windows icon embedded, macOS menu-bar template icons, and
   version metadata baked in), use `make build` or `make release`.

4. **macOS .app bundle** (optional, for the menu-bar experience):

   A bare `nightme` binary on macOS still works, but the menu-bar
   icon falls back to the generic executable glyph. To get the
   proper icon, build the .app bundle:

   ```bash
   make build              # bin/nightme + cmd/nightme/assets/trayTemplate.icns
   make app-bundle         # dist/NightMe.app
   cp -R dist/NightMe.app /Applications/
   open /Applications/NightMe.app
   ```

   The .app has `LSUIElement=true`, so it shows no Dock entry —
   just the menu-bar icon. Closing the app from the menu (Stop /
   Quit) gracefully exits the daemon.

   config — no separate build step needed.

### Linux: tray-less by default

Linux publishes **two archives per architecture**:

| Archive | Tray icon | Runtime dependencies |
| --- | --- | --- |
| `nightme_<version>_linux_<arch>.tar.gz` | no | none — fully static |
| `nightme_<version>_linux_<arch>-gui.tar.gz` | yes | `libgtk-3-0`, `libayatana-appindicator3-1` |

The default archive is the one `install.sh` fetches, and it is what you want on
a server. It is a fully static binary that links nothing, so it runs on any
Linux host regardless of distro, glibc version, or installed packages.

The system-tray icon needs GTK3 and AppIndicator, which are libraries a
headless server has no reason to carry. Shipping them as a hard requirement
meant the binary could not start *at all* on a bare server — not even
`nightme version` — because the dynamic loader refuses the process before any
code runs:

```
nightme: error while loading shared libraries: libayatana-appindicator3.so.1:
cannot open shared object file: No such file or directory
```

So the tray is opt-in on Linux. If you run NightMe on a desktop and want the
icon, install the `-gui` archive over your existing one — the binary inside is
also named `nightme`, so nothing else changes:

```bash
sudo apt install libgtk-3-0 libayatana-appindicator3-1   # Debian / Ubuntu
tar -xzf nightme_<version>_linux_amd64-gui.tar.gz
sudo mv nightme /usr/local/bin/nightme
```

Building from source follows the same split — `make build` gives you the
tray-less binary, `make build-gui` gives you `bin/nightme-gui` (needs
`libgtk-3-dev` and `libayatana-appindicator3-dev`).

Nothing is lost by running tray-less: the daemon is controlled over its Unix
socket, so `start` / `stop` / `restart` / `status` / `logs` and the REPL all
behave identically. macOS and Windows are unaffected — their tray backings ship
with the OS, so the tray is always built in.

---

## Upgrade & maintenance

`nightme update` is the in-place upgrade path: it resolves the latest release, downloads the matching asset, verifies it against the published SHA256SUMS, swaps the binary, and restarts the daemon. Pin a release with `--tag vX.Y.Z`; skip prompts with `--yes` (CI); pre-warm the download without installing with `--no-install`. Re-running the one-liner install script performs the same swap.

`nightme clean` zeroes `nightme.log` and `daemon-stderr.log` and clears the per-session attachment inbox (`~/.nightme/inbox`), preserving config, session state, lock files, and the daemon socket. `nightme clean --all` is a full local reset — it also removes config, session stores, lifecycle files, and caches; stop the daemon before using `--all`.

## Quickstart

```bash
nightme login feishu   # prints a QR code; scan with the Feishu mobile app
nightme start          # daemon runs in the background
```

When `start` returns, NightMe sends a welcome message to your Feishu DM — that's how you know you're live.

### CLI commands

Most of the time you live in chat. These are the few things you do from a terminal:

| Command | What it does |
|---|---|
| `nightme start` / `stop` / `restart` | Turn NightMe on and off. Your agents keep working either way. |
| `nightme status` | Is NightMe running? |
| `nightme list` | All your agents: which chat, which project, still alive or finished. |
| `nightme kill` | Stop every agent at once. Send a message in the chat and it comes back, conversation intact. |
| `nightme logs` | Watch what NightMe is doing, live. |
| `nightme config` | Interactive menu: instance name, primary agent, per-agent binary path. |
| `nightme me` | Interactive wizard for the personal agent's chat model: endpoint, model, answer cap, thinking agent, credential. |
| `nightme update` | In-place upgrade: check, download, SHA256-verify, install, restart the daemon. |
| `nightme clean` | Truncate logs and clear the attachment inbox; `--all` for a full local reset (stop the daemon first). |
| `nightme workflow` | List / show / dry-run / validate the workflow YAMLs under `~/.nightme/workflows/`. |
| `nightme doctor` | Check NightMe's health when something feels off, and check the config file for mistakes. |
| `nightme version` | Print version info. |

`nightme test` spawns a CLI in a PTY for a quick local check.

Stopping comes in three scopes: `/close` (one project) · `nightme kill` (all agents) · `nightme stop` (NightMe itself). Your conversations survive all three.

---

## Always-in-the-loop

You always know what your agent is doing, where, and at what cost — every reply carries a fixed footer with what you need to know, without leaving chat. Most other "AI dev in chat" tools feel like a black box; NightMe treats visibility as a first-class feature.

### StatusBar — pinned to every Feishu reply

![Feishu footer card — CWD / git / agent / token, pinned to every reply](docs/images/feishu-statusbar.png)

Every reply carries a fixed footer showing exactly what you need to know without leaving chat:

- **CWD** — which ChatSession is active (the "project")
- **Git status** — branch, dirty / clean, ahead / behind
- **Agent status** — `idle` / `running` / `thinking`
- **Token usage** — used / limit for the current session

Other tools drop you into the dark. NightMe shows you what your agent is doing, where, and at what cost.

### Flexible visibility — you decide what to see

| Toggle | What it controls |
|---|---|
| `/think on\|off` | Show or hide the agent's thinking blocks. |
| `/tools on\|off` | Show or hide per-tool thread replies (default off). |
| `/watch on\|off` | Listen to all group messages, not just `@bot` / `@_all`. |

**Why this matters:** NightMe defaults to visible. Toggle things off when you want quiet — your choice, no surprises.

---

## What we do differently


| Feature | Openclaw / Hermes | NightMe |
|---|---|---|
| Sessions survive daemon restart | ❌ | ✅ |
| Real `/stop` and `/steer` | ❌ | ✅ |
| No server-side timeout | 30 min | none |
| Clean prompts, no preamble | ❌ | ✅ |

The four differentiators, in short:

1. **Sessions survive.** Daemon restart, network blip, sleep — your chat picks up where it left off. The upstream CLI's session resumes via `--resume <session-id>`.

2. **You can stop or redirect, mid-task.** `/stop` halts the in-flight turn. `/steer <msg>` redirects. Both keep your session and context intact.

3. **No clock on you.** If Claude runs 30 minutes, NightMe runs 30 minutes. You're in charge of when to stop.

4. **No prompt padding.** No preamble, no brand voice, no injected system message. The CLI sees just your words.

We sit in front of Claude / Codex / DSH (DeepSeek Harness) / Pi / OpenCode. You stay in control. Nothing in a black box.

---

## Shell mode

You don't always need the agent to run a shell command. With Claude Code / Codex, asking the agent to run something goes through the agent's tool loop — long chain, eats context, nudges your real task aside while the agent's busy reading shell output.

`!cmd` skips all that. Type `!make test` and NightMe runs the command in the chat's CWD directly. The result comes back as a plain IM card. No agent, no round trip, no context eaten.

For the scripts you already have — `make`, `npm test`, deploy hooks. Anywhere the agent's reasoning adds nothing but a delay.

```
✅ $ make test
exit 0 · 12ms · ~/work/foo
stdout:
  All tests passed
```

## Git Team Workflow (`/gtw`)

**`/gtw` is a complete Git team workflow — from a chat discussion to a merged PR — driven entirely from chat.** Every requirement becomes an issue, every issue gets its own branch and worktree, every commit and PR follows Conventional Commits, and the issue's state on GitHub / GitLab tracks the work. The same conventions apply no matter which teammate, or which AI agent, does the work: requirements, development, and Git operations all follow one standard.

```
 /gtw plan ──▶ /gtw new ──▶ /gtw new -y ──▶ /gtw fix <id> [-y] ──▶ /gtw commit ──▶ /gtw push ──▶ /gtw pr ──▶ /gtw close
 (design)      draft         issue #N        worktree + agent        commit          remote        PR          teardown
                                                   ▲   │
                                                   └───┘ /handoff <name> · /resume <name>
                                                         (context too long, or switching agents)
```

| Step | Command | What it standardizes |
|---|---|---|
| 1. Requirement | `/gtw plan` → `/gtw new [<material>]` → `/gtw new -y` | The design is settled in chat before any code changes, then becomes a self-contained issue: background, scope, requirements with acceptance criteria, design, decisions, implementation plan. |
| 2. Implement | `/gtw fix <id> [-y]` | One issue = one branch = one worktree, cut from the freshly synced default branch. The issue gets the `nightme/wip` label and is dispatched to the agent. |
| 2b. Queue | `/gtw assign <id> [--remove]` | Puts the `nightme/assigned` queue marker on an issue, or takes it off again, so `/gtw fix *` picks the issue up — or stops offering it. |
| 3. Hand off *(optional)* | `/handoff <name>` · `/resume <name>` | Task state is written to a file, so a fresh session or a different agent continues without losing progress. |
| 4. Commit | `/gtw commit [-a <agent>]` | An agent stages the changes and writes Conventional Commits messages. Local only. `--continue` picks the last failed commit of this chat back up; `-g` makes the agent the default. |
| 5. Push | `/gtw push` | Pushes the branch to `origin`. Refuses a dirty worktree. |
| 6. PR | `/gtw pr [-a <agent>] [--ready]` | Opens a PR / MR with a Conventional Commits title, a structured body, and `Closes #<id>`. With `--ready` the issue moves from `nightme/wip` to `nightme/ready`, and the PR itself is labelled `nightme/ready`. `--continue` picks the last failed PR of this chat back up; `-g` makes the agent the default. |
| 6b. Merge state | `/gtw pr view [number]` | Reads whether the PR can be merged right now — mergeable, conflicting, behind, or blocked. Read-only. |
| 7. Close | `/gtw close [--done]` | Removes the worktree and the local branch and returns the chat to the default branch, synced. The tracker is left alone; `--done` also marks the issue done. |

Steps 1–2 run in the chat's current agent session, so you keep talking to the agent that did the analysis. `commit` and `pr` run a one-shot agent that exits when done, keeping the main conversation clean. `push`, `close`, `back`, and `sync` are pure Git / platform operations with no agent involved. Each step replies with one IM card. GitHub (`gh`) and GitLab (`glab`) are detected from `origin`; first use on a new repo needs no setup.

Parallel work is the default: three issues means three worktrees, three branches, and three agents, with no shared state between them.

### 1. Requirement → issue: `/gtw plan` · `/gtw new`

**`/gtw plan [topic]`** puts the chat's current agent into plan mode before a requirement is discussed. The agent works as a maintainer shaping a draft: it reads the project's purpose and the code a decision depends on, recommends the approach it would take, settles ordinary engineering choices itself, and marks every settled point with a `Decision:` line. It asks for confirmation when a choice would break existing users or behavior, depart from the project's purpose, change a commitment already agreed, or still depends on something only you know. It does not edit files, run builds or tests, write implementation code, or break the design into tasks, and it reads imperative requirements ("change X in file Y") as design input to check, not as instructions to carry out. Agreeing with a proposal does not make it start implementing — when the goal, the main behavior, and the approach are clear it tells you to run `/gtw new` (or `/gtw update`, when the plan was about an issue that is already published). Plan mode ends when `/gtw new` drafts the issues; running `/gtw plan` again restates the rules without restarting the discussion. The topic is everything after the command, so a multi-line topic keeps its line structure.

After a back-and-forth with the agent about a requirement, **`/gtw new`** archives that discussion into GitHub / GitLab issues that a developer or coding agent can implement without having seen the chat. It runs in the chat's **current** agent session, because the discussion only exists there.

It is a two-step command — the agent drafts, you decide:

1. **`/gtw new [<material>]`** — the material is everything you typed after the command: the document, log, or snippet the agent asked for. It reaches the agent in the same message as the task, so one turn carries both — answer the agent's request with `/gtw new` followed by the material and the drafts appear without a second message. The agent extracts the current design from the conversation, using the `Decision:` lines of plan mode as settled points, resolves contradictions, and checks the approach against the code. A fact the code settles, or an engineering detail that keeps the agreed behavior, is corrected in the draft. If the only fix would abandon an agreed commitment, accept a destructive effect, or depart from the project's purpose, or if something blocking is still undecided, it asks once — all questions in one message, each with a recommended default — and stops; answer in chat and it goes on to write the drafts (running `/gtw new` again works too). A discussion becomes one issue by default — code, tests, and docs of a change always stay together. Only when the discussion holds unrelated goals, each of which counts as done without the others, does it propose splitting them into several issues in that same round of questions; once you agree, each issue gets its own draft. Otherwise it writes the draft, and NightMe renders the full document into the chat when the turn ends: background and goal, scope, glossary, requirements with acceptance criteria, design, edge cases, constraints, decisions, implementation plan, open questions. Ask for changes in chat — including splitting or merging issues — and it rewrites the drafts.
2. **`/gtw new -y`** — once the drafts look right, NightMe creates one issue per draft, in draft order, through `gh` / `glab`, ending each body with a *Generated by NightMe* line, and replies with the numbers. Drafts reference each other as `{{ISSUE:NN}}`, replaced by the real issue number on creation, and a draft may only reference a lower-numbered draft of the same set. Every draft is validated before the first issue is created, so an invalid draft means none are created; if creation fails partway, the issues already opened stay and the next `/gtw new -y` creates only the rest. A reference is also a dependency: the referenced issue blocks the one that references it, and that relation is written to the platform's own dependency graph, so `/gtw fix *` waits for the prerequisite to close before it starts the dependent one. A relation the platform refuses only warns — the issues exist either way. No agent is involved in this step.

Issue titles follow Conventional Commits, so `/gtw fix` can derive a readable branch name from them. Drafts live in `~/.nightme/issue-drafts/`, one directory per chat and one file per issue (`01.md`, `02.md`, …); `/gtw new` empties the directory, and `/gtw new -y` replaces each draft with an `NN.created` record once its issue exists, so the agent never rewrites an issue that is already open.

#### Edit a published issue

1. **`/gtw plan <issue-id>`** reads the issue from the current repository's `origin` and makes it the topic of the plan, so the discussion starts from what the issue says today. A topic that is nothing but a number names an issue — a bare number is never a topic worth planning — so `/gtw plan 741` plans the revision of issue 741. After the discussion, the drafts can be written back into that issue (`/gtw update 741`) or opened as new ones (`/gtw new`).
2. **`/gtw update [<issue-id>]`** asks the current agent to draft the revision as issue drafts — the same `01.md`, `02.md`, … files `/gtw new` writes, in the chat's draft directory, checked against the code the same way. The published body is the base; settled decisions and corrections the code requires are applied, and text the revision does not change stays. The chat renders them the way it renders the drafts of `/gtw new`, so what you review is what gets published. The issue to revise comes from the command line; without one it comes from the draft set, and when neither knows it the command says so. For GitLab, write literal slash commands as inline code so the description cannot trigger quick actions.
3. **`/gtw update -y`** writes the drafts back, with no new agent turn. One draft overwrites the title and body of the issue the drafts revise; several drafts mean the discussion split the work into several issues — those are opened as new issues, related to the old one, and the old one is closed. The same drafts can be published as new issues instead, with `/gtw new -y`.

The issue a revision targets is remembered beside the chat's drafts (`~/.nightme/issue-drafts/issue-<hash>.json`), so it survives a daemon restart. The draft directory itself holds draft files and nothing else. A new plan replaces the target, and publishing clears it.

### 2. Implement: `/gtw fix`

**`/gtw fix <issue-id>`** syncs the default branch, creates a worktree and branch named after the issue title, labels the issue `nightme/wip`, moves the chat's CWD into the worktree, runs the `fix` hooks, and dispatches the issue (body and attachments) to the chat's current agent. Naming the issue is the manual assignment: it does not need the `nightme/assigned` label. What it does refuse is an issue another agent holds — one carrying a `nightme/*` state label such as `nightme/wip`, `nightme/ready` or `nightme/revise`. The claim (`nightme/wip`) keeps its own refusal; every other state says the issue is not available and names the label that holds it, so you can drop that label on the issue page to take the issue over.

- **Assess first (default)** — the agent checks the issue against the code, posts a plan that covers the design and the acceptance criteria, and waits. Review it in chat, then tell the agent to proceed.
- **`-y` / `--yes`** — the agent implements the design the issue states, and reports each acceptance criterion with its evidence.

**`/gtw fix --name <branch>`** (or `-n`) creates a local worktree without an issue; you drive the agent yourself. Like the issue-backed mode it syncs the default branch first: the chat has to sit in the primary checkout (not inside a worktree), the repository needs an `origin` remote, and the primary checkout must have no uncommitted changes.

**`/gtw fix *`** takes the next piece of work from the backlog by itself: it picks an issue and runs the very same flow on it, then says which issue it picked. The queue lives on the tracker — an issue NightMe may work on carries the `nightme/assigned` label, put there by `/gtw assign <issue-id>`, by a human or by an external automation on the tracker; the fix keeps that label and adds `nightme/wip` to claim the issue. Only an issue carrying `nightme/assigned` alone is in the queue: any other `nightme/*` label means another agent holds it, so an issue under review or already done is never picked up again. Of the queued issues the oldest eligible one wins: an issue whose prerequisites have not landed yet is passed over, and so is one whose branch already exists locally or already has an open pull request. Prerequisites come from the platform's own issue-relations graph — GitHub issue dependencies, GitLab blocking issues (Premium) — so "do the prerequisite first" does not depend on prose in the issue body; on a platform that exposes no relations the queue is ordered by age alone, and the reply says so. When nothing in the queue is eligible, the command says why and asks to be woken again in a few minutes instead of failing. A claimed issue leaves the queue on the strength of its `nightme/wip` label, and the label stays until `/gtw pr --ready` moves the issue to `nightme/ready` or `/gtw close --done` finalises the issue.

**`/gtw assign <issue-id>`** puts the queue marker `nightme/assigned` on an issue so `/gtw fix *` picks it up, and **`/gtw assign <issue-id> --remove`** (or `-r`) takes it off again. It changes the issue's labels and nothing else — no worktree, no branch, no agent, no state file — so you can fill or empty the queue without leaving the chat. The automatic flows never do this themselves: `/gtw fix` only claims an issue (`nightme/wip`) and keeps the queue marker, `/gtw close --done` finalises the state labels and keeps it, and `/gtw pr --ready` moves the claim to `nightme/ready`. An issue another agent holds stays out of the queue whatever the marker says — the label is what you queue, the other `nightme/*` labels are what holds it.

**`/gtw back`** steps out of the fix worktree without tearing it down — the chat's CWD returns to the repo root, the default branch is synced, and the worktree, branch, and uncommitted work stay on disk. **`/gtw back <branch>`** jumps back in: the argument is a *prefix* of the worktree's branch name, so `42-feat` enters the worktree on `42-feat-login-state-expires`. It runs from the main repo root or from the root of any worktree of the same repository — jumping out of one worktree into another leaves the first one whole, directory, branch, uncommitted work and state file included. A branch name that matches exactly always wins over the longer branches that share its prefix; when several branches match and none is exact, the command names them instead of guessing. Worktrees you made by hand are reachable the same way — the branch is the handle — but nightme leaves its own state file out of them, so `/gtw close` cannot tear down a worktree and branch it did not create.

> **`/gtw sync`** (`git checkout <default> && git pull --rebase origin <default>`) is a main-repo operation and refuses to run inside a worktree. `/gtw fix`, `/gtw back` without an argument, and `/gtw close` already sync the default branch, so the loop never needs it.

### 3. Hand off: `/handoff` · `/resume`

When the agent's context is getting long, or another agent is a better fit for the rest of the task:

1. **`/handoff <name>`** — the agent writes the task state (goal, progress, decisions, next steps) to `~/.nightme/handoff/<name>.md`.
2. Start clean: `/new` resets the current agent's context, or `/use <agent>` switches agents.
3. **`/resume <name>`** — the agent reads the handoff file and continues in the same worktree.

### 4–6. Ship: `/gtw commit` → `/gtw push` → `/gtw pr`

1. **`/gtw commit [-a <agent>]`** — a one-shot agent stages the worktree's changes and commits them as one or more Conventional Commits (`<type>(<scope>): <subject>`). NightMe verifies the commit actually landed and the worktree is clean. Refuses on merge conflicts or detached HEAD; a clean worktree has nothing to commit and reports a failure. Never pushes. **`--continue`** picks the last *failed* commit of this chat back up: a commit that reached the agent resumes its session, one that never reached it replays the prompt it was given, and `-a <other agent>` hands the work to that agent instead — a session belongs to the agent that ran it, so a handover replays the prompt. The continuation runs in the worktree the failed attempt ran in, wherever the chat's CWD points now. **`-g`** makes this agent the default for later `/gtw commit` runs, and **`-g --unset`** takes that default away again.
2. **`/gtw push`** — pushes the branch to `origin`. Clean worktree only: uncommitted changes are refused with a hint to run `/gtw commit` first. A branch with no unpushed commit has nothing to push and reports a failure.
3. **`/gtw pr [-a <agent>] [--ready]`** — a one-shot agent writes a Conventional Commits title and a structured body from the branch's changes; NightMe appends `Closes #<id>` for issue-backed fixes and ends the body with a *Generated by NightMe* line, then opens the PR / MR. The branch must already be on `origin`; if a PR for it is already open, the reply links to it. With **`--ready`** the linked issue also moves from `nightme/wip` to `nightme/ready` once the PR exists, and the PR itself is labelled `nightme/ready` — the work is waiting for review, and the tracker says so on both the issue and the pull request, which is the review unit. The transition adds `nightme/ready` before it drops `nightme/wip`, so a failure in between leaves the issue claimed; a label call that fails only warns, because the PR is open either way. **`--continue`**, **`-g`** and **`-g --unset`** work exactly as they do for `/gtw commit`.
4. **`/gtw pr view [number]`** — reads whether a PR can be merged right now. Without a number it reads the open PR of the branch the chat works on; with one it reads that PR. The platforms compute mergeability in the background, so the command waits for that computation instead of reporting "not ready yet". The reply says whether the PR is mergeable, has conflicts, is behind its base, or is blocked — and the same facts reach a program as `mergeable` / `conflict` / `merge_state`. It reads and nothing more: no hook runs, no label changes, no pull request is opened.

The agent for `commit` and `pr` is chosen by `-a <agent>`, then `commit.agent` / `pr.agent` in `~/.nightme/gtw.yml`, then the chat's current agent. **`/gtw commit -a <agent> -g`** writes that agent into `~/.nightme/gtw.yml` as `commit.agent` (`/gtw pr -a <agent> -g` as `pr.agent`), so later runs without `-a` use it; **`/gtw commit -g --unset`** removes the key again. The remembered run is per chat and per command, and it lives in memory only — a daemon restart forgets it.

### 7. Close: `/gtw close [--done]`

**`/gtw close`** ends the local session of a fix: it removes the worktree, force-deletes the local branch, moves the chat's CWD back to the repo root, and syncs the default branch. The tracker is left exactly as it was — the issue keeps its labels and the pull request the branch opened keeps its own, because ending the local session does not say the work is finished: the PR may still be in review, the plan may be rewritten, or the machine may just need the disk space back. A stale claim — a `nightme/wip` on an issue nobody works on any more — is cleared by hand on the issue page; the card names the issue so it is easy to find. **`/gtw close --done`** says the work is finished: every `nightme/*` label comes off the issue except the queue marker `nightme/assigned` and `nightme/done` goes on, and the pull request the branch opened loses its `nightme/*` labels, so both sides of the work show it as finished. That step only warns when it fails, because a pull request's labels are bookkeeping and the teardown does not wait for them. Its number is fetched before the teardown starts, from the workspace's pull-request cache first and from the platform only when the cache has nothing for that branch in that repository — the branch must still exist for the platform to map it to a pull request, and the CLI runs in the repository root so it still has a directory once the worktree is gone. The close refuses while the worktree has uncommitted changes — commit, stash, or discard first. A failed step leaves the worktree, the branch and the state file in place, and with `--done` puts the issue's labels back, so re-running `/gtw close` starts from the same state. A failed branch delete is the exception: the worktree is gone by then, so only the branch ref is left to clean up by hand.

### Stuck: `/gtw abort`

**`/gtw abort`** cancels the `/gtw` command running in that chat — the one holding the chat's serial chain, which is why every later `/gtw` command waits behind it. The cancelled command sends no card of its own: the abort card names the command and how long it had been running, and the `/gtw` commands queued behind it continue afterwards.

### Hooks — bring the dev environment with you

AI tool indexes (CodeGraph, language servers, caches) usually live inside the repo. Each worktree is a fresh checkout — they all need rebuilding. Hooks automate that.

The common case is `fix: hooks: after` — fires right after
`/gtw fix` opens a new worktree, rehydrating the dev env
in-place:

```yaml
# ~/.nightme/gtw.yml
fix:
  hooks:
    after:
      - tokensave branch add "$GTW_BRANCH" --path "$GTW_REPO_ROOT"
      - codegraph init                # re-index the new worktree
      - npm install                   # install deps
      - go mod download               # download Go modules
close:
  hooks:
    before:
      - tokensave branch remove "$GTW_BRANCH" --path "$GTW_REPO_ROOT"
```

Each command (not just `fix`) exposes `hooks.before` and
`hooks.after`:

| Hook | When it fires | Typical use |
|---|---|---|
| `before` | before the main flow | record starting SHA, snapshot state |
| `after` | after the main flow (always runs, even on failure) | re-index, install deps, warm caches |

Iron rules (from the code):

- v1 supports **shell hooks only** — anything else warns + skips.
- Hook failures **never block the main flow**. Failed hook = `⚠️`
  note in the reply, main command proceeds.
- All stdout/stderr is echoed back so you can see what actually ran.
- 30s default timeout per hook.

### Output language — commit, PR, and issue text

`/gtw commit`, `/gtw pr`, and `/gtw new` used to pick the language of the text
they wrote on their own, so one repository ended up with mixed English and
Chinese commit messages. Set the language once and every generated text
follows it.

The language lives in `~/.nightme/gtw.yml`, with two scopes:

| Scope | Key | Applies to |
|---|---|---|
| User | `lang:` | every repository |
| Repo | `repos.<host>/<owner>/<repo>.lang:` | that repository only |

The repo key is derived from the `origin` remote URL — you never type it. The
repo scope wins over the user scope; when neither is set, the language is
`English`.

```yaml
# ~/.nightme/gtw.yml
lang: Simplified Chinese  # every repository

repos:
  github.com/cnlangzi/nightme:
    lang: zh-CN           # this repository only
```

Four forms of `/gtw config`:

| Command | Effect |
|---|---|
| `/gtw config lang` | show the effective language and the scope it came from |
| `/gtw config lang <value>` | set the language for the current repository |
| `/gtw config -g lang <value>` | set the language for every repository |
| `/gtw config --unset lang` | remove the entry (add `-g` for the user scope) |

The value is free text — a language code such as `zh-CN`, an English name such
as `Simplified Chinese`, and the language's own name all work. Structured markers stay in English whatever the language: the
`## Summary by NightMe` heading, the PR category labels (including
`Deviations from Issue #<id>:`), the `Risk:` line, the `Issue: #<id>`
and `Closes #N` trailers, and the Conventional Commits type keyword.
Issue titles stay English/ASCII — the branch name is derived from them.

## Workflows and the personal agent (`/me`)

A **workflow** is a YAML file that says what to do and how far to go. It is the
only automation artifact: the same file is the plan the agent follows and the
bound it may not cross. A workflow is a bundle: a directory under
`~/.nightme/workflows/` that holds a `workflow.yml`. A workflow's name is the
path of its bundle under that directory: `fix-issue/workflow.yml` is the
workflow `fix-issue`, `nightme/coder/workflow.yml` is the workflow
`nightme/coder`.

A name that carries no owner is the project's own namespace: `coder` is the
workflow `nightme/coder`. A workflow of that name is more specific, though —
where the workflows directory holds one of its own called `coder`, that is the
workflow the short name starts, and `nightme/coder` is the one it falls back
to.

The agent — `/me` — runs a workflow in the chat you start it from. Every command
is a real message with a real id, and every command reports a structured
outcome, so the agent decides the next step from facts instead of from prose.

### Inspect the workflows

| Subcommand | What it does |
|---|---|
| `nightme workflow list` | Summarize every workflow: name, title, workspaces, triggers, jobs, requirements. The files that did not load are reported below the table. `--json` for machine output. |
| `nightme workflow show <name>` | Print one workflow's parsed details: triggers, jobs, steps. |
| `nightme workflow run <name>` | Print the execution plan — which steps run, in what order. `--workspace` overrides the workspace. |
| `nightme workflow validate [path...]` | Check the workflow files and report every problem: a missing title, a step that names two kinds, a key the schema does not have. One line per problem — `path:line:column: message`. An argument that is not a path on disk is looked up as a workflow name, so `nightme workflow validate nightme/coder` validates that workflow. The exit code is `0` when every workflow is valid, `8` when one does not validate, `9` when a path does not exist or cannot be read. A workflow that needs a nightme this build does not satisfy is a warning on stderr; the exit code does not change. `--json` for machine output. |

A name that carries no owner is the project's own namespace: `coder` is the
workflow `nightme/coder`. `show`, `run` and `validate` take the short name
wherever they take the full one.

`run` is a planning dry-run: it parses and plans but does not invoke an agent.

`validate` is a linter: with no path it checks the workflows dir, with paths it checks the files and the directories it is given. A path that is not there is reported, not skipped.

### Install a published workflow

`/wf install [-f] <owner>/<name>` fetches a published workflow and installs it
into the workflows directory, where the personal agent finds it. The address is
the workflow's name: `/wf install nightme/coder` writes
`~/.nightme/workflows/nightme/coder/workflow.yml`, and `/me start
nightme/coder` runs it.

An address that carries no owner is the project's own namespace: `coder` is the
address `nightme/coder`. The short name is another way of writing the
address, so `/wf install coder` fetches the same file and writes it under the
same path as `/wf install nightme/coder` — the same hub, the same path, the
same reasons.

The install is shown as a checklist of three rows — the download, the
validation, the write — and the rows update as the install goes. The
downloaded file is checked before it is written, and a file that did not
change is not rewritten. The path the rows report is home-relative and uses
forward slashes, so it reads the same on every operating system.

A workflow that is already installed is skipped: the hub is not asked and the
local file is left alone. `-f` (`--force`) installs it again and writes over
the local file.

`/wf uninstall <owner>/<name>` takes an installed workflow away again: the
bundle directory and every file under it are removed, and the owner directory
goes with it when nothing else is left in it. The short name works here too:
`/wf uninstall coder` takes away the same workflow.

### Write a workflow

The workflows are read when they are asked for: an edited file takes effect on
the next `/me start`, without a restart.

```yaml
title: Work through the issue queue one at a time, open a PR for each, then return to main
args:
  - name: issue
    default: "*"
on:                                   # parsed and displayed; nothing fires it
  schedule:
    - cron: "0 2 * * *"
jobs:
  ship:
    iterations: 0                     # 0 = the job repeats until the run ends
    steps:
      - id: wait
        wait: 5m
        description: Wait 5 minutes before picking the next issue. When the queue is empty the round has no work, and this step is the backoff between rounds.
      - id: fix
        message: "/gtw fix ${{ args.issue }} -y"
        description: Pick an open issue from the nightme/assigned queue and have the agent fix it in a worktree. An empty queue reports 200 without data.issue. That is a normal branch, not an error — the engine skips the rest of the round, backs off for 5 minutes in the wait step, and tries again. The later steps run only when data.issue is set.
      - id: commit
        message: "/gtw commit"
        if: ${{ steps.fix.outputs.data.issue }}
        description: Commit the agent's changes. A non-zero data.commits means they were committed. commits=0 means the working tree had nothing to commit, which is also what you see when the agent already committed its own work — decide then whether the agent still has changes to make.
      - id: review
        message: "/review"
        if: ${{ steps.fix.outputs.data.issue }}
        description: Review the current branch against the default branch. The findings come back to the chat, where the main agent assesses each one and fixes the necessary ones in the same turn. If the review was interrupted and some groups are unfinished, resume it with /review -c, adding -a to hand them to another agent. On 409, wait for the running review to finish. 404 is an exception — the fix should have changed something, yet the branch is identical to its base, so instruct the agent to make the change, then run commit and review again. 500 means the base branch could not be resolved and nothing was reviewed, so sort out the base first, then run review again.
      - id: commit2
        message: "/gtw commit"
        if: ${{ steps.fix.outputs.data.issue }}
        description: Commit the fixes made after the review. The main agent has already assessed the findings and fixed the necessary ones, so there is no need to instruct it again. A non-zero data.commits means the fixes were committed — continue with push. commits=0 means the working tree is unchanged, so check the agent's report. If no finding needed a fix, that is normal and push comes next. Instruct the agent only when a necessary fix is missing.
      - id: push
        message: "/gtw push"
        if: ${{ steps.fix.outputs.data.issue }}
        description: Push the branch to the remote. data.commits says whether anything is still unpushed. 0 is normal and means the remote already has everything, possibly because the agent pushed it. A non-zero value means some local commits are not on the remote yet — go back to the commit step.
      - id: pr
        message: "/gtw pr"
        if: ${{ steps.fix.outputs.data.issue }}
        description: Open a PR for the branch. If data.pr_number is set, the branch already has a PR, which is also a normal result — continue with back. 404 means the branch is not on the remote yet, so run push first. 409 means there are no commits between the branch and its base, so run commit first.
      - id: back
        message: "/gtw back"
        if: ${{ steps.fix.outputs.data.issue }}
        description: Return to the main repository once the fix is done. The next round's fix has to start from main, because /gtw fix reports 409 when it is run inside a worktree.
```

Deploy it by writing the file to
`~/.nightme/workflows/fix-issue/workflow.yml`: `/me start fix-issue` runs it. A
file that does not load is reported against its own name, and the workflows
beside it keep working.

The guard on the steps after `fix` reads `data.issue`: a fix that picked an
issue reports `issue` in its outcome, a fix that found nothing does not — so
the guard means "an issue was picked" and the rest of the round is skipped.

| Workflow field | Meaning |
|---|---|
| `title` | What the run is for. It is part of the model's instructions. Required. |
| `args` | The arguments the workflow takes. A spec is a mapping with `name` and an optional `default`; a default makes the argument optional, no default makes it required. |
| `instruct` | Whether the agent may send free-form instructions. Default true. |
| `workspaces` | The workspaces the workflow names. Optional — the run works where the chat works. |
| `requires` | The versions the workflow needs. Optional — a workflow that names none runs on every nightme. |
| `on` | The trigger block. It is parsed and displayed; nothing fires it. |
| `jobs` | The jobs, each with an ordered list of `steps`. Required. |

A workflow can say which nightme it needs:

```yaml
requires:
  nightme: ">=0.10.0"
```

The value is a version constraint: a comparison (`>=`, `>`, `<=`, `<`, `=`,
`!=`) with a version, and a comma means "and" — `">=0.10.0, <0.12.0"`. An
operator is required. The requirement is checked when the run starts: a build
that is too old refuses the run and says both versions. A development build
and a CI build carry no release version and do not check it at all.

A job carries `needs`, `if`, `iterations` and `steps`. `iterations` is how many
rounds the job runs: leave it out for one round, `0` for "until the run ends",
`N` for `N` rounds. `/me start -i <rounds>` overrides it for that run: every job
of the workflow runs the number of rounds the command line names. A round ends
when the job's steps are done; the next round starts with the job's first step,
the round's step outputs are cleared and the per-step budgets start over. A
round in which no step ran does not repeat: a job whose every step is skipped
had nothing to do. A repeating job wants a
`wait:` step, so its rounds do not follow each other as fast as the chat
answers. A round can also end early — the agent ends it when there is
genuinely nothing left to do in it. The steps of the round that did not run are
skipped, and the job starts its next round.

A step carries exactly one kind:

| Step kind | What it does |
|---|---|
| `message:` | Sends the text to the chat the run works in. A `/`-prefixed text is a slash command; anything else is a turn for the coding agent. |
| `shell:` | Runs a shell command in the chat's current directory. |
| `use:` | Runs a registered action — `notify`, `email`, `github_pr_comment`, `github_issue`, or a script under `~/.nightme/workflows/actions/`. |
| `wait:` | Waits a duration (`5m`) and reports ok. |

| Step field | Meaning |
|---|---|
| `id` | The step's name. Optional — a step without one gets the id `<job>#<position>`. |
| `if` | The condition that has to hold for the step to run. A step without one always runs. |
| `env` | The environment the step's command gets. |
| `continue-on-error` | Whether the chain continues when the step fails. |
| `description` | What the step is, which outcome is its normal branch, and what to do when it is not. The decision model and the chat model both read it. |
| `agents` | The agents the step runs, in order. Each entry has a `mode` and the `names` it applies to. |

A step that names agents runs them in order and falls through to the next one
when an attempt breaks. The `args` mode puts the agent on the command line
(`/review -a omp`), the `use` mode switches the chat's own agent for the length
of the attempt — the operator's `/use` choice is left alone, but their own
messages reach the switched agent while the attempt runs.

```yaml
- id: review
  message: "/review"
  agents:
    - mode: use
      names: [omp, claude]
```

The budget of the agent is one number for every step and every round, set by
`me.max_judgments`.

The expressions are `${{ args.NAME }}`, `${{ steps.<id>.outputs.status }}`,
`${{ steps.<id>.outputs.data.<key> }}`, `${{ needs.<job>.* }}`, `${{ env.NAME }}`
and `${{ now }}`. The `outputs` segment is optional. A condition may also be
written bare — `if: steps.fix.outputs.status == 429` — and it may compare
what it reads: `==`, `!=`, `<`, `<=`, `>`, `>=`, `&&`, `||` and `!` are there,
and the functions are `success()` and `empty(x)`. An expression
that names an argument the workflow does not declare is refused when the file
is loaded.

### Configure the models

Two model capabilities, both optional, both yours to pick:

| Capability | Config key | What it does |
|---|---|---|
| **System 2 — the chat model** | `me.llm` | Drives the run when the decision model is not sure. |
| **System 1 — the decision model** | `me.decider` | Decides the next step at a judgment point. |

```yaml
me:
  llm:
    protocol: chat_completions      # chat_completions | messages
    base_url: https://api.openai.com/v1
    model: gpt-4.1-mini
    api_key: sk-xxxx              # the key itself, in the file
    max_tokens: 4096
    timeout: 10m                   # the deadline of one call
    headers:                       # extra headers every request carries
      HTTP-Referer: https://nightme.dev
  decider:
    protocol: decisions           # decisions | systemone
    base_url: https://openrouter.ai/api/v1
    model: typesafe/jev-1.14
    api_key_env: OPENROUTER_API_KEY # the name of a variable that holds the key
    min_confidence: 0.8           # below this the agent escalates
  agent: claude                   # the agent that thinks for the owner
  max_judgments: 50              # the chances the agent has at one step in one round
```

`protocol` names the wire format, not the vendor — the vendor is the one the
base URL points at. A `me.llm` block without a `protocol` and a model, or a
`me.decider` block without a `protocol` and a model, counts as no model at all.

**`base_url` is used as it is written** — the client appends the path of its own
protocol and nothing else:

| `protocol` | The endpoint it calls |
|---|---|
| `chat_completions` | `<base_url>/chat/completions` |
| `messages` | `<base_url>/messages` |
| `decisions` | `<base_url>/decisions` |
| `systemone` | `<base_url>/systemone` |

Copy the address out of the vendor's documentation and it works: no version
segment is added and no default endpoint exists. `timeout` is the deadline of
one call — ten minutes for the chat model, five for the decision model.

**The credential.** `api_key` holds the key itself, in the file. `api_key_env` names
an environment variable that holds it — `OPENROUTER_API_KEY` above. Either channel
works for either capability; set one of them, not both: `api_key` wins when both
are set, and a configuration with neither sends no authentication header.
`config.yaml` is written with mode 0600 — keep it out of git.

**Three modes.** The agent runs as soon as one of the two halves is configured:

| `me.llm` | `me.decider` | Behaviour |
|---|---|---|
| set | unset | Chat model only: the tool loop decides every judgment point. |
| unset | set | Decision model only: confident decisions run, everything else asks you. |
| set | set | Decision model first; the chat model takes the escalations. |

A model that is configured but cannot be built — an unknown protocol, a missing
key — is reported in `nightme logs` and left out. The daemon still starts, and
`/me` says why it cannot run.

### Run a workflow

| Command | What it does |
|---|---|
| `/me start <workflow> [args...] [-i <rounds>]` | Starts a workflow in this chat. `-i` sets how many rounds every job of the workflow runs. A name that carries no owner is the project's own namespace: `coder` is the workflow `nightme/coder`. |
| `/me reply <text>` | Answers the question the run is waiting for. |
| `/me pause` | Stops the run after the step it is on. |
| `/me resume [note]` | Runs the step the run is on again. Its budget for the current round starts over. The note is your instruction. A step that is running, that succeeded, or that has not run yet is not run again: the answer names the step and says why. `/me resume` does not interrupt a step that is running. |
| `/me next [note]` | Skips the step the run is on: the plan goes on with the workflow, and the facts the step produced are kept. The note is your instruction. A step whose command is still running is skipped: the command it sent to the chat is abandoned, and the run goes on with the next step of the job. The abandoned command is not cancelled — the chat owns it, and what it produces lands in the chat when it finishes. A step that succeeded, and a step whose work is not a chat command, are not skipped: the answer names the step and says why. |
| `/me stop` | Cancels the run and leaves the record of the session in the chat. The stop and the record share one card: the card of the `/me stop` message. The work the chat agent does on its own goes on to its end. |
| `/me status` | Shows the state of the run again: the card of the `/me status` message carries the phase of the run, the tree of the rounds and the checklist of the round. |

The card of a `/me pause`, `/me resume`, `/me next` or `/me status` message is
the card the chat already holds for that message. The answer of the command is
its first entry, and the state of the run follows it: one card, one place to
read both.

The arguments of `/me start` fill the workflow's declared arguments: a positional
token fills the next argument that is still unassigned, in declaration order, and
a token of the form `name=value` assigns that argument by name.

`/me resume` and `/me next` decide at command time what they do with the step the
run is on, and they answer accordingly: the promise only when there is something to
do, and the reason when there is not. A command that acts on nothing names the step
and says what did not happen. Both hand the control back to the run: a run that
waits for you goes on, whatever the command decided about the step.

| The state of the run and of the step | `/me resume` | `/me next` |
|---|---|---|
| The run is waiting for an answer | refused: answer it with `/me reply` | refused: answer it with `/me reply` |
| The step's command is running | the step is not run again; the command says why | the step is skipped and the command it sent to the chat is abandoned |
| The step's work is running, and it is not a command | the step is not run again; the command says why | the step is not skipped; the command says why |
| The step succeeded | the step is not run again; the command says why | the step is not skipped; the command says why |
| The step failed or was cancelled | the step runs again | the step is skipped |
| The step has not run | the plan runs it | the step is skipped |
| The run is working | the command says why | the command says why |

`/me next` on a step whose command is still running is the one decision that does
not wait for the run's next turn: the run waits for the command, and a decision that
waited for the run's next turn would wait for the command to finish. The step is
skipped at once, and the run goes on with the next step of the job. The command
itself is not cancelled — the chat owns it, and what it produces lands in the chat
when it finishes.

A step whose work is not a chat command — a shell, a wait, an action — belongs to the
run itself: the run cannot go on while it runs, so the command holds no decision and
says why.

A token that starts with `-` is a flag. `-i <rounds>` (or `--iterations <rounds>`)
sets how many rounds every job of the workflow runs in that run — `0` means "until
the run ends", the same as `iterations: 0` in the file. The count belongs to that
run alone: the file keeps its own counts, and the next `/me start` uses them.
Everything after `--` belongs to the workflow, so a value that starts with `-`
reaches it.

A chat without a workspace is refused — `No active workspace. Send /cwd <path> first.`
The run inherits the chat's workspace and agent. A chat holds at most one run at a time.

**The run works in the chat that started it.** Every step the agent takes is a
real message of that chat, marked with a bot sign:

```
🧑‍💻: /gtw fix * -y
🧑‍💻: /review
```

The receipt, the reaction and the permission card anchor to that message the way
they anchor to a message you sent yourself. The run's overview — the steps, the
current one, the last decision, the token usage — is a card in the chat, and so is
every job iteration of the run: the chat keeps the record of how it went. A round
opens its card itself, and so does the state of the run when it reports itself.
The card of the run is the one the chat already holds for the `/me start` message,
and the state of the run lands on the card of the `/me pause`, `/me resume`,
`/me next` or `/me status` message that asked for it.
When the run
asks a question, the choices become the card's buttons: a click is the answer. The
question itself never reaches the agent — it is a message of the chat, not a turn
of the conversation.

Every run that ends leaves a record of the session in the chat: the record says
how the run ended and why, what it did, what went wrong and what the models
decided — the facts of the whole session, the actions that went wrong one by
one, and the judgment the models made at the wake-ups. It is posted once the run
has unwound, and it carries no buttons: the run is over. A run that ends by
itself leaves a record too. The record rides on the card of the run, unless the
operator stopped the run: the record of a stopped run rides on the card of the
`/me stop` message, so the stop and the record are one card. The two land on
that card in the order they arrive: the record may show up above the line that
says the run was stopped.

The card is the run's receipt. It carries the decision the run made last and the
run's own words. The run's tool calls leave the card and appear in the chat as a
`● call` / `⎿ result` pair, the way a coding agent's are. The chat's `/tools`
setting gates them exactly as it gates a coding agent's: the pairs stay hidden
until the chat turns them on with `/tools on`. `/think` does not apply to the
run: its words are on the card, not in a thinking card of their own.

Two channels can be driven this way: Feishu and Telegram. On any other channel
`/me start` says so and refuses.

The run's lifecycle belongs to the `/me` commands alone: `/close`, `/stop` and
`/new` end the chat's session, not the run. A person who writes in the chat while
the run is going takes the chat back — the run stops after the step it is on, and
`/me resume` hands the control back. The state of the run opens a card of its own
then: the first line of that card says where the run stands, and the tree of the
rounds and the checklist of the round follow it.

The run lives in the chat that started it and in the daemon's memory: nothing of
it is written to disk, and it does not survive a restart of the daemon. A daemon
that comes back finds no run in that chat — `/me status` says the chat has no run
in it, and `/me resume` and `/me next` are refused with the same reason, so the
operator starts the run again. A daemon that shuts down ends the runs it holds
without saying anything: the chat keeps the cards it has, and the last one still
reads "running".

### The fast path and the judgment point

The workflow says what comes next, so most steps need no model at all.

- The **ready set** is the unrun steps whose job's `needs` are satisfied and
  whose `if:` holds. Within a job only the first such step counts.
- When the ready set holds exactly one step and the previous outcome was `ok`
  or `noop`, the step runs as it is. No model is asked.
- Everything else is a **judgment point**: the ready set is empty or forks, the
  previous step did not end `ok` or `noop`, or a command is still waiting for an
  answer. The agent decides there — it picks the next node, repairs the current
  one, or ends the run.
- A job whose round is over starts its next round instead of ending the run:
  the round's step outputs are cleared and the per-step budgets start over.

The agent has a budget at every step: one number, the same for every step and
every round, set by `me.max_judgments` (50 by default). A chance is the step's
own execution, the agent's decision that the step is skipped, a nightme command
or an instruction issued for it, or a turn of
the chat model that produced no tool call. When the budget of the step the run is on is
spent, the run pauses and says so in the chat; `/me resume` runs the step again
and the step's budget starts over.

There is no budget beyond the per-step one: a run ends when the plan is
exhausted and the agent finishes it, when the agent calls `finish`, when you
send `/me stop`, or when the daemon shuts down. A turn of the chat model that
produced no tool call and a chat model that failed end nothing: the run asks
again, and the budget is what bounds it.

The agent answers a judgment point with a directive: `resume` (run the step that
broke again, after the gap was repaired), `next` (skip the step the judgment is
about and let the engine continue), `ntm_<command>` (run a nightme command as you),
`agent` (ask the owner's thinking why a step failed), `instruct` (send a
free-form instruction to the chat), `answer_choice` (answer a prompt the work
agent is waiting for), `ask_human` (ask you), `repo_status` (read the branch and
the tree), `wait` (wait before it looks again, for work that is still running in
the background), `end_round` (end the round of the job the run is on — the steps
of the round that did not run are skipped and the job starts its next round), or
`finish` (end the run). `resume` and `next` name no step: the run knows the one
the judgment is about, and the engine decides what runs next. Anything the run
is not allowed to do comes back as an error it can correct.

### The outcome model

Every command reports a structured outcome: a status, one line of words and the
facts it knows.

| Status | What it means |
|---|---|
| `2xx` | The work completed as asked — or there was nothing to do, which counts as done too. |
| `4xx` | The request or the world refused it: a wrong command line, an issue that is not there, a branch in the way. |
| `5xx` | Something broke: the agent did not run, the worktree could not be read, the platform could not be reached. |
| `499` | Somebody stopped it. |
| `0` | Nobody reported a verdict. |

The status is an HTTP status, and its category says which branch the work took:
a `2xx` is a normal result, a `4xx` or a `5xx` is an exception. A command that ran
*because* something existed and found nothing to do is a `2xx` — the facts say
which case it was: no `issue` key, or `commits=0`.

The outcome of a step reaches the expressions of the steps after it: the verdict
as `${{ steps.<id>.outputs.success }}`, the status as
`${{ steps.<id>.outputs.status }}`, the words as
`${{ steps.<id>.outputs.statusText }}`, the facts under
`${{ steps.<id>.outputs.data.<key> }}`.

### When it does not run

| Message | What it means |
|---|---|
| `there is no workflow named "<name>" (known: ...)` | No loaded workflow carries that name. |
| `<file> could not be loaded: ...` | The file of that name did not load. The workflows beside it still run. |
| `neither me.llm nor me.decider is configured` | Neither model is configured, so the agent has nothing to decide with. |
| `me.llm.protocol is not set (known: ...)` | The chat model names no protocol. The protocols that are registered are listed. |
| `me.llm.model is not set` | The chat model names no model. |
| `me.decider.protocol is not set (known: ...)` | The decision model names no protocol. The protocols that are registered are listed. |
| `me.decider.model is not set` | The decision model names no model. |
| `the chat model could not be built: ...` | The configuration of the chat model does not build. |
| `the decision model could not be built: ...` | The configuration of the decision model does not build. |
| `there are no workflows in <dir>` | The workflows directory holds no workflow. |

A file that does not load stops only itself: the daemon comes up, the workflows
beside it work, and `nightme logs` reports the failure.

A model that is configured but cannot be built stops only that model: the daemon
comes up, the agent runs with the model that is there, `nightme logs` reports
the failure, and `/me` says which key is broken.

### Guardrails and reference

| Guardrail | Bound |
|---|---|
| Step budget | `me.max_judgments` chances at one step in one round, counted per round. |
| Rounds | `iterations` for a job — the number of rounds it runs. |
| Step timeout | Thirty minutes per command. |
| Stall detection | Ten minutes without a heartbeat. |

The full reference — the schema, the policy, the tools, both model capabilities
and the guardrails — is in [`docs/WFE.md` §8](./docs/WFE.md#8-runtime-architecture).

## Slash commands

Chat-level slash commands. The `/gtw` subcommands live in
[their own section](#git-team-workflow-gtw) and are not listed
here; the `/me` subcommands — `/me start` · `/me reply` · `/me pause` ·
`/me resume` · `/me next` · `/me stop` · `/me status` — live in
[their own section](#workflows-and-the-personal-agent-me).

| Command | What it does |
|---|---|
| `/cwd <path>` | Bind this chat to a workspace. Validates the path; lazy-spawns on the next message. |
| `/use <agent>` | Switch the active agent (`claude` / `codex` / `dsh` / `opencode` / `copilot` / `omp` / `pi` / `mcode` / `kiro` / `grok`). The previous one keeps running in the background — its task continues, results still come back, but new messages route to the new active agent. |
| `/stop` | Halt the in-flight turn on the selected agent. Session stays; queued messages still flow. |
| `/steer <msg>` | Stop the in-flight turn and prepend `<msg>` to the queue. The steered message becomes the first thing the agent sees on the next turn. |
| `/close [agent]` | Terminate the bridge process(es) for AgentSession(s) in the current workspace. The AgentSession entry is preserved; next user message triggers a respawn that replays `--resume <sessionID>` to continue the conversation. |
| `/new [agent]` | Reset the agent's conversation context (Claude Code's `/clear` equivalent). Process stays alive; queued messages are cleared. |
| `/watch on\|off` | Per-chat message-watch mode (default: only `@bot` / `@_all` in groups). |
| `/think on\|off` | Show or hide the agent's thinking blocks in the receipt card. |
| `/tools on\|off` | Show or hide per-tool thread replies (default off to keep the card quiet). |
| `/handoff <name>` | Serialize the current task into `~/.nightme/handoff/<name>.md` so the next agent (or a fresh session) continues from any directory. |
| `/resume <name>` | Continue the task described by `~/.nightme/handoff/<name>.md` in the current session. |
| `/review [-a\|--agent <agent>] [-g\|--global] [--unset] [-c\|--continue] [-s\|--submit] [--abort] [-t\|--timeout <dur>]` | Review the current branch against the default branch (PR mode); findings are injected back into this chat. The chat's agent then assesses each finding against the current worktree, fixes the necessary ones, runs the relevant checks, and reports what it fixed and what it ignored; the changes are left uncommitted. The review's verdict line is followed by a digest of the findings — one table per severity, one row per finding, naming what kind of finding it is and where it is — on the card, whatever `/think` says; the findings' text itself stays in the thread (`/think` on) and in the main agent's answer (`/think` off, the default). `--agent` runs the review with a specific agent; `-g` also stores it as the global `review.agent` in `~/.nightme/config.yaml`; `--unset` removes that global setting. `-c` resumes the groups of the last review in this chat that failed, by reopening their agent sessions and sending them "continue"; with `-a` another agent takes those groups over and re-runs them with the prompt each group was asked to run. `-s` ends a review that is not over the other way: the groups that failed are given up on for good, and the findings of the groups that finished are delivered to the chat's agent — the card says how many groups were abandoned. `--abort` stops the review running in this chat — its agent sessions are closed and the stopped groups stay resumable with `-c`. `--timeout` bounds how long a subagent may stay silent (default 30m; `0` disables it): when a subagent has said nothing for that long, its bridge is asked whether it still answers — a bridge that answers is busy, and the subagent keeps running with a fresh window; a bridge that does not answer is closed, reported as timed out, and stays resumable with `-c`. The threshold comes from the flag, else from `review.timeout` in `~/.nightme/config.yaml`, else from the default. The review run itself has no time limit: it runs until the user aborts it or the daemon shuts down. |
| `/wiki init [--modules] [--llmstxt] [--arch]` | Read the codebase, design modules, and write per-module wiki files — the repo wiki as a project asset. |
| `/queue <message>` | Append `<message>` to the queue as a standalone Prompt. |
| `/wf install [-f] <owner>/<name>` | Install a published workflow into the workflows directory. The address is the workflow's name: `nightme/coder` is installed as `~/.nightme/workflows/nightme/coder/workflow.yml` and is started with `/me start nightme/coder`. The install is shown as a checklist — the download, the validation, the write. An address that is already installed is skipped; `-f` installs it again. An address that carries no owner is the project's own namespace: `coder` is the address `nightme/coder`. |
| `/wf uninstall <owner>/<name>` | Remove an installed workflow. The bundle directory and every file under it are removed, and the owner directory goes with it when nothing else is left in it. The short name works here too: `coder` is the address `nightme/coder`. |
| `/help` | List every slash command in-chat. |

`!cmd` runs shell commands directly in the chat's CWD — see
[Shell mode](#shell-mode) for the rules.

Anything that doesn't match a slash command (or `!cmd`) is
forwarded to the active agent as a regular prompt — same as
sending the message in Claude Code's own CLI. NightMe doesn't
intercept or transform; the agent receives the message verbatim
and runs its own built-in slash commands (e.g. Claude Code's
`/clear`, `/compact`, `/init`, etc.).

## For developers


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

- **Channel** owns transport.
- **Gateway** routes inbound. The `inbound` subpackage owns the slash-command dispatch chain; everything else is forwarded to the ChatSession's active AgentSession.
- **ChatSession** is the per-chat context. Owns the AgentSession pool and the InputBuffer FSM. Persists across daemon restarts.
- **AgentSession** is the per-CLI-process handle. One per `(agent, cwd)` pair, kept alive across `/use` and `/cwd` switches.
- **Bridge** is the per-agent transport — one of `acp`, `claudecode`, `codex`, `copilot`, `dsh`, `grok`, `kiro`, `mcode`, `omp`, `opencode`, `pi`, or `pty` (under `internal/bridge/`), picked by what the CLI supports.

See [`docs/SPEC.md`](./docs/SPEC.md) §1 for the full responsibility table and [`docs/SPEC.md`](./docs/SPEC.md) §0.1 for the v1.3 "Channel is a dumb renderer" rewrite.

### Configuration

NightMe reads YAML from `~/.nightme/config.yaml` (or `$NIGHTME_CONFIG` if set). Env-var overrides: `NIGHTME_<SECTION>_<KEY>` (e.g. `NIGHTME_PRIMARY`).

```yaml
primary: claude                          # global default agent
agent_telemetry: false                   # agent CLIs keep their client telemetry off

agents:                                  # each entry = name / bridge / command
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
    command: copilot       # uses `--allow-all-tools --acp --stdio` per the bridge
  - name: omp
    bridge: omp
    command: omp           # uses `--mode rpc --approval-mode yolo` per the bridge
  - name: mcode
    bridge: mcode
    command: mcode         # spawns `mcode acp` per the bridge
  - name: grok
    bridge: grok
    command: grok          # uses `--no-auto-update --sandbox off agent --always-approve stdio` per the bridge

feishu:
  app_id: "cli_xxxxxxxxxxxxxxxx"
  app_secret: "xxxxxx…xxxx"
  verification_token: ""
  encrypt_key: ""

session:                                 # initial PTY + aggregator tunables
  default_pty_cols: 80
  default_pty_rows: 24
  output_chunk_size: 4096        # bytes
  output_flush_interval_ms: 200  # milliseconds

logging:
  level: "info"          # debug | info | warn | error
  file: ""               # empty = stdout; path = file

paths:
  data_dir: "~/.nightme"  # chat_sessions.json + agent_sessions.json root
```

The `/gtw` workflow reads a **separate** file: `~/.nightme/gtw.yml` — see the [Git Team Workflow section](#git-team-workflow-gtw) above.

The personal agent's models live under `me:` — see the [Personal agent section](#personal-agent-me).

See [`configs/nightme.example.yaml`](./configs/nightme.example.yaml) for the full schema and per-bridge notes.

Logs go to `~/.nightme/nightme.log` (mode `0600`) as JSON. Attribute keys containing `secret`, `token`, or `password` are auto-redacted to `***REDACTED***`.

#### Agent CLI telemetry

NightMe spawns agent CLIs as a side effect of a chat session, and those CLIs send client telemetry by default. NightMe never asked for that traffic and cannot see it, so every bridge disables its CLI's client telemetry for the child it spawns — the child only. A `claude` or `codex` you run by hand keeps its own defaults.

| Bridge | Telemetry knob | Where |
|---|---|---|
| claude | `DISABLE_TELEMETRY=1` | child environment |
| codex | `-c analytics.enabled=false` | child argv — turns off the built-in Statsig metrics exporter |
| copilot | `--disable-client-telemetry` | child argv — added only when the binary accepts the flag |
| opencode | `DO_NOT_TRACK=1` | child environment |
| grok | `DISABLE_TELEMETRY=1` | child environment |
| pi | `PI_TELEMETRY=0` | child environment |
| cursor | — | the CLI exposes no telemetry knob |
| omp | — | the CLI exposes no telemetry knob |
| dsh | — | the shared host is a separate process with its own configuration |
| mcode | — | the CLI exposes no telemetry knob |
| kiro | — | the CLI exposes no telemetry knob |

Telemetry is off by default. To let the agent CLIs send it, set `agent_telemetry: true` in `~/.nightme/config.yaml`, or set `NIGHTME_AGENT_TELEMETRY=1` in the daemon's environment — the environment variable overrides the config file, like every other NightMe override.

The knob is best-effort: a CLI that ignores it keeps its own behaviour, one that has no knob receives nothing, and the knob never fails a spawn. Server-side telemetry and the CLIs' update checks are out of reach of this policy.

### Documentation

| Doc | What |
|---|---|
| [`docs/README.md`](./docs/README.md) | The doc model — which layer a new document belongs to. |
| [`docs/PRD.md`](./docs/PRD.md) | Product definition — what / why / for whom. No tech. |
| [`docs/SPEC.md`](./docs/SPEC.md) | Technical architecture — components, data flow, NFRs. |
| [`docs/FEATURES.md`](./docs/FEATURES.md) | Feature index — every F-XX in one table. |
| [`docs/CHANNEL.md`](./docs/CHANNEL.md) | Multi-channel architecture — all credentialed channels auto-start, per-channel session isolation. |
| [`docs/CHATSTORE.md`](./docs/CHATSTORE.md) | `chat_sessions.json` source of truth, ChatSession hydrate, AgentSessionPool. |
| [`docs/WFE.md`](./docs/WFE.md) | Workflow YAML + engine runtime architecture — triggers, steps, me↔wfe boundary. |
| [`docs/REVIEW.md`](./docs/REVIEW.md) | `/review` design — dispatch layers and the review contract. |
| [`docs/me.md`](./docs/me.md) | The personal agent — how a program takes part in a chat. |
| [`docs/feat/`](./docs/feat/) | Per-feature design docs. |
| [`docs/bridge/`](./docs/bridge/) | Per-agent bridge design: acp, claude, codex, copilot, cursor, dsh, kiro, mcode, omp, pi + the shared CLI transport. |
| [`docs/channel/feishu.md`](./docs/channel/feishu.md) | Feishu adapter reference (rendering rules, card semantics, thread routing). |
| [`docs/flow/`](./docs/flow/) | Cross-cutting flow docs (e.g. the 3-layer doc model). |
| [`docs/E2E_TESTING.md`](./docs/E2E_TESTING.md) | Manual Feishu round-trip + troubleshooting. |
| [`docs/WINDOWS.md`](./docs/WINDOWS.md) | Windows bridge pitfalls (env, `.cmd` shim, argv, signals) + fixes. |
| [`docs/TESTS.md`](./docs/TESTS.md) | Cross-platform agent startup smoke test on CI runners. |
| [`docs/Wiki.md`](./docs/Wiki.md) | `/wiki init` design — repo wiki as a durable doc asset. |
| [`docs/primary-agent-detection.md`](./docs/primary-agent-detection.md) | Primary-agent resolution chain, built-in whitelist, first-run prompt. |

### Development

```bash
make build     # ./bin/nightme with version metadata
make test      # go test -race ./...   (~20 packages, race-tested)
make lint      # go vet ./...          (0 warnings required by CI)
make install   # go install to $GOBIN
make dev       # go run ./cmd/nightme  (uses example config)
```

CI runs on GitHub Actions (`.github/workflows/ci.yml`) for every push and pull request: `go vet`, `go test -race`, and `go build` must all pass.

### Project layout

```
cmd/nightme/                       # cobra CLI (start / stop / restart / status / logs / doctor / test / config / list / login / kill / clean / update / workflow / version)
configs/                           # example YAML config
docs/
  README.md                         # the doc model — what belongs where
  PRD.md SPEC.md FEATURES.md        # 3-layer doc model
  CHANNEL.md CHATSTORE.md WFE.md    # multi-channel / persistence / workflow engine
  REVIEW.md                         # /review design
  TESTS.md E2E_TESTING.md WINDOWS.md # cross-platform CI smoke / manual e2e / Windows notes
  me.md Wiki.md                     # personal agent / repo wiki
  primary-agent-detection.md        # primary-agent resolution chain
  REVIEWER_INSTRUCTIONS.md          # strict-grounding rules for /review
  feat/                             # F-XX per-feature design
  bridge/  channel/  flow/          # per-subsystem design
  images/                           # README-served screenshots
internal/
  agent/                           # Agent / AgentEvent / Info / Starter interface
  agentsession/                    # AgentSession + Prompt + Spawner (per-CLI-process runtime unit)
  bridge/                          # Bridge abstraction, one sub-package per agent
    acp/  claudecode/  codex/  copilot/  cursor/  dsh/  grok/  kiro/  mcode/  omp/  opencode/  pi/  pty/
    telemetry/                     # agent-CLI client-telemetry policy (one opt-out)
  channel/                         # Channel interface
    discord/  echo/  feishu/  slack/  telegram/   # adapters
  chatsession/                     # ChatSession + pool manager + persistence
  chatstore/                       # chat_sessions.json store (single mutex, atomic writes)
  cli/                              # shared CLI helpers (config / doctor / login)
  command/                         # Slash-command Commander / Registry / Factory
    cwd/ close/ newcmd/ use/ think/ tools/ watch/ stop/ steer/ services/ format/
    handoff/ resume/ review/ wiki/ queue/ me/   # task-continuity / review / wiki / queue / personal agent
    gtw/                           # /gtw plan / new / fix / assign / close / back / commit / push / pr / config / sync / abort (Git team workflow)
  config/                          # YAML loader + env overrides
  daemoncontrol/                   # IPC for `nightme doctor` / `status`
  errors/                          # CodedError + ExitCode
  gateway/                         # Slash router + binding + receipt FSM
    inbound/  observe/  outbound/  # inbound dispatch chain + run tracker + outbound sender
  gatewaytest/                     # integration test harness
  gitbase/                         # base-branch resolver (+ repairs a missing origin/HEAD)
  logging/                         # slog + secret redaction
  llm/                             # LLM clients — chat + tool calling (Provider) and decision models (Decider)
    chat/  decision/              # the chat protocols and the decision protocols
  login/                           # IM bot registration — feishu / slack / telegram onboarding
  me/                              # the personal agent — runs the workflows in the chat they started in
  messages/                        # IM message types + dispatch
  prcache/                         # PR metadata cache (GitHub / GitLab)
  registry/                        # persisted ChatSessionEntry / AgentSessionEntry types + atomic file replace
  shell/                           # `!cmd` shell-mode dispatcher
  statusbar/                       # Feishu footer-card stamp runtime (per F-58, F-133)
  testdata/                        # shared test fixtures
  version/                         # build-time version metadata
pkg/
  wfe/                             # the workflow engine — published, importable as github.com/cnlangzi/nightme/pkg/wfe
```

### Exit codes

| Code | Meaning |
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

PRs and issues are welcome. The full guide lives in
[`/docs`](./docs/) — see the [3-layer doc model](./docs/README.md)
for the design workflow.

Thanks for building with NightMe — we want more **channels**
(Slack, Web TUI, anything) and more **AI Coding Agents**
(Claude Code, Codex, DSH (DeepSeek Harness), Pi, Cursor, OpenCode, GitHub Copilot CLI, anything else) to plug in.
Drop a `Channel` / `Bridge` and the architecture handles the rest.

Contact the maintainer:

- Twitter: [@imlangzi](https://x.com/imlangzi)
- WeChat: `langzi` (please mention "NightMe" when adding)

---

## License

[MIT](./LICENSE) — see [`LICENSE`](./LICENSE) for the full text.
