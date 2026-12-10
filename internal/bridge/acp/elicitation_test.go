// Tests for the elicitation capability opt-in.
//
// The client capabilities in initialize decide whether the agent sends
// its questionnaires as elicitation/create requests. The opt-in is per
// bridge: a starter that does not ask for it must announce exactly the
// capabilities it announced before, and a starter that asks for it
// must announce the elicitation form capability.

package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

// TestCapabilities_DefaultOmitsElicitation pins the unchanged default:
// a starter without the opt-in announces no elicitation capability.
func TestCapabilities_DefaultOmitsElicitation(t *testing.T) {
	caps := NewStarter("mcode", "mcode", nil, nil, 0, 0).Capabilities()
	if _, ok := caps["elicitation"]; ok {
		t.Errorf("capabilities = %v, want no elicitation key", caps)
	}
}

// TestCapabilities_DefaultKeepsTheRest pins that the opt-in does not
// disturb the capabilities the bridge announced before.
func TestCapabilities_DefaultKeepsTheRest(t *testing.T) {
	caps := NewStarter("mcode", "mcode", nil, nil, 0, 0).Capabilities()
	fs, ok := caps["fs"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities[fs] = %v, want an object", caps["fs"])
	}
	if fs["readTextFile"] != false || fs["writeTextFile"] != false {
		t.Errorf("capabilities[fs] = %v, want both file capabilities off", fs)
	}
	if caps["terminal"] != false {
		t.Errorf("capabilities[terminal] = %v, want false", caps["terminal"])
	}
}

// TestCapabilities_WithElicitation pins the opt-in: the capabilities
// carry the elicitation form capability.
func TestCapabilities_WithElicitation(t *testing.T) {
	caps := NewStarter("mcode", "mcode", nil, nil, 0, 0, WithElicitation()).Capabilities()
	elicitation, ok := caps["elicitation"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities[elicitation] = %v, want an object", caps["elicitation"])
	}
	if _, ok := elicitation["form"]; !ok {
		t.Errorf("capabilities[elicitation] = %v, want a form key", elicitation)
	}
}

// TestInitializeFrame_WithoutElicitation pins the initialize frame a
// starter without the opt-in sends: no elicitation key.
func TestInitializeFrame_WithoutElicitation(t *testing.T) {
	log := &wireLog{}
	a, _, _ := newStubDriver(t, log)
	a.clientCaps = NewStarter("mcode", "mcode", nil, nil, 0, 0).Capabilities()

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	caps := initializeCapabilities(t, log)
	if _, ok := caps["elicitation"]; ok {
		t.Errorf("initialize capabilities = %v, want no elicitation key", caps)
	}
}

// TestInitializeFrame_WithElicitation pins the initialize frame a
// starter with the opt-in sends: the elicitation form capability is
// there.
func TestInitializeFrame_WithElicitation(t *testing.T) {
	log := &wireLog{}
	a, _, _ := newStubDriver(t, log)
	a.clientCaps = NewStarter("mcode", "mcode", nil, nil, 0, 0, WithElicitation()).Capabilities()

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	caps := initializeCapabilities(t, log)
	elicitation, ok := caps["elicitation"].(map[string]any)
	if !ok {
		t.Fatalf("initialize capabilities = %v, want an elicitation object", caps)
	}
	if _, ok := elicitation["form"]; !ok {
		t.Errorf("initialize capabilities[elicitation] = %v, want a form key", elicitation)
	}
}

// initializeCapabilities returns the client capabilities of the
// initialize frame the stub server recorded.
func initializeCapabilities(t *testing.T, log *wireLog) map[string]any {
	t.Helper()
	frame := log.waitForFrame(t, "initialize")
	params, ok := frame["params"].(map[string]any)
	if !ok {
		t.Fatalf("initialize params = %v, want an object", frame["params"])
	}
	caps, ok := params["clientCapabilities"].(map[string]any)
	if !ok {
		t.Fatalf("initialize clientCapabilities = %v, want an object", params["clientCapabilities"])
	}
	return caps
}

// TestElicitationCreate_ReachesMethodHandler pins that an
// elicitation request reaches the bridge's method handler: the
// generic fallback knows nothing about elicitation, so the bridge
// that announced the capability is the one that answers them.
//
// The error the handler answers with is what sends an agent back to
// its fallback channel, so the error frame is pinned too.
func TestElicitationCreate_ReachesMethodHandler(t *testing.T) {
	var output bytes.Buffer
	a := &driver{
		ctx:    context.Background(),
		events: make(chan agent.AgentEvent, 2),
		rpc:    newRPCClient(&output),
	}
	seen := ""
	a.SetMethodHandler(func(method string, _ json.RawMessage, respond func(json.RawMessage, any, error) bool) bool {
		seen = method
		respond(nil, nil, errors.New("unsupported mode"))
		return true
	})
	a.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "elicitation/create",
		Params:  json.RawMessage(`{"mode":"url"}`),
	})
	if seen != "elicitation/create" {
		t.Fatalf("method handler saw %q, want elicitation/create", seen)
	}
	got := output.String()
	if !strings.Contains(got, `"id":7`) || !strings.Contains(got, `"error"`) {
		t.Fatalf("response = %s, want an error frame for the request", got)
	}
}
