package codex

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

// frameCapConn serves a canned read side; the bridge's own writes
// land nowhere.
type frameCapConn struct{ io.Reader }

func (frameCapConn) Write(p []byte) (int, error) { return len(p), nil }

// TestReadPump_DispatchesFrameOverTenMiB pins the read cap: a frame
// past the old 10 MiB ceiling still reaches its waiter instead of
// tearing the session down with ErrFrameTooLarge.
func TestReadPump_DispatchesFrameOverTenMiB(t *testing.T) {
	if MaxFrameSize != 32*1024*1024 {
		t.Fatalf("MaxFrameSize = %d, want %d", MaxFrameSize, 32*1024*1024)
	}

	blob := strings.Repeat("a", 12*1024*1024)
	frame := `{"jsonrpc":"2.0","id":1,"result":{"blob":"` + blob + `"}}` + "\n"

	client := newRPCClient(frameCapConn{Reader: strings.NewReader(frame)},
		func(string, json.RawMessage, json.RawMessage) {},
		func(string, json.RawMessage) {})

	var wireErr error
	go client.readPump(context.Background(), func(err error) { wireErr = err })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var got struct {
		Blob string `json:"blob"`
	}
	if err := client.request(ctx, "thread/start", nil, &got); err != nil {
		t.Fatalf("request() = %v (wireErr=%v), want nil", err, wireErr)
	}
	if len(got.Blob) != len(blob) {
		t.Errorf("blob length = %d, want %d", len(got.Blob), len(blob))
	}
}
