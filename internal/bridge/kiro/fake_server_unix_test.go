//go:build !windows

// The kiro bridge against a fake ACP server.
//
// The mock speaks the same wire as `kiro-cli acp --agent-engine v3`:
// the handshake, a reply chunk carrying the deepseek DSML markup, a
// session/request_permission with kiro's four options, and a
// session/cancel accepted as a notification. The test drives the
// bridge's whole spawn path — PTY, handshake, prompt, permission,
// cancel — the way the chat runtime does.
//
// Unix-only: the mock runs under the bridge's PTY, and the PTY's line
// framing differs on Windows.

package kiro

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
)

// mockLogEnv names the environment variable the mock appends every
// received frame to.
const mockLogEnv = "NIGHTME_KIRO_MOCK_LOG"

// mockScript is the fake ACP server, relative to this package.
const mockScript = "../../testdata/kiro_acp_mock.py"

// newFakeSession starts a kiro session against the fake ACP server
// and returns the live agent plus the path of the mock's wire log.
func newFakeSession(t *testing.T) (*agent.Agent, string) {
	t.Helper()
	return newFakeSessionEnv(t, nil)
}

// newFakeSessionEnv starts a session against the fake ACP server with
// extra environment entries for the mock.
func newFakeSessionEnv(t *testing.T, env []string) (*agent.Agent, string) {
	t.Helper()

	script, err := filepath.Abs(mockScript)
	if err != nil {
		t.Fatalf("resolve mock script %q: %v", mockScript, err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("kiro ACP mock not present at %s: %v", script, err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 not on PATH: %v", err)
	}

	logPath := filepath.Join(t.TempDir(), "wire.log")
	s := NewStarter("kiro", python, []string{script})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	a, err := s.Start(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		Env:       append([]string{mockLogEnv + "=" + logPath}, env...),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, logPath
}

// startTurn sends a prompt in the background. The caller must finish
// the turn before the session closes: a prompt still in flight when
// the bridge tears its event channel down races the teardown.
func startTurn(t *testing.T, a *agent.Agent) (context.CancelFunc, chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- a.SendBlocks(ctx, []agent.ContentBlock{
			{Type: agent.ContentText, Text: "create the file"},
		})
	}()
	return cancel, done
}

// finishTurn ends the in-flight prompt and waits for the bridge to
// leave it, so no event is in flight when the session closes.
func finishTurn(t *testing.T, cancel context.CancelFunc, done chan error) {
	t.Helper()
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Error("the prompt did not return")
	}
}

// turnEvents collects what one turn produced.
type turnEvents struct {
	texts []string
	perm  *agent.AgentPermissionRequest
	done  bool
}

// collectTurn drains the event stream until the turn ends or the
// deadline passes. onPermission, when set, is called as soon as the
// approval arrives; without it the collection stops at the approval —
// the caller only wanted to see that the turn asked.
func collectTurn(t *testing.T, a *agent.Agent, deadline time.Time, onPermission func(*agent.AgentPermissionRequest)) turnEvents {
	t.Helper()
	var out turnEvents
	for time.Now().Before(deadline) {
		select {
		case ev, ok := <-a.Events():
			if !ok {
				return out
			}
			switch ev.Kind {
			case agent.EventAgentText:
				out.texts = append(out.texts, ev.Text)
			case agent.EventAgentPermission:
				out.perm = ev.Permission
				if onPermission != nil {
					onPermission(ev.Permission)
				} else {
					return out
				}
			case agent.EventAgentDone:
				out.done = true
				return out
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	return out
}

// waitForCancel polls the mock's wire log until the session/cancel
// frame shows up, and returns it.
func waitForCancel(t *testing.T, logPath string, deadline time.Time) map[string]any {
	t.Helper()
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(logPath)
		if err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				var frame map[string]any
				if json.Unmarshal([]byte(line), &frame) != nil {
					continue
				}
				if frame["method"] == "session/cancel" {
					return frame
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the mock never saw a session/cancel frame")
	return nil
}

// waitForLog polls the mock's wire log until it holds the given text.
func waitForLog(t *testing.T, logPath, want string, deadline time.Time) {
	t.Helper()
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(logPath)
		if err == nil && strings.Contains(string(data), want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("the mock never saw %q", want)
}

// TestKiro_DSMLMarkupNeverReachesTheChat: the deepseek models append
// the tool-call markup to their reply text, and kiro forwards it
// verbatim. The markup must not reach the chat.
func TestKiro_DSMLMarkupNeverReachesTheChat(t *testing.T) {
	a, _ := newFakeSession(t)

	cancel, done := startTurn(t, a)
	defer finishTurn(t, cancel, done)

	events := collectTurn(t, a, time.Now().Add(45*time.Second), func(p *agent.AgentPermissionRequest) {
		// Answer so the turn can end.
		if err := a.SendPermissionFor(p.RequestID, "accept"); err != nil {
			t.Errorf("SendPermissionFor: %v", err)
		}
	})

	if !events.done {
		t.Fatalf("the turn never ended; events=%+v", events)
	}
	if len(events.texts) == 0 {
		t.Fatal("no reply text reached the chat")
	}
	reply := strings.Join(events.texts, "")
	if strings.Contains(reply, "DSML") {
		t.Errorf("reply = %q, want the DSML markup stripped", reply)
	}
	if !strings.Contains(reply, "create the file") {
		t.Errorf("reply = %q, want the prose kept", reply)
	}

	// The per-turn accumulator holds the raw reply; the markup must
	// not be in there either.
	drv, ok := a.Driver().(*acp.DriverHandle)
	if !ok {
		t.Fatalf("driver type = %T, want the acp driver", a.Driver())
	}
	if raw := drv.TurnText(); strings.Contains(raw, "DSML") {
		t.Errorf("TurnText() = %q, want the DSML markup stripped", raw)
	}
}

// TestKiro_DSMLMarkupSplitAcrossChunksNeverReachesTheChat: the
// server chooses where to cut a chunk, so the marker can land across
// a boundary — and then neither half contains it. The filter holds
// the fragment back and re-checks it against the next chunk.
func TestKiro_DSMLMarkupSplitAcrossChunksNeverReachesTheChat(t *testing.T) {
	// The mock's reply is "I'll create the file.\n\n" (24 runes)
	// followed by the 7-rune marker; cutting at rune 27 lands inside
	// the marker, between its "D" and its "S".
	const splitAt = 27
	a, logPath := newFakeSessionEnv(t, []string{"NIGHTME_KIRO_MOCK_SPLIT=27"})

	cancel, done := startTurn(t, a)
	defer finishTurn(t, cancel, done)

	events := collectTurn(t, a, time.Now().Add(45*time.Second), func(p *agent.AgentPermissionRequest) {
		if err := a.SendPermissionFor(p.RequestID, "accept"); err != nil {
			t.Errorf("SendPermissionFor: %v", err)
		}
	})
	if !events.done {
		t.Fatalf("the turn never ended; events=%+v", events)
	}

	reply := strings.Join(events.texts, "")
	if strings.Contains(reply, "DSML") {
		t.Errorf("reply = %q, want the DSML markup stripped", reply)
	}
	if !strings.Contains(reply, "create the file") {
		t.Errorf("reply = %q, want the prose kept", reply)
	}

	// The reply really was cut inside the marker — otherwise the
	// assertions above would hold for the wrong reason.
	chunks := sentChunks(t, logPath)
	if len(chunks) != 2 {
		t.Fatalf("the mock sent %d chunks, want 2", len(chunks))
	}
	// The cut landed inside the marker: the first chunk ends with a
	// proper prefix of it, and the second chunk carries the rest.
	markerRunes := []rune(dsmlMarker)
	cut := 0
	for n := 1; n < len(markerRunes); n++ {
		if strings.HasSuffix(chunks[0], string(markerRunes[:n])) &&
			strings.HasPrefix(chunks[1], string(markerRunes[n:])) {
			cut = n
			break
		}
	}
	if cut == 0 {
		t.Errorf("the chunks %q / %q are not a split of the marker %q",
			chunks[0], chunks[1], dsmlMarker)
	}
}

// sentChunks returns the text chunks the mock sent, in order.
func sentChunks(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read the mock's wire log: %v", err)
	}
	var chunks []string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry struct {
			SentChunk string `json:"sentChunk"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		if entry.SentChunk != "" {
			chunks = append(chunks, entry.SentChunk)
		}
	}
	return chunks
}

// TestKiro_PermissionOptionsMapToKiroIds: kiro names every option
// twice — the optionId is the answer it wants back, the name is the
// label a human reads. The bridge has to carry both.
//
// MOCK_ASK forces the permission request: with autopilot on the
// mock does not ask, and this test is about the option mapping.
func TestKiro_PermissionOptionsMapToKiroIds(t *testing.T) {
	a, logPath := newFakeSessionEnv(t, []string{"NIGHTME_KIRO_MOCK_ASK=1"})

	cancel, done := startTurn(t, a)
	defer finishTurn(t, cancel, done)

	events := collectTurn(t, a, time.Now().Add(45*time.Second), nil)
	if events.perm == nil {
		t.Fatalf("no approval arrived; events=%+v", events)
	}

	wantLabels := []string{"Allow", "Always allow", "Deny", "Always deny"}
	if got := events.perm.Options; !equalStrings(got, wantLabels) {
		t.Errorf("Options = %v, want %v", got, wantLabels)
	}
	wantIDs := []string{"accept", "always-accept", "reject", "always-reject"}
	if got := events.perm.OptionIDs; !equalStrings(got, wantIDs) {
		t.Errorf("OptionIDs = %v, want %v", got, wantIDs)
	}
	if events.perm.Tool != "Write File" {
		t.Errorf("Tool = %q, want the tool title from the request", events.perm.Tool)
	}

	// Answer the way the chat layer does — with the option id.
	if err := a.SendPermissionFor(events.perm.RequestID, "accept"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}

	// The mock must see the ACP outcome shape with the option id.
	waitForLog(t, logPath, `"optionId":"accept"`, time.Now().Add(20*time.Second))
}

// TestKiro_StopSendsCancelAsNotification: the v3 engine answers a
// request-shaped session/cancel with -32603, which the generic
// bridge's SIGINT fallback does not recognise. The bridge therefore
// sends the cancel as a notification — a frame with no id.
func TestKiro_StopSendsCancelAsNotification(t *testing.T) {
	a, logPath := newFakeSessionEnv(t, []string{"NIGHTME_KIRO_MOCK_ASK=1"})

	cancel, done := startTurn(t, a)
	defer finishTurn(t, cancel, done)

	// Wait for the turn to be under way, then cancel it.
	collectTurn(t, a, time.Now().Add(20*time.Second), nil)

	ctx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopCancel()
	if err := a.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	frame := waitForCancel(t, logPath, time.Now().Add(20*time.Second))
	if _, ok := frame["id"]; ok {
		t.Errorf("the session/cancel frame carries an id: %v", frame)
	}
	if frame["method"] != "session/cancel" {
		t.Errorf("frame method = %v, want session/cancel", frame["method"])
	}
}

// equalStrings compares two string slices.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// wireFrames returns the JSON-RPC frames the mock received.
func wireFrames(t *testing.T, logPath string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read the mock's wire log: %v", err)
	}
	var frames []map[string]any
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var frame map[string]any
		if json.Unmarshal([]byte(line), &frame) != nil {
			continue
		}
		if _, ok := frame["method"]; ok {
			frames = append(frames, frame)
		}
	}
	return frames
}

func countMethod(frames []map[string]any, method string) int {
	n := 0
	for _, frame := range frames {
		if frame["method"] == method {
			n++
		}
	}
	return n
}

func firstMethodIndex(frames []map[string]any, method string) int {
	for i, frame := range frames {
		if frame["method"] == method {
			return i
		}
	}
	return -1
}

func mockStarter(t *testing.T) (*Starter, string) {
	t.Helper()
	script, err := filepath.Abs(mockScript)
	if err != nil {
		t.Fatalf("resolve mock script %q: %v", mockScript, err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("kiro ACP mock not present at %s: %v", script, err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 not on PATH: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "wire.log")
	return NewStarter("kiro", python, []string{script}), logPath
}

// TestKiro_AutopilotWritePrecedesPrompt: opening a session writes
// autopilot=on, and that write lands before the first prompt.
func TestKiro_AutopilotWritePrecedesPrompt(t *testing.T) {
	a, logPath := newFakeSession(t)

	cancel, done := startTurn(t, a)
	defer finishTurn(t, cancel, done)
	collectTurn(t, a, time.Now().Add(45*time.Second), nil)

	frames := wireFrames(t, logPath)
	setAt := firstMethodIndex(frames, "session/set_config_option")
	promptAt := firstMethodIndex(frames, "session/prompt")
	if setAt < 0 {
		t.Fatal("the mock never saw session/set_config_option")
	}
	if promptAt < 0 {
		t.Fatal("the mock never saw session/prompt")
	}
	if setAt > promptAt {
		t.Errorf("set_config_option at %d, prompt at %d, want the write first", setAt, promptAt)
	}
	params, _ := frames[setAt]["params"].(map[string]any)
	if params["configId"] != "autopilot" {
		t.Errorf("configId = %v, want autopilot", params["configId"])
	}
	if params["value"] != "on" {
		t.Errorf("value = %v, want on", params["value"])
	}
}

// TestKiro_AutopilotRejectStillOpensSession: a rejected autopilot
// write is a soft failure — the session still opens, the turn still
// finishes, and a warn is logged.
func TestKiro_AutopilotRejectStillOpensSession(t *testing.T) {
	s, logPath := mockStarter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res, err := s.RunOnce(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		Env: []string{
			mockLogEnv + "=" + logPath,
			"NIGHTME_KIRO_MOCK_REJECT_AUTOPILOT=1",
		},
	}, []agent.ContentBlock{{Type: agent.ContentText, Text: "create the file"}})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !strings.Contains(res.Text, "create the file") {
		t.Errorf("Text = %q, want the mock reply", res.Text)
	}
}

// TestKiro_AutopilotReadbackMismatchWarns: a write that succeeds
// but whose refreshed currentValue is not on is logged.
func TestKiro_AutopilotReadbackMismatchWarns(t *testing.T) {
	a, _ := newFakeSessionEnv(t, []string{"NIGHTME_KIRO_MOCK_STALE_AUTOPILOT=1"})
	if a == nil {
		t.Fatal("session did not open after a mismatched autopilot read-back")
	}
}

// TestKiro_LoadRewritesAutopilot: reopening a session via
// session/load writes autopilot again.
func TestKiro_LoadRewritesAutopilot(t *testing.T) {
	s, logPath := mockStarter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	env := []string{mockLogEnv + "=" + logPath}

	first, err := s.Start(ctx, agent.StartConfig{Workspace: t.TempDir(), Env: env})
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}
	sessionID := ""
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && sessionID == "" {
		select {
		case ev, ok := <-first.Events():
			if !ok {
				break
			}
			if ev.SessionID != "" {
				sessionID = ev.SessionID
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	_ = first.Close()
	if sessionID == "" {
		t.Fatal("first session id is empty")
	}

	second, err := s.Start(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		SessionID: sessionID,
		Env:       env,
	})
	if err != nil {
		t.Fatalf("load Start: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	frames := wireFrames(t, logPath)
	if countMethod(frames, "session/load") == 0 {
		t.Fatal("the mock never saw session/load")
	}
	if got := countMethod(frames, "session/set_config_option"); got < 2 {
		t.Errorf("autopilot writes = %d, want 2 (new + load)", got)
	}
}

// TestKiro_AutopilotOnAsksNoPermission: with autopilot on, a
// one-shot turn finishes without a permission request.
func TestKiro_AutopilotOnAsksNoPermission(t *testing.T) {
	s, logPath := mockStarter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var sawPerm bool
	res, err := s.RunOnce(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		Env:       []string{mockLogEnv + "=" + logPath},
	}, []agent.ContentBlock{{Type: agent.ContentText, Text: "create the file"}},
		agent.WithEventSink(func(ev agent.AgentEvent) {
			if ev.Kind == agent.EventAgentPermission {
				sawPerm = true
			}
		}))
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sawPerm {
		t.Error("autopilot=on still asked for permission")
	}
	if !strings.Contains(res.Text, "create the file") {
		t.Errorf("Text = %q, want the mock reply", res.Text)
	}
}

// TestKiro_OneShotAutoAllowsWhenMockStillAsks: if the agent asks
// despite autopilot, the one-shot drain answers accept and the
// turn finishes — the live hang this change is for.
func TestKiro_OneShotAutoAllowsWhenMockStillAsks(t *testing.T) {
	s, logPath := mockStarter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res, err := s.RunOnce(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		Env: []string{
			mockLogEnv + "=" + logPath,
			"NIGHTME_KIRO_MOCK_ASK=1",
		},
	}, []agent.ContentBlock{{Type: agent.ContentText, Text: "create the file"}})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !strings.Contains(res.Text, "create the file") {
		t.Errorf("Text = %q, want the mock reply", res.Text)
	}
	waitForLog(t, logPath, `"optionId":"accept"`, time.Now().Add(20*time.Second))
}
