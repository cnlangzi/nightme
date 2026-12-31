package grok

import (
	"errors"
	"os"
	"strings"

	"github.com/cnlangzi/nightme/internal/bridge/acp"
)

const authUnavailableMessage = `grok: ACP authentication required but no non-interactive auth method is available; run "grok login" or set XAI_API_KEY`

// selectGrokAuthMethod picks a non-interactive authentication method
// from what the agent advertised. The daemon runs unattended, so
// browser/OIDC methods (for example grok.com) are never selected even
// when the agent marks one as its default.
func selectGrokAuthMethod(methods []acp.AuthMethod, defaultMethodID string) (string, error) {
	available := make(map[string]bool, len(methods))
	for _, m := range methods {
		if m.ID != "" {
			available[m.ID] = true
		}
	}
	if defaultMethodID != "" && available[defaultMethodID] && grokAuthMethodUsable(defaultMethodID) {
		return defaultMethodID, nil
	}
	if available[AuthMethodCachedToken] {
		return AuthMethodCachedToken, nil
	}
	if available[AuthMethodXAIAPIKey] && grokAuthMethodUsable(AuthMethodXAIAPIKey) {
		return AuthMethodXAIAPIKey, nil
	}
	return "", errors.New(authUnavailableMessage)
}

func grokAuthMethodUsable(id string) bool {
	switch id {
	case AuthMethodCachedToken:
		return true
	case AuthMethodXAIAPIKey:
		return strings.TrimSpace(os.Getenv(EnvXAIAPIKey)) != ""
	default:
		return false
	}
}
