# Primary-Agent Resolution, Built-in Whitelist, and First-Run Prompt

> **Status**: implemented
> **Scope**: `cfg.Primary` resolution chain, `cmd/nightme/agents.go` insertion order, `internal/bridge/pty` exclusion from `agent.Builtins`, `cfg.Agents` path-override semantics, `cmd/nightme/firstrun.go` interactive prompt
> **Related docs**:
> - [`SPEC.md`](./SPEC.md) §1.1 Primary Agent、§1.3 不变式
> - [`feat/F-09-agent-abstraction.md`](./feat/F-09-agent-abstraction.md) 三层抽象(AgentSpec / Starter / Agent)
> - [`feat/F-chat-session.md`](./feat/F-chat-session.md) §3 ChatSession.PrimaryAgent 只读语义
> - [`CHATSTORE.md`](./CHATSTORE.md) §3 ChatSession bootstrap 失败兜底

---

## 1. Resolution chain (`cfg.Primary`)

`LoadDefault` (`internal/config/config.go`) layers four sources, later wins:

| # | Source | Mechanism |
|---|--------|-----------|
| 1 | `cfg.Primary` persisted in YAML | `Load(path)` → `yaml.Unmarshal` |
| 2 | `NIGHTME_PRIMARY` env | `applyEnvOverrides` |
| 3 | First built-in whose `Detect()` passes | `detectPrimaryFromBuiltins` |
| 4 | Interactive first-run prompt | `cmd/nightme/firstrun.go::EnsureAgentAvailable` (when none of the above yields a working agent) |

Steps 1–3 run inside `LoadDefault`. Step 4 runs at the entry point of `nightme run` and `nightme test` after the config has been loaded; it never re-reads disk on its own.

```text
$ NIGHTME_PRIMARY=codex nightme run
    ├─ yaml primary: codex     ← step 1, no prompt
    └─ Env overrides same value
```

```text
$ nightme run            # fresh install, only opencode on PATH
    ├─ yaml: empty
    ├─ env: unset
    ├─ Builtins.List() probe:
    │     claude   → error  ✗
    │     codex    → error  ✗
    │     dsh      → error  ✗
    │     opencode → nil    ✓
    ├─ cfg.Primary = "opencode"
    └─ SaveDefault:         ~/.nightme/config.yaml (primary: opencode)
```

```text
$ nightme run            # nothing on PATH, TTY attached
    ├─ yaml: empty
    ├─ env: unset
    ├─ Builtins.List() probe: all fail
    ├─ First-run prompt:
    │     nightme: no AI coding agent found in PATH or cfg.Agents.
    │     Supported built-ins:
    │       [1] claude       not found
    │       [2] codex        not found
    │       ...
    │     Enter a number to configure that agent's path, or q to abort:
    │     > 1
    │     Absolute path to claude binary (q to abort):
    │     > /Users/me/.local/bin/claude
    │     ✓ wrote primary=claude, cfg.Agents[claude]=/Users/me/.local/bin/claude
    └─ cfg.Agents and cfg.Primary persisted
```

---

## 2. `cfg.Agents` is a path-override table, not an agent list

Each entry is `{name, command}` where `name` MUST be a built-in (`claude / codex / dsh / opencode / cursor / pi / copilot / omp / mcode / kiro / grok`) and `command` is an absolute path to that binary. The bridge, mode, args, env, and protocol wiring stay fixed by nightme; the user only gets to point the binary at a non-PATH location.

`agentregistry.Build` (`internal/agentregistry/agentregistry.go`) applies the overrides built-in-driven rather than config-driven:

```go
for _, a := range agent.Builtins.List() {  // every registered built-in
    a.Init("")                             // reset to baked-in default
    if cfg != nil {
        if path := cfgAgentPath(cfg.Agents, a.Info().Name); path != "" {
            a.Init(path)                    // consult cfg.Agents as a side lookup
        }
    }
    reg.Register(a)
}
```

Iteration is over the registered built-ins, not over cfg.Agents. Names outside the whitelist are never read — no PTY fallback, no silently aliased shell agent. The bridge surface (AskUserQuestion, tool events, ACP handshake) is too valuable to lose; users who want a shell wrapper go through `nightme test --agent /path/to/bin` (bare-path auto-register), which is explicitly a one-shot escape hatch rather than a primary.

`cfgAgentPath` stores the path verbatim (trimmed, not whitespace-split) so Windows paths with spaces (`C:\Program Files\claude\claude.exe`) round-trip unchanged. Args / env / mode / protocol flags are not user-configurable here — they're fixed by the bridge.

---

## 3. Built-in whitelist & registration order

`cmd/nightme/agents.go::init` registers the built-ins in a fixed order. The order is the auto-detection priority chain when more than one resolves; new built-ins append to the end.

```
claude / codex / dsh / opencode / cursor / pi / copilot / omp / mcode / kiro / grok
```

`cmd/nightme/agents.go` is the single source of truth for that list. The registry-driven conformance suite derives its expectations from `agent.Builtins` rather than from a copy of the list, so an agent added there is covered the moment it is registered.

Append-only: the `cmd/nightme/agents.go` doc explains why inserting a new entry earlier permanently shifts every existing user's auto-detection outcome.

`cursor` uses binary name `cursor-agent`, not `cursor`, because the official installers (bash and PowerShell variants) both create `cursor-agent` as the real entry-point and only optionally alias it.

### Conformance of a registered agent

A registered agent is held to the same contract as every other one, checked without any per-agent test code:

| Invariant | Enforced by |
|---|---|
| the bridge's driver implements the package-private `agent.driver` interface | `agent.NewAgent`'s type parameter — a compile error at the bridge's call site |
| `Info()` reports a unique name, a command and a known transport | `cmd/nightme/agentconformance_test.go` — walks `agent.Builtins.List()` |
| `Detect()` agrees with the command it was given | same |
| `cfg.Agents` path override is honoured | same |
| the spawn path does not panic | same — starts the agent when its CLI is installed, skips when it is not |
| the agent is still in the registry after `agentregistry.Build` | `cmd/nightme/agentregistry_test.go` — the expected set is derived from the registry |

The suite lives in `cmd/nightme` because that is where the built-ins register themselves via `init()`.

The working-path check runs against the agent's real CLI: it confirms the agent is installed, skips when it is not, and drives the path a chat session takes. A bridge whose CLI needs setup this machine does not have (auth, a first-run wizard) is skipped rather than failed — the bridge is not what is missing there. The per-bridge real-binary tests cover each agent's protocol in more depth.

---

## 4. `Detect()` now resolves absolute paths too

Every built-in starter's `Detect()` was rewritten as:

```go
return agent.ResolveCommand(s.command)
```

`ResolveCommand` (`internal/agent/commandpath.go`) prefers `os.Stat` for absolute paths and falls back to `exec.LookPath` for relative names. This is what makes the cfg.Agents override actually work: a non-PATH absolute path is stat-checked, not searched.

Each built-in starter implements `Starter.Init(string)` to receive the override path. Calling `Init("")` resets the command to the starter's baked-in default (the value passed to `NewStarter` at registration time), so a subsequent `Build` with the entry removed from `cfg.Agents` reverts the singleton rather than leaving it pinned to the previous override.

---

## 5. First-run prompt (`cmd/nightme/firstrun.go`)

`EnsureAgentAvailable(cfg, in, out)` runs at the top of `nightme run` and `nightme test`. Decision tree:

```
load cfg
    │
    ▼
probe every built-in (cfg.Agents overrides applied)
    │
    ├─ cfg.Primary resolves ─────────► return nil
    │
    ├─ at least one built-in resolves ► auto-pick first, save, return nil
    │
    ├─ no TTY / NIGHTME_NO_PROMPT=1 ──► return errNoAgentConfigured
    │
    └─ otherwise ─────────────────────► firstrunPrompt(in, out):
                                           list built-ins with status
                                           read agent choice
                                           promptAgentPath loop:
                                               absolute, file exists, ResolveCommand OK
                                           applyAgentOverride + SaveDefault
                                           cfg.Primary = picked
```

`firstrunPrompt` validates the user-supplied path before saving: `os.Stat` (must be a regular file) plus `agent.ResolveCommand` (must resolve to an invokable binary). On success it writes a single `cfg.Agents` entry and sets `cfg.Primary` in one `SaveDefault`.

`canPrompt` returns false when stdin is not a TTY OR `NIGHTME_NO_PROMPT=1` is set. CI / container invocations that hit the all-fail branch surface `errNoAgentConfigured` verbatim rather than hanging on a read.

---

## 6. Why PTY is not in Builtins

`internal/bridge/pty` is shared infrastructure for the bridges that need a PTY transport, and for the one-shot bare-path agent case (`nightme test --agent /path/to/bin`). It is NOT a user-facing agent. Putting `"bash"` into `agent.Builtins` would auto-resolve on every Unix box and silently claim the `bash` primary slot, which is wrong on every level:

- The primary agent should be an AI coding CLI, not a shell.
- `nightme agents` would list `bash` as a usable agent.
- Auto-detection would never get past the first probe.

The whitelist keeps pty out. Bare-path auto-register still works for one-off testing.

---

## 7. Non-interactive bail-out contract

`errNoAgentConfigured` is the canonical "no agent available" error. Its message embeds the remediation hint:

```
no AI coding agent available; install one of the built-ins
(claude / codex / dsh / opencode / cursor / pi / copilot / omp / mcode / kiro / grok) or set
cfg.Agents to override its path, then retry
```

`nightme run` and `nightme test` propagate this verbatim to stderr and exit non-zero. CI smoke tests assert on the string and the exit code.

---

## 8. Code map

| File | Role |
|------|------|
| `internal/agent/commandpath.go` | `ResolveCommand` (absolute vs PATH) |
| `internal/agent/registry.go` | `Builtins` package var, registration helpers |
| `internal/agentregistry/agentregistry.go` | `Build(cfg, requested)` — whitelist enforcement + path overrides + bare-path escape hatch |
| `internal/config/config.go` | `LoadDefault` (steps 1–3), `detectPrimaryFromBuiltins` |
| `cmd/nightme/firstrun.go` | `EnsureAgentAvailable`, `firstrunPrompt`, `promptAgentPath`, `applyAgentOverride`, `removeAgentOverride` |
| `cmd/nightme/run.go` | Pre-flight `EnsureAgentAvailable` before `runtime.Runner.Run` |
| `cmd/nightme/test.go` | Same pre-flight before `agentregistry.Build` |
| `cmd/nightme/config.go` | `[2] Agents` interactive menu — built-in list with status, sub-menu for set-primary / change-path / remove-override |
| `cmd/nightme/agents.go` | Built-in registration (`init`) |
| `cmd/nightme/agentconformance_test.go` | Registry-driven conformance suite — walks every registered agent |

