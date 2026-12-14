// emitter_guard.go — the outbound send deadline on the event pump.
//
// The event pump runs inline: the goroutine that drains a bridge's
// events is the one that sends them, so a send that hangs holds
// every later event with it — including the question card the agent
// is blocked on. The guard gives every send a deadline and drops the
// message when the deadline expires, so one stuck channel costs one
// message instead of the whole turn.
package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/cnlangzi/nightme/internal/messages"
)

var (
	// sendWatchdog is how long an outbound send may run before the
	// guard says it has not returned. It only logs — the deadline
	// below is what ends the send.
	sendWatchdog = 5 * time.Second

	// sendDeadline bounds one outbound send on the pump path. It
	// sits above the channel layer's own budget so the channel
	// names the operation that failed before the guard gives up.
	sendDeadline = 45 * time.Second
)

// sendTimeoutError says the guard gave up on a send.
type sendTimeoutError struct {
	timeout time.Duration
}

func (e *sendTimeoutError) Error() string {
	return fmt.Sprintf("runtime: outbound send exceeded %s", e.timeout)
}

// Unwrap makes errors.Is(err, context.DeadlineExceeded) true.
func (e *sendTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// guardedEmitter bounds every outbound send the daemon makes through
// the per-channel emitter.
//
// The send runs on its own goroutine so the guard can return even
// when the channel ignores the deadline. The abandoned goroutine
// finishes on its own; the channel layer bounds the I/O it does.
type guardedEmitter struct {
	inner  messages.Emitter
	logger *slog.Logger
}

// newGuardedEmitter wraps inner with the send deadline. A nil inner
// stays nil — there is nothing to bound.
func newGuardedEmitter(inner messages.Emitter, logger *slog.Logger) messages.Emitter {
	if inner == nil {
		return nil
	}
	return &guardedEmitter{inner: inner, logger: logger}
}

func (g *guardedEmitter) Send(ctx context.Context, msg messages.OutboundMessage) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	timer := time.AfterFunc(sendWatchdog, func() {
		g.log().Warn("runtime: outbound send has not returned",
			append(g.attrs(msg), "stalled_ms", time.Since(started).Milliseconds())...)
	})
	defer timer.Stop()

	sendCtx, cancel := context.WithTimeout(ctx, sendDeadline)
	defer cancel()

	type outcome struct {
		id  string
		err error
	}
	result := make(chan outcome, 1)
	go func() {
		id, err := g.inner.Send(sendCtx, msg)
		result <- outcome{id: id, err: err}
	}()

	var (
		id  string
		err error
	)
	select {
	case res := <-result:
		id, err = res.id, res.err
	case <-sendCtx.Done():
		// The send may have landed as the context ended.
		select {
		case res := <-result:
			id, err = res.id, res.err
		default:
			err = g.giveUp(ctx)
		}
	}

	elapsed := time.Since(started)
	attrs := append(g.attrs(msg), "elapsed_ms", elapsed.Milliseconds())
	switch {
	case err != nil:
		g.log().Warn("runtime: outbound send failed", append(attrs, "err", err.Error())...)
	case elapsed >= sendWatchdog:
		g.log().Warn("runtime: outbound send was slow", attrs...)
	default:
		g.log().Debug("runtime: outbound send done", attrs...)
	}
	return id, err
}

// giveUp says why the guard stopped waiting. The caller's context
// ending is the caller's business — a session closing mid-send is a
// cancellation, not a stall — so its error is passed through
// unchanged. Only the guard's own deadline becomes a timeout error.
func (g *guardedEmitter) giveUp(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return &sendTimeoutError{timeout: sendDeadline}
}

// attrs are the correlation fields of the message being sent: which
// chat, which turn, which agent session.
func (g *guardedEmitter) attrs(msg messages.OutboundMessage) []any {
	attrs := []any{
		"kind", msg.Kind.String(),
		"chat_id", msg.ChatID,
		"user_msg_id", msg.ReplyTo,
		"session_id", msg.SessionID,
		"agent_name", msg.AgentName,
	}
	if msg.Choice != nil {
		attrs = append(attrs, "request_id", msg.Choice.RequestID)
	}
	return attrs
}

func (g *guardedEmitter) log() *slog.Logger {
	if g.logger != nil {
		return g.logger
	}
	return slog.Default()
}
