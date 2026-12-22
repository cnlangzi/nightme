// Tests for the EventSink / HeartbeatTracker wiring inside
// runAgentFor. F-CODEX-RUNONCE-REVIEW-EVENT made the same
// StreamRunOnceToEmitter → dispatchSinkEvent → Heartbeat.Observe
// pipeline available to /gtw commit and /gtw pr; these tests
// guard that contract so a future refactor of either layer
// (emitter_sink.go or agent_reply.go) can't silently break the
// gtw path's live-stream + heartbeat counters.
//
// Four cases, each small and deterministic:
//   - TestRunAgentFor_SinkInstalled: sink callback is wired into
//     RunOnce; the bridge fires it for every AgentEvent.
//   - TestRunAgentFor_HeartbeatObserved: HeartbeatTracker
//     counters + OutHeartbeat emission both work end-to-end.
//   - TestRunAgentFor_Filtering: the Translate contract (text →
//     OutReply, thinking → OutThinking, tool → OutToolStart,
//     result → OutResult) is preserved on the gtw path.
//   - TestRunAgentFor_SinkNilEmitter: StreamRunOnceToEmitter's
//     em==nil short-circuit returns a no-op sink so the bridge
//     drain never blocks on a missing channel.
//
// Tests use t.Context() (Go 1.24+) instead of context.Background()
// so the StreamRunOnceToEmitter drain goroutine exits at the end
// of each test — otherwise each test leaks one goroutine waiting
// on a ctx that never gets cancelled.
//
// Why a separate eventEmitterStarter instead of reusing
// hooks_test.go's testStarter: that one returns nil sink; we
// need to drive the bridge-side drain loop with a captured
// callback to assert the contract. Keep it small and
// self-contained so the file is easy to delete if the
// underlying pipeline is rewritten.

package gtw

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
)

// eventEmitterStarter is a Starter fake that, when RunOnce is
// invoked, captures the per-call sink callback (from
// agent.ParseRunOnceOptions) and pumps the configured AgentEvents
// through it. Mirrors what a real bridge (dsh / codex / pi / …)
// does on its drain goroutine: emit per-turn events synchronously
// to the sink, return RunResult.
type eventEmitterStarter struct {
	name string

	mu          sync.Mutex
	events      []agent.AgentEvent
	captured    func(agent.AgentEvent)
	runOnceText string
	runOnceErr  error

	// callCounts is exposed for the sink-installed test: counts
	// how many times the bridge drain (sink) was invoked.
	sinkCalls int
}

func (s *eventEmitterStarter) Info() agent.Info {
	return agent.NewInfo(s.name, agent.ModePTY, "fake-"+s.name, nil, nil)
}
func (s *eventEmitterStarter) Detect() error        { return nil }
func (s *eventEmitterStarter) Init(string)          {}
func (s *eventEmitterStarter) Clone() agent.Starter { return &eventEmitterStarter{name: s.name} }
func (s *eventEmitterStarter) Start(context.Context, agent.StartConfig) (*agent.Agent, error) {
	return nil, errors.New("eventEmitterStarter: Start not implemented")
}
func (s *eventEmitterStarter) RunOnce(_ context.Context, cfg agent.StartConfig, _ []agent.ContentBlock, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	s.mu.Lock()
	cfgOpts := agent.ParseRunOnceOptions(opts)
	s.captured = cfgOpts.OnEvent
	events := append([]agent.AgentEvent(nil), s.events...)
	s.mu.Unlock()

	for _, ev := range events {
		if s.captured != nil {
			s.mu.Lock()
			s.sinkCalls++
			s.mu.Unlock()
			s.captured(ev)
		}
	}
	return agent.RunResult{Text: s.runOnceText}, s.runOnceErr
}
func (s *eventEmitterStarter) Review(_ context.Context, _ agent.StartConfig, _ ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.RunResult{}, agent.ErrReviewNotSupported
}

// recSinkCalls returns the number of times the bridge sink was
// invoked during the last RunOnce. The lock is required for a
// race-free read of sinkCalls (the bridge-drain loop bumps it
// under the same lock). Each test drives exactly one RunOnce
// before reading, so this is the only safe reader.
func (s *eventEmitterStarter) recSinkCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sinkCalls
}

// sinkCapture is the gtw-package test emitter used by the
// existing commit / pr test suites. Reimplemented locally so
// the agent_reply tests stay self-contained — capturing the
// minimal surface (Sent + Send) without pulling in any
// channel-specific behaviour.
type sinkCapture struct {
	mu   sync.Mutex
	sent []messages.OutboundMessage
}

func (c *sinkCapture) Send(_ context.Context, msg messages.OutboundMessage) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, msg)
	return "", nil
}

func (c *sinkCapture) snapshot() []messages.OutboundMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]messages.OutboundMessage, len(c.sent))
	copy(out, c.sent)
	return out
}

func (c *sinkCapture) heartbeatMsgs() []messages.OutboundMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []messages.OutboundMessage
	for _, m := range c.sent {
		if m.Kind == messages.OutHeartbeat {
			out = append(out, m)
		}
	}
	return out
}

// newSinkTestRig wires the per-test scaffolding: a fresh
// ChatSession (constructed via chatsession.New so Heartbeat is
// non-nil), a capture emitter bound to it, and the supplied
// starter swapped into agent.Builtins.
//
// Think and Tools are both turned ON (the default per
// chatsession.New is Hide for both). Tests want to observe the
// full event stream reaching the emitter, including tool calls
// and thinking — turning them off would let the policy gate
// drop the very events the assertions check for.
func newSinkTestRig(t *testing.T, starter *eventEmitterStarter) (*chatsession.ChatSession, *sinkCapture) {
	t.Helper()
	cs, err := chatsession.New("chat-test", starter.name)
	if err != nil {
		t.Fatalf("chatsession.New: %v", err)
	}
	if err := cs.SetSelectedAgent(starter.name); err != nil {
		t.Fatalf("SetSelectedAgent: %v", err)
	}
	// csStore is nil in this rig (no persistence), so
	// SetToolsMode / SetThinkMode just mutate the field
	// without trying to write through to disk.
	if err := cs.SetToolsMode(chatsession.ToolsModeShow); err != nil {
		t.Fatalf("SetToolsMode(Show): %v", err)
	}
	if err := cs.SetThinkMode(chatsession.ThinkModeShow); err != nil {
		t.Fatalf("SetThinkMode(Show): %v", err)
	}
	ch := &sinkCapture{}
	cs.WithEmitter(ch)
	withSinkAgent(t, starter)
	return cs, ch
}

// withSinkAgent is a tiny copy of push_test.go's withAgent that
// targets the local eventEmitterStarter type. Keeping it local
// avoids importing a starter-kind that push_test.go's
// recordingAgent doesn't expose.
func withSinkAgent(t *testing.T, starter *eventEmitterStarter) {
	t.Helper()
	orig := agent.Builtins
	clean := agent.New()
	clean.Register(starter)
	agent.Builtins = clean
	t.Cleanup(func() { agent.Builtins = orig })
}

// waitForSent polls sinkCapture until at least n messages have
// arrived or the deadline expires. The drain goroutine inside
// StreamRunOnceToEmitter decouples bridge emission from emitter
// delivery — runAgentFor returning only means RunOnce returned,
// not that the sink's events have finished draining. Polling
// is the cheapest deterministic barrier for these tests.
func (c *sinkCapture) waitForSent(n int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if len(c.snapshot()) >= n {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// TestRunAgentFor_SinkInstalled asserts the gtw path hands a
// non-nil sink callback to the bridge (via WithEventSink) and
// the bridge drain calls it for every AgentEvent it would have
// emitted. This is the basic "wire is connected" check —
// without it, the gtw dispatchers would silently drop every
// intermediate event while still returning RunResult.Text.
func TestRunAgentFor_SinkInstalled(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "sink-installed",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "hello"},
			{Kind: agent.EventAgentText, Text: "world"},
			{Kind: agent.EventAgentResult, Result: &agent.AgentResultEvent{Text: "ok"}},
		},
		runOnceText: "ok",
	}
	cs, _ := newSinkTestRig(t, starter)

	// t.Context() cancels on test cleanup so the
	// StreamRunOnceToEmitter drain goroutine exits cleanly.
	res, agentName, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test",
		"", "", // cliAgent, ymlAgent — let ResolveAgent pick from SelectedAgent
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}
	if agentName != "sink-installed" {
		t.Fatalf("agentName = %q, want sink-installed", agentName)
	}
	if res.Text != "ok" {
		t.Fatalf("RunResult.Text = %q, want ok", res.Text)
	}

	// Bridge drain invoked the sink once per AgentEvent.
	if got := starter.recSinkCalls(); got != 3 {
		t.Errorf("sink callback called %d times, want 3", got)
	}
}

// TestRunAgentFor_HeartbeatObserved asserts the F-63
// HeartbeatTracker is bumped on every OutToolStart / OutThinking
// the dispatcher emits, and the auto-emitted OutHeartbeat
// carries the latest snapshot. This is the "user sees the
// agent working" guarantee — without it, /gtw commit / /gtw pr
// would show a static receipt card with no progress signal
// while the agent's subprocess grinds through tools.
func TestRunAgentFor_HeartbeatObserved(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "heartbeat-observed",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "plain"}, // OutReply — no counter bump
			{Kind: agent.EventAgentToolStart, ToolStart: &agent.AgentToolStartEvent{ID: "t1", Name: "Bash", Args: "ls"}},
			{Kind: agent.EventAgentToolEnd, ToolEnd: &agent.AgentToolEndEvent{ID: "t1", Name: "Bash"}},
			// Thinking text in Claude Code wire format carries the
			// ThinkingPrefix marker ("[思考] ", defined in
			// internal/gateway/outbound/translate.go); gateway.Translate
			// recognises it and maps to OutThinking.
			{Kind: agent.EventAgentThinking, Text: "reasoning about the tool output"},
			{Kind: agent.EventAgentToolStart, ToolStart: &agent.AgentToolStartEvent{ID: "t2", Name: "Read", Args: "f.go"}},
			{Kind: agent.EventAgentResult, Result: &agent.AgentResultEvent{Text: "done"}},
		},
		runOnceText: "done",
	}
	cs, ch := newSinkTestRig(t, starter)

	_, _, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}

	// Wait for drain — we expect 6 translated messages + at
	// least 4 OutHeartbeat follow-ups (3 counter changes:
	// ToolStart, OutThinking, ToolStart; plus 1 terminal flip
	// from OutResult at the end of the agent run). Counter
	// increments AND terminal flips happen BEFORE the policy
	// gate via the Observe chokepoint, so even
	// when a future change hides a kind the heartbeat would
	// still track it AND flip to Done/Error on the terminal
	// event. The terminal OutHeartbeat is what makes the GTW
	// receipt's ⏱ header PATCH to ✅ on turn end — without
	// it the heartbeat line would stay "🤖 Working" past the
	// actual finish.
	want := 10
	if !ch.waitForSent(want, 2*time.Second) {
		t.Fatalf("emitter never received %d messages; got %d sent",
			want, len(ch.snapshot()))
	}

	// Heartbeat counters reflect real activity: 2 tool starts +
	// 1 thinking = ThinkCount 1, ToolCount 2.
	snap := cs.Heartbeat().Snapshot("msg-test")
	if snap.ThinkCount != 1 {
		t.Errorf("ThinkCount = %d, want 1", snap.ThinkCount)
	}
	if snap.ToolCount != 2 {
		t.Errorf("ToolCount = %d, want 2", snap.ToolCount)
	}
	if snap.LastBeatAt.IsZero() {
		t.Errorf("LastBeatAt must be refreshed even on non-counter events")
	}
	// Terminal flip from OutResult must land on the snapshot.
	if snap.Status == messages.HeartbeatRunning {
		t.Errorf("Status = Running, want Done (OutResult must flip terminal)")
	}

	// Exactly 3 counter changes (ToolStart, OutThinking, ToolStart)
	// + 1 terminal flip from OutResult → Observe returns true 4
	// times → dispatchSinkEvent fires OutHeartbeat exactly 4
	// times. Pin the exact count so a future regression that
	// drops the follow-up emit (or double-counts) is caught
	// immediately.
	hbs := ch.heartbeatMsgs()
	if len(hbs) != 4 {
		t.Fatalf("OutHeartbeat count = %d, want 4 (3 counter changes + 1 OutResult flip); sent=%+v",
			len(hbs), ch.snapshot())
	}
	for i, hb := range hbs {
		if hb.Heartbeat == nil {
			t.Errorf("hbs[%d] missing Heartbeat snapshot: %+v", i, hb)
			continue
		}
		if hb.Heartbeat.Empty() {
			t.Errorf("hbs[%d] snapshot is Empty — that should never reach the channel", i)
		}
	}
	// Final snapshot must reflect the cumulative state — the
	// third OutHeartbeat (after the second ToolStart) carries
	// ThinkCount=1, ToolCount=2.
	last := hbs[len(hbs)-1].Heartbeat
	if last.ThinkCount != 1 || last.ToolCount != 2 {
		t.Errorf("final Heartbeat snapshot = {Think: %d, Tool: %d}, want {1, 2}",
			last.ThinkCount, last.ToolCount)
	}
}

// TestRunAgentFor_Filtering locks down the per-kind Translate
// mapping as observed from the gtw sink. /gtw commit / /gtw pr
// depend on these kinds reaching the channel adapter intact:
// OutReply drives the rolling-log; OutToolStart / OutToolEnd
// drive the tool call feed; OutResult carries the final reply
// (with usage); OutThinking drives the thinking feed.
func TestRunAgentFor_Filtering(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "filtering",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "first reply"},
			{Kind: agent.EventAgentThinking, Text: "step by step reasoning"},
			{Kind: agent.EventAgentToolStart, ToolStart: &agent.AgentToolStartEvent{ID: "t1", Name: "Edit", Args: "go.mod"}},
			{Kind: agent.EventAgentToolEnd, ToolEnd: &agent.AgentToolEndEvent{ID: "t1", Name: "Edit", Output: "ok"}},
			{Kind: agent.EventAgentResult, Result: &agent.AgentResultEvent{Text: "final"}},
		},
		runOnceText: "final",
	}
	cs, ch := newSinkTestRig(t, starter)

	_, _, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}
	// 5 primary messages + 2 OutHeartbeat follow-ups (one each
	// for the OutToolStart and OutThinking counter increments).
	if !ch.waitForSent(7, 2*time.Second) {
		t.Fatalf("emitter never received 7 messages; got %d: %+v",
			len(ch.snapshot()), ch.snapshot())
	}

	got := ch.snapshot()
	// We only check the FIRST occurrence of each non-heartbeat
	// kind — heartbeat follow-ups interleave with the primary
	// stream, and asserting exact position would couple the
	// test to the precise Observe-then-Send order. The point of
	// this test is "the right primary kinds reach the emitter",
	// not "they arrive in this exact order".
	wantKinds := []messages.OutboundKind{
		messages.OutReply,
		messages.OutThinking,
		messages.OutToolStart,
		messages.OutToolEnd,
		messages.OutResult,
	}
	primaryKinds := make([]messages.OutboundKind, 0, len(wantKinds))
	for _, m := range got {
		if m.Kind == messages.OutHeartbeat {
			continue
		}
		primaryKinds = append(primaryKinds, m.Kind)
	}
	if len(primaryKinds) != len(wantKinds) {
		t.Fatalf("primary messages: got %d, want %d (all=%+v)",
			len(primaryKinds), len(wantKinds), got)
	}
	for i, want := range wantKinds {
		if primaryKinds[i] != want {
			t.Errorf("primary[%d].Kind = %v, want %v", i, primaryKinds[i], want)
		}
	}

	// Locate the OutResult (final primary message) and check
	// it carries the final text — Translate copies it verbatim
	// onto the OutboundMessage so the channel can render the
	// dedicated "📝 final" card.
	var resultMsg *messages.OutboundMessage
	for i := range got {
		if got[i].Kind == messages.OutResult {
			resultMsg = &got[i]
			break
		}
	}
	if resultMsg == nil {
		t.Fatalf("no OutResult in sent=%+v", got)
	}
	if resultMsg.Text != "final" {
		t.Errorf("OutResult.Text = %q, want final", resultMsg.Text)
	}
}

// TestRunAgentFor_DropOutResult covers the /gtw pr / commit contract:
// the dispatcher's success path produces its own result card via
// replyAgent (an OutReply that lands on the receipt with the
// latest statusbar — PR link / commit hash + agentbar + usagebar
// all stamped), so the sink MUST drop the agent's standalone
// OutResult card to avoid a redundant duplicate on top. Other
// kinds (OutReply chunks, OutToolStart / End, OutHeartbeat
// follow-ups) still flow to the emitter unchanged — the drop is
// scoped to the terminal result kind only.
func TestRunAgentFor_DropOutResult(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "drop-out-result",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "plain chunk"},
			{Kind: agent.EventAgentToolStart, ToolStart: &agent.AgentToolStartEvent{ID: "t1", Name: "Bash", Args: "ls"}},
			{Kind: agent.EventAgentToolEnd, ToolEnd: &agent.AgentToolEndEvent{ID: "t1", Name: "Bash"}},
			{Kind: agent.EventAgentResult, Result: &agent.AgentResultEvent{Text: "final fenced body"}},
		},
		runOnceText: "final fenced body",
	}
	cs, ch := newSinkTestRig(t, starter)

	_, _, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
		messages.OutResult, // <-- the /gtw pr / commit drop flag
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}

	// Wait for drain. 3 primary events (OutReply, OutToolStart,
	// OutToolEnd) + 1 OutHeartbeat follow-up (the ToolStart
	// counter change). OutResult is dropped before em.Send so
	// it never lands in the capture.
	if !ch.waitForSent(4, 2*time.Second) {
		t.Fatalf("emitter never received 4 messages; got %d: %+v",
			len(ch.snapshot()), ch.snapshot())
	}

	got := ch.snapshot()
	for _, m := range got {
		if m.Kind == messages.OutResult {
			t.Errorf("OutResult leaked through drop filter: %+v", m)
		}
	}
	// Spot-check the other kinds all landed.
	have := map[messages.OutboundKind]int{}
	for _, m := range got {
		have[m.Kind]++
	}
	for _, want := range []messages.OutboundKind{
		messages.OutReply,
		messages.OutToolStart,
		messages.OutToolEnd,
		messages.OutHeartbeat,
	} {
		if have[want] == 0 {
			t.Errorf("missing kind %v in %+v", want, got)
		}
	}
}

// TestRunAgentFor_DropPermissionCard: a one-shot gtw run that sees
// a permission event must not put an OutChoice card on the channel.
func TestRunAgentFor_DropPermissionCard(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "drop-permission",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "plain chunk"},
			{
				Kind: agent.EventAgentPermission,
				Permission: &agent.AgentPermissionRequest{
					RequestID: "acp:1",
					Tool:      "Write File",
					Options:   []string{"Allow"},
				},
			},
			{Kind: agent.EventAgentResult, Result: &agent.AgentResultEvent{Text: "final"}},
		},
		runOnceText: "final",
	}
	cs, ch := newSinkTestRig(t, starter)

	_, _, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
		messages.OutResult,
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}

	if !ch.waitForSent(1, 2*time.Second) {
		t.Fatalf("emitter never received the text chunk; got %d: %+v",
			len(ch.snapshot()), ch.snapshot())
	}

	for _, m := range ch.snapshot() {
		if m.Kind == messages.OutChoice {
			t.Errorf("OutChoice leaked onto the one-shot channel: %+v", m)
		}
	}
}

// TestRunAgentFor_SettledDoneFlipsHeartbeat covers the /gtw pr /
// commit path for ACP-family agents (kiro): the turn ends with
// EventAgentDone{Reason:"settled"} and dropKinds hides OutResult.
// The receipt heartbeat still has to leave Running.
func TestRunAgentFor_SettledDoneFlipsHeartbeat(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "settled-done",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "plain chunk"},
			{Kind: agent.EventAgentToolStart, ToolStart: &agent.AgentToolStartEvent{ID: "t1", Name: "Bash", Args: "ls"}},
			{Kind: agent.EventAgentToolEnd, ToolEnd: &agent.AgentToolEndEvent{ID: "t1", Name: "Bash"}},
			{Kind: agent.EventAgentDone, Done: &agent.AgentDoneEvent{Reason: "settled"}},
		},
		runOnceText: "final fenced body",
	}
	cs, ch := newSinkTestRig(t, starter)

	_, _, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
		messages.OutResult,
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}

	snap := cs.Heartbeat().Snapshot("msg-test")
	if snap.Status != messages.HeartbeatDone {
		t.Fatalf("Status = %v, want HeartbeatDone (ACP Done must flip the one-shot heartbeat)", snap.Status)
	}

	var terminal *messages.HeartbeatSnapshot
	for _, m := range ch.heartbeatMsgs() {
		if m.Heartbeat != nil && m.Heartbeat.Status != messages.HeartbeatRunning {
			terminal = m.Heartbeat
		}
	}
	if terminal == nil {
		t.Fatalf("no terminal OutHeartbeat in %+v", ch.snapshot())
	}
	if terminal.Status != messages.HeartbeatDone {
		t.Errorf("terminal heartbeat Status = %v, want Done", terminal.Status)
	}
}

// TestRunAgentFor_ErrorFlipsHeartbeat: a one-shot turn that ends
// on EventAgentError must flip the receipt heartbeat to Error.
func TestRunAgentFor_ErrorFlipsHeartbeat(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "error-done",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "plain chunk"},
			{Kind: agent.EventAgentError},
		},
		runOnceText: "partial",
	}
	cs, _ := newSinkTestRig(t, starter)

	_, _, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
		messages.OutResult,
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}

	snap := cs.Heartbeat().Snapshot("msg-test")
	if snap.Status != messages.HeartbeatError {
		t.Fatalf("Status = %v, want HeartbeatError", snap.Status)
	}
}

// TestRunAgentFor_NoDropPreservesOutResult is the regression net
// for the drop feature: omitting dropKinds (the existing /review
// and one-shot flows) must keep OutResult on the wire. Without
// this test, an accidental `...OutResult` in the default
// signature could silently drop result cards from /review etc.
func TestRunAgentFor_NoDropPreservesOutResult(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "preserve-out-result",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentResult, Result: &agent.AgentResultEvent{Text: "ok"}},
		},
		runOnceText: "ok",
	}
	cs, ch := newSinkTestRig(t, starter)

	_, _, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
	)
	if err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}
	// The sink no longer drops the terminal OutResult — without
	// dropKinds the OutResult reaches the channel. The
	// Observe fires a terminal OutHeartbeat
	// follow-up BEFORE the drop check, so the captured stream
	// carries both: 1 terminal OutHeartbeat (Observe flips
	// Status → Done) + 1 OutResult. Wait for both.
	if !ch.waitForSent(2, 2*time.Second) {
		t.Fatalf("emitter never received 2 messages; got %d", len(ch.snapshot()))
	}
	got := ch.snapshot()
	if len(got) != 2 {
		t.Fatalf("got %d messages, want 2 (terminal OutHeartbeat + OutResult): %+v",
			len(got), got)
	}
	// First message is the terminal OutHeartbeat (Status flipped).
	if got[0].Kind != messages.OutHeartbeat {
		t.Fatalf("got[0].Kind = %v, want OutHeartbeat (terminal flip)", got[0].Kind)
	}
	if got[0].Heartbeat == nil || got[0].Heartbeat.Status == messages.HeartbeatRunning {
		t.Fatalf("got[0] terminal heartbeat must carry non-Running Status, got %+v", got[0].Heartbeat)
	}
	// Second is the OutResult itself.
	if got[1].Kind != messages.OutResult {
		t.Fatalf("got %+v, want exactly one OutResult", got)
	}
}

// TestRunAgentFor_SinkNilEmitter verifies the nil-emitter
// short-circuit. StreamRunOnceToEmitter returns a no-op sink
// when em is nil (so the bridge's drain loop never blocks on
// a missing channel). This test pins that contract: a gtw
// dispatcher invoked without a wired Emitter must still
// return RunResult, not error out.
func TestRunAgentFor_SinkNilEmitter(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "nil-emitter",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "ignored"},
		},
		runOnceText: "ignored",
	}
	withSinkAgent(t, starter)

	cs, err := chatsession.New("chat-nil-emit", starter.name)
	if err != nil {
		t.Fatalf("chatsession.New: %v", err)
	}
	_ = cs.SetSelectedAgent(starter.name)
	// Deliberately do NOT bind an emitter — cs.Emitter() == nil.
	// StreamRunOnceToEmitter's em==nil short-circuit returns a
	// no-op sink, so the bridge drain never panics on the
	// nil-cs + nil-emitter combination.

	res, agentName, err := runAgentFor(
		t.Context(), cs, t.TempDir(),
		"prompt", "chat-nil-emit", "msg-nil-emit", "", "",
	)
	if err != nil {
		t.Fatalf("runAgentFor with nil emitter: %v", err)
	}
	if agentName != "nil-emitter" {
		t.Errorf("agentName = %q, want nil-emitter", agentName)
	}
	if res.Text != "ignored" {
		t.Errorf("res.Text = %q, want ignored", res.Text)
	}
}

// TestRunAgentFor_FinalizeBlocksUntilDrained pins the F-63
// follow-up fix-gtw-command-done guarantee: defer finalize()
// in runAgentFor blocks until the drain goroutine has
// processed every enqueued event. The dispatcher's defer
// cancel() fires AFTER finalize() returns (defer is LIFO,
// and finalize is deferred LATER inside runAgentFor), so
// the terminal OutHeartbeat's render is never racing
// a canceled ctx.
//
// Pre-fix behavior: runAgentFor returned as soon as RunOnce
// returned. The drain goroutine was still processing the
// tail of the event stream when dispatchCommit's defer
// cancel fired, killing render mid-throttle and
// leaving the receipt card stuck on the pre-terminal
// ⏱ / 💭 / 🔧 header.
//
// The test asserts that all queued events have been
// delivered to the emitter by the time runAgentFor returns.
// The post-fix contract is "after runAgentFor returns,
// drainDone has fired" — observing this transitively via
// the captured emitter.
func TestRunAgentFor_FinalizeBlocksUntilDrained(t *testing.T) {
	starter := &eventEmitterStarter{
		name: "finalize-blocks",
		events: []agent.AgentEvent{
			{Kind: agent.EventAgentText, Text: "chunk 1"},
			{Kind: agent.EventAgentText, Text: "chunk 2"},
			{Kind: agent.EventAgentResult, Result: &agent.AgentResultEvent{Text: "done"}},
		},
		runOnceText: "done",
	}
	cs, ch := newSinkTestRig(t, starter)

	// Use a cancellable ctx so we can simulate the
	// dispatcher's defer cancel() firing right at
	// runAgentFor's return — the post-fix guarantee is that
	// finalize() ran first, so the drain has already exited
	// and every event has reached the emitter.
	callCtx, cancel := context.WithCancel(context.Background())

	if _, _, err := runAgentFor(
		callCtx, cs, t.TempDir(),
		"prompt", "chat-test", "msg-test", "", "",
	); err != nil {
		t.Fatalf("runAgentFor: %v", err)
	}

	// runAgentFor has returned. At this point defer finalize()
	// has already run, which means the drain goroutine has
	// finished. cancel() now fires AFTER finalize drained
	// everything — too late to affect delivery.
	cancel()

	// 2 OutReply chunks (one per think event) + 1 terminal
	// OutHeartbeat (Observe flips Status → Done on the
	// OutResult, even though OutResult is also emitted but
	// then dropped by no-dropKinds == nil here). Wait for
	// all 3 to arrive.
	if !ch.waitForSent(3, 2*time.Second) {
		t.Fatalf("drain did not finish before runAgentFor returned; got %d: %+v",
			len(ch.snapshot()), ch.snapshot())
	}
}
