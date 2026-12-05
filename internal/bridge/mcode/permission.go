// permission.go — full access over the protocol, not over argv.
//
// `mcode acp` exposes no permission flag, so the only way to run a
// session unattended without changing the user's own configuration
// is the ACP session config option `permissionMode`. The bridge
// sets it once the session is open.
//
// The setting is scoped to the spawned process — MiniMax Code
// reports it as process-scoped — so the user's MiniMax Code
// configuration file is never written to.
package mcode

import (
	"encoding/json"
)

const (
	// permissionModeConfigID is the ACP session config option id
	// MiniMax Code exposes the permission mode under.
	permissionModeConfigID = "permissionMode"

	// bypassPermissions is the option value that turns off the
	// per-tool approval prompts. MiniMax Code's other values are
	// "default" (ask) and "auto".
	bypassPermissions = "bypassPermissions"
)

// configOptionSetter is the slice of the ACP driver the permission
// injection needs — one config option write. Narrow on purpose: the
// injection can then be unit-tested against a fake instead of a live
// agent.
type configOptionSetter interface {
	SetConfigOption(id, value string) (json.RawMessage, error)
}

// injectPermissionMode is the pre-Ready hook that puts the session
// into its permission mode.
//
// It runs after session/new answered and before the first prompt, so
// no turn ever runs under an approval prompt the chat cannot answer.
// The hook covers all three session-open paths (session/new /
// session/load / session/resume) and therefore also the one-shot
// RunOnce and Review turns.
//
// requested is the caller's agent.StartConfig.PermissionMode. Empty
// means the caller expressed no preference, and the bridge applies
// its own posture — full access, the one every nightme bridge spawns
// its session with (Claude Code gets --permission-mode
// bypassPermissions, cursor --force --trust, copilot
// --allow-all-tools). An unattended one-shot turn must never wait on
// an approval nobody is there to answer.
//
// A mode MiniMax Code does not know is rejected by the server, and
// the soft failure below then leaves the session on the user's own
// mode — a rejection never escalates to full access.
//
// Failure is soft: MiniMax Code may rename the option, and a bridge
// that refuses to spawn over a permission preference would take the
// agent offline. The session then runs on whatever permission mode
// the user's own configuration selects — riskier operations become
// permission cards in the chat, and an unattended one-shot turn is
// auto-allowed by the shared session drain.
func injectPermissionMode(setter configOptionSetter, requested string) error {
	mode := requested
	if mode == "" {
		mode = bypassPermissions
	}
	if _, err := setter.SetConfigOption(permissionModeConfigID, mode); err != nil {
		cLog("permission mode injection failed", "mode", mode, "err", err)
		return nil
	}
	cLog("permission mode applied", "mode", mode)
	return nil
}
