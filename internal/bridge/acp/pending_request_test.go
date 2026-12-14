// Tests for the pending-request queue: the key each entry carries,
// answering by key, the four points that drop the queue, and the
// pending list the chat layer polls.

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
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// bufferTransport collects everything the bridge writes and never
// answers anything.
type bufferTransport struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *bufferTransport) Read([]byte) (int, error) { return 0, io.EOF }
func (t *bufferTransport) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.Write(p)
}
func (t *bufferTransport) Close() error           { return nil }
func (t *bufferTransport) PID() int               { return 1 }
func (t *bufferTransport) Signal(os.Signal) error { return nil }

func (t *bufferTransport) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

// newPendingDriver is a driver with no transport: enough for the
// queue, which never touches the wire unless an answer is written.
func newPendingDriver(out io.Writer) *driver {
	return &driver{
		ctx:    context.Background(),
		events: make(chan agent.AgentEvent, 8),
		rpc:    newRPCClient(out),
	}
}

// queuePermission feeds one session/request_permission with the given
// raw JSON-RPC id through the bridge's own inbound path.
func queuePermission(t *testing.T, d *driver, id string) agent.AgentEvent {
	t.Helper()
	msg := rpcMessage{
		JSONRPC: jsonRPCVersion,
		Method:  "session/request_permission",
		Params:  json.RawMessage(`{"action":"run ls","toolCall":{"title":"Bash"},"options":[{"optionId":"allow_once","name":"Allow once"}]}`),
	}
	if id != "" {
		msg.ID = json.RawMessage(id)
	}
	d.handleMethod(msg)
	return receiveEvent(t, d.events)
}

// TestPermissionEventsCarryTheRequestKey pins R1: every card knows
// which request it was raised for, and a request without a JSON-RPC
// id has no key.
func TestPermissionEventsCarryTheRequestKey(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	d.SetMethodHandler(func(method string, _ json.RawMessage, _ func(json.RawMessage, any, error) bool) bool {
		if method != "elicitation/create" {
			return false
		}
		return d.View().AskUser(&agent.AgentPermissionRequest{
			Tool:    "AskUserQuestion",
			Kind:    agent.PermissionKindQuestion,
			Options: []string{"Yes", "No"},
		}, func(string) (any, error) { return map[string]any{"action": "accept"}, nil })
	})

	d.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "elicitation/create",
		Params:  json.RawMessage(`{}`),
	})
	ev := receiveEvent(t, d.events)
	if ev.Permission == nil || ev.Permission.RequestID != "acp:7" {
		t.Fatalf("elicitation RequestID = %q, want acp:7", ev.Permission.RequestID)
	}

	if ev := queuePermission(t, d, `8`); ev.Permission.RequestID != "acp:8" {
		t.Fatalf("permission RequestID = %q, want acp:8", ev.Permission.RequestID)
	}

	if ev := queuePermission(t, d, ""); ev.Permission.RequestID != "" {
		t.Fatalf("legacy RequestID = %q, want empty", ev.Permission.RequestID)
	}
}

// TestPendingRequestsCarryThePayload pins R1: the pending list
// carries the questions and the options the request was raised with,
// so a caller that never saw the card can rebuild it.
func TestPendingRequestsCarryThePayload(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	d.SetMethodHandler(func(method string, _ json.RawMessage, _ func(json.RawMessage, any, error) bool) bool {
		if method != "elicitation/create" {
			return false
		}
		return d.View().AskUser(&agent.AgentPermissionRequest{
			Tool:    "AskUserQuestion",
			Kind:    agent.PermissionKindQuestion,
			Options: []string{"Yes", "No"},
			Questions: []agent.AgentPermissionQuestion{
				{ID: "q1", Question: "Which one?", Options: []string{"Yes", "No"}},
			},
		}, func(string) (any, error) { return map[string]any{"action": "accept"}, nil })
	})
	d.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "elicitation/create",
		Params:  json.RawMessage(`{}`),
	})
	receiveEvent(t, d.events)

	pending := d.PendingRequests()
	if len(pending) != 1 {
		t.Fatalf("pending = %+v, want one entry", pending)
	}
	if pending[0].Request == nil {
		t.Fatal("the pending request carries no payload")
	}
	if pending[0].Request.ResponseCh != nil {
		t.Error("the payload keeps the channel the answer comes back on")
	}
	if !reflect.DeepEqual(pending[0].Request.Options, []string{"Yes", "No"}) {
		t.Errorf("payload options = %v, want the offered options", pending[0].Request.Options)
	}
	if len(pending[0].Request.Questions) != 1 || pending[0].Request.Questions[0].Question != "Which one?" {
		t.Errorf("payload questions = %+v, want the asked question", pending[0].Request.Questions)
	}
	if pending[0].Request.RequestID != "acp:7" {
		t.Errorf("payload request id = %q, want acp:7", pending[0].Request.RequestID)
	}
}

// TestPendingRequestsCarryTheApprovalPayload pins R1 for the
// approval path: the tool and the options the agent offered are
// part of the payload too.
func TestPendingRequestsCarryTheApprovalPayload(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	queuePermission(t, d, `0`)

	pending := d.PendingRequests()
	if len(pending) != 1 || pending[0].Request == nil {
		t.Fatalf("pending = %+v, want one entry with a payload", pending)
	}
	if pending[0].Request.ResponseCh != nil {
		t.Error("the payload keeps the channel the answer comes back on")
	}
	if pending[0].Request.Tool != "Bash" {
		t.Errorf("payload tool = %q, want Bash", pending[0].Request.Tool)
	}
	if !reflect.DeepEqual(pending[0].Request.Options, []string{"Allow once"}) {
		t.Errorf("payload options = %v, want the offered options", pending[0].Request.Options)
	}
	if !reflect.DeepEqual(pending[0].Request.OptionIDs, []string{"allow_once"}) {
		t.Errorf("payload option ids = %v, want the option ids", pending[0].Request.OptionIDs)
	}
}

// TestSendPermissionFor_EmptyAnswerDeclines pins R6: an empty answer
// means nobody answered, so a request that carries a decline encoder
// is declined and one that does not is voided. Neither is answered
// with one of the request's own options.
func TestSendPermissionFor_EmptyAnswerDeclines(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	d.SetMethodHandler(func(method string, _ json.RawMessage, _ func(json.RawMessage, any, error) bool) bool {
		if method != "elicitation/create" {
			return false
		}
		return d.View().AskUser(&agent.AgentPermissionRequest{
			Tool:    "AskUserQuestion",
			Kind:    agent.PermissionKindQuestion,
			Options: []string{"Yes", "No"},
			Decline: func() (any, error) {
				return map[string]any{"action": "decline"}, nil
			},
		}, func(string) (any, error) { return map[string]any{"action": "accept"}, nil })
	})
	d.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "elicitation/create",
		Params:  json.RawMessage(`{}`),
	})
	receiveEvent(t, d.events)
	output.Reset()

	if err := d.SendPermissionFor("acp:7", ""); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	got := output.String()
	if !strings.Contains(got, `"decline"`) {
		t.Fatalf("response = %s, want the decline", got)
	}
	if strings.Contains(got, "Yes") || strings.Contains(got, "No") {
		t.Fatalf("response = %s, want no option", got)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want the request answered", pending)
	}
}

// TestSendPermissionFor_EmptyAnswerCancelsAnApproval pins R6 for an
// approval: a request nobody answered is cancelled with ACP's own
// outcome shape, not answered with one of its options.
func TestSendPermissionFor_EmptyAnswerCancelsAnApproval(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	queuePermission(t, d, `0`)
	output.Reset()

	if err := d.SendPermissionFor("acp:0", ""); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	got := output.String()
	if !strings.Contains(got, `"cancelled"`) {
		t.Fatalf("response = %s, want the request cancelled", got)
	}
	if strings.Contains(got, "allow_once") || strings.Contains(got, "selected") {
		t.Fatalf("response = %s, want no option", got)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want the request answered", pending)
	}
}

// TestSendPermissionFor_EmptyAnswerVoidsAnUndecodableRequest pins the
// last resort: a request that carries no decline encoder is voided
// with a JSON-RPC error rather than answered with a wrong option.
func TestSendPermissionFor_EmptyAnswerVoidsAnUndecodableRequest(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	d.SetMethodHandler(func(method string, _ json.RawMessage, _ func(json.RawMessage, any, error) bool) bool {
		if method != "vendor/ask" {
			return false
		}
		return d.View().AskUser(&agent.AgentPermissionRequest{
			Tool:    "AskUserQuestion",
			Kind:    agent.PermissionKindQuestion,
			Options: []string{"Yes", "No"},
		}, func(string) (any, error) { return map[string]any{"action": "accept"}, nil })
	})
	d.handleMethod(rpcMessage{
		JSONRPC: jsonRPCVersion,
		ID:      json.RawMessage(`7`),
		Method:  "vendor/ask",
		Params:  json.RawMessage(`{}`),
	})
	receiveEvent(t, d.events)
	output.Reset()

	if err := d.SendPermissionFor("acp:7", ""); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	got := output.String()
	if !strings.Contains(got, `"error"`) {
		t.Fatalf("response = %s, want the request voided", got)
	}
	if strings.Contains(got, "Yes") || strings.Contains(got, "No") {
		t.Fatalf("response = %s, want no option", got)
	}
}

// TestSendPermissionFor_AnswersTheRequestedEntry pins R3: the answer
// goes to the request the card was raised for and the others keep
// their place.
func TestSendPermissionFor_AnswersTheRequestedEntry(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	queuePermission(t, d, `0`)
	queuePermission(t, d, `1`)
	output.Reset()

	if err := d.SendPermissionFor("acp:1", "allow_once"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	got := output.String()
	if !strings.Contains(got, `"id":1`) || strings.Contains(got, `"id":0`) {
		t.Fatalf("response = %s, want an answer to id 1 only", got)
	}
	pending := d.PendingRequests()
	if len(pending) != 1 || pending[0].ID != "acp:0" {
		t.Fatalf("pending = %+v, want acp:0 alone", pending)
	}
}

// TestSendPermissionFor_UnknownKeyWritesNothing pins R3's miss
// contract: an answer for a request that is gone changes nothing and
// is reported.
func TestSendPermissionFor_UnknownKeyWritesNothing(t *testing.T) {
	var output bytes.Buffer
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	d := newPendingDriver(&output)
	queuePermission(t, d, `0`)
	queuePermission(t, d, `1`)
	output.Reset()

	err := d.SendPermissionFor("acp:9", "allow_once")
	if !errors.Is(err, agent.ErrNoPendingRequest) {
		t.Fatalf("SendPermissionFor = %v, want agent.ErrNoPendingRequest", err)
	}
	if output.Len() != 0 {
		t.Fatalf("response = %s, want no frame", output.String())
	}
	if pending := d.PendingRequests(); len(pending) != 2 {
		t.Fatalf("pending = %+v, want both entries", pending)
	}
	if !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "acp:9") {
		t.Fatalf("logs = %s, want a warning naming the missing id", logs.String())
	}
}

// TestSendPermissionFor_EmptyQueue — a click with nothing pending is
// a miss, not a FIFO answer.
func TestSendPermissionFor_EmptyQueue(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	if err := d.SendPermissionFor("acp:1", "allow_once"); !errors.Is(err, agent.ErrNoPendingRequest) {
		t.Fatalf("SendPermissionFor = %v, want agent.ErrNoPendingRequest", err)
	}
	if output.Len() != 0 {
		t.Fatalf("response = %s, want no frame", output.String())
	}
}

// TestPendingRequests pins R7: the list carries what the chat layer
// needs to decide a request is stale.
func TestPendingRequests(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	before := time.Now()
	queuePermission(t, d, `0`)
	queuePermission(t, d, `1`)

	pending := d.PendingRequests()
	if len(pending) != 2 {
		t.Fatalf("pending = %+v, want two entries", pending)
	}
	if pending[0].ID != "acp:0" || pending[1].ID != "acp:1" {
		t.Fatalf("pending = %+v, want the queue order", pending)
	}
	if pending[0].Tool != "Bash" || pending[0].Kind != agent.PermissionKindApproval {
		t.Fatalf("pending[0] = %+v, want the tool and the approval kind", pending[0])
	}
	for _, p := range pending {
		if p.Since.IsZero() || p.Since.After(time.Now()) || p.Since.Before(before) {
			t.Fatalf("Since = %v, want the enqueue moment", p.Since)
		}
	}
}

// TestClearPermissionsOnStop pins the /stop half of R6: the queue is
// dropped and no answer is written for what was dropped.
func TestClearPermissionsOnStop(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	transport := &bufferTransport{}
	d := &driver{
		transport:            transport,
		rpc:                  newRPCClient(transport),
		ctx:                  context.Background(),
		events:               make(chan agent.AgentEvent, 8),
		sessionID:            "session-1",
		cancelAsNotification: true,
	}
	queuePermission(t, d, `0`)
	queuePermission(t, d, `1`)

	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want none", pending)
	}
	if written := transport.String(); strings.Contains(written, `"result"`) {
		t.Fatalf("transport = %s, want no answer frame", written)
	}
	if !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "acp:1") {
		t.Fatalf("logs = %s, want a warning naming the dropped requests", logs.String())
	}
}

// TestClearPermissionsOnNew pins the /new half of R6.
func TestClearPermissionsOnNew(t *testing.T) {
	client, server := net.Pipe()
	transport := &mockTransport{Conn: client, pid: 42}
	defer server.Close()

	serverReader := bufio.NewReader(server)
	extra := make(chan string, 1)
	go func() {
		req := readRPCForTest(t, serverReader)
		writeRPCForTest(t, server, rpcMessage{
			JSONRPC: jsonRPCVersion,
			ID:      req.ID,
			Result:  json.RawMessage(`{"sessionId":"session-2"}`),
		})
		line, err := serverReader.ReadString('\n')
		if err == nil {
			extra <- line
		}
	}()

	d := newAgentForTest(transport, "mcode", "/tmp/ws")
	defer d.Close()
	queuePermission(t, d, `0`)
	queuePermission(t, d, `1`)

	if err := d.New(context.Background()); err != nil {
		t.Fatalf("New: %v", err)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want none", pending)
	}
	select {
	case line := <-extra:
		t.Fatalf("transport received %s, want no frame after session/new", line)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestClearPermissionsOnClose pins the Close half of R6.
func TestClearPermissionsOnClose(t *testing.T) {
	transport := &bufferTransport{}
	d := &driver{
		transport: transport,
		rpc:       newRPCClient(transport),
		ctx:       context.Background(),
		events:    make(chan agent.AgentEvent, 8),
	}
	queuePermission(t, d, `0`)
	queuePermission(t, d, `1`)

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want none", pending)
	}
	if written := transport.String(); written != "" {
		t.Fatalf("transport = %s, want no frame", written)
	}
}

// TestClearPermissionsOnCancelledPrompt pins the cancelled-turn half
// of R6.
func TestClearPermissionsOnCancelledPrompt(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	queuePermission(t, d, `0`)
	queuePermission(t, d, `1`)

	d.translatePromptResponse(json.RawMessage(`{"stopReason":"cancelled"}`))
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want none", pending)
	}
	if output.Len() != 0 {
		t.Fatalf("response = %s, want no frame", output.String())
	}
}

// TestNormalTurnEndKeepsTheQueue — a questionnaire can outlive the
// turn that raised it, so a settled prompt must not drop it.
func TestNormalTurnEndKeepsTheQueue(t *testing.T) {
	var output bytes.Buffer
	d := newPendingDriver(&output)
	queuePermission(t, d, `0`)

	d.translatePromptResponse(json.RawMessage(`{"stopReason":"end_turn"}`))
	if pending := d.PendingRequests(); len(pending) != 1 {
		t.Fatalf("pending = %+v, want the request to survive", pending)
	}
}

// failingTransport refuses every write, as a wedged transport does.
type failingTransport struct{ bufferTransport }

func (t *failingTransport) Write([]byte) (int, error) { return 0, errors.New("transport wedged") }

// TestStop_FailedCancelKeepsTheQueue — a cancel that never lands
// leaves the turn, and the requests it raised, still live: the
// clicks for them must keep answering their own request.
func TestStop_FailedCancelKeepsTheQueue(t *testing.T) {
	transport := &failingTransport{}
	d := &driver{
		transport:            transport,
		rpc:                  newRPCClient(transport),
		ctx:                  context.Background(),
		events:               make(chan agent.AgentEvent, 8),
		sessionID:            "session-1",
		cancelAsNotification: true,
	}
	queuePermission(t, d, `0`)

	if err := d.Stop(context.Background()); err == nil {
		t.Fatal("Stop() = nil, want the failed cancel")
	}
	if pending := d.PendingRequests(); len(pending) != 1 {
		t.Fatalf("pending = %+v, want the request to survive a cancel that never landed", pending)
	}
}
