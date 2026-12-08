package acp

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// capTransport serves a canned read side and records Close, so a test
// can tell whether readPump tore the transport down.
type capTransport struct {
	rd     io.Reader
	closed atomic.Bool
}

func (t *capTransport) Read(p []byte) (int, error)  { return t.rd.Read(p) }
func (t *capTransport) Write(p []byte) (int, error) { return len(p), nil }
func (t *capTransport) Close() error                { t.closed.Store(true); return nil }
func (t *capTransport) PID() int                    { return 0 }
func (t *capTransport) Signal(os.Signal) error      { return nil }

// endlessLine yields remaining bytes of filler with no newline, so a
// bufio.Scanner reading it runs into its token cap instead of EOF.
type endlessLine struct{ remaining int }

func (r *endlessLine) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.remaining -= n
	return n, nil
}

func newCapDriver(t *testing.T, rd io.Reader) (*driver, *capTransport) {
	t.Helper()
	transport := &capTransport{rd: rd}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d := &driver{
		transport: transport,
		rpc:       newRPCClient(transport),
		ctx:       ctx,
		cancel:    cancel,
		events:    make(chan agent.AgentEvent, eventBufferSize),
	}
	go d.readPump()
	return d, transport
}

func TestReadPump_DispatchesFrameOverOneMiB(t *testing.T) {
	blob := strings.Repeat("a", 2*1024*1024)
	frame := `{"jsonrpc":"2.0","id":1,"result":{"blob":"` + blob + `"}}` + "\n"

	d, _ := newCapDriver(t, strings.NewReader(frame))

	result, err := d.rpc.request(context.Background(), "session/prompt", nil)
	if err != nil {
		t.Fatalf("request() = %v, want nil", err)
	}
	var got struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(got.Blob) != len(blob) {
		t.Errorf("blob length = %d, want %d", len(got.Blob), len(blob))
	}

	for ev := range d.events {
		if ev.Kind == agent.EventAgentError {
			t.Errorf("EventAgentError = %v, want none", ev.Err)
		}
	}
}

func TestReadPump_OversizedFrameEmitsTerminalEventsThenClosesTransport(t *testing.T) {
	d, transport := newCapDriver(t, &endlessLine{remaining: maxFrameSize + 1})

	var kinds []agent.EventKind
	deadline := time.After(30 * time.Second)
	for closed := false; !closed; {
		select {
		case ev, ok := <-d.events:
			if !ok {
				closed = true
				break
			}
			kinds = append(kinds, ev.Kind)
		case <-deadline:
			t.Fatal("events channel never closed")
		}
	}

	if len(kinds) != 2 || kinds[0] != agent.EventAgentError || kinds[1] != agent.EventAgentDone {
		t.Fatalf("events = %v, want [EventAgentError EventAgentDone]", kinds)
	}
	if !transport.closed.Load() {
		t.Error("transport not closed after the read failure")
	}
}
