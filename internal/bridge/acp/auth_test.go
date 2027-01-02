package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

type selectorCall struct {
	methods   []AuthMethod
	defaultID string
}

func beginAuthHandshake(t *testing.T, selector AuthMethodSelector, initResult, resumeID string) (*driver, net.Conn, *bufio.Reader, chan error) {
	t.Helper()
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	a := newAgentForTest(transport, "grok", "/tmp/ws")
	a.authSelector = selector
	a.resumeSessionID = resumeID
	t.Cleanup(func() {
		_ = a.Close()
		_ = server.Close()
	})

	done := make(chan error, 1)
	go func() { done <- a.handshake(context.Background(), "/tmp/ws") }()

	reader := bufio.NewReader(server)
	init := readRPCForTest(t, reader)
	if init.Method != "initialize" {
		t.Fatalf("first method = %q, want initialize", init.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: init.ID, Result: json.RawMessage(initResult)})
	return a, server, reader, done
}

func waitAuthHandshake(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("handshake timed out")
		return nil
	}
}

func expectNoRPCFrame(t *testing.T, conn net.Conn, reader *bufio.Reader) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	line, err := reader.ReadBytes('\n')
	if err == nil {
		t.Fatalf("unexpected JSON-RPC frame after handshake: %s", strings.TrimSpace(string(line)))
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("read after handshake: %v, want a timeout (no frame)", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
}

func decodeAuthParams(t *testing.T, frame rpcMessage) string {
	t.Helper()
	var params struct {
		MethodID string `json:"methodId"`
	}
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("decode authenticate params: %v", err)
	}
	return params.MethodID
}

func TestHandshake_AuthRequiredAuthenticatesAndRetries(t *testing.T) {
	var calls []selectorCall
	selector := func(methods []AuthMethod, defaultID string) (string, error) {
		calls = append(calls, selectorCall{methods: append([]AuthMethod(nil), methods...), defaultID: defaultID})
		return "cached_token", nil
	}
	a, server, reader, done := beginAuthHandshake(t, selector,
		`{"protocolVersion":1,"authMethods":[{"id":"cached_token","name":"Cached token"}],"_meta":{"defaultAuthMethodId":"cached_token"}}`, "")

	newReq := readRPCForTest(t, reader)
	if newReq.Method != "session/new" {
		t.Fatalf("second method = %q, want session/new", newReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	authReq := readRPCForTest(t, reader)
	if authReq.Method != "authenticate" {
		t.Fatalf("third method = %q, want authenticate", authReq.Method)
	}
	if got := decodeAuthParams(t, authReq); got != "cached_token" {
		t.Errorf("authenticate methodId = %q, want cached_token", got)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: authReq.ID, Result: json.RawMessage(`{}`)})

	retryReq := readRPCForTest(t, reader)
	if retryReq.Method != "session/new" {
		t.Fatalf("fourth method = %q, want session/new retry", retryReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: retryReq.ID, Result: json.RawMessage(`{"sessionId":"sess-grok"}`)})

	if err := waitAuthHandshake(t, done); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("selector calls = %d, want 1", len(calls))
	}
	if calls[0].defaultID != "cached_token" {
		t.Errorf("selector default = %q, want cached_token", calls[0].defaultID)
	}
	if len(calls[0].methods) != 1 || calls[0].methods[0].ID != "cached_token" || calls[0].methods[0].Name != "Cached token" {
		t.Errorf("selector methods = %+v, want the advertised cached_token method", calls[0].methods)
	}
	ev := receiveEvent(t, a.Events())
	if ev.Kind != agent.EventAgentReady || ev.SessionID != "sess-grok" {
		t.Fatalf("event = %+v, want Ready with session sess-grok", ev)
	}
}

func TestHandshake_NoSelectorDoesNotAuthenticate(t *testing.T) {
	_, server, reader, done := beginAuthHandshake(t, nil,
		`{"protocolVersion":1,"authMethods":[{"id":"cached_token"}],"_meta":{"defaultAuthMethodId":"cached_token"}}`, "")

	newReq := readRPCForTest(t, reader)
	if newReq.Method != "session/new" {
		t.Fatalf("second method = %q, want session/new", newReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	err := waitAuthHandshake(t, done)
	if err == nil {
		t.Fatal("handshake() error = nil, want the auth-required error")
	}
	if !strings.Contains(err.Error(), "bridge/acp: session/new:") {
		t.Errorf("error = %v, want the session/new phase wrapper", err)
	}
	var rpcErr *rpcError
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32000 {
		t.Errorf("error = %v, want the original -32000 rpcError", err)
	}
	expectNoRPCFrame(t, server, reader)
}

func TestHandshake_FirstSessionNewSuccessSkipsAuthenticate(t *testing.T) {
	var calls []selectorCall
	selector := func(methods []AuthMethod, defaultID string) (string, error) {
		calls = append(calls, selectorCall{methods: methods, defaultID: defaultID})
		return "cached_token", nil
	}
	a, server, reader, done := beginAuthHandshake(t, selector,
		`{"protocolVersion":1,"authMethods":[{"id":"cached_token"}],"_meta":{"defaultAuthMethodId":"cached_token"}}`, "")

	newReq := readRPCForTest(t, reader)
	if newReq.Method != "session/new" {
		t.Fatalf("second method = %q, want session/new", newReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newReq.ID, Result: json.RawMessage(`{"sessionId":"sess-ok"}`)})

	if err := waitAuthHandshake(t, done); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("selector was called %d times on a successful first session/new, want 0", len(calls))
	}
	ev := receiveEvent(t, a.Events())
	if ev.Kind != agent.EventAgentReady || ev.SessionID != "sess-ok" {
		t.Fatalf("event = %+v, want Ready with session sess-ok", ev)
	}
	expectNoRPCFrame(t, server, reader)
}

func TestHandshake_SelectorErrorReturnsDirectlyWithoutAuthenticate(t *testing.T) {
	selectorErr := errors.New("grok: selector refused")
	var calls []selectorCall
	selector := func(methods []AuthMethod, defaultID string) (string, error) {
		calls = append(calls, selectorCall{methods: methods, defaultID: defaultID})
		return "", selectorErr
	}
	_, server, reader, done := beginAuthHandshake(t, selector,
		`{"protocolVersion":1,"authMethods":[{"id":"grok.com"}],"_meta":{"defaultAuthMethodId":null}}`, "")

	newReq := readRPCForTest(t, reader)
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	err := waitAuthHandshake(t, done)
	if !errors.Is(err, selectorErr) {
		t.Fatalf("handshake() error = %v, want the selector error directly", err)
	}
	if len(calls) != 1 {
		t.Errorf("selector calls = %d, want 1", len(calls))
	}
	expectNoRPCFrame(t, server, reader)
}

func TestHandshake_AuthenticateFailureReturnsPhaseErrorWithoutRetry(t *testing.T) {
	selector := func([]AuthMethod, string) (string, error) { return "cached_token", nil }
	_, server, reader, done := beginAuthHandshake(t, selector,
		`{"protocolVersion":1,"authMethods":[{"id":"cached_token"}],"_meta":{"defaultAuthMethodId":"cached_token"}}`, "")

	newReq := readRPCForTest(t, reader)
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	authReq := readRPCForTest(t, reader)
	if authReq.Method != "authenticate" {
		t.Fatalf("third method = %q, want authenticate", authReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: authReq.ID, Error: &rpcError{Code: -32001, Message: "bad token"}})

	err := waitAuthHandshake(t, done)
	if err == nil {
		t.Fatal("handshake() error = nil, want the authenticate failure")
	}
	errText := err.Error()
	if !strings.Contains(errText, "bridge/acp: authenticate cached_token:") || !strings.Contains(errText, "bad token") {
		t.Errorf("error = %v, want bridge/acp: authenticate cached_token phase and cause", err)
	}
	if !strings.Contains(errText, "session/new") || !strings.Contains(errText, "Authentication required") {
		t.Errorf("error = %v, want the original session/new failure preserved", err)
	}
	var rpcErr *rpcError
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32001 {
		t.Errorf("error = %v, want the underlying -32001 rpcError", err)
	}
	expectNoRPCFrame(t, server, reader)
}

func TestHandshake_RetryStillAuthRequiredDoesNotReauthenticate(t *testing.T) {
	var calls []selectorCall
	selector := func(methods []AuthMethod, defaultID string) (string, error) {
		calls = append(calls, selectorCall{methods: methods, defaultID: defaultID})
		return "cached_token", nil
	}
	_, server, reader, done := beginAuthHandshake(t, selector,
		`{"protocolVersion":1,"authMethods":[{"id":"cached_token"}],"_meta":{"defaultAuthMethodId":"cached_token"}}`, "")

	newReq := readRPCForTest(t, reader)
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: newReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	authReq := readRPCForTest(t, reader)
	if authReq.Method != "authenticate" {
		t.Fatalf("third method = %q, want authenticate", authReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: authReq.ID, Result: json.RawMessage(`{}`)})

	retryReq := readRPCForTest(t, reader)
	if retryReq.Method != "session/new" {
		t.Fatalf("fourth method = %q, want session/new retry", retryReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: retryReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	err := waitAuthHandshake(t, done)
	if err == nil {
		t.Fatal("handshake() error = nil, want the retry failure")
	}
	if !strings.Contains(err.Error(), "bridge/acp: session/new:") {
		t.Errorf("error = %v, want the session/new phase wrapper", err)
	}
	if len(calls) != 1 {
		t.Errorf("selector calls = %d, want 1", len(calls))
	}
	expectNoRPCFrame(t, server, reader)
}

func TestHandshake_ResumeAuthRequiredAuthenticatesAndRetries(t *testing.T) {
	var calls []selectorCall
	selector := func(methods []AuthMethod, defaultID string) (string, error) {
		calls = append(calls, selectorCall{methods: methods, defaultID: defaultID})
		return "cached_token", nil
	}
	a, server, reader, done := beginAuthHandshake(t, selector,
		`{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{}}},"authMethods":[{"id":"cached_token"}],"_meta":{"defaultAuthMethodId":"cached_token"}}`, "sess-old")

	resumeReq := readRPCForTest(t, reader)
	if resumeReq.Method != "session/resume" {
		t.Fatalf("second method = %q, want session/resume", resumeReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: resumeReq.ID, Error: &rpcError{Code: -32603, Message: "Authentication Required"}})

	authReq := readRPCForTest(t, reader)
	if authReq.Method != "authenticate" {
		t.Fatalf("third method = %q, want authenticate", authReq.Method)
	}
	if got := decodeAuthParams(t, authReq); got != "cached_token" {
		t.Errorf("authenticate methodId = %q, want cached_token", got)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: authReq.ID, Result: json.RawMessage(`{}`)})

	retryReq := readRPCForTest(t, reader)
	if retryReq.Method != "session/resume" {
		t.Fatalf("fourth method = %q, want session/resume retry", retryReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: retryReq.ID, Result: json.RawMessage(`{}`)})

	if err := waitAuthHandshake(t, done); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	if len(calls) != 1 {
		t.Errorf("selector calls = %d, want 1", len(calls))
	}
	ev := receiveEvent(t, a.Events())
	if ev.Kind != agent.EventAgentReady || ev.SessionID != "sess-old" {
		t.Fatalf("event = %+v, want Ready with session sess-old", ev)
	}
}

func TestHandshake_LoadAuthRequiredAuthenticatesAndSuppressesReplay(t *testing.T) {
	var calls []selectorCall
	selector := func(methods []AuthMethod, defaultID string) (string, error) {
		calls = append(calls, selectorCall{methods: methods, defaultID: defaultID})
		return "cached_token", nil
	}
	a, server, reader, done := beginAuthHandshake(t, selector,
		`{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"authMethods":[{"id":"cached_token"}]}`, "sess-load")

	firstLoad := readRPCForTest(t, reader)
	if firstLoad.Method != "session/load" {
		t.Fatalf("second method = %q, want session/load", firstLoad.Method)
	}
	writeRPCForTest(t, server, rpcMessage{
		JSONRPC: jsonRPCVersion,
		Method:  "session/update",
		Params:  json.RawMessage(`{"sessionId":"sess-load","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"replay-1"}}}`),
	})
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: firstLoad.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	authReq := readRPCForTest(t, reader)
	if authReq.Method != "authenticate" {
		t.Fatalf("third method = %q, want authenticate", authReq.Method)
	}
	if got := decodeAuthParams(t, authReq); got != "cached_token" {
		t.Errorf("authenticate methodId = %q, want cached_token", got)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: authReq.ID, Result: json.RawMessage(`{}`)})

	retryLoad := readRPCForTest(t, reader)
	if retryLoad.Method != "session/load" {
		t.Fatalf("fourth method = %q, want session/load retry", retryLoad.Method)
	}
	if string(retryLoad.ID) == string(firstLoad.ID) {
		t.Errorf("retry session/load reused request id %s", firstLoad.ID)
	}
	writeRPCForTest(t, server, rpcMessage{
		JSONRPC: jsonRPCVersion,
		Method:  "session/update",
		Params:  json.RawMessage(`{"sessionId":"sess-load","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"replay-2"}}}`),
	})
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: retryLoad.ID, Result: json.RawMessage(`{}`)})

	if err := waitAuthHandshake(t, done); err != nil {
		t.Fatalf("handshake() error = %v", err)
	}
	if len(calls) != 1 {
		t.Errorf("selector calls = %d, want 1", len(calls))
	}
	ev := receiveEvent(t, a.Events())
	if ev.Kind != agent.EventAgentReady || ev.SessionID != "sess-load" || ev.Text != "" {
		t.Fatalf("event = %+v, want Ready session sess-load with empty text", ev)
	}
	select {
	case ev := <-a.Events():
		t.Fatalf("unexpected event after load: %+v", ev)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestNew_AuthRequiredAuthenticatesAndRetries(t *testing.T) {
	var calls []selectorCall
	selector := func(methods []AuthMethod, defaultID string) (string, error) {
		calls = append(calls, selectorCall{methods: append([]AuthMethod(nil), methods...), defaultID: defaultID})
		return "cached_token", nil
	}
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	a := newAgentForTest(transport, "grok", "/tmp/ws")
	a.authSelector = selector
	a.authMethods = []AuthMethod{{ID: "cached_token", Name: "Cached token"}}
	a.defaultAuthMethodID = "cached_token"
	// A handshake may already have authenticated once; New() still gets
	// its own single authenticate attempt for the fresh session/new.
	a.authAttempted = true
	t.Cleanup(func() {
		_ = a.Close()
		_ = server.Close()
	})

	done := make(chan error, 1)
	go func() { done <- a.New(context.Background()) }()

	reader := bufio.NewReader(server)
	firstReq := readRPCForTest(t, reader)
	if firstReq.Method != "session/new" {
		t.Fatalf("first method = %q, want session/new", firstReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: firstReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	authReq := readRPCForTest(t, reader)
	if authReq.Method != "authenticate" {
		t.Fatalf("second method = %q, want authenticate", authReq.Method)
	}
	if got := decodeAuthParams(t, authReq); got != "cached_token" {
		t.Errorf("authenticate methodId = %q, want cached_token", got)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: authReq.ID, Result: json.RawMessage(`{}`)})

	retryReq := readRPCForTest(t, reader)
	if retryReq.Method != "session/new" {
		t.Fatalf("third method = %q, want session/new retry", retryReq.Method)
	}
	if string(retryReq.ID) == string(firstReq.ID) {
		t.Errorf("retry session/new reused request id %s", firstReq.ID)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: retryReq.ID, Result: json.RawMessage(`{"sessionId":"sess-new"}`)})

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("New timed out")
	}
	if len(calls) != 1 {
		t.Fatalf("selector calls = %d, want 1", len(calls))
	}
	if calls[0].defaultID != "cached_token" {
		t.Errorf("selector default = %q, want cached_token", calls[0].defaultID)
	}
	if a.sessionID != "sess-new" {
		t.Errorf("sessionID = %q, want sess-new", a.sessionID)
	}
	if !a.authAttempted {
		t.Errorf("authAttempted = false, want the pre-New state restored")
	}
	ev := receiveEvent(t, a.Events())
	if ev.Kind != agent.EventAgentReady || ev.SessionID != "sess-new" {
		t.Fatalf("event = %+v, want Ready with session sess-new", ev)
	}
}

func TestNew_NoSelectorReturnsOriginalErrorShape(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	a := newAgentForTest(transport, "opencode", "/tmp/ws")
	t.Cleanup(func() {
		_ = a.Close()
		_ = server.Close()
	})

	done := make(chan error, 1)
	go func() { done <- a.New(context.Background()) }()

	reader := bufio.NewReader(server)
	firstReq := readRPCForTest(t, reader)
	if firstReq.Method != "session/new" {
		t.Fatalf("first method = %q, want session/new", firstReq.Method)
	}
	writeRPCForTest(t, server, rpcMessage{JSONRPC: jsonRPCVersion, ID: firstReq.ID, Error: &rpcError{Code: -32000, Message: "Authentication required"}})

	var err error
	select {
	case err = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("New timed out")
	}
	if err == nil {
		t.Fatal("New() error = nil, want the original -32000 error")
	}
	if !strings.HasPrefix(err.Error(), "bridge/acp: session/new:") {
		t.Errorf("error = %v, want the original bridge/acp: session/new prefix", err)
	}
	var rpcErr *rpcError
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32000 || rpcErr.Message != "Authentication required" {
		t.Errorf("error = %v, want the original -32000 rpcError unchanged", err)
	}
	expectNoRPCFrame(t, server, reader)
}

func TestIsAuthRequiredError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"code -32000", rpcPhaseError("session/new", time.Second, &rpcError{Code: -32000, Message: "nope"}), true},
		{"message case-insensitive", rpcPhaseError("session/new", time.Second, &rpcError{Code: -32603, Message: "AuthENTICATION Required: login"}), true},
		{"other rpc error", rpcPhaseError("session/new", time.Second, &rpcError{Code: -32601, Message: "Method not found"}), false},
		{"plain error text", errors.New("Authentication required"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAuthRequiredError(tc.err); got != tc.want {
				t.Errorf("isAuthRequiredError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestNewStarter_AuthSelectorIsOptIn(t *testing.T) {
	sel := func([]AuthMethod, string) (string, error) { return "cached_token", nil }
	without := NewStarter("opencode", "opencode", nil, nil, 0, 0)
	if without.authSelector != nil {
		t.Fatal("starter without WithAuthSelector has a selector")
	}
	with := NewStarter("grok", "grok", nil, nil, 0, 0, WithAuthSelector(sel))
	if with.authSelector == nil {
		t.Fatal("starter with WithAuthSelector has no selector")
	}
	if great := with.Capabilities(); great["elicitation"] != nil {
		t.Errorf("capabilities = %v, want no elicitation capability from auth opt-in", great)
	}
}
