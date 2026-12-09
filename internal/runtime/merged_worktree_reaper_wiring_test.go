package runtime

// Wiring test for the daemon-level merged-worktree reaper: the
// worker is started from the gtw factory the command registry
// built, and it ends when the daemon context does.

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/internal/command/gtw"
)

func TestMergedWorktreeReaper_StartsFromTheGtwFactory(t *testing.T) {
	command.SetDeps(command.Deps{GTWExt: gtw.HandlerDeps{}})
	reg := command.Default()
	if _, ok := reg.FindByName("gtw").(*gtw.Factory); !ok {
		t.Fatalf("the registry's gtw factory is %T, want *gtw.Factory", reg.FindByName("gtw"))
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// A live worker waits for its first delay; stop must end it
	// without waiting for that delay.
	stop := startMergedWorktreeReaper(context.Background(), reg, logger)
	waitStopped(t, stop)
	waitStopped(t, stop)

	// A cancelled daemon context ends the loop on its own.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waitStopped(t, startMergedWorktreeReaper(ctx, reg, logger))
}

func waitStopped(t *testing.T, stop func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the merged-worktree reaper did not stop")
	}
}
