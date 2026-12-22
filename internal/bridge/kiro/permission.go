// permission.go — full access over the protocol, not over argv.
//
// kiro-cli's v3 engine has no spawn-time approval flag:
// --trust-all-tools is mutually exclusive with --agent-engine v3
// and the CLI refuses to start. Whether a tool asks is the session
// config option autopilot: "on" runs tools without asking, "off"
// asks before a file change via session/request_permission.
//
// The bridge sets autopilot to on once the session is open. The
// write is a protocol request; the user's ~/.kiro/ files are never
// written.
package kiro

import (
	"bytes"
	"encoding/json"
	"log/slog"
)

const (
	// autopilotConfigID is the ACP session config option id kiro
	// exposes the approval posture under.
	autopilotConfigID = "autopilot"

	// autopilotFullAccess is the option value that runs tools
	// without asking. The other value is "off" (ask before a file
	// change).
	autopilotFullAccess = "on"
)

// configOptionSetter is the slice of the ACP driver the autopilot
// write needs — one config option write. Narrow on purpose: the
// write can then be unit-tested against a fake instead of a live
// agent.
type configOptionSetter interface {
	SetConfigOption(id, value string) (json.RawMessage, error)
}

// applyFullAccess puts the session into the full-access posture.
//
// Failure is soft: kiro may rename the option, and a bridge that
// refuses to spawn over a permission preference would take the
// agent offline. The session then runs on the user's own posture —
// the agent still asks, and an unattended one-shot turn is
// auto-allowed by the shared session drain.
func applyFullAccess(setter configOptionSetter) error {
	raw, err := setter.SetConfigOption(autopilotConfigID, autopilotFullAccess)
	if err != nil {
		slog.Default().Warn("kiro: autopilot write failed",
			"config_id", autopilotConfigID, "value", autopilotFullAccess, "err", err)
		return nil
	}
	current, ok := autopilotCurrentValue(raw)
	if !ok || current != autopilotFullAccess {
		slog.Default().Warn("kiro: autopilot write did not take effect",
			"config_id", autopilotConfigID, "want", autopilotFullAccess, "current", current)
	}
	return nil
}

// autopilotCurrentValue reads autopilot's currentValue from a
// session/set_config_option response. The ACP shape is
// {"configOptions":[...]}; a bare array is accepted too.
func autopilotCurrentValue(raw json.RawMessage) (string, bool) {
	options := configOptionsFromResult(raw)
	if len(options) == 0 {
		return "", false
	}
	var list []struct {
		ID           string `json:"id"`
		CurrentValue string `json:"currentValue"`
	}
	if json.Unmarshal(options, &list) != nil {
		return "", false
	}
	for _, opt := range list {
		if opt.ID == autopilotConfigID {
			return opt.CurrentValue, true
		}
	}
	return "", false
}

// configOptionsFromResult extracts the config option list from a
// session/set_config_option response.
func configOptionsFromResult(result json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(result)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '[' {
		return trimmed
	}
	var response struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	if json.Unmarshal(result, &response) != nil {
		return nil
	}
	return response.ConfigOptions
}
