// Tests for the cancel-as-notification opt-in.
//
// The ACP spec registers session/cancel as a notification, but the
// default Stop() path sends it as a request and reads a -32601
// answer as "this agent predates the method" — falling back to
// SIGINT. On an agent that registers the method as a notification
// (and therefore answers a request-shaped cancel with "method not
// found"), that fallback stops the whole ACP process instead of the
// turn.
//
// The opt-in (acp.WithCancelAsNotification) sends the frame without
// an id, so nothing answers it and no SIGINT fallback is reachable.
// The tests below pin that shape, the unchanged default, and the
// pending-permission contract.

package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// errHookFailed is the error a failing session-id hook reports.
var errHookFailed = errors.New("hook failed")

// wireLog records both the order of the client's requests and the
// frames the client wrote, so a test can assert on either.
type wireLog struct {
	mu     sync.Mutex
	events []string
	frames []map[string]any
}

func (l *wireLog) event(name string) {
	l.mu.Lock()
	l.events = append(l.events, name)
	l.mu.Unlock()
}

func (l *wireLog) frame(raw []byte) {
	var decoded map[string]any
	if json.Unmarshal(raw, &decoded) != nil {
		return
	}
	l.mu.Lock()
	l.frames = append(l.frames, decoded)
	l.mu.Unlock()
}

func (l *wireLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.events))
	copy(out, l.events)
	return out
}

func (l *wireLog) recordedFrames() []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]map[string]any, len(l.frames))
	copy(out, l.frames)
	return out
}

// findFrame returns the first recorded frame with the given method.
func (l *wireLog) findFrame(method string) map[string]any {
	for _, frame := range l.recordedFrames() {
		if frame["method"] == method {
			return frame
		}
	}
	return nil
}

// waitForFrame waits until a frame with the given method shows up.
// The stub server reads the client's frames on its own goroutine, so
// a frame the client already wrote may not be recorded yet when the
// write returned.
func (l *wireLog) waitForFrame(t *testing.T, method string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if frame := l.findFrame(method); frame != nil {
			return frame
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge never wrote a %s frame", method)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// notifyStubServer answers the ACP handshake and records every frame
// the client writes.
//
// A session/cancel that arrives WITH an id is answered with null —
// the request form expects a reply. A session/cancel that arrives
// without one is a notification and gets no reply at all, which is
// what the opt-in sends.
func notifyStubServer(conn net.Conn, log *wireLog) {
	defer conn.Close()
	buf := make([]byte, 4096)
	var pending []byte
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		pending = append(pending, buf[:n]...)
		for {
			idx := bytes.IndexByte(pending, '\n')
			if idx < 0 {
				break
			}
			line := pending[:idx]
			pending = pending[idx+1:]

			var msg rpcMessage
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			log.frame(line)
			if len(msg.ID) == 0 {
				// A notification: nothing to answer.
				continue
			}
			log.event("req:" + msg.Method)
			switch msg.Method {
			case "initialize":
				_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":` + string(msg.ID) +
					`,"result":{"protocolVersion":1}}` + "\n"))
			case "session/new":
				_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":` + string(msg.ID) +
					`,"result":{"sessionId":"sess-mcode"}}` + "\n"))
			case "session/prompt":
				_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":` + string(msg.ID) +
					`,"result":{"stopReason":"end_turn"}}` + "\n"))
			case "session/cancel":
				_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":` + string(msg.ID) +
					`,"result":null}` + "\n"))
			}
		}
	}
}

// newStubDriver wires a driver to a stub server over a net.Pipe and
// returns the driver, the signal recorder and the server end of the
// pipe. The test writes server→client frames on the server end.
func newStubDriver(t *testing.T, log *wireLog) (*driver, *sigRecorder, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	sig := &sigRecorder{Conn: client}
	go notifyStubServer(server, log)

	a := newAgentForTest(sig, "mcode", "/tmp/ws")
	t.Cleanup(func() {
		_ = a.Close()
		_ = server.Close()
		_ = client.Close()
	})
	return a, sig, server
}

// TestStop_CancelAsNotification_OmitsID pins the notification shape:
// the frame carries a method and params but no id, so the receiver
// answers nothing and Stop() has no reply to wait for.
func TestStop_CancelAsNotification_OmitsID(t *testing.T) {
	log := &wireLog{}
	a, sig, _ := newStubDriver(t, log)
	a.cancelAsNotification = true

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	// The notification form is never answered. A Stop() that waited
	// for an answer would block until the deadline; this one must
	// return straight away.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	cancelFrame := log.waitForFrame(t, "session/cancel")
	if _, ok := cancelFrame["id"]; ok {
		t.Errorf("session/cancel carried an id (%v); the notification form must omit it", cancelFrame["id"])
	}
	params, _ := cancelFrame["params"].(map[string]any)
	if got := params["sessionId"]; got != "sess-mcode" {
		t.Errorf("params.sessionId = %v, want sess-mcode", got)
	}

	// No SIGINT: the whole point of the opt-in is that the cancel
	// never falls back to signalling the process.
	if got := sig.record(); len(got) != 0 {
		t.Errorf("Stop sent %d signals; want 0 (signals=%v)", len(got), got)
	}
}

// TestStop_CancelAsNotification_WriteFailureIsWrapped pins that a
// failed cancel-notification write carries the same "acp: stop:"
// context as the request path, so the chat layer's "stop failed"
// reply says which bridge failed.
func TestStop_CancelAsNotification_WriteFailureIsWrapped(t *testing.T) {
	log := &wireLog{}
	a, _, peer := newStubDriver(t, log)
	a.cancelAsNotification = true

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	// The peer is gone — the write cannot land.
	if err := peer.Close(); err != nil {
		t.Fatalf("close peer: %v", err)
	}

	err := a.Stop(context.Background())
	if err == nil {
		t.Fatal("Stop() error = nil, want the failed write")
	}
	if !strings.Contains(err.Error(), "acp: stop:") {
		t.Errorf("Stop() error = %v, want it to carry the acp: stop: context", err)
	}
}

// TestStop_CancelAsNotification_LeavesPendingPermissionUnanswered
// pins that a stop neither answers the permission request the agent
// was waiting on nor keeps it around for a later click to answer.
//
// Answering it with a "cancelled" outcome is what the ACP spec
// asks for, but on an agent that tracks "this session is waiting for
// an answer" the next prompt then fails. Dropping it instead leaves
// the session usable and keeps a later click from being applied to
// a request the cancelled turn already took with it.
func TestStop_CancelAsNotification_LeavesPendingPermissionUnanswered(t *testing.T) {
	log := &wireLog{}
	a, _, server := newStubDriver(t, log)
	a.cancelAsNotification = true

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	// The server asks for permission once the session is up. The id
	// is fixed so the test can look for a response to it.
	go func() {
		_, _ = server.Write([]byte(`{"jsonrpc":"2.0","id":77,"method":"session/request_permission",` +
			`"params":{"toolCall":{"title":"bash"},"options":[{"optionId":"allow-once"}]}}` + "\n"))
	}()

	// Wait for the permission request to land on the events
	// channel — the bridge queues it there.
	deadline := time.After(2 * time.Second)
	seen := false
	for !seen {
		select {
		case ev := <-a.Events():
			if ev.Kind == agent.EventAgentPermission {
				seen = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for the permission request")
		}
	}

	if err := a.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	for _, frame := range log.recordedFrames() {
		if id, ok := frame["id"]; ok && jsonNumber(id) == 77 {
			t.Errorf("bridge answered the pending permission request (id=%v); stop must leave it open", id)
		}
	}

	// The pending permission is gone with the cancelled turn, so a
	// late click cannot answer it — or, worse, answer some other
	// request that arrived since.
	if err := a.SendPermissionFor("acp:77", "allow-once"); !errors.Is(err, agent.ErrNoPendingRequest) {
		t.Errorf("SendPermissionFor after Stop = %v; want agent.ErrNoPendingRequest", err)
	}
}

// TestStop_DefaultSendsRequest pins the unchanged default: without
// the opt-in, Stop() still sends session/cancel as a request, with
// an id.
func TestStop_DefaultSendsRequest(t *testing.T) {
	log := &wireLog{}
	a, _, _ := newStubDriver(t, log)

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	cancelFrame := log.waitForFrame(t, "session/cancel")
	if _, ok := cancelFrame["id"]; !ok {
		t.Error("the default Stop() must keep sending session/cancel as a request (with an id)")
	}
}

// TestOnSessionIDHook_RunsBeforeFirstPrompt pins the hook's place in
// the handshake: after session/new answered, before the first
// session/prompt.
func TestOnSessionIDHook_RunsBeforeFirstPrompt(t *testing.T) {
	log := &wireLog{}
	a, _, _ := newStubDriver(t, log)
	a.onSessionID = func(d *driver, sessionID string) error {
		log.event("hook:" + sessionID)
		return nil
	}

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if err := a.SendBlocks(context.Background(), []agent.ContentBlock{
		{Type: agent.ContentText, Text: "hello"},
	}); err != nil {
		t.Fatalf("SendBlocks: %v", err)
	}

	want := []string{"req:initialize", "req:session/new", "hook:sess-mcode", "req:session/prompt"}
	got := log.snapshot()
	if len(got) != len(want) {
		t.Fatalf("event order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event order = %v, want %v", got, want)
		}
	}
}

// TestOnSessionIDHook_NilError_StartsSession pins that a hook which
// reports success lets the session start and the ready event reach
// the consumer.
func TestOnSessionIDHook_NilError_StartsSession(t *testing.T) {
	log := &wireLog{}
	a, _, _ := newStubDriver(t, log)
	a.onSessionID = func(d *driver, _ string) error { return nil }

	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	select {
	case ev := <-a.Events():
		if ev.Kind != agent.EventAgentReady {
			t.Fatalf("first event = %v, want EventAgentReady", ev.Kind)
		}
		if ev.SessionID != "sess-mcode" {
			t.Errorf("Ready session id = %q, want sess-mcode", ev.SessionID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventAgentReady")
	}
}

// TestOnSessionIDHook_Error_AbortsSpawn pins the other half of the
// contract: a hook that reports an error aborts the spawn.
func TestOnSessionIDHook_Error_AbortsSpawn(t *testing.T) {
	log := &wireLog{}
	a, _, _ := newStubDriver(t, log)
	a.onSessionID = func(d *driver, _ string) error { return errHookFailed }

	if err := a.handshake(context.Background(), "/tmp/ws"); err == nil {
		t.Fatal("handshake() error = nil, want the hook's error")
	}
}

// TestOnSessionIDHook_CanceledContextAbortsSpawn pins that a
// session whose context was canceled while the hook ran does not
// report itself ready. A hook can block on a protocol round trip, so
// the cancellation can land inside the hook — and a ready event for
// a dying session hands the caller an agent whose transport is
// already closing.
func TestOnSessionIDHook_CanceledContextAbortsSpawn(t *testing.T) {
	log := &wireLog{}
	a, _, _ := newStubDriver(t, log)
	a.onSessionID = func(d *driver, _ string) error {
		d.cancel()
		return nil
	}

	err := a.handshake(context.Background(), "/tmp/ws")
	if err == nil {
		t.Fatal("handshake() error = nil, want the canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("handshake() error = %v, want context.Canceled", err)
	}
	select {
	case ev := <-a.Events():
		if ev.Kind == agent.EventAgentReady {
			t.Error("a canceled session reported EventAgentReady")
		}
	default:
	}
}

// jsonNumber renders a decoded JSON number for comparison.
func jsonNumber(v any) float64 {
	f, _ := v.(float64)
	return f
}
