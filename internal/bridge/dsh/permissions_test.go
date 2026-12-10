package dsh

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/dsh/host"
	"github.com/cnlangzi/nightme/internal/messages"
)

func TestQuestionAnswerFor_MatchingLabel(t *testing.T) {
	qs := []questionPayload{
		{
			ID: "q-trigger",
			Options: []AskUserQuestionOption{
				{Label: "仅 REPL 启动(裸 nightme)"},
				{Label: "REPL + 所有 CLI 子命令"},
			},
		},
		{
			ID: "q-source",
			Options: []AskUserQuestionOption{
				{Label: "GitHub Releases API"},
				{Label: "go-github-selfupdate"},
			},
		},
	}
	got, err := questionAnswerFor(qs, "仅 REPL 启动(裸 nightme)")
	if err != nil {
		t.Fatalf("questionAnswerFor: %v", err)
	}
	if len(got.Answers) != 2 {
		t.Fatalf("answers = %d, want 2", len(got.Answers))
	}
	if got.Answers[0].ID != "q-trigger" || len(got.Answers[0].Selected) != 1 || got.Answers[0].Selected[0] != "仅 REPL 启动(裸 nightme)" {
		t.Errorf("answer[0] = %+v, want selected first option", got.Answers[0])
	}
	if got.Answers[0].Custom != "" {
		t.Errorf("answer[0].Custom = %q, want empty", got.Answers[0].Custom)
	}
	if got.Answers[1].ID != "q-source" || len(got.Answers[1].Selected) != 0 {
		t.Errorf("answer[1] = %+v, want empty selected", got.Answers[1])
	}
}

func TestQuestionAnswerFor_CustomFallback(t *testing.T) {
	qs := []questionPayload{
		{ID: "q1", Options: []AskUserQuestionOption{{Label: "A"}, {Label: "B"}}},
		{ID: "q2", Options: []AskUserQuestionOption{{Label: "C"}}},
	}
	got, err := questionAnswerFor(qs, "进启动REPL时")
	if err != nil {
		t.Fatalf("questionAnswerFor: %v", err)
	}
	if got.Answers[0].Custom != "进启动REPL时" {
		t.Errorf("custom = %q, want typed text", got.Answers[0].Custom)
	}
	if len(got.Answers[0].Selected) != 0 {
		t.Errorf("selected = %v, want empty when using custom", got.Answers[0].Selected)
	}
	if got.Answers[1].Custom != "" || len(got.Answers[1].Selected) != 0 {
		t.Errorf("answer[1] = %+v, want empty", got.Answers[1])
	}
}

func TestQuestionAnswerFor_CorruptBatch(t *testing.T) {
	qs := []questionPayload{{ID: "q1", Options: []AskUserQuestionOption{{Label: "A"}}}}
	_, err := questionAnswerFor(qs, messages.QuestionBatchPrefix+"{")
	if err == nil {
		t.Fatal("want error for prefix plus invalid JSON")
	}
}

func TestQuestionAnswerFor_MissingID(t *testing.T) {
	_, err := questionAnswerFor([]questionPayload{{Question: "no id"}}, "x")
	if err == nil {
		t.Fatal("want error for missing question id")
	}
}

func TestQuestionAnswerFor_BatchPicks(t *testing.T) {
	qs := []questionPayload{
		{ID: "q-trigger", Options: []AskUserQuestionOption{{Label: "仅 REPL 启动(裸 nightme)"}}},
		{ID: "q-source", Options: []AskUserQuestionOption{{Label: "GitHub Releases API"}}},
	}
	payload := messages.EncodeQuestionPicks([]messages.QuestionPick{
		{ID: "q-trigger", Selected: []string{"仅 REPL 启动(裸 nightme)"}},
		{ID: "q-source", Selected: []string{"GitHub Releases API"}},
	})
	got, err := questionAnswerFor(qs, payload)
	if err != nil {
		t.Fatalf("questionAnswerFor: %v", err)
	}
	if len(got.Answers) != 2 {
		t.Fatalf("answers = %d, want 2", len(got.Answers))
	}
	if got.Answers[0].ID != "q-trigger" || len(got.Answers[0].Selected) != 1 || got.Answers[0].Selected[0] != "仅 REPL 启动(裸 nightme)" {
		t.Errorf("answer[0] = %+v", got.Answers[0])
	}
	if got.Answers[1].ID != "q-source" || len(got.Answers[1].Selected) != 1 || got.Answers[1].Selected[0] != "GitHub Releases API" {
		t.Errorf("answer[1] = %+v", got.Answers[1])
	}
}

func TestQuestionAnswerFor_BatchCustom(t *testing.T) {
	qs := []questionPayload{
		{ID: "q1", Options: []AskUserQuestionOption{{Label: "A"}, {Label: "B"}}},
		{ID: "q2", Options: []AskUserQuestionOption{{Label: "C"}}},
	}
	payload := messages.EncodeQuestionPicks([]messages.QuestionPick{
		{ID: "q1", Selected: []string{}, Custom: "都不选，改用 daemon"},
		{ID: "q2", Selected: []string{}},
	})
	got, err := questionAnswerFor(qs, payload)
	if err != nil {
		t.Fatalf("questionAnswerFor: %v", err)
	}
	if got.Answers[0].Custom != "都不选，改用 daemon" || len(got.Answers[0].Selected) != 0 {
		t.Errorf("answer[0] = %+v, want custom with empty selected", got.Answers[0])
	}
	if got.Answers[1].Custom != "" || len(got.Answers[1].Selected) != 0 {
		t.Errorf("answer[1] = %+v, want skip", got.Answers[1])
	}
}

func TestQuestionAnswerFor_BatchSkip(t *testing.T) {
	qs := []questionPayload{
		{ID: "q1", Options: []AskUserQuestionOption{{Label: "A"}}},
		{ID: "q2", Options: []AskUserQuestionOption{{Label: "B"}}},
	}
	payload := messages.EncodeQuestionPicks([]messages.QuestionPick{
		{ID: "q1", Selected: []string{}},
		{ID: "q2", Selected: []string{"B"}},
	})
	got, err := questionAnswerFor(qs, payload)
	if err != nil {
		t.Fatalf("questionAnswerFor: %v", err)
	}
	if len(got.Answers[0].Selected) != 0 {
		t.Errorf("answer[0].Selected = %v, want skip", got.Answers[0].Selected)
	}
	if len(got.Answers[1].Selected) != 1 || got.Answers[1].Selected[0] != "B" {
		t.Errorf("answer[1] = %+v", got.Answers[1])
	}
}

func TestQuestionAnswerFor_BatchMultiKeepsSelectedAndCustom(t *testing.T) {
	qs := []questionPayload{
		{ID: "q1", Options: []AskUserQuestionOption{{Label: "A"}, {Label: "B"}}, Multi: true},
		{ID: "q2", Options: []AskUserQuestionOption{{Label: "C"}}},
	}
	payload := messages.EncodeQuestionPicks([]messages.QuestionPick{
		{ID: "q1", Selected: []string{"A", "B"}, Custom: "还有别的"},
		{ID: "q2", Selected: []string{"C"}, Custom: "typed"},
	})
	got, err := questionAnswerFor(qs, payload)
	if err != nil {
		t.Fatalf("questionAnswerFor: %v", err)
	}
	if len(got.Answers) != 2 {
		t.Fatalf("answers = %d, want 2", len(got.Answers))
	}
	if len(got.Answers[0].Selected) != 2 || got.Answers[0].Selected[0] != "A" || got.Answers[0].Selected[1] != "B" {
		t.Errorf("answer[0].Selected = %v, want [A B]", got.Answers[0].Selected)
	}
	if got.Answers[0].Custom != "还有别的" {
		t.Errorf("answer[0].Custom = %q", got.Answers[0].Custom)
	}
	// A single-choice question still rejects custom combined with
	// selected.
	if len(got.Answers[1].Selected) != 0 {
		t.Errorf("answer[1].Selected = %v, want empty", got.Answers[1].Selected)
	}
	if got.Answers[1].Custom != "typed" {
		t.Errorf("answer[1].Custom = %q", got.Answers[1].Custom)
	}
}

func TestHandleQuestionRequested_PassesMultiFlag(t *testing.T) {
	mock := newRespondMock(t)
	cli := mock.installGlobal(t)
	d := newTestDriver(cli, "/tmp/ws")
	d.sessionID = "session-multi"
	setTestHostClientID(t, "test-client-id")
	t.Cleanup(func() { close(d.closed) })

	d.handleQuestionRequested("rpc-q-multi", muxQuestionRequested{
		SessionID: d.sessionID,
		Questions: []questionPayload{
			{
				ID:       "q-many",
				Header:   "Many",
				Question: "which ones?",
				Options:  []AskUserQuestionOption{{Label: "A"}, {Label: "B"}},
				Multi:    true,
			},
			{
				ID:       "q-one",
				Header:   "One",
				Question: "which one?",
				Options:  []AskUserQuestionOption{{Label: "C"}},
			},
		},
	})

	select {
	case ev := <-d.events:
		if ev.Kind != agent.EventAgentPermission {
			t.Fatalf("kind = %v, want EventAgentPermission", ev.Kind)
		}
		if len(ev.Permission.Questions) != 2 {
			t.Fatalf("questions = %d, want 2", len(ev.Permission.Questions))
		}
		if !ev.Permission.Questions[0].Multi {
			t.Errorf("multi question = %+v, want Multi", ev.Permission.Questions[0])
		}
		if ev.Permission.Questions[1].Multi {
			t.Errorf("single question = %+v, want no Multi", ev.Permission.Questions[1])
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for permission event")
	}
}

func TestSendPermission_QuestionUsesWaterfallAnswerBatch(t *testing.T) {
	mock := newRespondMock(t)
	cli := mock.installGlobal(t)
	d := newTestDriver(cli, "/tmp/ws")
	d.sessionID = "session-6292d9e4-5039-40ee-9a53-a408bddb1773"
	setTestHostClientID(t, "test-client-id")
	t.Cleanup(func() { close(d.closed) })

	d.handleQuestionRequested("rpc-q-1", muxQuestionRequested{
		SessionID: d.sessionID,
		Questions: []questionPayload{
			{
				ID:       "q-trigger",
				Header:   "Trigger",
				Question: "何时检查版本?",
				Options: []AskUserQuestionOption{
					{Label: "仅 REPL 启动(裸 nightme)"},
					{Label: "REPL + 所有 CLI 子命令"},
				},
			},
			{
				ID:       "q-source",
				Header:   "Source",
				Question: "怎么查?",
				Options:  []AskUserQuestionOption{{Label: "GitHub Releases API"}},
			},
		},
	})

	select {
	case ev := <-d.events:
		if ev.Kind != agent.EventAgentPermission {
			t.Fatalf("kind = %v, want EventAgentPermission", ev.Kind)
		}
		if len(ev.Permission.Options) != 2 {
			t.Errorf("options = %v, want first question labels only", ev.Permission.Options)
		}
		if len(ev.Permission.Questions) != 2 {
			t.Errorf("questions = %d, want 2", len(ev.Permission.Questions))
		}
		if ev.Permission.Questions[0].ID != "q-trigger" || ev.Permission.Questions[1].ID != "q-source" {
			t.Errorf("question ids = %q / %q", ev.Permission.Questions[0].ID, ev.Permission.Questions[1].ID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for permission event")
	}

	if err := d.SendPermission("仅 REPL 启动(裸 nightme)"); err != nil {
		t.Fatalf("SendPermission: %v", err)
	}
	if mock.count.Load() != 1 {
		t.Fatalf("waterfall result calls = %d, want 1", mock.count.Load())
	}

	env := decodeWaterfallResult(t, mock.body())
	if env.Method != "$events/result" {
		t.Errorf("method = %q, want $events/result", env.Method)
	}
	if env.Payload.Args.EventID != "rpc-q-1" {
		t.Errorf("eventId = %q, want rpc-q-1", env.Payload.Args.EventID)
	}
	if env.Payload.Args.Outcome.Kind != "result" {
		t.Errorf("outcome.kind = %q, want result", env.Payload.Args.Outcome.Kind)
	}
	var answers host.QuestionAnswer
	if err := json.Unmarshal(env.Payload.Args.Outcome.Value, &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if len(answers.Answers) != 2 {
		t.Fatalf("answers = %d, want 2", len(answers.Answers))
	}
	if answers.Answers[0].ID != "q-trigger" || len(answers.Answers[0].Selected) != 1 || answers.Answers[0].Selected[0] != "仅 REPL 启动(裸 nightme)" {
		t.Errorf("answers[0] = %+v", answers.Answers[0])
	}
	if answers.Answers[1].ID != "q-source" || answers.Answers[1].Selected == nil || len(answers.Answers[1].Selected) != 0 {
		t.Errorf("answers[1] = %+v, want empty selected slice", answers.Answers[1])
	}
	if answers.Answers[0].Custom != "" {
		t.Errorf("answers[0].Custom = %q, want omitted/empty", answers.Answers[0].Custom)
	}
}

func TestSendPermission_ApprovalStillUsesOutcome(t *testing.T) {
	mock := newRespondMock(t)
	cli := mock.installGlobal(t)
	d := newTestDriver(cli, "/tmp/ws")
	d.sessionID = "session-approval"
	setTestHostClientID(t, "test-client-id")
	t.Cleanup(func() { close(d.closed) })

	d.handleApprovalRequested("rpc-appr-1", muxApprovalRequested{
		SessionID:  d.sessionID,
		ApprovalID: "appr-1",
		ToolName:   "Bash",
		Reason:     "run ls",
	})
	select {
	case <-d.events:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approval event")
	}

	if err := d.SendPermission("approved"); err != nil {
		t.Fatalf("SendPermission: %v", err)
	}
	env := decodeWaterfallResult(t, mock.body())
	if env.Method != "$events/result" {
		t.Errorf("method = %q, want $events/result", env.Method)
	}
	if env.Payload.Args.EventID != "rpc-appr-1" {
		t.Errorf("eventId = %q, want rpc-appr-1 (the waterfall eventId, not the approvalId)", env.Payload.Args.EventID)
	}
	var outcome string
	if err := json.Unmarshal(env.Payload.Args.Outcome.Value, &outcome); err != nil {
		t.Fatalf("decode outcome: %v", err)
	}
	if outcome != "allowed-once" {
		t.Errorf("outcome = %q, want allowed-once", outcome)
	}
}

func TestSendPermission_AllowOnceLabel(t *testing.T) {
	mock := newRespondMock(t)
	cli := mock.installGlobal(t)
	d := newTestDriver(cli, "/tmp/ws")
	d.sessionID = "session-allow-once"
	setTestHostClientID(t, "test-client-id")
	t.Cleanup(func() { close(d.closed) })

	d.handleApprovalRequested("rpc-appr-2", muxApprovalRequested{
		SessionID:  d.sessionID,
		ApprovalID: "appr-2",
		ToolName:   "Bash",
		Reason:     "escalate sandbox",
	})
	select {
	case ev := <-d.events:
		if ev.Permission == nil || ev.Permission.Kind != agent.PermissionKindApproval {
			t.Fatalf("kind = %+v, want approval", ev.Permission)
		}
		if len(ev.Permission.Options) != 2 || ev.Permission.Options[0] != approvalAllowOnce {
			t.Errorf("options = %v, want Allow once / Reject", ev.Permission.Options)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approval event")
	}
	if err := d.SendPermission(approvalAllowOnce); err != nil {
		t.Fatalf("SendPermission: %v", err)
	}
	env := decodeWaterfallResult(t, mock.body())
	if env.Payload.Args.EventID != "rpc-appr-2" {
		t.Errorf("eventId = %q, want the waterfall eventId rpc-appr-2 (not the approvalId)", env.Payload.Args.EventID)
	}
	var outcome string
	if err := json.Unmarshal(env.Payload.Args.Outcome.Value, &outcome); err != nil {
		t.Fatalf("decode outcome: %v", err)
	}
	if outcome != "allowed-once" {
		t.Errorf("outcome = %q, want allowed-once", outcome)
	}
}

func TestDropPendingByRPCID_DropsWithoutRespond(t *testing.T) {
	// dsh 0.1.2-rc.1 dropped the mux approval/resolved frame in
	// favour of host waterfall cancel; this test pins the new
	// contract: dropPendingByRPCID (the path handleHostFrame uses
	// for host/cancel on a waterfall) drains the pending channel
	// without answering the host, so a subsequent SendPermission
	// from the runtime finds nothing to answer.
	mock := newRespondMock(t)
	cli := mock.installGlobal(t)
	d := newTestDriver(cli, "/tmp/ws")
	d.sessionID = "session-cancel"
	t.Cleanup(func() { close(d.closed) })

	d.handleApprovalRequested("rpc-cancel-1", muxApprovalRequested{
		SessionID:  d.sessionID,
		ApprovalID: "appr-cancel-1",
		ToolName:   "Bash",
		Reason:     "git add",
	})
	select {
	case <-d.events:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approval event")
	}

	if !d.dropPendingByRPCID("rpc-cancel-1") {
		t.Fatal("dropPendingByRPCID returned false on live entry")
	}
	if mock.count.Load() != 0 {
		t.Fatalf("waterfall result calls = %d, want 0 (cancel must not answer the host)", mock.count.Load())
	}
	if err := d.SendPermission(approvalAllowOnce); err == nil {
		t.Fatal("SendPermission after host cancel should fail (no pending)")
	}
}

// TestSendPermission_FailingRPCKeepsPendingEntry pins the new
// contract: when /api/$events/result fails (or fires before the
// $events ready frame populates clientId), the pending FIFO entry
// must stay alive so a retry can re-route through the same rpcID.
// Pre-fix the entry was deleted before the RPC call, so a transient
// failure or a quick first-click race lost the user's answer.
func TestSendPermission_FailingRPCKeepsPendingEntry(t *testing.T) {
	mock := newRespondMock(t)
	cli := mock.installGlobal(t)
	d := newTestDriver(cli, "/tmp/ws")
	d.sessionID = "session-retry"
	t.Cleanup(func() { close(d.closed) })

	d.handleApprovalRequested("rpc-retry-1", muxApprovalRequested{
		SessionID:  d.sessionID,
		ApprovalID: "appr-retry-1",
		ToolName:   "Bash",
		Reason:     "retry-after-fail",
	})
	select {
	case <-d.events:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approval event")
	}

	// Simulate "no ready frame yet" by leaving the captured
	// clientId empty; SendPermission must return the
	// empty-clientId error and leave the pending entry alive.
	// The reset lives in host/ (the dsh-level var moved there
	// to close the dispatch-vs-handler install race — see host/host_state.go).
	host.ResetHostClientIDForTest()

	if err := d.SendPermission(approvalAllowOnce); err == nil {
		t.Fatal("SendPermission should fail when clientId is empty")
	}

	d.pendingMu.Lock()
	_, stillPending := d.pendingApprovals["rpc-retry-1"]
	stillInOrder := false
	for _, id := range d.pendingOrder {
		if id == "rpc-retry-1" {
			stillInOrder = true
			break
		}
	}
	d.pendingMu.Unlock()
	if !stillPending {
		t.Fatal("pendingApprovals lost the entry after a failed SendPermission")
	}
	if !stillInOrder {
		t.Fatal("pendingOrder lost the entry after a failed SendPermission")
	}
	if mock.count.Load() != 0 {
		t.Errorf("respond mock fired %d times on failed call", mock.count.Load())
	}
}

// waterfallResultEnvelope is the shape the bridge posts to
// /api/$events/result when it answers a host waterfall frame.
type waterfallResultEnvelope struct {
	Type    string `json:"type"`
	Method  string `json:"method"`
	Payload struct {
		Args struct {
			ClientID string `json:"clientId"`
			EventID  string `json:"eventId"`
			Outcome  struct {
				Kind  string          `json:"kind"`
				Value json.RawMessage `json:"value"`
			} `json:"outcome"`
		} `json:"args"`
	} `json:"payload"`
}

// setTestHostClientID stands in for the host $events ready frame
// (host/stream.go::case "ready" → host.SetHostClientID), which in
// production is what supplies the clientId the answer is keyed on.
func setTestHostClientID(t *testing.T, id string) {
	t.Helper()
	host.SetHostClientID(id)
	t.Cleanup(func() { host.ResetHostClientIDForTest() })
}

// decodeWaterfallResult decodes the captured /api/$events/result
// body.
func decodeWaterfallResult(t *testing.T, body []byte) waterfallResultEnvelope {
	t.Helper()
	var env waterfallResultEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode waterfall result: %v (body=%s)", err, body)
	}
	return env
}

type respondMock struct {
	server *httptest.Server
	count  atomic.Int64
	raw    atomic.Value
}

func newRespondMock(t *testing.T) *respondMock {
	t.Helper()
	m := &respondMock{}
	mux := http.NewServeMux()
	// Host waterfall path (dsh 0.1.2-rc.1) — the only place the
	// bridge answers a pending approval / question.
	mux.HandleFunc("/api/$events/result", func(w http.ResponseWriter, r *http.Request) {
		m.count.Add(1)
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		m.raw.Store(append([]byte(nil), body...))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":true}`))
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *respondMock) installGlobal(t *testing.T) *host.Client {
	t.Helper()
	cli := host.New(m.server.URL, nil)
	host.UnsetGlobal()
	host.SetGlobal(cli)
	t.Cleanup(func() {
		cli.Close()
		host.UnsetGlobal()
	})
	return cli
}

func (m *respondMock) body() []byte {
	v, _ := m.raw.Load().([]byte)
	return v
}
