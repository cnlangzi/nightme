package pi

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

// TestReadPump_DispatchesFrameOverFourMiB pins the read cap: a frame
// past the old 4 MiB ceiling still reaches its waiter instead of
// tearing the session down with ErrFrameTooLarge.
func TestReadPump_DispatchesFrameOverFourMiB(t *testing.T) {
	if MaxFrameSize != 32*1024*1024 {
		t.Fatalf("MaxFrameSize = %d, want %d", MaxFrameSize, 32*1024*1024)
	}

	blob := strings.Repeat("a", 5*1024*1024)
	frame := `{"type":"response","id":"boot","command":"get_state","success":true,"data":{"blob":"` +
		blob + `"}}` + "\n"

	d := &driver{
		rpc:        newRPCClient(nopCloser{Writer: io.Discard}),
		stdoutR:    io.NopCloser(strings.NewReader(frame)),
		events:     make(chan agent.AgentEvent, eventsBufferSize),
		closed:     make(chan struct{}),
		exitDone:   make(chan struct{}),
		translator: newTranslator("pi", "/tmp", "main"),
		logger:     slog.Default(),
	}
	waiter := d.rpc.expectResponse("boot")

	d.readPump()

	select {
	case env, ok := <-waiter:
		if !ok {
			t.Fatal("waiter closed without a response")
		}
		if !env.Success || env.Command != "get_state" {
			t.Errorf("response = %+v, want a successful get_state", env)
		}
		if len(env.Data) <= 4*1024*1024 {
			t.Errorf("response data = %d bytes, want the whole >4 MiB payload", len(env.Data))
		}
	default:
		t.Fatal("frame was not dispatched")
	}

	select {
	case ev := <-d.events:
		t.Errorf("event = %v (%v), want none", ev.Kind, ev.Err)
	default:
	}
}
