// Tests for the review findings that wait in the chat's queue while
// the bridge behind it is replaced.
//
// A bridge that rejects every prompt is replaced, and the findings
// wait for the bridge that replaces it. Nothing is dropped on the
// way: the queue holds the findings until a bridge takes them.

package review

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
)

// replacingDriver is a bridge that rejects every prompt until the
// test says otherwise. Its events channel closes when the bridge is
// closed, so the readpump sees the death the way it sees a real one.
type replacingDriver struct {
	mu     sync.Mutex
	events chan agent.AgentEvent
	fail   bool
	closed bool
	sent   []agent.ContentBlock
}

func newReplacingDriver(fail bool) *replacingDriver {
	return &replacingDriver{events: make(chan agent.AgentEvent, 8), fail: fail}
}

// live wraps the bridge in the shared agent.Agent.
func (d *replacingDriver) live() *agent.Agent {
	return agent.NewAgent(
		agent.NewInfo("fake", agent.ModeACP, "fake", nil, nil),
		0, d.events, d)
}

func (d *replacingDriver) SendBlocks(_ context.Context, blocks []agent.ContentBlock) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("fake: closed")
	}
	if d.fail {
		return errors.New("bridge: write failed: the agent is gone")
	}
	d.sent = append(d.sent, blocks...)
	return nil
}

func (d *replacingDriver) SendPermission(string) error { return nil }
func (d *replacingDriver) Reset(context.Context) error { return nil }

func (d *replacingDriver) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		d.closed = true
		close(d.events)
	}
	return nil
}

func (d *replacingDriver) Stop(context.Context) error { return agent.ErrNotSupported }

func (d *replacingDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

func (d *replacingDriver) Ping(context.Context) error { return nil }

// blocks returns the blocks the bridge received.
func (d *replacingDriver) blocks() []agent.ContentBlock {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]agent.ContentBlock(nil), d.sent...)
}

// replacementSpawner hands out one bridge that rejects every prompt
// and healthy bridges after that.
type replacementSpawner struct {
	mu       sync.Mutex
	failures int
	drivers  []*replacingDriver
}

func (s *replacementSpawner) Spawn(_ context.Context, _, _ string, _ []string, _ string) (*agent.Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := s.failures > 0
	if fail {
		s.failures--
	}
	d := newReplacingDriver(fail)
	s.drivers = append(s.drivers, d)
	return d.live(), nil
}

// last returns the bridge the spawner handed out last.
func (s *replacementSpawner) last() *replacingDriver {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.drivers) == 0 {
		return nil
	}
	return s.drivers[len(s.drivers)-1]
}

// replacementChat wires a chat whose first bridge rejects every
// prompt and whose replacement works.
func replacementChat(t *testing.T, chatID, agentName string, em messages.Emitter) (*chatsession.ChatSession, *replacementSpawner) {
	t.Helper()
	mgr := chatsession.NewManager()
	cs, err := mgr.GetOrCreate(chatID, agentName)
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := cs.SetSelectedCwd(t.TempDir()); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	cs.WithEmitter(em)
	spawner := &replacementSpawner{}
	cs.WithSpawner(spawner)

	as := chatsession.NewAgentSession("as-"+chatID, cs.ID, agentName, cs.SelectedCwd(), nil)
	agentstest.SetHandle(as, newReplacingDriver(true).live())
	agentstest.SetStatus(as, agentsession.StatusRunning)
	agentstest.StartReadPump(as)
	// The production backoff waits a second; the test does not need
	// to wait that long.
	agentstest.SetRetryBaseDelay(as, 20*time.Millisecond)
	cs.AttachAgentSessionForTest(as)
	cs.SelectedAgentSessionForTest(as)
	cs.AttachPendingSubscriptions()
	return cs, spawner
}

// TestHandle_TheFindingsSurviveTheBridgeReplacement — the findings
// ride the chat's queue as a barrier. The bridge that keeps
// rejecting the prompt is replaced, and the findings are still there
// afterwards: the replacement holds the queue, it does not empty it.
func TestHandle_TheFindingsSurviveTheBridgeReplacement(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-replacement-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-replacement-chat"
	cs, spawner := replacementChat(t, chatID, starter.name, em)

	// The findings are never dropped: the queue keeps them while
	// the bridge is replaced.
	var mu sync.Mutex
	var dropped []string
	cs.MessageStateBus.Subscribe(func(e chatsession.MessageStateEvent) bool {
		if e.State == agent.MessageDropped {
			mu.Lock()
			dropped = append(dropped, e.UserMsgID)
			mu.Unlock()
		}
		return false
	})

	// The agent is busy: the findings wait in the queue.
	as := cs.SelectedAgentSession()
	agentstest.SetCurrentPrompt(as, &agentsession.Prompt{ID: "p_busy", LastMessageID: "u_busy"})
	agentstest.SetIsReady(as, false)

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	waitForQueueLen(t, cs, 1)

	// The busy turn ends: the findings go out to a bridge that
	// rejects them, again and again.
	agentstest.SetIsReady(as, true)
	if err := cs.TryFlush(); err == nil {
		t.Fatal("the delivery was expected to fail")
	}

	// The bridge is replaced and the findings reach the new one.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cs.QueueLen() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := cs.QueueLen(); got != 0 {
		t.Fatalf("the queue holds %d findings, want them delivered", got)
	}
	last := spawner.last()
	if last == nil {
		t.Fatal("the bridge was not replaced")
	}
	if blocks := last.blocks(); len(blocks) == 0 {
		t.Fatal("the new bridge received no findings")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dropped) != 0 {
		t.Fatalf("the findings were dropped while the bridge was replaced: %v", dropped)
	}
}
