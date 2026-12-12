package dsh

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/dsh/host"
)

// pendingMock records every /api/$events/result the bridge posts and
// answers /api/session.cancel so the /stop path can be driven.
type pendingMock struct {
	server *httptest.Server

	mu        sync.Mutex
	eventIDs  []string
	cancelled int
}

func newPendingMock(t *testing.T) *pendingMock {
	t.Helper()
	m := &pendingMock{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/$events/result", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		var env waterfallResultEnvelope
		_ = json.Unmarshal(body, &env)
		m.mu.Lock()
		m.eventIDs = append(m.eventIDs, env.Payload.Args.EventID)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":true}`))
	})
	mux.HandleFunc("/api/session/cancel", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.cancelled++
		m.mu.Unlock()
		writeOK(w, decodeEnvelope(r).RPCID, map[string]any{"accepted": true})
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *pendingMock) install(t *testing.T) *host.Client {
	t.Helper()
	cli := host.New(m.server.URL, nil)
	host.UnsetGlobal()
	host.SetGlobal(cli)
	t.Cleanup(func() {
		cli.Close()
		host.UnsetGlobal()
	})
	return cli
}

func (m *pendingMock) postedEventIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.eventIDs...)
}

func (m *pendingMock) cancelCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancelled
}

// newPendingDriver builds a driver wired to the mock host.
func newPendingDriver(t *testing.T, mock *pendingMock) *driver {
	t.Helper()
	cli := mock.install(t)
	d := newTestDriver(cli, "/tmp/ws")
	d.sessionID = "session-pending"
	setTestHostClientID(t, "test-client-id")
	t.Cleanup(func() { closeDriverChannel(d) })
	return d
}

// closeDriverChannel closes the driver's closed channel unless the
// driver closed it itself.
func closeDriverChannel(d *driver) {
	select {
	case <-d.closed:
	default:
		close(d.closed)
	}
}

// queueTwoApprovals raises two approval requests and returns the
// driver ready to answer them.
func queueTwoApprovals(t *testing.T, d *driver) {
	t.Helper()
	for _, id := range []string{"rpc-a", "rpc-b"} {
		d.handleApprovalRequested(id, muxApprovalRequested{
			SessionID:  d.sessionID,
			ApprovalID: id,
			ToolName:   "Bash",
			Reason:     "run " + id,
		})
		select {
		case <-d.events:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for approval event")
		}
	}
}

func TestApprovalRequested_StampsRequestID(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)

	d.handleApprovalRequested("rpc-1", muxApprovalRequested{
		SessionID:  d.sessionID,
		ApprovalID: "appr-1",
		ToolName:   "Bash",
		Reason:     "git add",
	})

	select {
	case ev := <-d.events:
		if ev.Kind != agent.EventAgentPermission {
			t.Fatalf("kind = %v, want EventAgentPermission", ev.Kind)
		}
		if ev.Permission.RequestID != "dsh:rpc-1" {
			t.Fatalf("RequestID = %q, want dsh:rpc-1", ev.Permission.RequestID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for permission event")
	}
}

func TestQuestionRequested_StampsRequestID(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)

	d.handleQuestionRequested("rpc-q-1", muxQuestionRequested{
		SessionID: d.sessionID,
		Questions: []questionPayload{{
			ID:      "q1",
			Options: []AskUserQuestionOption{{Label: "A"}, {Label: "B"}},
		}},
	})

	select {
	case ev := <-d.events:
		if ev.Kind != agent.EventAgentPermission {
			t.Fatalf("kind = %v, want EventAgentPermission", ev.Kind)
		}
		if ev.Permission.RequestID != "dsh:rpc-q-1" {
			t.Fatalf("RequestID = %q, want dsh:rpc-q-1", ev.Permission.RequestID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for permission event")
	}
}

func TestSendPermissionFor_AnswersTheNamedRequestOnly(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	if err := d.SendPermissionFor("dsh:rpc-b", approvalAllowOnce); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}

	posted := mock.postedEventIDs()
	if len(posted) != 1 || posted[0] != "rpc-b" {
		t.Fatalf("posted eventIds = %v, want [rpc-b]", posted)
	}

	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	if len(d.pendingOrder) != 1 || d.pendingOrder[0] != "rpc-a" {
		t.Fatalf("pendingOrder = %v, want [rpc-a]", d.pendingOrder)
	}
	if _, ok := d.pendingApprovals["rpc-b"]; ok {
		t.Fatal("rpc-b is still pending after it was answered")
	}
}

func TestSendPermissionFor_UnknownKeyIsAMiss(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	err := d.SendPermissionFor("dsh:rpc-missing", approvalAllowOnce)
	if err != agent.ErrNoPendingRequest {
		t.Fatalf("err = %v, want ErrNoPendingRequest", err)
	}
	if posted := mock.postedEventIDs(); len(posted) != 0 {
		t.Fatalf("posted eventIds = %v, want none", posted)
	}
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	if len(d.pendingOrder) != 2 {
		t.Fatalf("pendingOrder = %v, want both entries untouched", d.pendingOrder)
	}
}

func TestSendPermissionFor_FailingRPCKeepsTheEntry(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	host.ResetHostClientIDForTest()
	if err := d.SendPermissionFor("dsh:rpc-b", approvalAllowOnce); err == nil {
		t.Fatal("SendPermissionFor should fail when clientId is empty")
	}

	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	if _, ok := d.pendingApprovals["rpc-b"]; !ok {
		t.Fatal("rpc-b was dropped after a failed answer")
	}
	if len(d.pendingOrder) != 2 {
		t.Fatalf("pendingOrder = %v, want both entries", d.pendingOrder)
	}
}

func TestPendingRequests_ReportsTheQueue(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	pending := d.PendingRequests()
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2", len(pending))
	}
	if pending[0].ID != "dsh:rpc-a" || pending[1].ID != "dsh:rpc-b" {
		t.Fatalf("pending ids = %q / %q, want rpc-a / rpc-b", pending[0].ID, pending[1].ID)
	}
	if pending[0].Kind != agent.PermissionKindApproval {
		t.Errorf("kind = %q, want %q", pending[0].Kind, agent.PermissionKindApproval)
	}
	if pending[0].Tool != "Bash" {
		t.Errorf("tool = %q, want Bash", pending[0].Tool)
	}
	if pending[0].Action != "run rpc-a" {
		t.Errorf("action = %q, want 'run rpc-a'", pending[0].Action)
	}
	if pending[0].Since.IsZero() {
		t.Error("since = zero, want the queue time")
	}
	if pending[0].Since.After(time.Now()) {
		t.Error("since is in the future")
	}
}

func TestStop_DropsPendingRequestsWithoutAnsweringTheHost(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if mock.cancelCount() == 0 {
		t.Fatal("session.cancel was not called")
	}
	if posted := mock.postedEventIDs(); len(posted) != 0 {
		t.Fatalf("posted eventIds = %v, want none (a dropped request is not answered)", posted)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0", len(pending))
	}
}

func TestClose_DropsPendingRequestsWithoutAnsweringTheHost(t *testing.T) {
	mock := newHandshakeMock(t)
	mock.installGlobal(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := newDriver(ctx, NewStarter("dsh"), agent.StartConfig{Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("newDriver: %v", err)
	}

	// Drain the startup Ready so the queue starts clean.
	select {
	case <-d.events:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out draining startup EventAgentReady")
	}

	queueTwoApprovals(t, d)

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if posted := mock.waterfallCount.Load(); posted != 0 {
		t.Fatalf("waterfall results = %d, want none", posted)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0", len(pending))
	}
}

func TestReset_DropsPendingRequests(t *testing.T) {
	mock := newHandshakeMock(t)
	mock.installGlobal(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := newDriver(ctx, NewStarter("dsh"), agent.StartConfig{Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("newDriver: %v", err)
	}
	defer d.Close()

	// Drain the startup Ready so the queue starts clean.
	select {
	case <-d.events:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out draining startup EventAgentReady")
	}

	d.handleApprovalRequested("rpc-reset-1", muxApprovalRequested{
		SessionID:  d.sessionID,
		ApprovalID: "appr-reset-1",
		ToolName:   "Bash",
		Reason:     "before /new",
	})
	select {
	case <-d.events:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approval event")
	}
	if pending := d.PendingRequests(); len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}

	if err := d.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0 after /new", len(pending))
	}
}

func TestTurnEndAbort_DropsPendingRequests(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	env, _ := decodeMuxEvent(t, makeMuxEvent(t, "turn/end", `{"turn":1,"stopReason":"abort"}`))
	d.dispatcher.dispatch(env, nil)

	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0 after an aborted turn", len(pending))
	}
	if posted := mock.postedEventIDs(); len(posted) != 0 {
		t.Fatalf("posted eventIds = %v, want none", posted)
	}
}

func TestTurnEndNormal_KeepsPendingRequests(t *testing.T) {
	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	env, _ := decodeMuxEvent(t, makeMuxEvent(t, "turn/end", `{"turn":1,"stopReason":"stop"}`))
	d.dispatcher.dispatch(env, nil)

	if pending := d.PendingRequests(); len(pending) != 2 {
		t.Fatalf("pending = %d, want 2 (a finished turn keeps its requests)", len(pending))
	}
}

// TestPendingLogs_MissAndDropAreWarn — the two paths an operator
// has to see in the log: a click that hit no request, and the
// cleanup that dropped the requests.
func TestPendingLogs_MissAndDropAreWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	mock := newPendingMock(t)
	d := newPendingDriver(t, mock)
	queueTwoApprovals(t, d)

	if err := d.SendPermissionFor("dsh:rpc-missing", approvalAllowOnce); err != agent.ErrNoPendingRequest {
		t.Fatalf("err = %v, want ErrNoPendingRequest", err)
	}
	if !strings.Contains(buf.String(), "no pending request for id") {
		t.Errorf("logs = %q, want the miss logged", buf.String())
	}

	buf.Reset()
	d.clearPending("test")
	if !strings.Contains(buf.String(), "dropped pending requests") {
		t.Errorf("logs = %q, want the drop logged", buf.String())
	}
}
