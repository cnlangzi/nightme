// Package chatsession — delivery backoff and bridge replacement.
//
// A bridge that rejects every prompt is replaced, and the delivery
// backs off while the failure lasts. The retry happens on its own:
// the user does not have to send anything.
package chatsession

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
)

// fakeBridge is a bridge whose prompt delivery fails on demand. Its
// events channel closes when the bridge is closed, so the readpump
// sees the death the way it sees a real one.
type fakeBridge struct {
	mu     sync.Mutex
	events chan agent.AgentEvent
	fail   bool
	closed bool
	sent   []string
}

func newFakeBridge(fail bool) *fakeBridge {
	return &fakeBridge{events: make(chan agent.AgentEvent, 8), fail: fail}
}

// live wraps the bridge in the shared agent.Agent.
func (b *fakeBridge) live() *agent.Agent {
	return agent.NewAgent(
		agent.NewInfo("pi", agent.ModePTY, "pi", nil, nil),
		0, b.events, &fakeBridgeDriver{inner: b})
}

func (b *fakeBridge) SendBlocks(_ context.Context, blocks []agent.ContentBlock) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errors.New("fake: closed")
	}
	b.sent = append(b.sent, blockText(blocks))
	if b.fail {
		return errors.New("bridge/acp: session/prompt: boom")
	}
	return nil
}

func (b *fakeBridge) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.events)
	}
	return nil
}

// sentTexts returns the text of every delivery the bridge received.
func (b *fakeBridge) sentTexts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.sent...)
}

// fakeBridgeDriver forwards the driver calls to the bridge.
type fakeBridgeDriver struct{ inner *fakeBridge }

func (d *fakeBridgeDriver) SendBlocks(ctx context.Context, b []agent.ContentBlock) error {
	return d.inner.SendBlocks(ctx, b)
}
func (d *fakeBridgeDriver) SendPermission(string) error { return nil }
func (d *fakeBridgeDriver) Reset(context.Context) error { return nil }
func (d *fakeBridgeDriver) Close() error                { return d.inner.Close() }
func (d *fakeBridgeDriver) Stop(context.Context) error  { return nil }
func (d *fakeBridgeDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}
func (d *fakeBridgeDriver) Ping(context.Context) error { return nil }

// replacingSpawner hands out failing bridges while it has any left,
// healthy bridges after that.
type replacingSpawner struct {
	mu       sync.Mutex
	failures int
	bridges  []*fakeBridge
}

func (s *replacingSpawner) Spawn(_ context.Context, _, _ string, _ []string, _ string) (*agent.Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := s.failures > 0
	if fail {
		s.failures--
	}
	b := newFakeBridge(fail)
	s.bridges = append(s.bridges, b)
	return b.live(), nil
}

// count returns how many bridges the spawner handed out.
func (s *replacingSpawner) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bridges)
}

// bridge returns the n-th bridge the spawner handed out.
func (s *replacingSpawner) bridge(n int) *fakeBridge {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 0 || n >= len(s.bridges) {
		return nil
	}
	return s.bridges[n]
}

// backoffChat wires a chat whose first bridges reject every prompt.
//
// The bridge has no child process (the PID stays 0), so the respawn
// has no orphan to reap.
func backoffChat(t *testing.T, failures int) (*ChatSession, *AgentSession, *replacingSpawner) {
	t.Helper()
	cs := newChatSessionForTest("cs_backoff")
	spawner := &replacingSpawner{failures: failures}
	cs.WithSpawner(spawner)

	as := NewAgentSession(newAgentSessionID(), cs.ID, "pi", "/tmp", nil)
	cs.mu.Lock()
	cs.pool[agentCwdKey{Agent: "pi", Cwd: "/tmp"}] = as
	cs.selectedAS = as
	cs.mu.Unlock()

	as.Activate(cs.Context())
	as.SetSpawner(spawner)
	// The production backoff waits a second; the test does not need
	// to wait that long.
	agentstest.SetRetryBaseDelay(as, 20*time.Millisecond)
	if err := as.Spawn(context.Background(), spawner); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	cs.attachAllPendingSubscriptions()
	t.Cleanup(as.Shutdown)
	return cs, as, spawner
}

// TestTryFlush_SkipsWhileTheBackoffRuns — a failed delivery holds the
// next one back, and the skip says so.
func TestTryFlush_SkipsWhileTheBackoffRuns(t *testing.T) {
	cs, _, spawner := backoffChat(t, 1)

	if err := cs.queue.Push(makeTestMessage(cs,
		[]agent.ContentBlock{{Type: agent.ContentText, Text: "hello"}}, "m_1")); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if err := cs.TryFlush(); err == nil {
		t.Fatal("the delivery was expected to fail")
	}

	if _, reason := cs.drainTarget(); reason != drainReasonBackoff {
		t.Fatalf("the drain reason is %q, want %q", reason, drainReasonBackoff)
	}

	// A drain inside the backoff window reaches nobody.
	bridge := spawner.bridge(0)
	before := len(bridge.sentTexts())
	if err := cs.TryFlush(); err != nil {
		t.Fatalf("TryFlush: %v", err)
	}
	if got := len(bridge.sentTexts()); got != before {
		t.Fatalf("the bridge received %d sends inside the backoff, want %d", got, before)
	}
	// The message is still owed a reply.
	if got := cs.QueueLen(); got != 1 {
		t.Fatalf("the queue holds %d messages, want 1", got)
	}
}

// TestQueueDrainsOntoTheNewBridgeWithoutUserInput — the whole
// recovery: the broken bridge is replaced, the message the user sent
// reaches the new bridge, and the queue is empty again. Nobody sends
// anything in between.
func TestQueueDrainsOntoTheNewBridgeWithoutUserInput(t *testing.T) {
	cs, _, spawner := backoffChat(t, 1)

	var mu sync.Mutex
	var states []agent.MessageState
	cs.MessageStateBus.Subscribe(func(e MessageStateEvent) bool {
		mu.Lock()
		states = append(states, e.State)
		mu.Unlock()
		return false
	})

	if err := cs.QueueUserMessage(makeTestMessage(cs,
		[]agent.ContentBlock{{Type: agent.ContentText, Text: "hello"}}, "m_1")); err != nil {
		t.Fatalf("QueueUserMessage: %v", err)
	}

	if !waitFor(func() bool { return cs.QueueLen() == 0 }, 10*time.Second) {
		t.Fatalf("the queue still holds %d messages, want 0", cs.QueueLen())
	}
	if got := spawner.count(); got < 2 {
		t.Fatalf("the chat handed out %d bridges, want the broken one replaced", got)
	}

	// The message reached the bridge that replaced the broken one.
	last := spawner.bridge(spawner.count() - 1)
	sent := last.sentTexts()
	if len(sent) == 0 || !strings.Contains(sent[0], "hello") {
		t.Fatalf("the new bridge received %v, want the queued message", sent)
	}

	// The message was never dropped: the replacement holds it, it
	// does not lose it.
	mu.Lock()
	defer mu.Unlock()
	for _, s := range states {
		if s == agent.MessageDropped {
			t.Fatalf("the message was dropped while the bridge was replaced: %v", states)
		}
	}
}

// failingSpawner refuses to hand out a bridge: the session cannot
// come back.
type failingSpawner struct{}

func (failingSpawner) Spawn(context.Context, string, string, []string, string) (*agent.Agent, error) {
	return nil, errors.New("spawn: no bridge")
}

// TestRespawnFailure_NotifiesTheUser — a bridge that cannot be
// replaced is the end of the road: the user is told, once.
func TestRespawnFailure_NotifiesTheUser(t *testing.T) {
	cs := newChatSessionForTest("cs_respawn_fail")
	spawner := failingSpawner{}
	cs.WithSpawner(spawner)

	as := NewAgentSession(newAgentSessionID(), cs.ID, "pi", "/tmp", nil)
	cs.mu.Lock()
	cs.pool[agentCwdKey{Agent: "pi", Cwd: "/tmp"}] = as
	cs.selectedAS = as
	cs.mu.Unlock()

	as.Activate(cs.Context())
	as.SetSpawner(spawner)
	agentstest.SetHandle(as, newFakeBridge(false).live())
	agentstest.SetStatus(as, StatusRunning)
	agentstest.StartReadPump(as)
	cs.attachAllPendingSubscriptions()
	t.Cleanup(as.Shutdown)

	notices := make(chan EnrichedEvent, 4)
	as.EventBus.Subscribe(func(e EnrichedEvent) bool {
		if e.Kind == KindAgentEvent && e.AgentEvent != nil &&
			e.AgentEvent.Kind == agent.EventAgentNotice {
			notices <- e
		}
		return false
	})

	// The bridge dies and the session cannot come back.
	if err := as.Handle().Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case <-notices:
	case <-time.After(5 * time.Second):
		t.Fatal("the failed respawn published no notice")
	}
}

// TestDropQueue_ClearsTheBackoff — the queue the backoff was holding
// back is gone, so the backoff goes with it.
func TestDropQueue_ClearsTheBackoff(t *testing.T) {
	cs, as, _ := backoffChat(t, 1)

	if err := cs.queue.Push(makeTestMessage(cs,
		[]agent.ContentBlock{{Type: agent.ContentText, Text: "hello"}}, "m_1")); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if err := cs.TryFlush(); err == nil {
		t.Fatal("the delivery was expected to fail")
	}
	if as.RetryDelay() == 0 {
		t.Fatal("the failed delivery left no backoff")
	}

	if got := cs.DropQueue(); got != 1 {
		t.Fatalf("DropQueue returned %d, want 1", got)
	}
	if got := as.RetryDelay(); got != 0 {
		t.Fatalf("the backoff after the drop is %s, want 0", got)
	}
	if !as.RetryNotBefore().IsZero() {
		t.Fatalf("the retry deadline after the drop is %s, want none", as.RetryNotBefore())
	}
}
