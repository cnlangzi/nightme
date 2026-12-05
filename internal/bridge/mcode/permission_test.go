// Package mcode — permission-injection tests.
//
// The injection runs against the narrow configOptionSetter
// interface, so these tests need no live agent.
package mcode

import (
	"encoding/json"
	"errors"
	"testing"
)

// fakeSetter records the config-option writes the injection makes
// and can be told to fail.
type fakeSetter struct {
	calls []configCall
	err   error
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
	return json.RawMessage(`{"configOptions":[]}`), nil
}

// TestInjectPermissionMode_DefaultGrantsFullAccess pins the
// bridge's own posture: with no mode requested by the caller, the
// session gets full access — the option id is "permissionMode" and
// the value is "bypassPermissions". It is the only way to run a
// session unattended without a spawn flag.
func TestInjectPermissionMode_DefaultGrantsFullAccess(t *testing.T) {
	setter := &fakeSetter{}
	if err := injectPermissionMode(setter, ""); err != nil {
		t.Fatalf("injectPermissionMode() error = %v, want nil", err)
	}
	if len(setter.calls) != 1 {
		t.Fatalf("config option writes = %d, want 1", len(setter.calls))
	}
	if setter.calls[0].id != "permissionMode" {
		t.Errorf("configId = %q, want permissionMode", setter.calls[0].id)
	}
	if setter.calls[0].value != "bypassPermissions" {
		t.Errorf("value = %q, want bypassPermissions", setter.calls[0].value)
	}
}

// TestInjectPermissionMode_RequestedModeWins pins that a caller
// asking for a specific mode through agent.StartConfig.PermissionMode
// gets that mode, not the bridge's full-access posture.
func TestInjectPermissionMode_RequestedModeWins(t *testing.T) {
	setter := &fakeSetter{}
	if err := injectPermissionMode(setter, "default"); err != nil {
		t.Fatalf("injectPermissionMode() error = %v, want nil", err)
	}
	if len(setter.calls) != 1 {
		t.Fatalf("config option writes = %d, want 1", len(setter.calls))
	}
	if setter.calls[0].value != "default" {
		t.Errorf("value = %q, want default", setter.calls[0].value)
	}
}

// TestInjectPermissionMode_SoftFailure pins the soft degradation: a
// rejected option (mcode renamed it, the server refused the value)
// leaves the session on the user's own permission mode instead of
// taking the bridge down — and never escalates to full access.
func TestInjectPermissionMode_SoftFailure(t *testing.T) {
	setter := &fakeSetter{err: errors.New("invalid params: unknown option")}
	if err := injectPermissionMode(setter, ""); err != nil {
		t.Errorf("injectPermissionMode() error = %v, want nil on a rejected option", err)
	}
	if len(setter.calls) != 1 {
		t.Errorf("config option writes = %d, want 1 (the attempt still happened)", len(setter.calls))
	}
	if setter.calls[0].value != "bypassPermissions" {
		t.Errorf("value = %q, want bypassPermissions", setter.calls[0].value)
	}
}
