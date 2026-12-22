//go:build !windows

// The probes against the real kiro-cli.
//
// Kiro CLI's v3 engine speaks the Agent Client Protocol natively, so
// it inherits the acp liveness probe: a JSON-RPC request for a method
// the agent does not implement, answered with a "method not found"
// error.
//
// The tests are opt-in (NIGHTME_REAL_KIRO=1) because they spawn the
// user's CLI and need it on PATH.
//
// Logging in is a user-side prerequisite — `kiro-cli login`. Without
// it, session/new answers -32000 "Authentication required", and the
// bridge relays that verbatim. The liveness probe therefore checks
// the relay when the CLI is logged out and only drives the full
// probe when a session can be opened.

package kiro

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// requireRealKiro skips the test unless the real CLI is opted in, on
// PATH and logged in.
//
// The login check matters: a logged-out CLI exits at startup with a
// "Not logged in" notice, so the probe would fail on the handshake
// rather than on anything the bridge does.
func requireRealKiro(t *testing.T) {
	t.Helper()
	if os.Getenv("NIGHTME_REAL_KIRO") == "" {
		t.Skip("NIGHTME_REAL_KIRO not set; skipping the real-CLI probe")
	}
	if _, err := exec.LookPath("kiro-cli"); err != nil {
		t.Skipf("kiro-cli not on PATH: %v", err)
	}
	out, err := exec.Command("kiro-cli", "whoami").Output()
	if err != nil {
		t.Skipf("kiro-cli is not logged in (run `kiro-cli login`): %v", err)
	}
	t.Logf("kiro-cli identity: %s", strings.TrimSpace(string(out)))
}

// isAuthFailure reports whether the error is Kiro CLI's "not logged
// in" answer.
func isAuthFailure(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Authentication required")
}

// TestPing_RealKiro — the probe against the real CLI.
func TestPing_RealKiro(t *testing.T) {
	requireRealKiro(t)

	s := NewStarter("kiro", "kiro-cli", DefaultACPArgs)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	ag, err := s.Start(ctx, agent.StartConfig{Workspace: t.TempDir()})
	if err != nil {
		if isAuthFailure(err) {
			t.Skipf("kiro-cli is not logged in (run `kiro-cli login`): %v", err)
		}
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = ag.Close() })

	start := time.Now()
	if err := ag.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	t.Logf("probe round trip: %s", time.Since(start))
}

// TestACP_Handshake_RealBinary drives `kiro-cli acp --agent-engine
// v3` over bare stdio — no nightme bridge involved — and checks the
// handshake the bridge depends on: a protocolVersion in the
// initialize answer and a sessionId in the session/new answer.
//
// It is a wire-level probe: if the wire changes, the bridge breaks
// too.
func TestACP_Handshake_RealBinary(t *testing.T) {
	requireRealKiro(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "kiro-cli", DefaultACPArgs...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("StderrPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()
	go io.Copy(io.Discard, stderr)

	if err := writeNDJSON(stdin, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion":    1,
			"clientCapabilities": map[string]any{},
			"clientInfo": map[string]any{
				"name":    "nightme-probe",
				"version": "0.0.1",
			},
		},
	}); err != nil {
		t.Fatalf("write initialize: %v", err)
	}

	initResp, err := readJSONRPC(stdout, 45*time.Second)
	if err != nil {
		t.Fatalf("read initialize response: %v", err)
	}
	if initResp.Error != nil {
		t.Fatalf("initialize returned error: %+v", initResp.Error)
	}
	var initResult struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := json.Unmarshal(initResp.Result, &initResult); err != nil {
		t.Fatalf("unmarshal initialize result: %v", err)
	}
	if initResult.ProtocolVersion != 1 {
		t.Errorf("protocolVersion = %d, want 1", initResult.ProtocolVersion)
	}

	if err := writeNDJSON(stdin, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params": map[string]any{
			"cwd":        t.TempDir(),
			"mcpServers": []any{},
		},
	}); err != nil {
		t.Fatalf("write session/new: %v", err)
	}

	sessionResp, err := readJSONRPC(stdout, 45*time.Second)
	if err != nil {
		t.Fatalf("read session/new response: %v", err)
	}
	if sessionResp.Error != nil {
		if strings.Contains(sessionResp.Error.Message, "Authentication required") {
			t.Skipf("kiro-cli is not logged in (run `kiro-cli login`): %s", sessionResp.Error.Message)
		}
		t.Fatalf("session/new returned error: %+v", sessionResp.Error)
	}
	var sessionResult struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(sessionResp.Result, &sessionResult); err != nil {
		t.Fatalf("unmarshal session/new result: %v", err)
	}
	if sessionResult.SessionID == "" {
		t.Error("session/new returned an empty sessionId")
	}
	t.Logf("kiro ACP session/new OK: sessionId=%s", sessionResult.SessionID)
}

// writeNDJSON writes one JSON object + \n.
func writeNDJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return err
	}
	return nil
}

// jsonRPCResponse is the subset of a JSON-RPC 2.0 response the
// handshake probe reads.
type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// readJSONRPC reads one JSON object (terminated by \n) and returns
// it. Notifications (a method and no result/error) are skipped —
// only real responses are returned.
func readJSONRPC(r io.Reader, timeout time.Duration) (*jsonRPCResponse, error) {
	type result struct {
		resp *jsonRPCResponse
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var resp jsonRPCResponse
			if err := json.Unmarshal(line, &resp); err != nil {
				ch <- result{nil, errors.New("unmarshal: " + err.Error())}
				return
			}
			if resp.Method != "" {
				continue
			}
			ch <- result{&resp, nil}
			return
		}
		if err := scanner.Err(); err != nil {
			ch <- result{nil, err}
			return
		}
		ch <- result{nil, io.EOF}
	}()
	select {
	case res := <-ch:
		return res.resp, res.err
	case <-time.After(timeout):
		return nil, errors.New("timeout")
	}
}
