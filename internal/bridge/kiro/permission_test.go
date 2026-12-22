// Package kiro — full-access posture tests.
//
// The write runs against the narrow configOptionSetter interface,
// so these tests need no live agent.
package kiro

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// fakeSetter records the config-option writes and can be told to
// fail or to return a refreshed option list.
type fakeSetter struct {
	calls []configCall
	err   error
	raw   json.RawMessage
}

// configCall is one recorded config-option write.
type configCall struct {
	id    string
	value string
}

func (f *fakeSetter) SetConfigOption(id, value string) (json.RawMessage, error) {
	f.calls = append(f.calls, configCall{id: id, value: value})
	if f.err != nil {
		return nil, f.err
	}
	if f.raw != nil {
		return f.raw, nil
	}
	return json.RawMessage(`{"configOptions":[{"id":"autopilot","currentValue":"on"}]}`), nil
}

func captureWarnLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestApplyFullAccess_WritesAutopilotOn pins the bridge's posture:
// the session gets autopilot=on, the only way to run a v3 session
// unattended without a spawn flag.
func TestApplyFullAccess_WritesAutopilotOn(t *testing.T) {
	setter := &fakeSetter{}
	if err := applyFullAccess(setter); err != nil {
		t.Fatalf("applyFullAccess() error = %v, want nil", err)
	}
	if len(setter.calls) != 1 {
		t.Fatalf("config option writes = %d, want 1", len(setter.calls))
	}
	if setter.calls[0].id != "autopilot" {
		t.Errorf("configId = %q, want autopilot", setter.calls[0].id)
	}
	if setter.calls[0].value != "on" {
		t.Errorf("value = %q, want on", setter.calls[0].value)
	}
}

// TestApplyFullAccess_SoftFailure pins the soft degradation: a
// rejected option leaves the session on the user's own posture
// instead of taking the bridge down.
func TestApplyFullAccess_SoftFailure(t *testing.T) {
	logs := captureWarnLogs(t)
	setter := &fakeSetter{err: errors.New("invalid params: unknown option")}
	if err := applyFullAccess(setter); err != nil {
		t.Errorf("applyFullAccess() error = %v, want nil on a rejected option", err)
	}
	if len(setter.calls) != 1 {
		t.Errorf("config option writes = %d, want 1 (the attempt still happened)", len(setter.calls))
	}
	if !strings.Contains(logs.String(), "autopilot write failed") {
		t.Errorf("logs = %q, want a warn that the write failed", logs.String())
	}
}

// TestApplyFullAccess_ReadbackMismatchWarns pins the read-back
// check: a successful write whose refreshed currentValue is not
// "on" is logged, because the posture may not have taken effect.
func TestApplyFullAccess_ReadbackMismatchWarns(t *testing.T) {
	logs := captureWarnLogs(t)
	setter := &fakeSetter{raw: json.RawMessage(`{"configOptions":[{"id":"autopilot","currentValue":"off"}]}`)}
	if err := applyFullAccess(setter); err != nil {
		t.Fatalf("applyFullAccess() error = %v, want nil", err)
	}
	if !strings.Contains(logs.String(), "autopilot write did not take effect") {
		t.Errorf("logs = %q, want a warn that currentValue is not on", logs.String())
	}
}

// TestApplyFullAccess_BareArrayReadback accepts the bare-array
// response shape as well as {"configOptions":[...]}.
func TestApplyFullAccess_BareArrayReadback(t *testing.T) {
	logs := captureWarnLogs(t)
	setter := &fakeSetter{raw: json.RawMessage(`[{"id":"autopilot","currentValue":"on"}]`)}
	if err := applyFullAccess(setter); err != nil {
		t.Fatalf("applyFullAccess() error = %v, want nil", err)
	}
	if strings.Contains(logs.String(), "did not take effect") {
		t.Errorf("logs = %q, want no mismatch warn for a bare-array on", logs.String())
	}
}
