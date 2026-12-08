package claudecode

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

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

func TestPumpStream_TranslatesLineOverOneMiB(t *testing.T) {
	text := strings.Repeat("a", 2*1024*1024)
	line := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` +
		text + `"}]}}` + "\n"

	events := make(chan agent.AgentEvent, 8)
	if err := pumpStream(strings.NewReader(line), events, nil, nil, nil,
		"claude", "/tmp", "main", nil); err != nil {
		t.Fatalf("pumpStream() = %v, want nil", err)
	}
	close(events)

	var got []agent.AgentEvent
	for ev := range events {
		got = append(got, ev)
	}
	if len(got) != 1 {
		t.Fatalf("events = %d, want 1 (%v)", len(got), got)
	}
	if got[0].Kind != agent.EventAgentText {
		t.Fatalf("kind = %v, want EventAgentText", got[0].Kind)
	}
	if got[0].Text != text {
		t.Errorf("text length = %d, want %d", len(got[0].Text), len(text))
	}
}

func TestPumpStream_OversizedLineReportsOnePlainError(t *testing.T) {
	events := make(chan agent.AgentEvent, 8)
	err := pumpStream(&endlessLine{remaining: maxStreamLineBytes + 1}, events,
		nil, nil, nil, "claude", "/tmp", "main", nil)
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("pumpStream() = %v, want bufio.ErrTooLong", err)
	}
	close(events)

	var got []agent.AgentEvent
	for ev := range events {
		got = append(got, ev)
	}
	if len(got) != 1 {
		t.Fatalf("events = %d, want 1 (%v)", len(got), got)
	}
	if got[0].Kind != agent.EventAgentError {
		t.Fatalf("kind = %v, want EventAgentError", got[0].Kind)
	}
	if !strings.HasPrefix(got[0].Err.Error(), "claudecode stream: ") {
		t.Errorf("Err = %q, want the claudecode stream wrapper", got[0].Err)
	}
	if got[0].Diagnostic != nil {
		t.Errorf("Diagnostic = %+v, want nil", got[0].Diagnostic)
	}
}

func TestDrainStderr_ForwardsLineOverSixtyFourKiB(t *testing.T) {
	line := strings.Repeat("x", 128*1024)
	lines := make(chan string, 1)
	sink := agent.NewStderrRingBuffer(agent.StderrTailBytes)

	if err := drainStderr(strings.NewReader(line+"\n"), nil, lines, sink,
		isFatalStderr, func(string) {}); err != nil {
		t.Fatalf("drainStderr() = %v, want nil", err)
	}

	got, ok := <-lines
	if !ok {
		t.Fatal("lines channel closed without the line")
	}
	if got != line {
		t.Errorf("forwarded line length = %d, want %d", len(got), len(line))
	}
	// The sink is a ring buffer: it keeps the tail of what it saw.
	if tail := sink.String(); !strings.HasSuffix(tail, line[len(line)-64:]+"\n") {
		t.Errorf("sink tail = %q, want the end of the line", tail)
	}
}

func TestDrainStderr_OversizedLineReturnsReadError(t *testing.T) {
	err := drainStderr(&endlessLine{remaining: maxStderrLineBytes + 1}, nil, nil, nil,
		isFatalStderr, func(string) {})
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("drainStderr() = %v, want bufio.ErrTooLong", err)
	}
}
