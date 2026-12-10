package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

type mockTransport struct {
	net.Conn
	pid int
}

func (b *mockTransport) PID() int { return b.pid }

// Signal is a no-op for the test bridge. Production paths use this
// to fan out SIGINT to the child; the test path never spawns a real
// child and never reads Signal.
func (b *mockTransport) Signal(_ os.Signal) error { return nil }

// TestAcpSession_SendBlocks_EncodesCorrectly verifies the JSON-RPC
// envelope for session/prompt.
//
// Note (F-OPENCODE-ACP-MIGRATION): SendBlocks now awaits the
// session/prompt response (opencode acp's response is server-side
// synchronous, carrying stopReason + per-turn usage we want on
// EventAgentDone). The test therefore writes both the prompt
// request AND the response so SendBlocks can return cleanly, then
// asserts the terminal EventAgentDone{Reason:"settled"} lands on
// the events channel with the expected Usage.
//
// Wiring detail: only ONE goroutine (the server-side goroutine)
// reads from serverReader — bufio.Reader is not concurrent-safe.
// The server-side goroutine forwards the prompt request it
// observed to the test body via promptSeen, where the assertions
// on the request envelope shape live.
func TestAcpSession_SendBlocks_EncodesCorrectly(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	promptSeen := make(chan rpcMessage, 1)
	serverReader := bufio.NewReader(server)
	go func() {
		initialize := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: initialize.ID, Result: json.RawMessage(`{"protocolVersion":1}`)})
		newSession := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newSession.ID, Result: json.RawMessage(`{"sessionId":"session-1"}`)})
		// Read the prompt request and forward it for assertion.
		// Wire shape verified against opencode 1.18.18 + the
		// @agentclientprotocol/sdk types:
		//   { "stopReason": "end_turn", "usage": {...} }
		prompt := readRPCForTest(t, serverReader)
		promptSeen <- prompt
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      prompt.ID,
			Result:  json.RawMessage(`{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2}}`),
		})
	}()

	a := newAgentForTest(transport, "mock", "/tmp/workspace")
	if err := a.handshake(context.Background(), "/tmp/workspace"); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	defer a.Close()

	// Drain the EventAgentReady that handshake synthesized.
	select {
	case ev := <-a.Events():
		if ev.Kind != agent.EventAgentReady {
			t.Fatalf("first event after handshake = %v, want EventAgentReady", ev.Kind)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventAgentReady")
	}

	if err := a.SendBlocks(context.Background(), []agent.ContentBlock{
		{Type: agent.ContentText, Text: "hello"},
	}); err != nil {
		t.Fatalf("SendBlocks() error = %v", err)
	}

	// Assert the wire envelope shape for the prompt request
	// the server-side goroutine observed.
	select {
	case request := <-promptSeen:
		if request.Method != "session/prompt" {
			t.Fatalf("method = %q, want session/prompt", request.Method)
		}
		var params promptParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			t.Fatal(err)
		}
		if params.SessionID != "session-1" || len(params.Prompt) != 1 || params.Prompt[0].Text != "hello" {
			t.Fatalf("prompt params = %+v", params)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for prompt")
	}

	// SendBlocks awaited the response; assert the terminal
	// event landed on the events channel.
	select {
	case ev := <-a.Events():
		if ev.Kind != agent.EventAgentDone {
			t.Fatalf("first event after SendBlocks = %v, want EventAgentDone", ev.Kind)
		}
		if ev.Done == nil || ev.Done.Reason != "settled" {
			t.Errorf("Done = %+v, want Reason=settled", ev.Done)
		}
		if ev.Done.Usage == nil || ev.Done.Usage.InputTokens != 1 || ev.Done.Usage.OutputTokens != 2 {
			t.Errorf("Usage = %+v, want input=1 output=2", ev.Done.Usage)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventAgentDone")
	}
}

// TestHandshake_EmitsInit asserts that handshake() synthesizes a
// single EventAgentReady on the events channel carrying the ACP session
// id, so the runtime can capture the resume id uniformly with
// Claude Code / Pi. The EventAgentReady is emitted before handshake
// returns, so the first event on Events() is the init.
func TestHandshake_EmitsInit(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	serverReader := bufio.NewReader(server)
	go func() {
		initialize := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: initialize.ID, Result: json.RawMessage(`{"protocolVersion":1}`)})
		newSession := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newSession.ID, Result: json.RawMessage(`{"sessionId":"sess-acp-abc"}`)})
	}()

	a := newAgentForTest(transport, "codex", "/tmp/ws")
	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	defer a.Close()

	select {
	case ev := <-a.Events():
		if ev.Kind != agent.EventAgentReady {
			t.Fatalf("first event kind = %v, want EventAgentReady", ev.Kind)
		}
		if ev.SessionID != "sess-acp-abc" {
			t.Errorf("Init.SessionID = %q, want %q", ev.SessionID, "sess-acp-abc")
		}
		if ev.AgentName != "codex" {
			t.Errorf("Init.AgentName = %q, want %q", ev.AgentName, "codex")
		}
		if ev.Workspace != "/tmp/ws" {
			t.Errorf("Init.Workspace = %q, want %q", ev.Workspace, "/tmp/ws")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventAgentReady")
	}
}

// TestHandshake_NoSessionID_NoInit asserts that when the
// session/new response has no sessionId, handshake returns an
// error and emits no EventAgentReady.
func TestHandshake_NoSessionID_NoInit(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	serverReader := bufio.NewReader(server)
	go func() {
		initialize := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: initialize.ID, Result: json.RawMessage(`{"protocolVersion":1}`)})
		newSession := readRPCForTest(t, serverReader)
		// Response has neither sessionId nor session_id.
		writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newSession.ID, Result: json.RawMessage(`{}`)})
	}()

	a := newAgentForTest(transport, "codex", "/tmp/ws")
	if err := a.handshake(context.Background(), "/tmp/ws"); err == nil {
		t.Fatal("handshake() error = nil, want non-nil")
	}
}

const testModelConfig = `{"configOptions":[{"id":"model","category":"model","type":"select","currentValue":"default[]","options":[{"value":"default[]","name":"Auto"}]}]}`

// TestHandshake_ResumePreferred verifies a non-empty resume id
// calls session/resume when the agent advertises it, and stamps
// the model from the response onto EventAgentReady.
func TestHandshake_ResumePreferred(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	serverReader := bufio.NewReader(server)
	go func() {
		initialize := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      initialize.ID,
			Result:  json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}}}}`),
		})
		opened := readRPCForTest(t, serverReader)
		if opened.Method != "session/resume" {
			t.Errorf("method = %q, want session/resume", opened.Method)
		}
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      opened.ID,
			Result:  json.RawMessage(testModelConfig),
		})
	}()

	a := newAgentForTest(transport, "cursor", "/tmp/ws")
	a.resumeSessionID = "sess-old"
	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	defer a.Close()

	select {
	case ev := <-a.Events():
		if ev.Kind != agent.EventAgentReady {
			t.Fatalf("kind = %v, want EventAgentReady", ev.Kind)
		}
		if ev.SessionID != "sess-old" {
			t.Errorf("SessionID = %q, want sess-old", ev.SessionID)
		}
		if ev.Model != "Auto" {
			t.Errorf("Model = %q, want Auto", ev.Model)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventAgentReady")
	}
}

// TestHandshake_LoadSuppressesReplay verifies session/load is used
// when resume is not advertised, the response's model is captured
// even without a sessionId field, and replayed session/update
// content is not delivered.
func TestHandshake_LoadSuppressesReplay(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	serverReader := bufio.NewReader(server)
	go func() {
		initialize := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      initialize.ID,
			Result:  json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}}}`),
		})
		opened := readRPCForTest(t, serverReader)
		if opened.Method != "session/load" {
			t.Errorf("method = %q, want session/load", opened.Method)
		}
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			Method:  "session/update",
			Params:  json.RawMessage(`{"sessionId":"sess-old","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"replayed history"}}}`),
		})
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      opened.ID,
			Result:  json.RawMessage(testModelConfig),
		})
	}()

	a := newAgentForTest(transport, "cursor", "/tmp/ws")
	a.resumeSessionID = "sess-old"
	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	defer a.Close()

	select {
	case ev := <-a.Events():
		if ev.Kind != agent.EventAgentReady {
			t.Fatalf("kind = %v, want EventAgentReady", ev.Kind)
		}
		if ev.Model != "Auto" {
			t.Errorf("Model = %q, want Auto", ev.Model)
		}
		if ev.SessionID != "sess-old" {
			t.Errorf("SessionID = %q, want sess-old", ev.SessionID)
		}
		if ev.Text != "" {
			t.Errorf("Ready.Text = %q, want empty (replay suppressed)", ev.Text)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventAgentReady")
	}
	select {
	case ev := <-a.Events():
		t.Fatalf("unexpected event after load: %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestHandshake_ResumeFailsFallsBackToLoad verifies a failed
// session/resume still tries session/load when that capability
// is advertised.
func TestHandshake_ResumeFailsFallsBackToLoad(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	serverReader := bufio.NewReader(server)
	go func() {
		initialize := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      initialize.ID,
			Result:  json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}}}}`),
		})
		resume := readRPCForTest(t, serverReader)
		if resume.Method != "session/resume" {
			t.Errorf("first method = %q, want session/resume", resume.Method)
		}
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      resume.ID,
			Error:   &rpcError{Code: -32601, Message: "Method not found"},
		})
		load := readRPCForTest(t, serverReader)
		if load.Method != "session/load" {
			t.Errorf("second method = %q, want session/load", load.Method)
		}
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      load.ID,
			Result:  json.RawMessage(testModelConfig),
		})
	}()

	a := newAgentForTest(transport, "cursor", "/tmp/ws")
	a.resumeSessionID = "sess-old"
	if err := a.handshake(context.Background(), "/tmp/ws"); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	defer a.Close()

	select {
	case ev := <-a.Events():
		if ev.Kind != agent.EventAgentReady || ev.Model != "Auto" || ev.SessionID != "sess-old" {
			t.Fatalf("event = %+v, want Ready model=Auto session=sess-old", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventAgentReady")
	}
}

// TestHandshake_NoResumeCapability verifies a resume id against an
// agent that advertises neither resume nor loadSession fails with
// ErrResumeUnhealthy instead of opening a fresh session.
func TestHandshake_NoResumeCapability(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	serverReader := bufio.NewReader(server)
	go func() {
		initialize := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      initialize.ID,
			Result:  json.RawMessage(`{"protocolVersion":1}`),
		})
	}()

	a := newAgentForTest(transport, "cursor", "/tmp/ws")
	a.resumeSessionID = "sess-old"
	err := a.handshake(context.Background(), "/tmp/ws")
	if !errors.Is(err, agent.ErrResumeUnhealthy) {
		t.Fatalf("handshake() error = %v, want ErrResumeUnhealthy", err)
	}
}

func TestAcpSession_ParseMessageChunkEvent(t *testing.T) {
	s := testSession()
	s.handleMethod(rpcMessage{Method: "message_chunk", Params: json.RawMessage(`{"text":"hello"}`)})
	event := receiveEvent(t, s.events)
	if event.Kind != agent.EventAgentText || event.Text != "hello" {
		t.Fatalf("event = %+v", event)
	}
}

// TestAcpSession_ParsePermissionRequest verifies that the option id
// the agent expects back travels apart from the label a human reads,
// and that the answer keeps the id.
func TestAcpSession_ParsePermissionRequest(t *testing.T) {
	var output bytes.Buffer
	a := &driver{ctx: context.Background(), events: make(chan agent.AgentEvent, 1), rpc: newRPCClient(&output)}
	a.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "session/request_permission",
		Params:  json.RawMessage(`{"action":"run ls","toolCall":{"title":"Bash"},"options":[{"optionId":"allow_once","name":"Allow once"},{"optionId":"deny","name":"Deny"}]}`),
	})
	event := receiveEvent(t, a.events)
	if event.Kind != agent.EventAgentPermission || event.Permission == nil {
		t.Fatalf("event = %+v", event)
	}
	if event.Permission.Tool != "Bash" {
		t.Fatalf("tool = %q, want Bash", event.Permission.Tool)
	}
	if got := event.Permission.Options; !slices.Equal(got, []string{"Allow once", "Deny"}) {
		t.Fatalf("options = %v, want the labels", got)
	}
	if got := event.Permission.OptionIDs; !slices.Equal(got, []string{"allow_once", "deny"}) {
		t.Fatalf("option ids = %v, want the option ids", got)
	}
	if err := a.SendPermission("allow_once"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"optionId":"allow_once"`) {
		t.Fatalf("response = %s", output.String())
	}
}

// TestAcpSession_PermissionOptionFallbacks covers the two halves an
// option can be missing: a nameless option falls back to its id, an
// idless option answers with its label.
func TestAcpSession_PermissionOptionFallbacks(t *testing.T) {
	tests := []struct {
		name   string
		params string
		labels []string
		ids    []string
	}{
		{
			name:   "name missing",
			params: `{"options":[{"optionId":"allow-once"}]}`,
			labels: []string{"allow-once"},
			ids:    []string{"allow-once"},
		},
		{
			name:   "option id missing",
			params: `{"options":[{"name":"Allow"}]}`,
			labels: []string{"Allow"},
			ids:    []string{""},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &driver{ctx: context.Background(), events: make(chan agent.AgentEvent, 1), rpc: newRPCClient(io.Discard)}
			a.handleMethod(rpcMessage{
				JSONRPC: jsonRPCVersion,
				ID:      json.RawMessage(`7`),
				Method:  "session/request_permission",
				Params:  json.RawMessage(tc.params),
			})
			event := receiveEvent(t, a.events)
			if event.Permission == nil {
				t.Fatalf("event = %+v", event)
			}
			if got := event.Permission.Options; !slices.Equal(got, tc.labels) {
				t.Errorf("options = %v, want %v", got, tc.labels)
			}
			if got := event.Permission.OptionIDs; !slices.Equal(got, tc.ids) {
				t.Errorf("option ids = %v, want %v", got, tc.ids)
			}
		})
	}
}

// TestAcpSession_SendPermissionUnknownOptionID — an answer the agent
// never offered still goes out (refusing it wedges the agent) and is
// reported.
func TestAcpSession_SendPermissionUnknownOptionID(t *testing.T) {
	var output bytes.Buffer
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	a := &driver{ctx: context.Background(), events: make(chan agent.AgentEvent, 1), rpc: newRPCClient(&output)}
	a.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "session/request_permission",
		Params:  json.RawMessage(`{"options":[{"optionId":"allow-once","name":"Allow once"},{"optionId":"deny","name":"Deny"}]}`),
	})
	receiveEvent(t, a.events)

	if err := a.SendPermission("Allow once"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"optionId":"Allow once"`) {
		t.Fatalf("response = %s", output.String())
	}
	if !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "Allow once") {
		t.Fatalf("logs = %s, want a warning about the unknown option id", logs.String())
	}
}

// TestAcpSession_SendPermissionIDlessOption — an option that carries
// no id is answered with its label; that answer is sanctioned and
// must not be reported as unknown.
func TestAcpSession_SendPermissionIDlessOption(t *testing.T) {
	var output bytes.Buffer
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	a := &driver{ctx: context.Background(), events: make(chan agent.AgentEvent, 1), rpc: newRPCClient(&output)}
	a.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "session/request_permission",
		Params:  json.RawMessage(`{"options":[{"name":"Allow"},{"optionId":"deny","name":"Deny"}]}`),
	})
	receiveEvent(t, a.events)

	if err := a.SendPermission("Allow"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"optionId":"Allow"`) {
		t.Fatalf("response = %s", output.String())
	}
	if strings.Contains(logs.String(), "WARN") {
		t.Fatalf("logs = %s, want no warning for a sanctioned answer", logs.String())
	}
}

// TestAcpSession_LegacyPermissionRequest — the id-less permission_request
// notification answers with permission_response, not the ACP outcome.
func TestAcpSession_LegacyPermissionRequest(t *testing.T) {
	var output bytes.Buffer
	a := &driver{ctx: context.Background(), events: make(chan agent.AgentEvent, 1), rpc: newRPCClient(&output)}
	a.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		Method:  "permission_request",
		Params:  json.RawMessage(`{"tool":"Bash","options":[{"optionId":"allow_once"}]}`),
	})
	event := receiveEvent(t, a.events)
	if event.Permission == nil {
		t.Fatalf("event = %+v", event)
	}
	if got := event.Permission.Options; !slices.Equal(got, []string{"allow_once"}) {
		t.Fatalf("options = %v", got)
	}
	if err := a.SendPermission("allow_once"); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if !strings.Contains(got, `"method":"permission_response"`) || !strings.Contains(got, `"response":"allow_once"`) {
		t.Fatalf("response = %s", got)
	}
	if strings.Contains(got, "optionId") {
		t.Fatalf("response = %s, want the legacy shape", got)
	}
}

func TestAskUser_SendPermissionEncodesExtensionResult(t *testing.T) {
	var output bytes.Buffer
	a := &driver{
		ctx:    context.Background(),
		events: make(chan agent.AgentEvent, 2),
		rpc:    newRPCClient(&output),
	}
	a.SetMethodHandler(func(method string, _ json.RawMessage, _ func(json.RawMessage, any, error) bool) bool {
		if method != "cursor/ask_question" {
			return false
		}
		return a.View().AskUser(&agent.AgentPermissionRequest{
			Tool:    "question",
			Kind:    agent.PermissionKindQuestion,
			Options: []string{"Yes"},
		}, func(answer string) (any, error) {
			return map[string]any{"outcome": map[string]any{"outcome": "answered", "echo": answer}}, nil
		})
	})
	a.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`9`),
		Method:  "cursor/ask_question",
		Params:  json.RawMessage(`{}`),
	})
	event := receiveEvent(t, a.events)
	if event.Kind != agent.EventAgentPermission || event.Permission == nil {
		t.Fatalf("event = %+v", event)
	}
	if event.Permission.Kind != agent.PermissionKindQuestion {
		t.Fatalf("kind = %q", event.Permission.Kind)
	}
	if err := a.SendPermission("Yes"); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if !strings.Contains(got, `"id":9`) || !strings.Contains(got, `"answered"`) || !strings.Contains(got, `"echo":"Yes"`) {
		t.Fatalf("response = %s", got)
	}
}

func TestAcpSession_ParseToolEvents(t *testing.T) {
	s := testSession()
	s.handleMethod(rpcMessage{Method: "tool_start", Params: json.RawMessage(`{"id":"tool-1","name":"Bash","rawInput":{"command":"ls"}}`)})
	start := receiveEvent(t, s.events)
	if start.Kind != agent.EventAgentToolStart || start.ToolStart.ID != "tool-1" {
		t.Fatalf("start = %+v", start)
	}
	s.handleMethod(rpcMessage{Method: "tool_end", Params: json.RawMessage(`{"id":"tool-1","name":"Bash","status":"completed"}`)})
	end := receiveEvent(t, s.events)
	if end.Kind != agent.EventAgentToolEnd || end.ToolEnd.ID != "tool-1" || end.Err != nil {
		t.Fatalf("end = %+v", end)
	}
}

func TestAcpSession_EOFClosesEvents(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client}
	a := &driver{transport: transport, rpc: newRPCClient(io.Discard), ctx: context.Background(), events: make(chan agent.AgentEvent, eventBufferSize)}
	go a.readPump()
	_ = server.Close()

	var gotDone bool
	for event := range a.events {
		if event.Kind == agent.EventAgentDone {
			gotDone = true
		}
	}
	if !gotDone {
		t.Fatal("EOF did not emit EventAgentDone")
	}
}

func TestRPCDecodeRejectsWrongVersion(t *testing.T) {
	if _, err := decodeRPCMessage([]byte(`{"jsonrpc":"1.0","id":1,"result":null}`)); err == nil {
		t.Fatal("decodeRPCMessage accepted JSON-RPC 1.0")
	}
}

func testSession() *driver {
	return &driver{ctx: context.Background(), events: make(chan agent.AgentEvent, eventBufferSize), rpc: newRPCClient(io.Discard)}
}

// newAgentForTest constructs an Agent wired to a mock transport (no real
// PTY spawn), with rpc / events / ctx wired so handshake() can run
// against the in-process server. Returns an Agent ready to call
// handshake() and then Send* / Close.
func newAgentForTest(transport Transport, name, workspace string) *driver {
	ctx, cancel := context.WithCancel(context.Background())
	a := &driver{
		transport: transport,
		rpc:       newRPCClient(transport),
		ctx:       ctx,
		cancel:    cancel,
		agentName: name,
		workspace: workspace,
		events:    make(chan agent.AgentEvent, eventBufferSize),
	}
	go a.readPump()
	return a
}

func receiveEvent(t *testing.T, events <-chan agent.AgentEvent) agent.AgentEvent {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for event")
		return agent.AgentEvent{}
	}
}

func readRPCForTest(t *testing.T, reader *bufio.Reader) rpcMessage {
	t.Helper()
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read RPC: %v", err)
	}
	message, err := decodeRPCMessage(bytes.TrimSpace(line))
	if err != nil {
		t.Fatalf("decode RPC: %v", err)
	}
	return message
}

func writeRPCForTest(t *testing.T, writer io.Writer, message rpcMessage) {
	t.Helper()
	payload, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(append(payload, '\n')); err != nil {
		t.Fatal(err)
	}
}
