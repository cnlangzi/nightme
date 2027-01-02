//go:build !windows

// The grok bridge against a fake ACP server.

package grok

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/telemetry"
)

const (
	mockLogEnv = "NIGHTME_GROK_MOCK_LOG"
	mockScript = "../../testdata/grok_acp_mock.py"
)

type mockStartup struct {
	Argv             []string `json:"argv"`
	DisableTelemetry *string  `json:"disableTelemetry"`
	XAIAPIKeyPresent bool     `json:"xaiApiKeyPresent"`
}

type mockFrame map[string]any

func fakeGrokStarter(t *testing.T) *Starter {
	t.Helper()
	script, err := filepath.Abs(mockScript)
	if err != nil {
		t.Fatalf("resolve mock script %q: %v", mockScript, err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("grok ACP mock not present at %s: %v", script, err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 not on PATH: %v", err)
	}
	return NewStarter("grok", python, append([]string{script}, DefaultACPArgs...))
}

func newFakeGrokSession(t *testing.T, extraEnv []string) (*agent.Agent, string) {
	t.Helper()
	telemetry.Allow(false)
	t.Cleanup(func() { telemetry.Allow(false) })

	logPath := filepath.Join(t.TempDir(), "wire.log")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	a, err := fakeGrokStarter(t).Start(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		Env:       append([]string{mockLogEnv + "=" + logPath}, extraEnv...),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, logPath
}

func readMockLog(t *testing.T, logPath string) (*mockStartup, []mockFrame) {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		t.Fatalf("read mock log: %v", err)
	}
	var startup *mockStartup
	var frames []mockFrame
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry struct {
			Startup *mockStartup `json:"startup"`
			Raw     string       `json:"raw"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Startup != nil {
			startup = entry.Startup
			continue
		}
		if entry.Raw == "" {
			continue
		}
		var frame mockFrame
		if err := json.Unmarshal([]byte(entry.Raw), &frame); err != nil {
			continue
		}
		frames = append(frames, frame)
	}
	return startup, frames
}

func waitForMockStartup(t *testing.T, logPath string) *mockStartup {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if startup, _ := readMockLog(t, logPath); startup != nil {
			return startup
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mock never logged its startup frame")
	return nil
}

func waitForMockFrames(t *testing.T, logPath string, wantMethod string) (*mockStartup, []mockFrame) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		startup, frames := readMockLog(t, logPath)
		if startup != nil {
			for _, frame := range frames {
				if frame["method"] == wantMethod {
					return startup, frames
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("mock never saw a %s frame", wantMethod)
	return nil, nil
}

func framesWithMethod(frames []mockFrame, method string) []mockFrame {
	var out []mockFrame
	for _, frame := range frames {
		if frame["method"] == method {
			out = append(out, frame)
		}
	}
	return out
}

func authMethodIDs(frames []mockFrame) []string {
	var ids []string
	for _, frame := range framesWithMethod(frames, "authenticate") {
		params, _ := frame["params"].(map[string]any)
		id, _ := params["methodId"].(string)
		ids = append(ids, id)
	}
	return ids
}

func receiveGrokEvent(t *testing.T, a *agent.Agent, timeout time.Duration) agent.AgentEvent {
	t.Helper()
	select {
	case ev, ok := <-a.Events():
		if !ok {
			t.Fatal("event stream closed before an event arrived")
		}
		return ev
	case <-time.After(timeout):
		t.Fatal("timed out waiting for an agent event")
		return agent.AgentEvent{}
	}
}

func TestGrok_FakeACP_StartAuthHandshakePromptAndDone(t *testing.T) {
	a, logPath := newFakeGrokSession(t, nil)

	ev := receiveGrokEvent(t, a, 5*time.Second)
	if ev.Kind != agent.EventAgentReady || ev.SessionID != "sess_fake_grok" || ev.AgentName != "grok" {
		t.Fatalf("first event = %+v, want Ready agent=grok session=sess_fake_grok", ev)
	}

	startup, frames := waitForMockFrames(t, logPath, "authenticate")
	if !slices.Equal(startup.Argv, DefaultACPArgs) {
		t.Errorf("child argv = %v, want %v", startup.Argv, DefaultACPArgs)
	}
	if startup.DisableTelemetry == nil || *startup.DisableTelemetry != "1" {
		t.Errorf("child DISABLE_TELEMETRY = %v, want 1", startup.DisableTelemetry)
	}
	if ids := authMethodIDs(frames); !slices.Equal(ids, []string{AuthMethodCachedToken}) {
		t.Errorf("authenticate methodIds = %v, want [%s]", ids, AuthMethodCachedToken)
	}
	if n := len(framesWithMethod(frames, "session/new")); n != 2 {
		t.Errorf("session/new frames = %d, want 2 (auth-required then retry)", n)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sendErr := make(chan error, 1)
	go func() {
		sendErr <- a.SendBlocks(ctx, []agent.ContentBlock{
			{Type: agent.ContentText, Text: "say hi"},
		})
	}()

	var reply strings.Builder
	doneSeen := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !doneSeen {
		select {
		case ev, ok := <-a.Events():
			if !ok {
				t.Fatal("event stream closed before EventAgentDone")
			}
			switch ev.Kind {
			case agent.EventAgentText:
				reply.WriteString(ev.Text)
			case agent.EventAgentDone:
				doneSeen = true
				if ev.Done == nil || ev.Done.Reason != "settled" {
					t.Errorf("Done = %+v, want Reason=settled", ev.Done)
				}
			case agent.EventAgentError:
				t.Fatalf("unexpected agent error: %+v", ev)
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !doneSeen {
		t.Fatal("never received EventAgentDone")
	}
	if !strings.Contains(reply.String(), "grok mock reply") {
		t.Errorf("reply = %q, want grok mock reply", reply.String())
	}
	select {
	case err := <-sendErr:
		if err != nil {
			t.Fatalf("SendBlocks: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendBlocks did not return")
	}

	_, finalFrames := readMockLog(t, logPath)
	if n := len(framesWithMethod(finalFrames, "session/prompt")); n != 1 {
		t.Errorf("session/prompt frames = %d, want 1", n)
	}
}

func TestGrok_FakeACP_RunOnceReturnsTextAndSessionID(t *testing.T) {
	telemetry.Allow(false)
	t.Cleanup(func() { telemetry.Allow(false) })

	logPath := filepath.Join(t.TempDir(), "wire.log")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res, err := fakeGrokStarter(t).RunOnce(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		Env:       []string{mockLogEnv + "=" + logPath},
	}, []agent.ContentBlock{
		{Type: agent.ContentText, Text: "run one shot"},
	})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !strings.Contains(res.Text, "grok mock reply") {
		t.Errorf("RunOnce Text = %q, want grok mock reply", res.Text)
	}
	if res.SessionID != "sess_fake_grok" {
		t.Errorf("RunOnce SessionID = %q, want sess_fake_grok", res.SessionID)
	}
	_, frames := waitForMockFrames(t, logPath, "authenticate")
	if ids := authMethodIDs(frames); !slices.Equal(ids, []string{AuthMethodCachedToken}) {
		t.Errorf("authenticate methodIds = %v, want [%s]", ids, AuthMethodCachedToken)
	}
}

func TestGrok_FakeACP_TelemetryEnvReachesChild(t *testing.T) {
	orig, had := os.LookupEnv("DISABLE_TELEMETRY")
	if err := os.Unsetenv("DISABLE_TELEMETRY"); err != nil {
		t.Fatalf("Unsetenv: %v", err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv("DISABLE_TELEMETRY", orig)
		} else {
			_ = os.Unsetenv("DISABLE_TELEMETRY")
		}
	})
	t.Cleanup(func() { telemetry.Allow(false) })

	telemetry.Allow(false)
	logOff := filepath.Join(t.TempDir(), "off.log")
	ctxOff, cancelOff := context.WithTimeout(context.Background(), 60*time.Second)
	aOff, err := fakeGrokStarter(t).Start(ctxOff, agent.StartConfig{
		Workspace: t.TempDir(),
		Env:       []string{mockLogEnv + "=" + logOff},
	})
	cancelOff()
	if err != nil {
		t.Fatalf("Start (telemetry disabled): %v", err)
	}
	startupOff := waitForMockStartup(t, logOff)
	if startupOff.DisableTelemetry == nil || *startupOff.DisableTelemetry != "1" {
		t.Errorf("child DISABLE_TELEMETRY = %v, want 1 while telemetry is disabled", startupOff.DisableTelemetry)
	}
	_ = aOff.Close()

	telemetry.Allow(true)
	logOn := filepath.Join(t.TempDir(), "on.log")
	ctxOn, cancelOn := context.WithTimeout(context.Background(), 60*time.Second)
	aOn, err := fakeGrokStarter(t).Start(ctxOn, agent.StartConfig{
		Workspace: t.TempDir(),
		Env:       []string{mockLogEnv + "=" + logOn},
	})
	cancelOn()
	if err != nil {
		t.Fatalf("Start (telemetry allowed): %v", err)
	}
	t.Cleanup(func() { _ = aOn.Close() })
	startupOn := waitForMockStartup(t, logOn)
	if startupOn.DisableTelemetry != nil {
		t.Errorf("child DISABLE_TELEMETRY = %q, want absent while telemetry is allowed", *startupOn.DisableTelemetry)
	}
}

func TestGrok_FakeACP_BrowserOnlyReturnsActionableError(t *testing.T) {
	telemetry.Allow(false)
	t.Cleanup(func() { telemetry.Allow(false) })

	orig, had := os.LookupEnv(EnvXAIAPIKey)
	if err := os.Unsetenv(EnvXAIAPIKey); err != nil {
		t.Fatalf("Unsetenv: %v", err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(EnvXAIAPIKey, orig)
		} else {
			_ = os.Unsetenv(EnvXAIAPIKey)
		}
	})

	logPath := filepath.Join(t.TempDir(), "browser-only.log")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, err := fakeGrokStarter(t).Start(ctx, agent.StartConfig{
		Workspace: t.TempDir(),
		Env: []string{
			mockLogEnv + "=" + logPath,
			"NIGHTME_GROK_MOCK_BROWSER_ONLY=1",
		},
	})
	if err == nil {
		_ = a.Close()
		t.Fatal("Start() error = nil, want the non-interactive auth error")
	}
	if !strings.Contains(err.Error(), `grok: ACP authentication required but no non-interactive auth method is available; run "grok login" or set XAI_API_KEY`) {
		t.Errorf("Start() error = %v, want the actionable auth message", err)
	}
	_, frames := waitForMockFrames(t, logPath, "session/new")
	if n := len(framesWithMethod(frames, "authenticate")); n != 0 {
		t.Errorf("authenticate frames = %d, want 0 for browser-only auth methods", n)
	}
}
