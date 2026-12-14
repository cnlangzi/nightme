// Tests for the unanswered-request watcher: the confirmation card,
// its budget, the restart it triggers, and the answer that is
// forwarded when its request is gone.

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
	"github.com/cnlangzi/nightme/internal/messages"
)

// pendingFakeDriver is a bridge that holds a scripted list of
// unanswered requests.
type pendingFakeDriver struct {
	mu      sync.Mutex
	events  chan agent.AgentEvent
	pending []agent.PendingRequest
	byKey   []string
	fifo    []string
	sent    []agent.ContentBlock
	closed  bool
	// failSend makes SendBlocks refuse the write, as a bridge that
	// is dying does.
	failSend bool
	// failSends makes the next n writes fail, as a bridge that is
	// not accepting writes yet does.
	failSends int
	// gate, when set, holds PendingRequests until it is closed — a
	// bridge that stops answering.
	gate chan struct{}
}

func newPendingFakeDriver() *pendingFakeDriver {
	return &pendingFakeDriver{events: make(chan agent.AgentEvent, 8)}
}

func (d *pendingFakeDriver) live() *agent.Agent {
	// A PID nothing owns: respawn reaps the previous one, and a real
	// PID here would be a real kill.
	return agent.NewAgent(agent.NewInfo("fake", agent.ModeACP, "fake", nil, nil), 4000000, d.events, d)
}

func (d *pendingFakeDriver) SendBlocks(_ context.Context, blocks []agent.ContentBlock) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failSend || d.failSends > 0 {
		if d.failSends > 0 {
			d.failSends--
		}
		return errors.New("bridge: write failed: the bridge is gone")
	}
	d.sent = append(d.sent, blocks...)
	return nil
}

func (d *pendingFakeDriver) SendPermission(resp string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fifo = append(d.fifo, resp)
	return nil
}

func (d *pendingFakeDriver) SendPermissionFor(requestID, answer string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byKey = append(d.byKey, requestID+"="+answer)
	return nil
}

func (d *pendingFakeDriver) PendingRequests() []agent.PendingRequest {
	d.mu.Lock()
	gate := d.gate
	d.mu.Unlock()
	if gate != nil {
		<-gate
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]agent.PendingRequest(nil), d.pending...)
}

// setPendingGate makes PendingRequests block until the gate closes.
func (d *pendingFakeDriver) setPendingGate(gate chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gate = gate
}

func (d *pendingFakeDriver) setPending(pending ...agent.PendingRequest) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pending = pending
}

func (d *pendingFakeDriver) sentText() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var b strings.Builder
	for _, block := range d.sent {
		b.WriteString(block.Text)
		b.WriteString("\n")
	}
	return b.String()
}

func (d *pendingFakeDriver) answeredByKey() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.byKey...)
}

func (d *pendingFakeDriver) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

func (d *pendingFakeDriver) Reset(context.Context) error { return nil }
func (d *pendingFakeDriver) Stop(context.Context) error  { return agent.ErrNotSupported }
func (d *pendingFakeDriver) Ping(context.Context) error  { return nil }

func (d *pendingFakeDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

func (d *pendingFakeDriver) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		d.closed = true
		close(d.events)
	}
	return nil
}

// pendingSpawner hands out a fresh fake bridge per Spawn.
type pendingSpawner struct {
	mu      sync.Mutex
	drivers []*pendingFakeDriver
	// failSends makes every bridge it hands out refuse its first n
	// writes.
	failSends int
}

func (s *pendingSpawner) Spawn(context.Context, string, string, []string, string) (*agent.Agent, error) {
	d := newPendingFakeDriver()
	s.mu.Lock()
	d.failSends = s.failSends
	s.drivers = append(s.drivers, d)
	s.mu.Unlock()
	return d.live(), nil
}

func (s *pendingSpawner) current() *pendingFakeDriver {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.drivers) == 0 {
		return nil
	}
	return s.drivers[len(s.drivers)-1]
}

func (s *pendingSpawner) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.drivers)
}

// at returns the n-th bridge the spawner handed out.
func (s *pendingSpawner) at(n int) *pendingFakeDriver {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 0 || n >= len(s.drivers) {
		return nil
	}
	return s.drivers[n]
}

func newPendingChat(t *testing.T) (*ChatSession, *pendingSpawner, *testEmitter) {
	t.Helper()
	sp := &pendingSpawner{}
	em := &testEmitter{}
	cs, err := New("chat-pending", "fake")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs = cs.WithSpawner(sp).WithEmitter(em)
	if err := cs.SetSelectedCwd("/tmp/ws"); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	if err := cs.SetSelectedAgent("fake"); err != nil {
		t.Fatalf("SetSelectedAgent: %v", err)
	}
	if _, err := cs.LookupSelectedAgentSession(); err != nil {
		t.Fatalf("LookupSelectedAgentSession: %v", err)
	}
	cs.AttachPendingSubscriptions()
	return cs, sp, em
}

// newPendingChatWithManager is newPendingChat through a Manager, for
// the paths that are Manager methods.
func newPendingChatWithManager(t *testing.T) (*Manager, *ChatSession, *pendingSpawner, *testEmitter) {
	t.Helper()
	sp := &pendingSpawner{}
	em := &testEmitter{}
	mgr := NewManager().WithSpawner(sp).WithEmitter(em)
	cs, err := mgr.GetOrCreate("chat-pending-mgr", "fake")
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
	cs.AttachPendingSubscriptions()
	return mgr, cs, sp, em
}

func overdueRequest() agent.PendingRequest {
	return agent.PendingRequest{
		ID:    "acp:1",
		Kind:  agent.PermissionKindQuestion,
		Tool:  "AskUserQuestion",
		Since: time.Now().Add(-2 * time.Hour),
	}
}

// confirmationCards returns the OutChoice messages the chat sent.
func confirmationCards(em *testEmitter) []messages.Choice {
	var out []messages.Choice
	for _, msg := range em.Sent {
		if msg.Kind == messages.OutChoice && msg.Choice != nil {
			out = append(out, *msg.Choice)
		}
	}
	return out
}

func replies(em *testEmitter) string {
	var b strings.Builder
	for _, msg := range em.Sent {
		if msg.Kind == messages.OutReply {
			b.WriteString(msg.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// TestCheckPendingRequests_RaisesOneConfirmationCard pins R9: one
// unanswered request past the threshold raises exactly one card, and
// a request that is not overdue raises none.
func TestCheckPendingRequests_RaisesOneConfirmationCard(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(agent.PendingRequest{
		ID: "acp:2", Since: time.Now().Add(-time.Minute),
	})
	cs.CheckPendingRequests(time.Now())
	if cards := confirmationCards(em); len(cards) != 0 {
		t.Fatalf("cards = %d, want none for a fresh request", len(cards))
	}

	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	cards := confirmationCards(em)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want exactly one", len(cards))
	}
	if !strings.HasPrefix(cards[0].RequestID, HealRequestIDPrefix) {
		t.Errorf("RequestID = %q, want a %s prefix", cards[0].RequestID, HealRequestIDPrefix)
	}
	if cards[0].Kind != messages.ChoiceKindDecision {
		t.Errorf("Kind = %v, want a decision card", cards[0].Kind)
	}
	if len(cards[0].Options) != 2 ||
		cards[0].Options[0].ID != HealOptionRestart ||
		cards[0].Options[1].ID != HealOptionNotNow {
		t.Errorf("Options = %+v, want restart / not now", cards[0].Options)
	}
}

// TestCheckPendingRequests_CardBudget pins that one request raises at
// most two cards.
func TestCheckPendingRequests_CardBudget(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(overdueRequest())

	now := time.Now()
	// Polling does not stack cards: the second one waits for the
	// first to have had the same window the request had.
	for i := 0; i < 3; i++ {
		cs.CheckPendingRequests(now)
	}
	if cards := confirmationCards(em); len(cards) != 1 {
		t.Fatalf("cards = %d, want the first one only", len(cards))
	}
	for i := 1; i <= 3; i++ {
		cs.CheckPendingRequests(now.Add(time.Duration(i) * cs.pendingRequestThreshold()))
	}
	if cards := confirmationCards(em); len(cards) != maxHealCardsPerRequest {
		t.Fatalf("cards = %d, want %d", len(cards), maxHealCardsPerRequest)
	}
	if !strings.Contains(replies(em), "still waiting") {
		t.Errorf("replies = %q, want the user told once", replies(em))
	}
}

// TestCheckPendingRequests_AnsweredRequestForgetsTheEpisode — a
// request that leaves the queue starts over.
func TestCheckPendingRequests_AnsweredRequestForgetsTheEpisode(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	sp.current().setPending()
	cs.CheckPendingRequests(time.Now())
	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	if cards := confirmationCards(em); len(cards) != 2 {
		t.Fatalf("cards = %d, want the new episode's card", len(cards))
	}
}

// TestAnswerHealRequest_NotNow pins that the user can leave the
// session alone and is not asked again.
func TestAnswerHealRequest_NotNow(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	card := confirmationCards(em)[0]

	if !cs.AnswerHealRequest(card.RequestID, HealOptionNotNow) {
		t.Fatal("AnswerHealRequest did not claim the click")
	}
	cs.CheckPendingRequests(time.Now())
	cs.CheckPendingRequests(time.Now())
	if cards := confirmationCards(em); len(cards) != 1 {
		t.Fatalf("cards = %d, want no further card", len(cards))
	}
	if sp.current().isClosed() {
		t.Error("the bridge was closed although the user declined")
	}
}

// TestAnswerHealRequest_RestartRespawnsTheSession pins the restart
// path: the bridge handle is closed (not the AgentSession — that
// would suppress the respawn) and the session comes back.
func TestAnswerHealRequest_RestartRespawnsTheSession(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	card := confirmationCards(em)[0]
	wedged := sp.current()

	if !cs.AnswerHealRequest(card.RequestID, HealOptionRestart) {
		t.Fatal("AnswerHealRequest did not claim the click")
	}
	if !wedged.isClosed() {
		t.Fatal("the wedged bridge handle was not closed")
	}
	if sp.count() < 2 {
		t.Fatalf("spawns = %d, want the session respawned", sp.count())
	}
	if as := cs.SelectedAgentSession(); as == nil || as.Status() != StatusRunning {
		t.Fatalf("session status = %v, want running after the respawn", as.Status())
	}
	if !strings.Contains(replies(em), "restarted") {
		t.Errorf("replies = %q, want the restart outcome", replies(em))
	}
}

// TestAnswerHealRequest_UnknownRequest — a click on a card whose
// request has since been answered is still claimed, and says so.
func TestAnswerHealRequest_UnknownRequest(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	if !cs.AnswerHealRequest(healRequestID("as_missing", "acp:1"), HealOptionRestart) {
		t.Fatal("AnswerHealRequest did not claim the click")
	}
	if sp.current().isClosed() {
		t.Error("a bridge was closed for a request that is not pending")
	}
	if !strings.Contains(replies(em), "no longer pending") {
		t.Errorf("replies = %q, want the user told", replies(em))
	}
}

// TestAnswerHealRequest_NotAConfirmationCard — an id that is not a
// confirmation card is left to the other click paths.
func TestAnswerHealRequest_NotAConfirmationCard(t *testing.T) {
	cs, _, _ := newPendingChat(t)
	if cs.AnswerHealRequest("acp:1", "allow_once") {
		t.Fatal("AnswerHealRequest claimed a click that is not a confirmation card")
	}
}

// TestForwardStaleAnswer_KeepsTheAnswer pins R4: the user is told,
// and the questionnaire plus the answer reach the agent as an
// ordinary message.
func TestForwardStaleAnswer_KeepsTheAnswer(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	card := &messages.Choice{
		RequestID: "acp:1",
		Title:     "Action Needed",
		Body:      "AskUserQuestion",
		Questions: []messages.ChoiceQuestion{{
			ID:       "q1",
			Question: "Which database?",
			Options:  []messages.ChoiceOption{{ID: "postgres", Label: "postgres"}, {ID: "sqlite", Label: "sqlite"}},
		}},
	}

	cs.forwardStaleAnswer("acp:1", "postgres", card)

	if !strings.Contains(replies(em), "no longer waiting") {
		t.Errorf("replies = %q, want the user told", replies(em))
	}
	forwarded := sp.current().sentText()
	for _, want := range []string{"no longer pending", "Which database?", "postgres", "sqlite"} {
		if !strings.Contains(forwarded, want) {
			t.Errorf("forwarded = %q, want it to carry %q", forwarded, want)
		}
	}
	if len(sp.current().fifo) != 0 || len(sp.current().byKey) != 0 {
		t.Errorf("driver answers = %v / %v, want none", sp.current().fifo, sp.current().byKey)
	}
}

// TestForwardStaleAnswer_BatchPayload — a multi-question wizard
// answer is forwarded as answers, not as its wire encoding.
func TestForwardStaleAnswer_BatchPayload(t *testing.T) {
	cs, sp, _ := newPendingChat(t)
	card := &messages.Choice{
		Questions: []messages.ChoiceQuestion{
			{ID: "q1", Question: "Which database?"},
			{ID: "q2", Question: "Which cache?"},
		},
	}
	option := messages.EncodeQuestionPicks([]messages.QuestionPick{
		{ID: "q1", Selected: []string{"postgres"}},
		{ID: "q2", Custom: "none"},
	})

	cs.forwardStaleAnswer("acp:1", option, card)

	forwarded := sp.current().sentText()
	if strings.Contains(forwarded, messages.QuestionBatchPrefix) {
		t.Errorf("forwarded = %q, want the batch decoded", forwarded)
	}
	for _, want := range []string{"Which database? -> postgres", "Which cache? -> none"} {
		if !strings.Contains(forwarded, want) {
			t.Errorf("forwarded = %q, want it to carry %q", forwarded, want)
		}
	}
}

// TestAnswerHealRequest_UnknownOptionDoesNotRestart — restarting
// kills a process, so only the option that says so does it.
func TestAnswerHealRequest_UnknownOptionDoesNotRestart(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	card := confirmationCards(em)[0]

	if !cs.AnswerHealRequest(card.RequestID, "something-else") {
		t.Fatal("AnswerHealRequest did not claim the click")
	}
	if sp.current().isClosed() {
		t.Error("a bridge was closed for an option that does not ask for a restart")
	}
	cs.CheckPendingRequests(time.Now())
	if cards := confirmationCards(em); len(cards) != 1 {
		t.Fatalf("cards = %d, want no further card", len(cards))
	}
}

// TestSendPermissionFor_AnswersTheSessionTheCardNames pins the
// routing: a chat can hold several sessions and only one is
// selected, so the click is answered by the session whose card it
// is — never by the selected one that happens to hold the same key.
func TestSendPermissionFor_AnswersTheSessionTheCardNames(t *testing.T) {
	mgr, cs, sp, _ := newPendingChatWithManager(t)
	background := newPendingFakeDriver()
	background.setPending(overdueRequest())
	other := NewAgentSession("as_background", cs.ID, "other", "/tmp/other", nil)
	agentstest.SetHandle(other, background.live())
	agentstest.SetStatus(other, StatusRunning)
	cs.attachAgentSession(other)
	sp.current().setPending(overdueRequest())

	if err := mgr.SendPermissionFor(cs.ChatID, other.ID, "acp:1", "yes"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	if got := background.answeredByKey(); len(got) != 1 || got[0] != "acp:1=yes" {
		t.Fatalf("background answers = %v, want the named session answered", got)
	}
	if got := sp.current().answeredByKey(); len(got) != 0 {
		t.Fatalf("selected session answers = %v, want none", got)
	}
}

// TestAnswerHealRequest_AnsweredRequestDoesNotRestart — the card was
// raised on an earlier poll; if the request has been answered since,
// restarting would kill a healthy session.
func TestAnswerHealRequest_AnsweredRequestDoesNotRestart(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	card := confirmationCards(em)[0]

	// The user answers the questionnaire before clicking the
	// confirmation card.
	sp.current().setPending()

	if !cs.AnswerHealRequest(card.RequestID, HealOptionRestart) {
		t.Fatal("AnswerHealRequest did not claim the click")
	}
	if sp.current().isClosed() {
		t.Fatal("a healthy session was restarted")
	}
	if !strings.Contains(replies(em), "has been answered") {
		t.Errorf("replies = %q, want the user told nothing was restarted", replies(em))
	}
}
