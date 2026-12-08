//go:build !windows

package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agent/procutil"
)

// oversizeLineScript writes one stdout line past the bridge's read cap
// and then stays alive, so the child wedges on a pipe nobody reads
// unless the bridge terminates it. The bridge's DefaultArgs land in
// the script's positional parameters and are ignored.
const oversizeLineScript = `#!/bin/sh
dd if=/dev/zero bs=1048576 count=33 2>/dev/null
exec sleep 600
`

func TestOversizedStdoutLine_TerminatesChildAndClosesEvents(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "oversize-mock.sh")
	if err := os.WriteFile(script, []byte(oversizeLineScript), 0o700); err != nil {
		t.Fatalf("write mock script: %v", err)
	}

	a := NewStarter("mock-oversize", script, nil)
	sess, err := a.Start(context.Background(), agent.StartConfig{
		Workspace:      dir,
		PermissionMode: PermissionBypass,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	pid := sess.PID()
	if pid <= 0 {
		t.Fatalf("PID = %d, want > 0", pid)
	}

	var errors []agent.AgentEvent
	deadline := time.After(30 * time.Second)
	closed := false
	for !closed {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				closed = true
				break
			}
			if ev.Kind == agent.EventAgentError {
				errors = append(errors, ev)
			}
		case <-deadline:
			t.Fatal("events channel never closed — the wedged child was not terminated")
		}
	}

	if len(errors) != 1 {
		t.Fatalf("EventAgentError count = %d, want 1 (%v)", len(errors), errors)
	}
	if !strings.HasPrefix(errors[0].Err.Error(), "claudecode stream: ") {
		t.Errorf("Err = %q, want the claudecode stream wrapper", errors[0].Err)
	}
	if errors[0].Diagnostic != nil {
		t.Errorf("Diagnostic = %+v, want nil (the read failure ends the turn, not the bridge)", errors[0].Diagnostic)
	}
	if err := procutil.AlivePID(pid); err == nil {
		t.Errorf("child pid %d still alive after the events channel closed", pid)
	}
}
