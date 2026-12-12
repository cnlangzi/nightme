// Tests for the per-request answer surface on *Agent and for the
// one-shot drain answering the request it observed.

package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// keyedFakeDriver is a driver that can answer by request key.
type keyedFakeDriver struct {
	byKey   []string
	fifo    []string
	pending []PendingRequest
	keys    bool
}

func (d *keyedFakeDriver) SendBlocks(context.Context, []ContentBlock) error { return nil }
func (d *keyedFakeDriver) SendPermission(resp string) error {
	d.fifo = append(d.fifo, resp)
	return nil
}
func (d *keyedFakeDriver) Reset(context.Context) error { return nil }
func (d *keyedFakeDriver) Close() error                { return nil }
func (d *keyedFakeDriver) Stop(context.Context) error  { return ErrNotSupported }
func (d *keyedFakeDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}
func (d *keyedFakeDriver) Ping(context.Context) error { return nil }

func (d *keyedFakeDriver) SendPermissionFor(requestID, answer string) error {
	d.byKey = append(d.byKey, requestID+"="+answer)
	return nil
}

func (d *keyedFakeDriver) PendingRequests() []PendingRequest { return d.pending }

func newKeyedAgent(d *keyedFakeDriver) *Agent {
	return NewAgent(NewInfo("fake", ModeACP, "fake", nil, nil), 1, make(chan AgentEvent, 1), d)
}

func TestAgentSendPermissionFor_ReachesTheDriver(t *testing.T) {
	d := &keyedFakeDriver{}
	a := newKeyedAgent(d)
	if err := a.SendPermissionFor("acp:1", "allow_once"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	if len(d.byKey) != 1 || d.byKey[0] != "acp:1=allow_once" {
		t.Fatalf("driver calls = %v, want the keyed answer", d.byKey)
	}
	if len(d.fifo) != 0 {
		t.Fatalf("fifo answers = %v, want none", d.fifo)
	}
}

func TestAgentSendPermissionFor_UnsupportedDriver(t *testing.T) {
	a := NewAgent(NewInfo("fake", ModePTY, "fake", nil, nil), 1, make(chan AgentEvent, 1), &plainFakeDriver{})
	if err := a.SendPermissionFor("acp:1", "allow_once"); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("SendPermissionFor = %v, want ErrNotSupported", err)
	}
	if got := a.PendingRequests(); got != nil {
		t.Fatalf("PendingRequests = %+v, want nil", got)
	}
}

func TestAgentPendingRequests_ReachesTheDriver(t *testing.T) {
	d := &keyedFakeDriver{pending: []PendingRequest{{ID: "acp:1", Since: time.Now()}}}
	if got := newKeyedAgent(d).PendingRequests(); len(got) != 1 || got[0].ID != "acp:1" {
		t.Fatalf("PendingRequests = %+v, want the driver's list", got)
	}
}

// plainFakeDriver has no per-request surface at all.
type plainFakeDriver struct{}

func (d *plainFakeDriver) SendBlocks(context.Context, []ContentBlock) error { return nil }
func (d *plainFakeDriver) SendPermission(string) error                      { return nil }
func (d *plainFakeDriver) Reset(context.Context) error                      { return nil }
func (d *plainFakeDriver) Close() error                                     { return nil }
func (d *plainFakeDriver) Stop(context.Context) error                       { return ErrNotSupported }
func (d *plainFakeDriver) Ping(context.Context) error                       { return nil }
func (d *plainFakeDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

// TestAutoAllowSessionPermission_AnswersByKey pins R5: the drain
// answers the request its event was raised for, so it cannot consume
// an entry that belongs to another request.
func TestAutoAllowSessionPermission_AnswersByKey(t *testing.T) {
	d := &keyedFakeDriver{}
	a := newKeyedAgent(d)
	ev := AgentEvent{
		Kind: EventAgentPermission,
		Permission: &AgentPermissionRequest{
			RequestID: "acp:1",
			Options:   []string{"Allow once", "Deny"},
			OptionIDs: []string{"allow_once", "deny"},
		},
	}
	if err := autoAllowSessionPermission(a, ev); err != nil {
		t.Fatalf("autoAllowSessionPermission: %v", err)
	}
	if len(d.byKey) != 1 || d.byKey[0] != "acp:1=allow_once" {
		t.Fatalf("driver calls = %v, want the keyed first option", d.byKey)
	}
	if len(d.fifo) != 0 {
		t.Fatalf("fifo answers = %v, want none", d.fifo)
	}
}

// TestAutoAllowSessionPermission_AnswersEachRequestByItsOwnKey —
// two requests are pending and the drain sees the second one: only
// the second one is answered.
func TestAutoAllowSessionPermission_AnswersEachRequestByItsOwnKey(t *testing.T) {
	d := &keyedFakeDriver{}
	a := newKeyedAgent(d)
	for _, id := range []string{"dsh:rpc-a", "codex:7"} {
		ev := AgentEvent{
			Kind: EventAgentPermission,
			Permission: &AgentPermissionRequest{
				RequestID: id,
				Options:   []string{"Allow once", "Deny"},
			},
		}
		if err := autoAllowSessionPermission(a, ev); err != nil {
			t.Fatalf("autoAllowSessionPermission: %v", err)
		}
	}
	if len(d.byKey) != 2 {
		t.Fatalf("driver calls = %v, want one answer per request", d.byKey)
	}
	if d.byKey[0] != "dsh:rpc-a=Allow once" || d.byKey[1] != "codex:7=Allow once" {
		t.Fatalf("driver calls = %v, want each request answered by its own key", d.byKey)
	}
	if len(d.fifo) != 0 {
		t.Fatalf("fifo answers = %v, want none", d.fifo)
	}
}

// TestAutoAllowSessionPermission_FallsBackToFIFO — a bridge without
// keys, or an event without one, still gets its answer.
func TestAutoAllowSessionPermission_FallsBackToFIFO(t *testing.T) {
	d := &keyedFakeDriver{}
	a := newKeyedAgent(d)
	ev := AgentEvent{
		Kind:       EventAgentPermission,
		Permission: &AgentPermissionRequest{Options: []string{"Allow once"}},
	}
	if err := autoAllowSessionPermission(a, ev); err != nil {
		t.Fatalf("autoAllowSessionPermission: %v", err)
	}
	if len(d.fifo) != 1 || d.fifo[0] != "Allow once" {
		t.Fatalf("fifo answers = %v, want the first option", d.fifo)
	}

	plain := NewAgent(NewInfo("fake", ModePTY, "fake", nil, nil), 1, make(chan AgentEvent, 1), &plainFakeDriver{})
	keyed := AgentEvent{
		Kind:       EventAgentPermission,
		Permission: &AgentPermissionRequest{RequestID: "acp:1", Options: []string{"Allow once"}},
	}
	if err := autoAllowSessionPermission(plain, keyed); err != nil {
		t.Fatalf("autoAllowSessionPermission on a keyless bridge: %v", err)
	}
}

// TestCardNonce_Uniqueness pins the property the card id depends
// on: the nonce tells two cards for the same request apart, and it
// does not come from the wall clock — the clock's resolution is a
// millisecond on Windows and a microsecond on macOS, so two cards
// raised inside one tick would share an id. A colon in the nonce
// would cut the key short when the id is parsed back.
func TestCardNonce_Uniqueness(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		n := CardNonce()
		if seen[n] {
			t.Fatalf("CardNonce returned %q twice", n)
		}
		seen[n] = true
		if strings.Contains(n, ":") {
			t.Fatalf("CardNonce = %q, want no colon", n)
		}
	}
}

// TestKeyedChoiceRequestID_RoundTrip — the card id carries the
// session and the bridge key, and a key containing colons survives.
func TestKeyedChoiceRequestID_RoundTrip(t *testing.T) {
	asID, key, ok := ParseKeyedChoiceRequestID(KeyedChoiceRequestID("as_1", "acp:7"))
	if !ok || asID != "as_1" || key != "acp:7" {
		t.Fatalf("round trip = (%q, %q, %v), want (as_1, acp:7, true)", asID, key, ok)
	}
	if _, _, ok := ParseKeyedChoiceRequestID(KeyedChoiceRequestID("as_1", `acp:"a:b"`)); !ok {
		t.Fatal("a key containing colons did not survive")
	}
	if id := KeyedChoiceRequestID("as_1", "acp:7"); id == KeyedChoiceRequestID("as_1", "acp:7") {
		t.Fatal("two cards for the same request got the same id")
	}
	if KeyedChoiceRequestID("", "acp:7") != "" || KeyedChoiceRequestID("as_1", "") != "" {
		t.Fatal("an id was built without both parts")
	}
	for _, id := range []string{"perm:chat:1", "heal:as_1:acp:7", "acp:as_1", "acp:as_1:", "acp::1:acp:7"} {
		if _, _, ok := ParseKeyedChoiceRequestID(id); ok {
			t.Errorf("ParseKeyedChoiceRequestID(%q) claimed it", id)
		}
	}
}
