// Tests for the card-click routing: a keyed click answers its own
// request, a confirmation click never reaches the agent, and an
// unkeyed click keeps the FIFO path.

package inbound

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
)

// clickDriver records how the chat layer answered a card click.
type clickDriver struct {
	mu          sync.Mutex
	events      chan agent.AgentEvent
	byKey       []string
	fifo        []string
	sent        []string
	pending     []agent.PendingRequest
	missing     bool
	unsupported bool
}

func (d *clickDriver) SendBlocks(_ context.Context, blocks []agent.ContentBlock) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, b := range blocks {
		if b.Type == agent.ContentText {
			d.sent = append(d.sent, b.Text)
		}
	}
	return nil
}

func (d *clickDriver) SendPermission(resp string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fifo = append(d.fifo, resp)
	return nil
}

func (d *clickDriver) SendPermissionFor(requestID, answer string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byKey = append(d.byKey, requestID+"="+answer)
	if d.unsupported {
		return agent.ErrNotSupported
	}
	if d.missing {
		return agent.ErrNoPendingRequest
	}
	return nil
}

func (d *clickDriver) PendingRequests() []agent.PendingRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]agent.PendingRequest(nil), d.pending...)
}

func (d *clickDriver) answers() (byKey, fifo []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.byKey...), append([]string(nil), d.fifo...)
}

// sentText is what the agent received as ordinary messages.
func (d *clickDriver) sentText() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Join(d.sent, "\n")
}

func (d *clickDriver) Reset(context.Context) error { return nil }
func (d *clickDriver) Stop(context.Context) error  { return agent.ErrNotSupported }
func (d *clickDriver) Ping(context.Context) error  { return nil }
func (d *clickDriver) Close() error                { return nil }

func (d *clickDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

type clickSpawner struct {
	mu      sync.Mutex
	drivers []*clickDriver
}

func (s *clickSpawner) Spawn(context.Context, string, string, []string, string) (*agent.Agent, error) {
	d := &clickDriver{events: make(chan agent.AgentEvent, 4)}
	s.mu.Lock()
	s.drivers = append(s.drivers, d)
	s.mu.Unlock()
	return agent.NewAgent(agent.NewInfo("fake", agent.ModeACP, "fake", nil, nil), 4000000, d.events, d), nil
}

func (s *clickSpawner) current() *clickDriver {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drivers[len(s.drivers)-1]
}

// clickEmitter records what the chat layer told the user.
type clickEmitter struct {
	mu   sync.Mutex
	sent []messages.OutboundMessage
}

func (e *clickEmitter) Send(_ context.Context, msg messages.OutboundMessage) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, msg)
	return "", nil
}

func (e *clickEmitter) Patch(context.Context, messages.OutboundMessage) error { return nil }

func (e *clickEmitter) text() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var b strings.Builder
	for _, msg := range e.sent {
		b.WriteString(msg.Text)
		b.WriteString("\n")
	}
	return b.String()
}

func newClickChat(t *testing.T) (*chatsession.Manager, *chatsession.ChatSession, *clickSpawner, *clickEmitter) {
	t.Helper()
	sp := &clickSpawner{}
	em := &clickEmitter{}
	mgr := chatsession.NewManager().WithSpawner(sp).WithEmitter(em)
	cs, err := mgr.GetOrCreate("chat-click", "fake")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := cs.SetSelectedCwd("/tmp/ws"); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	if err := cs.SetSelectedAgent("fake"); err != nil {
		t.Fatalf("SetSelectedAgent: %v", err)
	}
	if _, err := cs.LookupSelectedAgentSession(); err != nil {
		t.Fatalf("LookupSelectedAgentSession: %v", err)
	}
	return mgr, cs, sp, em
}

// TestDispatchPermissionClick_KeyedClickAnswersItsRequest — an acp:
// click is answered by key and never offered to the chat's own
// choice handler.
func TestDispatchPermissionClick_KeyedClickAnswersItsRequest(t *testing.T) {
	mgr, cs, sp, _ := newClickChat(t)
	claimed := false
	cs.SetChoiceHandler(func(string, string) bool { claimed = true; return true })

	(&Router{}).dispatchPermissionClick(mgr, &messages.InboundMessage{
		ChatID: "chat-click",
		Action: &messages.ActionPayload{
			RequestID: agent.KeyedChoiceRequestID(cs.SelectedAgentSession().ID, "acp:1"),
			Option:    "allow_once",
		},
	})

	byKey, fifo := sp.current().answers()
	if len(byKey) != 1 || byKey[0] != "acp:1=allow_once" {
		t.Fatalf("keyed answers = %v, want the click's own request", byKey)
	}
	if len(fifo) != 0 {
		t.Fatalf("fifo answers = %v, want none", fifo)
	}
	if claimed {
		t.Error("the chat's choice handler claimed an agent's card click")
	}
}

// TestDispatchPermissionClick_StaleKeyForwardsTheAnswer — a click
// whose request is gone tells the user and queues the answer.
func TestDispatchPermissionClick_StaleKeyForwardsTheAnswer(t *testing.T) {
	mgr, cs, sp, em := newClickChat(t)
	sp.current().missing = true

	(&Router{}).dispatchPermissionClick(mgr, &messages.InboundMessage{
		ChatID: "chat-click",
		Action: &messages.ActionPayload{
			RequestID: agent.KeyedChoiceRequestID(cs.SelectedAgentSession().ID, "acp:9"),
			Option:    "postgres",
			Card: &messages.Choice{
				Questions: []messages.ChoiceQuestion{{ID: "q1", Question: "Which database?"}},
			},
		},
	})

	if _, fifo := sp.current().answers(); len(fifo) != 0 {
		t.Fatalf("fifo answers = %v, want none", fifo)
	}
	if !strings.Contains(em.text(), "no longer waiting") {
		t.Errorf("chat replies = %q, want the user told", em.text())
	}
}

// TestDispatchPermissionClick_ConfirmationCardStaysInTheChat — a
// heal: click never reaches the agent's pending queue.
func TestDispatchPermissionClick_ConfirmationCardStaysInTheChat(t *testing.T) {
	mgr, _, sp, em := newClickChat(t)

	(&Router{}).dispatchPermissionClick(mgr, &messages.InboundMessage{
		ChatID: "chat-click",
		Action: &messages.ActionPayload{
			RequestID: chatsession.HealRequestIDPrefix + "as_missing:acp:1",
			Option:    chatsession.HealOptionRestart,
		},
	})

	byKey, fifo := sp.current().answers()
	if len(byKey) != 0 || len(fifo) != 0 {
		t.Fatalf("driver answers = %v / %v, want none", byKey, fifo)
	}
	if !strings.Contains(em.text(), "no longer pending") {
		t.Errorf("chat replies = %q, want the user told", em.text())
	}
}

// TestDispatchPermissionClick_UnkeyedClickKeepsTheFifoPath — a card
// rendered before the bridge had keys still claims through the chat
// handler first, then the agent's queue.
func TestDispatchPermissionClick_UnkeyedClickKeepsTheFifoPath(t *testing.T) {
	mgr, cs, sp, _ := newClickChat(t)
	claimed := false
	cs.SetChoiceHandler(func(requestID, option string) bool {
		claimed = requestID == "perm:chat-click:1" && option == "Allow once"
		return claimed
	})

	(&Router{}).dispatchPermissionClick(mgr, &messages.InboundMessage{
		ChatID: "chat-click",
		Action: &messages.ActionPayload{RequestID: "perm:chat-click:1", Option: "Allow once"},
	})

	if !claimed {
		t.Error("the chat's choice handler did not see the unkeyed click")
	}
	byKey, fifo := sp.current().answers()
	if len(byKey) != 0 || len(fifo) != 0 {
		t.Fatalf("driver answers = %v / %v, want none", byKey, fifo)
	}
}

// TestDispatchPermissionClick_BridgeWithoutKeysForwardsTheAnswer —
// the session the card was raised for is no longer the one that
// would answer it (a /use switch); the click must not vanish.
func TestDispatchPermissionClick_BridgeWithoutKeysForwardsTheAnswer(t *testing.T) {
	mgr, cs, sp, em := newClickChat(t)
	sp.current().unsupported = true

	(&Router{}).dispatchPermissionClick(mgr, &messages.InboundMessage{
		ChatID: "chat-click",
		Action: &messages.ActionPayload{
			RequestID: agent.KeyedChoiceRequestID(cs.SelectedAgentSession().ID, "acp:1"),
			Option:    "postgres",
			Card:      &messages.Choice{Body: "Which database?"},
		},
	})

	_, fifo := sp.current().answers()
	if len(fifo) != 0 {
		t.Fatalf("fifo answers = %v, want none — the answer must not land on another request", fifo)
	}
	if !strings.Contains(em.text(), "no longer waiting") {
		t.Errorf("chat replies = %q, want the user told", em.text())
	}
}

// TestDispatchPermissionClick_BridgeKeysAreAnsweredByKey — the dsh,
// codex and claudecode bridges key their pending requests. A click on
// one of their cards reaches the bridge that owns it and never the
// chat's own choice handler.
func TestDispatchPermissionClick_BridgeKeysAreAnsweredByKey(t *testing.T) {
	for _, key := range []string{"dsh:rpc-1", "codex:7", "cc:toolu_1#0"} {
		t.Run(key, func(t *testing.T) {
			mgr, cs, sp, _ := newClickChat(t)
			claimed := false
			cs.SetChoiceHandler(func(string, string) bool { claimed = true; return true })

			(&Router{}).dispatchPermissionClick(mgr, &messages.InboundMessage{
				ChatID: "chat-click",
				Action: &messages.ActionPayload{
					RequestID: agent.KeyedChoiceRequestID(cs.SelectedAgentSession().ID, key),
					Option:    "allow_once",
				},
			})

			byKey, fifo := sp.current().answers()
			if len(byKey) != 1 || byKey[0] != key+"=allow_once" {
				t.Fatalf("keyed answers = %v, want the click's own request", byKey)
			}
			if len(fifo) != 0 {
				t.Fatalf("fifo answers = %v, want none", fifo)
			}
			if claimed {
				t.Error("the chat's choice handler claimed the bridge's card click")
			}
		})
	}
}

// TestDispatchPermissionClick_StaleBridgeKeyForwardsTheAnswer — a
// click on a bridge card whose request is gone tells the user and
// keeps the answer instead of dropping it.
func TestDispatchPermissionClick_StaleBridgeKeyForwardsTheAnswer(t *testing.T) {
	for _, key := range []string{"dsh:rpc-9", "codex:9", "cc:toolu_9#0"} {
		t.Run(key, func(t *testing.T) {
			mgr, cs, sp, em := newClickChat(t)
			sp.current().missing = true

			(&Router{}).dispatchPermissionClick(mgr, &messages.InboundMessage{
				ChatID: "chat-click",
				Action: &messages.ActionPayload{
					RequestID: agent.KeyedChoiceRequestID(cs.SelectedAgentSession().ID, key),
					Option:    "postgres",
					Card: &messages.Choice{
						Questions: []messages.ChoiceQuestion{{ID: "q1", Question: "Which database?"}},
					},
				},
			})

			if _, fifo := sp.current().answers(); len(fifo) != 0 {
				t.Fatalf("fifo answers = %v, want none", fifo)
			}
			if !strings.Contains(em.text(), "no longer waiting") {
				t.Errorf("chat replies = %q, want the user told", em.text())
			}
			forwarded := sp.current().sentText()
			for _, want := range []string{"no longer pending", "Which database?", "postgres"} {
				if !strings.Contains(forwarded, want) {
					t.Errorf("forwarded = %q, want it to carry %q", forwarded, want)
				}
			}
		})
	}
}
