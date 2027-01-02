// Package grok is the nightme bridge for the Grok CLI.
//
// Grok CLI serves the Agent Client Protocol over stdio via
// `grok agent stdio`. The bridge reuses the generic ACP client in
// internal/bridge/acp and supplies only:
//
//   - the spawn recipe: `grok --no-auto-update --sandbox off agent
//     --always-approve stdio`,
//   - the telemetry switch: DISABLE_TELEMETRY=1 in the child env,
//   - the non-interactive auth selector used when a session-opening
//     request answers auth-required.
//
// Logging in is a user-side prerequisite (`grok login`, or
// XAI_API_KEY in the environment). The bridge does not touch the
// user's Grok configuration and forwards no model, provider,
// credential, rule, MCP or feature-switch configuration of its own.
package grok

// DefaultACPArgs is the argv for the grok builtin.
//
// --no-auto-update keeps the ACP server from running an update check
// mid-session; --sandbox off and --always-approve give the session
// full access for IM and unattended review turns, like the other
// ChatOps bridges. The trailing `agent ... stdio` selects the ACP
// server transport.
var DefaultACPArgs = []string{"--no-auto-update", "--sandbox", "off", "agent", "--always-approve", "stdio"}

// Auth method ids advertised by Grok CLI's ACP initialize response.
const (
	// AuthMethodCachedToken reuses the token written by `grok login`
	// without opening a browser or prompting for input.
	AuthMethodCachedToken = "cached_token"
	// AuthMethodXAIAPIKey is usable only when XAI_API_KEY is already
	// present in the environment the user started nightme with.
	AuthMethodXAIAPIKey = "xai.api_key"
)

// EnvXAIAPIKey is the environment variable Grok CLI reads for API-key
// authentication. The bridge only tests whether it is non-empty; it
// never logs or forwards the value itself, and the spawned child
// inherits it from the daemon environment.
const EnvXAIAPIKey = "XAI_API_KEY"
