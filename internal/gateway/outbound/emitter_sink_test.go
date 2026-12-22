package outbound

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
)

// TestDispatchSinkEvent_LogsDroppedEvent covers the one-shot path's
// drop branch: a dropped event never reaches the channel, so the
// debug log is the only trace it leaves.
func TestDispatchSinkEvent_LogsDroppedEvent(t *testing.T) {
	t.Run("dropped event is logged", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		dispatchSinkEvent(context.Background(), &fakeChannel{name: "test"}, nil, logger,
			"oc_test", "om_test_1", "pi", agent.AgentEvent{Kind: agent.EventAgentDone}, nil)

		out := buf.String()
		if !strings.Contains(out, "Translate dropped event") {
			t.Errorf("expected a dropped-event log record, got %q", out)
		}
		if !strings.Contains(out, "chat_id=oc_test") {
			t.Errorf("expected chat_id=oc_test in log record, got %q", out)
		}
		if !strings.Contains(out, "kind=done") {
			t.Errorf("expected kind=done in log record, got %q", out)
		}
	})

	t.Run("nil logger does not panic", func(t *testing.T) {
		dispatchSinkEvent(context.Background(), &fakeChannel{name: "test"}, nil, nil,
			"oc_test", "om_test_1", "pi", agent.AgentEvent{Kind: agent.EventAgentDone}, nil)
	})
}

// TestDispatchSinkEvent_DropsPermission: the one-shot path answers
// approvals itself, so a permission event produces no outbound
// message. A card here would carry no AS key and a click would
// land on the live chat agent's pending request.
func TestDispatchSinkEvent_DropsPermission(t *testing.T) {
	fc := &fakeChannel{name: "test"}
	dispatchSinkEvent(context.Background(), fc, nil, nil,
		"oc_test", "om_test_1", "kiro", agent.AgentEvent{
			Kind: agent.EventAgentPermission,
			Permission: &agent.AgentPermissionRequest{
				RequestID: "acp:1",
				Tool:      "Write File",
				Options:   []string{"Allow"},
			},
		}, nil)
	if fc.sendCalls != 0 {
		t.Errorf("permission event produced %d outbound messages, want 0", fc.sendCalls)
	}
}

// TestDispatchSinkEvent_ForwardsTextAndTool: dropping permission
// cards must not drop the rest of the turn.
func TestDispatchSinkEvent_ForwardsTextAndTool(t *testing.T) {
	fc := &fakeChannel{name: "test"}
	dispatchSinkEvent(context.Background(), fc, nil, nil,
		"oc_test", "om_test_1", "kiro", agent.AgentEvent{
			Kind: agent.EventAgentText,
			Text: "working",
		}, nil)
	if fc.sendCalls != 1 {
		t.Fatalf("text event produced %d outbound messages, want 1", fc.sendCalls)
	}

	dispatchSinkEvent(context.Background(), fc, nil, nil,
		"oc_test", "om_test_1", "kiro", agent.AgentEvent{
			Kind:      agent.EventAgentToolStart,
			ToolStart: &agent.AgentToolStartEvent{ID: "t1", Name: "Bash"},
		}, nil)
	if fc.sendCalls != 2 {
		t.Errorf("tool event produced %d outbound messages, want 2", fc.sendCalls)
	}
}

// TestDispatchSinkEvent_SettledDoneFlipsHeartbeat: ACP-family
// bridges end a turn with EventAgentDone, which Translate drops.
// The one-shot sink still has to flip the receipt heartbeat.
func TestDispatchSinkEvent_SettledDoneFlipsHeartbeat(t *testing.T) {
	cs, err := chatsession.New("oc_test", "kiro")
	if err != nil {
		t.Fatalf("chatsession.New: %v", err)
	}
	fc := &fakeChannel{name: "test"}
	dispatchSinkEvent(context.Background(), fc, cs, nil,
		"oc_test", "om_test_1", "kiro",
		agent.AgentEvent{
			Kind: agent.EventAgentDone,
			Done: &agent.AgentDoneEvent{Reason: "settled"},
		}, nil)

	snap := cs.Heartbeat().Snapshot("om_test_1")
	if snap.Status != messages.HeartbeatDone {
		t.Fatalf("Status = %v, want HeartbeatDone", snap.Status)
	}
	if fc.sendCalls != 1 {
		t.Fatalf("sendCalls = %d, want 1 terminal OutHeartbeat", fc.sendCalls)
	}
	if fc.lastSent.Kind != messages.OutHeartbeat {
		t.Fatalf("last sent kind = %v, want OutHeartbeat", fc.lastSent.Kind)
	}
	if fc.lastSent.Heartbeat == nil || fc.lastSent.Heartbeat.Status != messages.HeartbeatDone {
		t.Fatalf("terminal heartbeat = %+v, want Status=Done", fc.lastSent.Heartbeat)
	}
}

// TestDispatchSinkEvent_ErrorFlipsHeartbeat: EventAgentError is
// not a heartbeat terminal kind after Translate (OutError, or a
// drop when Diagnostic is nil). The one-shot sink maps it to
// OutPromptEnded so the receipt leaves Running.
func TestDispatchSinkEvent_ErrorFlipsHeartbeat(t *testing.T) {
	cs, err := chatsession.New("oc_test", "kiro")
	if err != nil {
		t.Fatalf("chatsession.New: %v", err)
	}
	fc := &fakeChannel{name: "test"}
	dispatchSinkEvent(context.Background(), fc, cs, nil,
		"oc_test", "om_test_1", "kiro",
		agent.AgentEvent{Kind: agent.EventAgentError}, nil)

	snap := cs.Heartbeat().Snapshot("om_test_1")
	if snap.Status != messages.HeartbeatError {
		t.Fatalf("Status = %v, want HeartbeatError", snap.Status)
	}
	if fc.sendCalls != 1 {
		t.Fatalf("sendCalls = %d, want 1 terminal OutHeartbeat", fc.sendCalls)
	}
	if fc.lastSent.Heartbeat == nil || fc.lastSent.Heartbeat.Status != messages.HeartbeatError {
		t.Fatalf("terminal heartbeat = %+v, want Status=Error", fc.lastSent.Heartbeat)
	}
}
