// Package config loads nightme configuration from a YAML file and
// applies environment-variable overrides.
//
// Resolution order (later wins):
//
//  1. Hard-coded defaults applied to every Config (applyDefaults).
//  2. Values deserialized from the YAML file (if Load finds it).
//  3. Values from NIGHTME_<SECTION>_<KEY> environment variables.
//  4. (LoadDefault only) Auto-detect cfg.Primary by probing the
//     registered builtins in registration order. The first one
//     whose Detect() succeeds becomes Primary and is persisted
//     to disk so subsequent starts don't re-probe. See
//     docs/primary-agent-detection.md for the full rationale.
//
// Environment variables are useful for secrets (Feishu AppSecret)
// and CI overrides; the YAML file is the source of truth for
// humans.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cnlangzi/nightme/internal/agent"
)

// configWriteMu serialises the config file's read-modify-write
// cycles inside this process: the node-level writers (review.agent)
// and the whole-file Save. Two writers at the same time would
// otherwise interleave their read → mutate → rename cycles and
// silently lose one of the two updates.
//
// The lock is process-local: a second nightme instance still races,
// which the atomic rename keeps safe from corruption.
var configWriteMu sync.Mutex

// Config is the root of the on-disk configuration. Field tags drive
// YAML deserialization; the struct itself is the public API.
//
// v1.2 schema (post interactive-config refactor):
//
//	name: macbook-pro                # instance identifier (optional; falls back to os.Hostname())
//	primary: cc                      # global default agent (top-level)
//	agents:                          # list of available agents (top-level)
//	  - name: cc
//	    bridge: claude
//	    command: "claude --dangerously-skip-permissions"
//	  - name: codex
//	    bridge: codex
//	    command: codex               # spawns `codex app-server` via JSON-RPC 2.0
//	feishu: ...
//	session: ...
//	logging: ...
//	paths: ...
//	review:                          # /review's global preferences (optional)
//	  agent: cc                      # the runner /review uses by default
//	  timeout: 30m                   # the per-subagent silence threshold
//
// User-configured `agents:` entries override built-in agents with the
// same name (merge happens at runtime, not parse time).
type Config struct {
	// Name identifies this nightme instance — i.e. which machine is
	// running the daemon. Surfaced later in logs / IM message headers
	// / gateway registrations so multiple machines can be told apart.
	//
	// If empty at runtime, callers should fall back to os.Hostname()
	// via EffectiveName — the fallback is intentionally NOT persisted
	// to config.yaml, so the on-disk file stays a record of choices
	// the user actually made.
	// Name uses `omitempty` so resetting (cfg.Name = "") produces a
	// YAML file with the `name:` line dropped entirely — matching
	// the "no name = fall back to hostname" semantics rather than
	// leaving an explicit `name: ""` in the user's config.
	Name     string         `yaml:"name,omitempty"`
	Feishu   FeishuConfig   `yaml:"feishu"`
	Telegram TelegramConfig `yaml:"telegram"`
	Slack    SlackConfig    `yaml:"slack"`
	Discord  DiscordConfig  `yaml:"discord"`
	Primary  string         `yaml:"primary"`
	Agents   []AgentEntry   `yaml:"agents"`
	// AgentTelemetry lets the agent CLIs nightme spawns send their own
	// client telemetry (usage analytics, error reporting). false — the
	// default — means every bridge disables that telemetry for the
	// child it spawns; the user's own agent runs are unaffected.
	//
	// The NIGHTME_AGENT_TELEMETRY environment variable overrides this
	// key (see applyEnvOverrides).
	AgentTelemetry bool          `yaml:"agent_telemetry"`
	Session        SessionConfig `yaml:"session"`
	Logging        LoggingConfig `yaml:"logging"`
	Paths          PathsConfig   `yaml:"paths"`
	Review         ReviewConfig  `yaml:"review,omitempty"`
	Me             MeConfig      `yaml:"me,omitempty"`
}

// MeConfig holds the personal agent's model configuration.
//
// The user picks the models; nightme never chooses one. Both halves
// are optional: with only me.llm the personal agent runs its tool
// loop, with only me.decider it runs its fast path and asks the user
// for everything it is not sure about, and with both the fast path
// hands the uncertain steps to the tool loop.
type MeConfig struct {
	// LLM is the chat model (System 2).
	LLM MeLLMConfig `yaml:"llm,omitempty"`
	// Decider is the decision model (System 1).
	Decider MeDeciderConfig `yaml:"decider,omitempty"`
	// Agent names the agent that thinks for the owner: the run asks
	// it when it cannot work out what to do. Empty means the agent of
	// the chat that started the run is used.
	Agent string `yaml:"agent,omitempty"`
	// MaxJudgments is the number of chances the agent has at one step
	// in one round. A chance is the step's own execution, a nightme
	// command issued for it, or a turn the agent produced no tool call
	// in. Zero means the built-in default.
	MaxJudgments int `yaml:"max_judgments,omitempty"`
}

// MeLLMConfig is the chat model configuration.
type MeLLMConfig struct {
	// Protocol names the registered chat protocol ("chat_completions"
	// or "messages").
	Protocol string `yaml:"protocol,omitempty"`
	// BaseURL is the root of the API. The client appends the path of
	// its protocol and nothing else: the address is used as it is
	// written.
	BaseURL string `yaml:"base_url,omitempty"`
	// Model is the model to call.
	Model string `yaml:"model,omitempty"`
	// APIKey holds the API key in plaintext. It wins over APIKeyEnv
	// when both are set.
	APIKey string `yaml:"api_key,omitempty"`
	// APIKeyEnv names the environment variable the API key is read
	// from when APIKey is empty.
	APIKeyEnv string `yaml:"api_key_env,omitempty"`
	// MaxTokens caps the length of an answer.
	MaxTokens int `yaml:"max_tokens,omitempty"`
	// Timeout is the deadline of one call. Zero means the default of
	// the protocol.
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// Headers are the extra headers every request carries.
	Headers map[string]string `yaml:"headers,omitempty"`
}

// MeDeciderConfig is the decision model configuration.
type MeDeciderConfig struct {
	// Protocol names the registered decision protocol ("decisions" or
	// "systemone").
	Protocol string `yaml:"protocol,omitempty"`
	// BaseURL is the root of the API. The client appends the path of
	// its protocol and nothing else: the address is used as it is
	// written.
	BaseURL string `yaml:"base_url,omitempty"`
	// Model is the model to call.
	Model string `yaml:"model,omitempty"`
	// APIKey holds the API key in plaintext. It wins over APIKeyEnv
	// when both are set.
	APIKey string `yaml:"api_key,omitempty"`
	// APIKeyEnv names the environment variable the API key is read
	// from when APIKey is empty.
	APIKeyEnv string `yaml:"api_key_env,omitempty"`
	// Timeout is the deadline of one call. Zero means the default of
	// the protocol.
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// Headers are the extra headers every request carries.
	Headers map[string]string `yaml:"headers,omitempty"`
	// MinConfidence is the confidence a decision must reach before
	// the personal agent acts on it without the chat model. Zero
	// means the built-in default.
	MinConfidence float64 `yaml:"min_confidence,omitempty"`
}

// ReviewConfig holds the /review command's global preferences.
type ReviewConfig struct {
	// Agent is the agent that runs /review when the invocation
	// carries no -a / --agent flag. Empty means "fall back to the
	// chat session's selected agent".
	Agent string `yaml:"agent,omitempty"`

	// Timeout is the per-subagent silence threshold of a review run:
	// a group whose subagent produced no event for this long has its
	// bridge asked whether it still answers — a bridge that answers
	// is busy and the group keeps running. A duration string ("30m").
	// Empty means the built-in default.
	Timeout string `yaml:"timeout,omitempty"`
}

// EffectiveName returns the configured Name, or the local machine
// hostname if Name is empty. Never returns "" — callers can rely on
// a non-empty string for log fields / message headers.
//
// The hostname fallback is NOT written back to c.Name: doing so
// would silently modify the user's config.yaml on first run. If the
// caller wants the host as the "real" name, they should run
// `nightme config` → Name explicitly.
func EffectiveName(c *Config) string {
	if c != nil && c.Name != "" {
		return c.Name
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "unknown"
}

// FeishuConfig holds credentials for the Feishu (Lark) channel.
// AppSecret is the only sensitive field; the rest are public IDs.
type FeishuConfig struct {
	AppID             string `yaml:"app_id"`
	AppSecret         string `yaml:"app_secret"`
	VerificationToken string `yaml:"verification_token"`
	EncryptKey        string `yaml:"encrypt_key"`

	// RateLimit 控制 feishu 包内全局 token bucket（F-35）。
	// 留空 = StrictDefault（保守，RatePerSec=5, Burst=1）。
	// 调高 = 冒触顶飞书限流错误码 230001 / 230020 风险。
	RateLimit *FeishuRateLimitConfig `yaml:"rate_limit,omitempty"`
}

// FeishuRateLimitConfig 是 feishu 包内全局 token bucket 的配置。
//
// RatePerSec：每秒补充令牌数（飞书侧：50 QPS per app + 5 QPS per user /
//
//	group / message_id）。
//
// Burst：桶容量（最大突发令牌数；1 = 无突发）。
//
// 详见 docs/channel/feishu-reliability.md。
type FeishuRateLimitConfig struct {
	RatePerSec float64 `yaml:"rate_per_sec"`
	Burst      int     `yaml:"burst"`
}

type TelegramConfig struct {
	BotToken       string `yaml:"bot_token"`
	PollingTimeout int    `yaml:"polling_timeout"`
}

// defaultDiscordIntents is the Phase 1 intent mask sent in
// IDENTIFY. Bitfield composition:
//
//	1<<0   GUILDS
//	1<<9   GUILD_MESSAGES
//	1<<10  GUILD_MESSAGE_REACTIONS
//	1<<12  DIRECT_MESSAGES
//	1<<13  DIRECT_MESSAGE_REACTIONS
//	1<<15  MESSAGE_CONTENT (privileged — must be enabled in the
//	                       Developer Portal, see docs/channel/discord.md
//	                       Phase 3)
const defaultDiscordIntents = 1 + 512 + 1024 + 4096 + 8192 + 32768

// DiscordConfig holds credentials for the Discord channel.
//
// BotToken is the literal "<bot-user-id>.<timestamp>.<hmac>" string
// from the Developer Portal → Bot → Reset Token. Never log it.
//
// ApplicationID is the OAuth2 Application ID (NOT the bot user id).
// Discord's /users/@me response returns only the bot user id, so
// the application id cannot be derived at login time; the user
// supplies it via `nightme login discord --application-id` (or
// NIGHTME_DISCORD_APPLICATION_ID). Required for printing the
// authorize URL during login; if empty at login time the CLI
// refuses to print the URL.
//
// Intents is the bitfield sent in op=2 IDENTIFY. Zero falls back
// to defaultDiscordIntents via applyDefaults. Operators override
// the mask by setting this directly in config.yaml or via the
// NIGHTME_DISCORD_INTENTS env var.
type DiscordConfig struct {
	BotToken      string `yaml:"bot_token"`
	ApplicationID string `yaml:"application_id"`
	Intents       int    `yaml:"intents"`

	// ReconnectMaxBackoffSec bounds the Gateway reconnect backoff.
	// Phase 3 picks this up; Phase 1 uses a fixed exponential curve
	// capped at 30s. Exposed here so the field is reserved in the
	// schema from day one.
	ReconnectMaxBackoffSec int `yaml:"reconnect_max_backoff_sec"`
}

// SlackConfig holds credentials for the Slack channel.
//
// Both tokens are sensitive. BotToken (xoxb-) authenticates Web API
// calls; AppToken (xapp-, scope connections:write) opens the Socket
// Mode WebSocket. nightme only supports Socket Mode — there is no
// Events API / public-URL path, so no signing secret is needed.
//
// StreamThrottleMs is the per-turn minimum interval between
// chat.appendStream calls (docs/channel/slack.md §2.3). The default
// is deliberately conservative: Slack's Tier 4 would allow ~600ms,
// but a chat placeholder does not need that refresh rate and
// leaving headroom avoids 429-driven backoff that looks worse than
// a slower tick.
type SlackConfig struct {
	BotToken         string `yaml:"bot_token"`
	AppToken         string `yaml:"app_token"`
	StreamThrottleMs int    `yaml:"stream_throttle_ms"`

	// RateLimit controls the slack package's global token bucket.
	// Empty = StrictDefault. See docs/channel/slack.md §2.6 — the
	// bucket is global (not per-chat) because nightme runs many
	// chats in parallel and they share one Slack app quota.
	RateLimit *SlackRateLimitConfig `yaml:"rate_limit,omitempty"`
}

// SlackRateLimitConfig is the slack package's global token bucket
// configuration. RatePerSec refills per second; Burst is the bucket
// capacity (1 = no burst).
type SlackRateLimitConfig struct {
	RatePerSec float64 `yaml:"rate_per_sec"`
	Burst      int     `yaml:"burst"`
}

// AgentsConfig is REMOVED in v1.2 (post interactive-config refactor).
// The global default + recipes are now top-level fields on Config:
//   - Config.Primary  (was AgentsConfig.Default)
//   - Config.Agents   (was AgentsConfig.Recipes; was a map[string]AgentEntry
//     with yaml:",inline"; now a flat list of AgentEntry)
//
// Kept as a comment placeholder so PR reviewers see the explicit
// removal. Delete on next doc pass.

// AgentEntry is a path override for one built-in agent.
//
// v1.2 schema: name / bridge / command. The whitelist rule is
// enforced at agentregistry.Build time — `name` MUST be a built-in
// (claude / codex / dsh / opencode / cursor / pi / copilot / omp /
// mcode / kiro / grok); any other value is logged and dropped, never
// silently aliased to a PTY shell.
//
// `bridge` is set automatically from `name` by nightme and is
// preserved only for schema round-trip stability; users do not
// configure it.
//
// `command` is the absolute path to the agent binary, taken
// verbatim (no whitespace splitting). Bridge args / env / mode /
// protocol flags stay fixed by nightme. Paths with spaces
// (Windows: `C:\Program Files\claude\claude.exe`) work because
// the string is not tokenised.
type AgentEntry struct {
	// Name is the agent identifier (must match a built-in).
	Name string `yaml:"name"`

	// Bridge is set by nightme from name; user input is ignored.
	Bridge string `yaml:"bridge"`

	// Command is the absolute path to the agent binary.
	Command string `yaml:"command"`
}

// SessionConfig holds runtime tunables for the Session Manager.
type SessionConfig struct {
	// DefaultPtyCols is the initial PTY width (characters) for a new
	// Claude Code / Codex / OpenCode session.
	DefaultPtyCols int `yaml:"default_pty_cols"`

	// DefaultPtyRows is the initial PTY height (lines).
	DefaultPtyRows int `yaml:"default_pty_rows"`

	// OutputChunkSize is the byte threshold the Aggregator uses before
	// flushing to the channel (4 KiB is a sensible default).
	OutputChunkSize int `yaml:"output_chunk_size"`

	// OutputFlushIntervalMs is the wall-clock flush window in
	// milliseconds.
	OutputFlushIntervalMs int `yaml:"output_flush_interval_ms"`

	// PendingRequestTimeoutMin is how long a bridge may hold a
	// permission / questionnaire request unanswered before the chat
	// re-sends the answer card. Twice that, the request is declined.
	// A bridge that keeps no payload for the request cannot re-send
	// its card, so the chat offers a session restart instead.
	PendingRequestTimeoutMin int `yaml:"pending_request_timeout_min"`
}

// LoggingConfig drives log/slog.
type LoggingConfig struct {
	// Level is one of debug, info, warn, error (case-insensitive).
	Level string `yaml:"level"`

	// File is the optional log file path. Empty means stdout.
	File string `yaml:"file"`
}

// PathsConfig holds filesystem locations for runtime state.
type PathsConfig struct {
	// DataDir is the root for the v1.2 persistence stores
	// (chat_sessions.json, agent_sessions.json) and per-session
	// scratch.
	DataDir string `yaml:"data_dir"`
}

// DefaultPath is the conventional location of the nightme config
// file: $HOME/.nightme/config.yaml.
//
// $NIGHTME_CONFIG overrides the location entirely (pointed at a
// non-default path for testing, a per-project override, etc.). All
// nightme state lives under $HOME/.nightme — no XDG split.
func DefaultPath() string {
	if v := os.Getenv("NIGHTME_CONFIG"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".nightme", "config.yaml")
}

// LoadDefault loads Config from DefaultPath(). If the file is missing
// it returns a Config populated entirely from defaults (no error).
//
// When cfg.Primary is still empty after Load (no YAML value, no
// env override), LoadDefault probes agent.Builtins in registration
// order — see internal/agent/registry.go — and uses the first
// Starter whose Detect() succeeds. The chosen agent name is then
// persisted via SaveDefault so subsequent starts skip probing.
//
// If no builtin is detectable, cfg.Primary stays empty and the
// caller (typically the daemon's GetOrCreate → chatstore.Bootstrap
// path) surfaces a "need primaryAgent to create" error. We do
// NOT write an empty Primary to disk on failure — leaving the
// field unset lets the user keep editing the file by hand or
// installing an agent before the next start.
//
// See docs/primary-agent-detection.md for the full rationale.
func LoadDefault() (*Config, error) {
	cfg, err := Load(DefaultPath())
	if err != nil {
		return nil, err
	}
	if cfg.Primary == "" {
		if detected := detectPrimaryFromBuiltins(); detected != "" {
			cfg.Primary = persistDetectedPrimary(detected)
		}
	}
	return cfg, nil
}

// persistDetectedPrimary stores the auto-detected primary in the
// config file and returns the primary the file ends up with.
//
// The file is re-read under the write lock: a node-level write (the
// review.agent key) may have landed while the agents were probed,
// and the whole-file save must not clobber it. A primary another
// writer set in the meantime wins over the detected one.
//
// A failure here is non-fatal — the in-memory cfg stays correct for
// this process, but the next start will re-probe. Log so operators
// can spot a misconfigured home dir or read-only filesystem.
func persistDetectedPrimary(detected string) string {
	configWriteMu.Lock()
	defer configWriteMu.Unlock()

	fresh, err := Load(DefaultPath())
	if err != nil {
		slog.Default().Warn("config: failed to persist auto-detected primary",
			"primary", detected,
			"err", err)
		return detected
	}
	if fresh.Primary != "" {
		return fresh.Primary
	}
	fresh.Primary = detected
	if err := save(fresh, DefaultPath()); err != nil {
		slog.Default().Warn("config: failed to persist auto-detected primary",
			"primary", detected,
			"err", err)
	}
	return detected
}

// detectPrimaryFromBuiltins iterates agent.Builtins in registration
// order (cmd/nightme/agents.go init) and returns the name of the
// first Starter whose Detect() reports the binary is available.
// Returns "" when nothing is detectable.
//
// Kept as a tiny pure helper so LoadDefault's control flow stays
// readable; no side effects, no logging, no I/O beyond Detect().
//
// PTY-backed starters are NOT excluded here — internal/bridge/pty
// is intentionally absent from agent.Builtins (see
// docs/primary-agent-detection.md §"Why PTY is not in Builtins"),
// so this function simply never sees them.
func detectPrimaryFromBuiltins() string {
	for _, s := range agent.Builtins.List() {
		if s == nil {
			continue
		}
		if err := s.Detect(); err == nil {
			return s.Info().Name
		}
	}
	return ""
}

// SaveDefault writes cfg atomically to DefaultPath(). Directories
// are created as needed (0700); the file is chmod 0600 (N-7).
func SaveDefault(c *Config) error {
	return Save(c, DefaultPath())
}

// Save writes cfg atomically to path. Same temp-file+rename pattern
// as the registry: a corrupted temp cannot leave a half-written
// config.yaml on disk.
//
// The write is serialised with the node-level writers (see
// SetReviewAgent) so a whole-file save and a node-level write cannot
// interleave their read → mutate → rename cycles.
func Save(c *Config, path string) error {
	configWriteMu.Lock()
	defer configWriteMu.Unlock()
	return save(c, path)
}

// Update loads the config file at path, applies fn to it and saves
// it, all under one write lock.
//
// The file is read when the update runs, not when the caller first
// looked at it: a value another writer changed in the meantime — the
// me.llm block the wizard wrote, say — survives the update. A caller
// that holds a configuration it loaded earlier keeps using it for
// rendering and applies its own change to that copy as well.
func Update(path string, fn func(*Config) error) error {
	if path == "" {
		return fmt.Errorf("config: empty path")
	}

	configWriteMu.Lock()
	defer configWriteMu.Unlock()

	c, err := Load(path)
	if err != nil {
		return err
	}
	if err := fn(c); err != nil {
		return err
	}
	return save(c, path)
}

// save is Save without the lock — for callers that already hold
// configWriteMu.
func save(c *Config, path string) error {
	if path == "" {
		return fmt.Errorf("config: empty path")
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".config-*.yaml.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: fsync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("config: rename: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("config: chmod: %w", err)
	}
	return nil
}

// Load reads a YAML file from path and returns a populated Config.
// Missing file is not an error — defaults are returned. A malformed
// file is an error.
func Load(path string) (*Config, error) {
	c := &Config{}

	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := yaml.Unmarshal(data, c); err != nil {
				return nil, fmt.Errorf("config: parse %s: %w", path, err)
			}
		case errors.Is(err, os.ErrNotExist):
			// missing file is fine; we'll fill defaults below
		default:
			return nil, fmt.Errorf("config: read %s: %w", path, err)
		}
	}

	applyDefaults(c)
	applyEnvOverrides(c)
	expandHomePaths(c)
	return c, nil
}

// applyDefaults populates zero-valued fields with the shipped
// defaults. It does not overwrite non-zero values.
//
// NOTE: cfg.Primary is intentionally NOT defaulted here. The
// default is resolved at LoadDefault time by probing
// agent.Builtins, so that the active agent reflects what the
// user actually has installed rather than a hard-coded name.
// See docs/primary-agent-detection.md.
func applyDefaults(c *Config) {
	if c.Session.DefaultPtyCols == 0 {
		c.Session.DefaultPtyCols = 80
	}
	if c.Session.DefaultPtyRows == 0 {
		c.Session.DefaultPtyRows = 24
	}
	if c.Session.OutputChunkSize == 0 {
		c.Session.OutputChunkSize = 4096
	}
	if c.Session.OutputFlushIntervalMs == 0 {
		c.Session.OutputFlushIntervalMs = 200
	}
	if c.Session.PendingRequestTimeoutMin == 0 {
		c.Session.PendingRequestTimeoutMin = 5
	}
	// Logging.Level intentionally left empty when unset. The
	// logger resolves "" to WARN via internal/logging.levelFor
	// — the "interactive surface shouldn't leak INFO chatter"
	// default that hard-coding "info" here used to break. Users
	// who want verbose logs set cfg.Logging.Level = "info" /
	// "debug" explicitly.
	if c.Paths.DataDir == "" {
		c.Paths.DataDir = "~/.nightme"
	}
	if c.Telegram.PollingTimeout == 0 {
		c.Telegram.PollingTimeout = 30
	}
	if c.Slack.StreamThrottleMs == 0 {
		c.Slack.StreamThrottleMs = 3000
	}
	if c.Discord.Intents == 0 {
		c.Discord.Intents = defaultDiscordIntents
	}
	// The chat model caps its own answers. An operator who never
	// touched me.llm.max_tokens gets the cap too — the daemon sends
	// it, and `nightme me` shows it as the value to keep.
	if c.Me.LLM.MaxTokens == 0 {
		c.Me.LLM.MaxTokens = defaultMeMaxTokens
	}
}

// parseBool reads the boolean spellings nightme accepts in
// environment variables: 1 / true / yes / on and 0 / false / no /
// off, case-insensitive. Anything else is not a boolean — the second
// return value is false and the caller keeps the value it had.
func parseBool(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	}
	return false, false
}

// applyEnvOverrides looks at every NIGHTME_<SECTION>_<KEY> variable
// and writes the value into the matching struct field. Unknown
// variables are silently ignored (forward-compatibility).
func applyEnvOverrides(c *Config) {
	if v := os.Getenv("NIGHTME_FEISHU_APP_ID"); v != "" {
		c.Feishu.AppID = v
	}
	if v := os.Getenv("NIGHTME_FEISHU_APP_SECRET"); v != "" {
		c.Feishu.AppSecret = v
	}
	if v := os.Getenv("NIGHTME_FEISHU_VERIFICATION_TOKEN"); v != "" {
		c.Feishu.VerificationToken = v
	}
	if v := os.Getenv("NIGHTME_FEISHU_ENCRYPT_KEY"); v != "" {
		c.Feishu.EncryptKey = v
	}
	if v := os.Getenv("NIGHTME_TELEGRAM_BOT_TOKEN"); v != "" {
		c.Telegram.BotToken = v
	}
	if v := os.Getenv("NIGHTME_TELEGRAM_POLLING_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Telegram.PollingTimeout = n
		}
	}
	if v := os.Getenv("NIGHTME_SLACK_BOT_TOKEN"); v != "" {
		c.Slack.BotToken = v
	}
	if v := os.Getenv("NIGHTME_SLACK_APP_TOKEN"); v != "" {
		c.Slack.AppToken = v
	}
	if v := os.Getenv("NIGHTME_SLACK_STREAM_THROTTLE_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Slack.StreamThrottleMs = n
		}
	}
	if v := os.Getenv("NIGHTME_DISCORD_BOT_TOKEN"); v != "" {
		c.Discord.BotToken = v
	}
	if v := os.Getenv("NIGHTME_DISCORD_APPLICATION_ID"); v != "" {
		c.Discord.ApplicationID = v
	}
	if v := os.Getenv("NIGHTME_DISCORD_INTENTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Discord.Intents = n
		}
	}
	if v := os.Getenv("NIGHTME_PRIMARY"); v != "" {
		c.Primary = v
	}
	if v := os.Getenv("NIGHTME_AGENT_TELEMETRY"); v != "" {
		if b, ok := parseBool(v); ok {
			c.AgentTelemetry = b
		}
	}
	if v := os.Getenv("NIGHTME_NAME"); v != "" {
		c.Name = v
	}
	if v := os.Getenv("NIGHTME_LOGGING_LEVEL"); v != "" {
		c.Logging.Level = v
	}
	if v := os.Getenv("NIGHTME_LOGGING_FILE"); v != "" {
		c.Logging.File = v
	}
	if v := os.Getenv("NIGHTME_PATHS_DATA_DIR"); v != "" {
		c.Paths.DataDir = v
	}

	// Numeric session overrides — only set when the variable parses.
	if v := os.Getenv("NIGHTME_SESSION_DEFAULT_PTY_COLS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Session.DefaultPtyCols = n
		}
	}
	if v := os.Getenv("NIGHTME_SESSION_DEFAULT_PTY_ROWS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Session.DefaultPtyRows = n
		}
	}
	if v := os.Getenv("NIGHTME_SESSION_OUTPUT_CHUNK_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Session.OutputChunkSize = n
		}
	}
	if v := os.Getenv("NIGHTME_SESSION_OUTPUT_FLUSH_INTERVAL_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Session.OutputFlushIntervalMs = n
		}
	}
	if v := os.Getenv("NIGHTME_SESSION_PENDING_REQUEST_TIMEOUT_MIN"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Session.PendingRequestTimeoutMin = n
		}
	}
}

// expandHomePaths rewrites "~" / "~/..." in path fields to the user's
// home directory. Other path fields are left untouched.
func expandHomePaths(c *Config) {
	c.Paths.DataDir = expandHome(c.Paths.DataDir)
	c.Logging.File = expandHome(c.Logging.File)
}

func expandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
