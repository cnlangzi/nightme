package codex

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// waitForPermission waits for the permission event the session
// delivered and returns its request id.
func waitForPermission(t *testing.T, rig *permTestRig) agent.AgentPermissionRequest {
	t.Helper()
	select {
	case ev := <-rig.session.events:
		if ev.Kind != agent.EventAgentPermission || ev.Permission == nil {
			t.Fatalf("event = %v, want EventAgentPermission", ev.Kind)
		}
		return *ev.Permission
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for permission event")
	}
	return agent.AgentPermissionRequest{}
}

func TestPerm_ApprovalStampsRequestID(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"ls -la"}`),
	)

	req := waitForPermission(t, rig)
	if req.RequestID != "codex:1" {
		t.Fatalf("RequestID = %q, want codex:1", req.RequestID)
	}
}

func TestPerm_ApprovalStampsRequestIDForStringID(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`"req-1"`),
		json.RawMessage(`{"command":"ls -la"}`),
	)

	req := waitForPermission(t, rig)
	if req.RequestID != "codex:req-1" {
		t.Fatalf("RequestID = %q, want codex:req-1", req.RequestID)
	}
}

func TestPerm_ConcurrentNumericIDsGetDistinctKeys(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	first := waitForPermission(t, rig)
	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`2`),
		json.RawMessage(`{"command":"second"}`),
	)
	second := waitForPermission(t, rig)

	if first.RequestID == second.RequestID {
		t.Fatalf("both requests got key %q", first.RequestID)
	}
	rig.session.pendingMu.Lock()
	defer rig.session.pendingMu.Unlock()
	if len(rig.session.pendingApprovals) != 2 {
		t.Fatalf("pending = %d, want 2", len(rig.session.pendingApprovals))
	}
	for id := range rig.session.pendingApprovals {
		if id == "" {
			t.Fatal("a pending request is keyed by the empty string")
		}
	}
}

func TestPerm_SendPermissionForAnswersTheNamedRequestOnly(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)
	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`2`),
		json.RawMessage(`{"command":"second"}`),
	)
	waitForPermission(t, rig)

	if err := rig.session.SendPermissionFor("codex:1", "accept"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}

	rig.waitForFrame(t, `"decision":"accept"`, time.Second)

	rig.session.pendingMu.Lock()
	defer rig.session.pendingMu.Unlock()
	if _, ok := rig.session.pendingApprovals["1"]; ok {
		t.Fatal("id 1 is still pending after it was answered")
	}
	if _, ok := rig.session.pendingApprovals["2"]; !ok {
		t.Fatal("id 2 was answered too")
	}
	if rig.session.lastPendingID != "2" {
		t.Fatalf("lastPendingID = %q, want 2", rig.session.lastPendingID)
	}
}

func TestPerm_SendPermissionForUnknownKeyIsAMiss(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)

	if err := rig.session.SendPermissionFor("codex:99", "accept"); err != agent.ErrNoPendingRequest {
		t.Fatalf("err = %v, want ErrNoPendingRequest", err)
	}
	if frames := rig.writes.all(); len(frames) != 0 {
		t.Fatalf("frames = %v, want none", frames)
	}
}

func TestPerm_PendingRequestsReportsTheQueue(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`7`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)

	pending := rig.session.PendingRequests()
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	if pending[0].ID != "codex:7" {
		t.Errorf("id = %q, want codex:7", pending[0].ID)
	}
	if pending[0].Kind != agent.PermissionKindApproval {
		t.Errorf("kind = %q, want %q", pending[0].Kind, agent.PermissionKindApproval)
	}
	if pending[0].Tool != "Bash" {
		t.Errorf("tool = %q, want Bash", pending[0].Tool)
	}
	if pending[0].Action != "Run command: first" {
		t.Errorf("action = %q, want 'Run command: first'", pending[0].Action)
	}
	if pending[0].Since.IsZero() {
		t.Error("since = zero, want the queue time")
	}
}

func TestPerm_ClearPendingAnswersEveryIDOnce(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)
	rig.session.handleApprovalRequest(
		"item/permissions/requestApproval",
		json.RawMessage(`2`),
		json.RawMessage(`{"reason":"needs permissions"}`),
	)
	waitForPermission(t, rig)

	rig.session.clearPending("test")

	// Every id must get exactly one response.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if countResponses(rig.writes.all(), `"id":1`) == 1 &&
			countResponses(rig.writes.all(), `"id":2`) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	frames := rig.writes.all()
	if got := countResponses(frames, `"id":1`); got != 1 {
		t.Errorf("responses for id 1 = %d, want 1", got)
	}
	if got := countResponses(frames, `"id":2`); got != 1 {
		t.Errorf("responses for id 2 = %d, want 1", got)
	}
	if pending := rig.session.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0", len(pending))
	}
}

func TestPerm_ClearPendingAnswersAQuestionWithAnError(t *testing.T) {
	rig := newPermTestRig(t)

	rig.session.handleServerRequest(
		"item/tool/requestUserInput",
		json.RawMessage(`5`),
		json.RawMessage(`{"questions":[{"id":"q1","header":"H","question":"Q?","options":[{"label":"A"},{"label":"B"}]}]}`),
	)
	waitForPermission(t, rig)

	rig.session.clearPending("test")

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if countResponses(rig.writes.all(), `"id":5`) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	frames := rig.writes.all()
	if got := countResponses(frames, `"id":5`); got != 1 {
		t.Fatalf("responses for id 5 = %d, want 1: %v", got, frames)
	}
	// A question the user never answered must not be answered with a
	// forged pick — it gets an error instead.
	for _, f := range frames {
		if strings.Contains(f, `"id":5`) && strings.Contains(f, `"answers"`) {
			t.Fatalf("the question was answered with a forged pick: %s", f)
		}
	}
}

// countResponses counts the frames that mention an id.
func countResponses(frames []string, idFragment string) int {
	n := 0
	for _, f := range frames {
		if strings.Contains(f, idFragment) {
			n++
		}
	}
	return n
}

func TestPerm_InterruptedTurnDropsPendingRequests(t *testing.T) {
	rig := newPermTestRig(t)

	tr := newTranslator(rig.session.deliver, "codex", "/tmp/ws", "main", nil, func() {})
	tr.onTurnInterrupted = func() { rig.session.clearPending("turn_interrupted") }
	rig.session.translator.Store(tr)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)

	tr.completeTurn(nil, "interrupted")

	if pending := rig.session.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0 after an interrupted turn", len(pending))
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if countResponses(rig.writes.all(), `"id":1`) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := countResponses(rig.writes.all(), `"id":1`); got != 1 {
		t.Errorf("responses for id 1 = %d, want 1", got)
	}
}

func TestPerm_NormalTurnEndKeepsPendingRequests(t *testing.T) {
	rig := newPermTestRig(t)

	tr := newTranslator(rig.session.deliver, "codex", "/tmp/ws", "main", nil, func() {})
	tr.onTurnInterrupted = func() { rig.session.clearPending("turn_interrupted") }
	rig.session.translator.Store(tr)

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)

	tr.completeTurn(nil, "completed")

	if pending := rig.session.PendingRequests(); len(pending) != 1 {
		t.Fatalf("pending = %d, want 1 (a finished turn keeps its requests)", len(pending))
	}
}

// TestPerm_LogsMissAndDropAsWarn — the two paths an operator has to
// see in the log: a click that hit no request, and the cleanup that
// dropped the requests.
func TestPerm_LogsMissAndDropAsWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	rig := newPermTestRig(t)
	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)

	if err := rig.session.SendPermissionFor("codex:99", "accept"); err != agent.ErrNoPendingRequest {
		t.Fatalf("err = %v, want ErrNoPendingRequest", err)
	}
	if !strings.Contains(buf.String(), "no pending request for id") {
		t.Errorf("logs = %q, want the miss logged", buf.String())
	}

	buf.Reset()
	rig.session.clearPending("test")
	if !strings.Contains(buf.String(), "dropped pending requests") {
		t.Errorf("logs = %q, want the drop logged", buf.String())
	}
}

// TestPerm_CloseAnswersEveryPendingID — the bridge is going away,
// but the app-server still needs a response on every id it asked
// for.
func TestPerm_CloseAnswersEveryPendingID(t *testing.T) {
	rig := newPermTestRig(t)
	rig.session.closed = make(chan struct{})
	rig.session.exitDone = make(chan struct{})
	close(rig.session.exitDone)

	d := &driver{closed: make(chan struct{})}
	d.session = rig.session

	rig.session.handleApprovalRequest(
		"item/commandExecution/requestApproval",
		json.RawMessage(`1`),
		json.RawMessage(`{"command":"first"}`),
	)
	waitForPermission(t, rig)

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if countResponses(rig.writes.all(), `"id":1`) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := countResponses(rig.writes.all(), `"id":1`); got != 1 {
		t.Errorf("responses for id 1 = %d, want 1", got)
	}
	if pending := rig.session.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0", len(pending))
	}
}

// TestPerm_InterruptedTurnHookDoesNotHoldTheTranslatorLock — the
// interrupt hook writes to the child, so it must run after the
// translator's lock is released: a child that stopped reading stdin
// must not stall every later notification.
func TestPerm_InterruptedTurnHookDoesNotHoldTheTranslatorLock(t *testing.T) {
	rig := newPermTestRig(t)

	hookEntered := make(chan struct{})
	release := make(chan struct{})
	tr := newTranslator(rig.session.deliver, "codex", "/tmp/ws", "main", nil, func() {})
	tr.onTurnInterrupted = func() {
		close(hookEntered)
		<-release
	}
	rig.session.translator.Store(tr)

	turned := make(chan struct{})
	go func() {
		tr.completeTurn(nil, "interrupted")
		close(turned)
	}()

	select {
	case <-hookEntered:
	case <-time.After(time.Second):
		t.Fatal("the interrupt hook never ran")
	}

	// The hook is blocked; the translator must still take work.
	notified := make(chan struct{})
	go func() {
		tr.notify("turn/started", json.RawMessage(`{}`))
		close(notified)
	}()
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("the translator is blocked while the interrupt hook runs")
	}

	close(release)
	select {
	case <-turned:
	case <-time.After(time.Second):
		t.Fatal("completeTurn never returned")
	}
}
