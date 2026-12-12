package config

import "testing"

// TestPendingRequestTimeout_Default pins the shipped threshold: a
// request may stay unanswered for half an hour before the chat
// offers to restart the session.
func TestPendingRequestTimeout_Default(t *testing.T) {
	t.Setenv("NIGHTME_SESSION_PENDING_REQUEST_TIMEOUT_MIN", "")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Session.PendingRequestTimeoutMin != 30 {
		t.Errorf("PendingRequestTimeoutMin = %d, want 30", cfg.Session.PendingRequestTimeoutMin)
	}
}

// TestPendingRequestTimeout_EnvOverride — the variable sets the
// threshold in minutes.
func TestPendingRequestTimeout_EnvOverride(t *testing.T) {
	t.Setenv("NIGHTME_SESSION_PENDING_REQUEST_TIMEOUT_MIN", "45")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Session.PendingRequestTimeoutMin != 45 {
		t.Errorf("PendingRequestTimeoutMin = %d, want 45", cfg.Session.PendingRequestTimeoutMin)
	}
}

// TestPendingRequestTimeout_UnparseableEnvKeepsTheDefault — a value
// that is not a number leaves the default in place.
func TestPendingRequestTimeout_UnparseableEnvKeepsTheDefault(t *testing.T) {
	t.Setenv("NIGHTME_SESSION_PENDING_REQUEST_TIMEOUT_MIN", "abc")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Session.PendingRequestTimeoutMin != 30 {
		t.Errorf("PendingRequestTimeoutMin = %d, want 30", cfg.Session.PendingRequestTimeoutMin)
	}
}
