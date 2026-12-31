// auth.go — opt-in reactive authentication for ACP sessions.
//
// The ACP handshake normally opens a session directly with session/new
// (or session/resume / session/load). Some agents answer the first
// session-opening request with an auth-required JSON-RPC error even
// when the user is already logged in, and expect the client to call
// authenticate and retry. The retry is opt-in: a bridge without an
// AuthMethodSelector keeps the handshake and its frames unchanged.

package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// AuthMethod is one authentication method advertised by an ACP agent
// in its initialize response.
type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// AuthMethodSelector chooses which advertised authentication method
// the bridge should use when opening a session returns auth-required.
// defaultMethodID is the agent's _meta.defaultAuthMethodId (empty when
// the agent does not advertise one). Returning an error aborts the
// handshake without sending authenticate.
type AuthMethodSelector func(methods []AuthMethod, defaultMethodID string) (string, error)

type authenticateParams struct {
	MethodID string `json:"methodId"`
}

// WithAuthSelector enables reactive authentication for a starter: when
// a session-opening request fails with auth-required, the selector
// picks an advertised method, the bridge sends authenticate once per
// session-opening flow (handshake or New reset), and retries the
// request once with a fresh timeout.
//
// A starter without this opt-in performs no authenticate request and
// returns the original session-opening error unchanged.
func WithAuthSelector(selector AuthMethodSelector) StarterOpt {
	return func(s *Starter) { s.authSelector = selector }
}

// parseAuthInfo extracts the auth methods and default method id from
// an initialize response. Both are optional and may be absent.
func parseAuthInfo(result json.RawMessage) ([]AuthMethod, string) {
	var resp struct {
		AuthMethods []AuthMethod `json:"authMethods"`
		Meta        struct {
			DefaultAuthMethodID string `json:"defaultAuthMethodId"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(result, &resp)
	return resp.AuthMethods, resp.Meta.DefaultAuthMethodID
}

// isAuthRequiredError reports whether err is the agent's auth-required
// JSON-RPC error. errors.As walks through rpcPhaseError's %w wrap.
func isAuthRequiredError(err error) bool {
	var rpcErr *rpcError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.Code == -32000 {
		return true
	}
	return strings.Contains(strings.ToLower(rpcErr.Message), "authentication required")
}

// requestWithAuth runs one session-opening request and, when the
// selector opts in and the agent answers auth-required, authenticates
// once and retries the request once. Each attempt gets its own
// newSessionTimeout budget; authenticate gets the same budget.
func (d *driver) requestWithAuth(ctx context.Context, method string, attempt func(context.Context) (json.RawMessage, error)) (json.RawMessage, error) {
	result, err := d.runSessionAttempt(ctx, method, attempt)
	if err == nil {
		return result, nil
	}
	if d.authSelector == nil || d.authAttempted || !isAuthRequiredError(err) {
		return nil, err
	}
	methodID, selErr := d.authSelector(d.authMethods, d.defaultAuthMethodID)
	if selErr != nil {
		return nil, selErr
	}
	// Mark the attempt before sending authenticate so a failed
	// authenticate can never lead to a second one for this request.
	d.authAttempted = true
	authCtx, cancel := context.WithTimeout(ctx, newSessionTimeout)
	defer cancel()
	if _, authErr := d.rpc.request(authCtx, "authenticate", authenticateParams{MethodID: methodID}); authErr != nil {
		phaseErr := rpcPhaseError("authenticate "+methodID, newSessionTimeout, authErr)
		return nil, fmt.Errorf("%w (session opening failed: %v)", phaseErr, err)
	}
	return d.runSessionAttempt(ctx, method, attempt)
}

// requestNewSession issues session/new for New(). With a selector it
// uses the same reactive auth flow as the handshake, allowing one
// authenticate for this request; without a selector it keeps New's
// request and error shape unchanged.
func (d *driver) requestNewSession(ctx context.Context) (json.RawMessage, error) {
	attempt := func(ctx context.Context) (json.RawMessage, error) {
		return d.rpc.request(ctx, "session/new", newSessionParams{
			CWD:        d.workspace,
			MCPServers: []any{},
		})
	}
	if d.authSelector == nil {
		reqCtx, cancel := context.WithTimeout(ctx, newSessionTimeout)
		defer cancel()
		result, err := attempt(reqCtx)
		if err != nil {
			return nil, fmt.Errorf("bridge/acp: session/new: %w", err)
		}
		return result, nil
	}
	prev := d.authAttempted
	d.authAttempted = false
	defer func() { d.authAttempted = prev }()
	return d.requestWithAuth(ctx, "session/new", attempt)
}

func (d *driver) runSessionAttempt(ctx context.Context, method string, attempt func(context.Context) (json.RawMessage, error)) (json.RawMessage, error) {
	reqCtx, cancel := context.WithTimeout(ctx, newSessionTimeout)
	defer cancel()
	result, err := attempt(reqCtx)
	if err != nil {
		return nil, rpcPhaseError(method, newSessionTimeout, err)
	}
	return result, nil
}
