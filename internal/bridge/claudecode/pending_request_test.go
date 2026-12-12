package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// ─── helpers ───

// newAskDriver wires a driver with a stdin pipe and an events
// channel, so a test can arm a question and read the card back. The
// returned reader is the only reader of the pipe.
func newAskDriver(t *testing.T) (d *driver, w *os.File, sr *stdinReader) {
	t.Helper()
	d, w, r := newStdinPipeDriver()
	d.events = make(chan agent.AgentEvent, 8)
	return d, w, newStdinReader(r)
}

// armAsk arms one request with the given questions and emits the
// cards. It returns the keys the cards carry, in order.
func armAsk(t *testing.T, d *driver, toolUseID string, questions []Question) []string {
	t.Helper()
	armedEvents, done := d.armPendingAsk(toolUseID, questions, false)
	emitAskCards(questions, armedEvents)
	close(armedEvents)
	<-done

	keys := make([]string, 0, len(questions))
	for range questions {
		select {
		case ev := <-d.events:
			if ev.Kind != agent.EventAgentPermission || ev.Permission == nil {
				t.Fatalf("event = %v, want EventAgentPermission", ev.Kind)
			}
			keys = append(keys, ev.Permission.RequestID)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for permission event")
		}
	}
	return keys
}

// stdinReader reads the driver's stdin in the background. A read that
// times out must not steal the next line, so the reads never race.
type stdinReader struct {
	lines chan string
}

func newStdinReader(r io.Reader) *stdinReader {
	sr := &stdinReader{lines: make(chan string, 8)}
	go func() {
		defer close(sr.lines)
		buf := make([]byte, 64*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				line := strings.TrimSuffix(string(buf[:n]), "\n")
				sr.lines <- line
			}
			if err != nil {
				return
			}
		}
	}()
	return sr
}

// next returns the next line, or "" when none arrives within the
// timeout.
func (sr *stdinReader) next(timeout time.Duration) string {
	select {
	case line, ok := <-sr.lines:
		if !ok {
			return ""
		}
		return line
	case <-time.After(timeout):
		return ""
	}
}

// toolResultFrame is the shape of the answer the bridge writes back
// for a tool_use question.
type toolResultFrame struct {
	Message struct {
		Content []struct {
			Type      string `json:"type"`
			ToolUseID string `json:"tool_use_id"`
			Content   any    `json:"content"`
		} `json:"content"`
	} `json:"message"`
}

// ─── tests ───

func TestAsk_SingleQuestionStampsRequestID(t *testing.T) {
	d, w, _ := newAskDriver(t)
	defer w.Close()

	keys := armAsk(t, d, "toolu_1", []Question{askTestQuestion()})
	if len(keys) != 1 {
		t.Fatalf("cards = %d, want 1", len(keys))
	}
	if keys[0] != "cc:toolu_1" {
		t.Fatalf("key = %q, want cc:toolu_1", keys[0])
	}
}

func TestAsk_MultipleQuestionsFanOutOneCardEach(t *testing.T) {
	d, w, _ := newAskDriver(t)
	defer w.Close()

	questions := []Question{
		{Question: "Which database?", Header: "DB", Options: []Option{{Label: "PostgreSQL"}, {Label: "SQLite"}}},
		{Question: "Which cache?", Header: "Cache", Options: []Option{{Label: "Redis"}, {Label: "Memcached"}}},
	}
	keys := armAsk(t, d, "toolu_1", questions)
	if len(keys) != 2 {
		t.Fatalf("cards = %d, want 2", len(keys))
	}
	if keys[0] != "cc:toolu_1#0" || keys[1] != "cc:toolu_1#1" {
		t.Fatalf("keys = %v, want [cc:toolu_1#0 cc:toolu_1#1]", keys)
	}
}

func TestAsk_MultipleQuestionsAnswerOneCardAtATime(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	questions := []Question{
		{Question: "Which database?", Header: "DB", Options: []Option{{Label: "PostgreSQL"}, {Label: "SQLite"}}},
		{Question: "Which cache?", Header: "Cache", Options: []Option{{Label: "Redis"}, {Label: "Memcached"}}},
	}
	armAsk(t, d, "toolu_1", questions)

	// The second question first: the request is not finished yet, so
	// nothing goes back to cc.
	if err := d.SendPermissionFor("cc:toolu_1#1", "Redis"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	if line := r.next(200 * time.Millisecond); line != "" {
		t.Fatalf("stdin got %q before every question was answered", line)
	}

	if err := d.SendPermissionFor("cc:toolu_1#0", "PostgreSQL"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	line := r.next(2 * time.Second)
	var frame toolResultFrame
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("unmarshal: %v\nline: %s", err, line)
	}
	if len(frame.Message.Content) != 1 {
		t.Fatalf("content count = %d, want 1", len(frame.Message.Content))
	}
	if frame.Message.Content[0].ToolUseID != "toolu_1" {
		t.Errorf("tool_use_id = %q, want toolu_1", frame.Message.Content[0].ToolUseID)
	}
	content, ok := frame.Message.Content[0].Content.([]any)
	if !ok {
		t.Fatalf("content = %v, want an array of per-question answers", frame.Message.Content[0].Content)
	}
	if len(content) != 2 {
		t.Fatalf("answers = %v, want 2", content)
	}
	if content[0] != "PostgreSQL" || content[1] != "Redis" {
		t.Fatalf("answers = %v, want [PostgreSQL Redis]", content)
	}
}

func TestAsk_RepeatedClickOnOneCardRecordsOnce(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	questions := []Question{
		{Question: "Which database?", Header: "DB", Options: []Option{{Label: "PostgreSQL"}, {Label: "SQLite"}}},
		{Question: "Which cache?", Header: "Cache", Options: []Option{{Label: "Redis"}, {Label: "Memcached"}}},
	}
	armAsk(t, d, "toolu_1", questions)

	if err := d.SendPermissionFor("cc:toolu_1#0", "PostgreSQL"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	// The last click on a card wins.
	if err := d.SendPermissionFor("cc:toolu_1#0", "SQLite"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	if err := d.SendPermissionFor("cc:toolu_1#1", "Redis"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}

	line := r.next(2 * time.Second)
	var frame toolResultFrame
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("unmarshal: %v\nline: %s", err, line)
	}
	content, ok := frame.Message.Content[0].Content.([]any)
	if !ok {
		t.Fatalf("content = %v, want an array", frame.Message.Content[0].Content)
	}
	if len(content) != 2 || content[0] != "SQLite" {
		t.Fatalf("answers = %v, want [SQLite Redis]", content)
	}
	if extra := r.next(200 * time.Millisecond); extra != "" {
		t.Fatalf("stdin got a second write %q", extra)
	}
}

func TestAsk_ConcurrentRequestsDoNotOverwriteEachOther(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	armAsk(t, d, "toolu_1", []Question{askTestQuestion()})
	armAsk(t, d, "toolu_2", []Question{askTestQuestion()})

	if err := d.SendPermissionFor("cc:toolu_2", "SQLite"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	line := r.next(2 * time.Second)
	var frame toolResultFrame
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("unmarshal: %v\nline: %s", err, line)
	}
	if frame.Message.Content[0].ToolUseID != "toolu_2" {
		t.Fatalf("tool_use_id = %q, want toolu_2", frame.Message.Content[0].ToolUseID)
	}
	if frame.Message.Content[0].Content != "SQLite" {
		t.Fatalf("content = %v, want SQLite", frame.Message.Content[0].Content)
	}

	pending := d.PendingRequests()
	if len(pending) != 1 || pending[0].ID != "cc:toolu_1" {
		t.Fatalf("pending = %+v, want only cc:toolu_1", pending)
	}
}

func TestAsk_UnknownKeyIsAMiss(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	armAsk(t, d, "toolu_1", []Question{askTestQuestion()})

	if err := d.SendPermissionFor("cc:toolu_missing", "PostgreSQL"); err != agent.ErrNoPendingRequest {
		t.Fatalf("err = %v, want ErrNoPendingRequest", err)
	}
	if line := r.next(200 * time.Millisecond); line != "" {
		t.Fatalf("stdin got %q on a miss", line)
	}
}

func TestAsk_TextFallbackGetsASyntheticKey(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	armedEvents, done := d.armPendingAsk("", []Question{askTestQuestion()}, true)
	emitAskFromText(askTestQuestion(), armedEvents, nil)
	close(armedEvents)
	<-done

	var key string
	select {
	case ev := <-d.events:
		key = ev.Permission.RequestID
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for permission event")
	}
	if key == "" {
		t.Fatal("RequestID is empty")
	}
	if key[:len("cc:text:")] != "cc:text:" {
		t.Fatalf("key = %q, want a cc:text: key", key)
	}

	if err := d.SendPermissionFor(key, "PostgreSQL"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	line := r.next(2 * time.Second)
	var msg struct {
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("unmarshal: %v\nline: %s", err, line)
	}
	if len(msg.Message.Content) != 1 || msg.Message.Content[0].Type != "text" {
		t.Fatalf("content = %+v, want one text block", msg.Message.Content)
	}
	if msg.Message.Content[0].Text != "PostgreSQL" {
		t.Errorf("text = %q, want PostgreSQL", msg.Message.Content[0].Text)
	}
}

func TestAsk_PendingRequestsReportsOneEntryPerRequest(t *testing.T) {
	d, w, _ := newAskDriver(t)
	defer w.Close()

	questions := []Question{
		{Question: "Which database?", Header: "DB", Options: []Option{{Label: "PostgreSQL"}, {Label: "SQLite"}}},
		{Question: "Which cache?", Header: "Cache", Options: []Option{{Label: "Redis"}, {Label: "Memcached"}}},
	}
	armAsk(t, d, "toolu_1", questions)
	armAsk(t, d, "toolu_2", []Question{askTestQuestion()})

	pending := d.PendingRequests()
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2", len(pending))
	}
	if pending[0].ID != "cc:toolu_1" || pending[1].ID != "cc:toolu_2" {
		t.Fatalf("pending ids = %q / %q, want cc:toolu_1 / cc:toolu_2", pending[0].ID, pending[1].ID)
	}
	if pending[0].Kind != agent.PermissionKindQuestion {
		t.Errorf("kind = %q, want %q", pending[0].Kind, agent.PermissionKindQuestion)
	}
	if pending[0].Since.IsZero() {
		t.Error("since = zero, want the arm time")
	}
}

func TestAsk_StopDropsPendingQuestionsWithoutWriting(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	armAsk(t, d, "toolu_1", []Question{askTestQuestion()})

	d.clearPending("stop")

	if line := r.next(200 * time.Millisecond); line != "" {
		t.Fatalf("stdin got %q, want nothing", line)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0", len(pending))
	}
	if err := d.SendPermissionFor("cc:toolu_1", "PostgreSQL"); err != agent.ErrNoPendingRequest {
		t.Fatalf("err = %v, want ErrNoPendingRequest", err)
	}
}

// TestAsk_LogsMissAndDropAsWarn — the two paths an operator has to
// see in the log: a click that hit no request, and the cleanup that
// dropped the requests.
func TestAsk_LogsMissAndDropAsWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	d, w, _ := newAskDriver(t)
	defer w.Close()

	armAsk(t, d, "toolu_1", []Question{askTestQuestion()})

	if err := d.SendPermissionFor("cc:toolu_missing", "PostgreSQL"); err != agent.ErrNoPendingRequest {
		t.Fatalf("err = %v, want ErrNoPendingRequest", err)
	}
	if !strings.Contains(buf.String(), "no pending question for id") {
		t.Errorf("logs = %q, want the miss logged", buf.String())
	}

	buf.Reset()
	d.clearPending("test")
	if !strings.Contains(buf.String(), "dropped pending questions") {
		t.Errorf("logs = %q, want the drop logged", buf.String())
	}
}

// TestAsk_NewDropsPendingQuestions — /clear ends the conversation,
// so the questions it raised die with it. A tool_result for them
// would be wrong.
func TestAsk_NewDropsPendingQuestions(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	armAsk(t, d, "toolu_1", []Question{askTestQuestion()})

	if err := d.New(context.Background()); err != nil {
		t.Fatalf("New: %v", err)
	}
	if pending := d.PendingRequests(); len(pending) != 0 {
		t.Fatalf("pending = %d, want 0", len(pending))
	}
	line := r.next(2 * time.Second)
	if strings.Contains(line, "tool_result") {
		t.Fatalf("stdin got a tool_result for a cleared question: %s", line)
	}
}

// TestAsk_RearmedRequestKeepsItsAnswers — the same tool_use coming
// back is the same request: the answers it collected stay, and the
// request does not queue twice.
func TestAsk_RearmedRequestKeepsItsAnswers(t *testing.T) {
	d, w, r := newAskDriver(t)
	defer w.Close()

	questions := []Question{
		{Question: "Which database?", Header: "DB", Options: []Option{{Label: "PostgreSQL"}, {Label: "SQLite"}}},
		{Question: "Which cache?", Header: "Cache", Options: []Option{{Label: "Redis"}, {Label: "Memcached"}}},
	}
	armAsk(t, d, "toolu_1", questions)
	if err := d.SendPermissionFor("cc:toolu_1#0", "PostgreSQL"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}

	// The same tool_use again.
	armAsk(t, d, "toolu_1", questions)

	pending := d.PendingRequests()
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1 — a re-armed request is the same request", len(pending))
	}
	if err := d.SendPermissionFor("cc:toolu_1#1", "Redis"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	line := r.next(2 * time.Second)
	var frame toolResultFrame
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("unmarshal: %v\nline: %s", err, line)
	}
	content, ok := frame.Message.Content[0].Content.([]any)
	if !ok {
		t.Fatalf("content = %v, want an array", frame.Message.Content[0].Content)
	}
	if len(content) != 2 || content[0] != "PostgreSQL" || content[1] != "Redis" {
		t.Fatalf("answers = %v, want [PostgreSQL Redis]", content)
	}
}

// TestAsk_NewKeepsPendingWhenTheResetFails — a /clear that never
// reaches cc leaves the conversation alive, so the question it is
// still waiting on must stay answerable.
func TestAsk_NewKeepsPendingWhenTheResetFails(t *testing.T) {
	d, w, _ := newAskDriver(t)
	defer w.Close()

	armAsk(t, d, "toolu_1", []Question{askTestQuestion()})

	// Closing the write end makes the next write fail.
	w.Close()
	if err := d.New(context.Background()); err == nil {
		t.Fatal("New should fail when the /clear write fails")
	}
	if pending := d.PendingRequests(); len(pending) != 1 {
		t.Fatalf("pending = %d, want 1 — a failed reset leaves the conversation alone", len(pending))
	}
}
