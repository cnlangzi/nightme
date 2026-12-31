package grok

import (
	"os"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/bridge/acp"
)

const wantAuthUnavailable = `grok: ACP authentication required but no non-interactive auth method is available; run "grok login" or set XAI_API_KEY`

func withXAIAPIKey(t *testing.T, value string, set bool) {
	t.Helper()
	orig, had := os.LookupEnv(EnvXAIAPIKey)
	if set {
		if err := os.Setenv(EnvXAIAPIKey, value); err != nil {
			t.Fatalf("Setenv: %v", err)
		}
	} else if err := os.Unsetenv(EnvXAIAPIKey); err != nil {
		t.Fatalf("Unsetenv: %v", err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(EnvXAIAPIKey, orig)
			return
		}
		_ = os.Unsetenv(EnvXAIAPIKey)
	})
}

func methods(ids ...string) []acp.AuthMethod {
	out := make([]acp.AuthMethod, 0, len(ids))
	for _, id := range ids {
		out = append(out, acp.AuthMethod{ID: id})
	}
	return out
}

func TestSelectGrokAuthMethod(t *testing.T) {
	cases := []struct {
		name      string
		methods   []acp.AuthMethod
		defaultID string
		apiKey    string
		apiKeySet bool
		want      string
		wantErr   bool
	}{
		{
			name:      "default cached_token wins",
			methods:   methods(AuthMethodCachedToken, AuthMethodXAIAPIKey, "grok.com"),
			defaultID: AuthMethodCachedToken,
			apiKey:    "key",
			apiKeySet: true,
			want:      AuthMethodCachedToken,
		},
		{
			name:      "default api key wins when env present",
			methods:   methods(AuthMethodXAIAPIKey, AuthMethodCachedToken),
			defaultID: AuthMethodXAIAPIKey,
			apiKey:    "key",
			apiKeySet: true,
			want:      AuthMethodXAIAPIKey,
		},
		{
			name:      "no default falls back to cached_token",
			methods:   methods(AuthMethodXAIAPIKey, AuthMethodCachedToken, "grok.com"),
			defaultID: "",
			apiKey:    "key",
			apiKeySet: true,
			want:      AuthMethodCachedToken,
		},
		{
			name:      "interactive default is ignored in favor of cached_token",
			methods:   methods("grok.com", AuthMethodCachedToken),
			defaultID: "grok.com",
			want:      AuthMethodCachedToken,
		},
		{
			name:      "cached_token only with no default",
			methods:   methods(AuthMethodCachedToken),
			defaultID: "",
			want:      AuthMethodCachedToken,
		},
		{
			name:      "api key only with env",
			methods:   methods(AuthMethodXAIAPIKey),
			defaultID: AuthMethodXAIAPIKey,
			apiKey:    "key",
			apiKeySet: true,
			want:      AuthMethodXAIAPIKey,
		},
		{
			name:      "api key only without env",
			methods:   methods(AuthMethodXAIAPIKey),
			defaultID: AuthMethodXAIAPIKey,
			apiKeySet: false,
			wantErr:   true,
		},
		{
			name:      "api key only with blank env",
			methods:   methods(AuthMethodXAIAPIKey),
			defaultID: AuthMethodXAIAPIKey,
			apiKey:    "   ",
			apiKeySet: true,
			wantErr:   true,
		},
		{
			name:      "interactive default without fallback",
			methods:   methods("grok.com"),
			defaultID: "grok.com",
			apiKey:    "key",
			apiKeySet: true,
			wantErr:   true,
		},
		{
			name:      "browser only no default",
			methods:   methods("grok.com"),
			defaultID: "",
			wantErr:   true,
		},
		{
			name:      "empty method list",
			methods:   nil,
			defaultID: AuthMethodCachedToken,
			apiKey:    "key",
			apiKeySet: true,
			wantErr:   true,
		},
		{
			name:      "default not in advertised methods falls back to cached_token",
			methods:   methods(AuthMethodCachedToken),
			defaultID: AuthMethodXAIAPIKey,
			apiKeySet: false,
			want:      AuthMethodCachedToken,
		},
		{
			name:      "unusable default api key falls back to cached_token",
			methods:   methods(AuthMethodXAIAPIKey, AuthMethodCachedToken),
			defaultID: AuthMethodXAIAPIKey,
			apiKeySet: false,
			want:      AuthMethodCachedToken,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withXAIAPIKey(t, tc.apiKey, tc.apiKeySet)
			got, err := selectGrokAuthMethod(tc.methods, tc.defaultID)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("selectGrokAuthMethod = %q, nil; want an error", got)
				}
				if err.Error() != wantAuthUnavailable {
					t.Fatalf("error = %q, want %q", err.Error(), wantAuthUnavailable)
				}
				return
			}
			if err != nil {
				t.Fatalf("selectGrokAuthMethod error = %v", err)
			}
			if got != tc.want {
				t.Errorf("selectGrokAuthMethod = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSelectGrokAuthMethod_DoesNotLeakAPIKey(t *testing.T) {
	const secret = "xai-secret-value-do-not-log"
	withXAIAPIKey(t, secret, true)
	got, err := selectGrokAuthMethod(methods(AuthMethodXAIAPIKey), AuthMethodXAIAPIKey)
	if err != nil {
		t.Fatalf("selectGrokAuthMethod error = %v", err)
	}
	if got != AuthMethodXAIAPIKey {
		t.Fatalf("method = %q, want %q", got, AuthMethodXAIAPIKey)
	}
	if strings.Contains(authUnavailableMessage, secret) {
		t.Error("authUnavailableMessage contains the API key")
	}
}
