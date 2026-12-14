// Package feishu — outbound deadlines.
//
// Every outbound call is bounded twice: one attempt gets
// feishuCallTimeout, the whole send — retries included — gets
// feishuSendBudget. Both deadlines are derived from the caller's
// context, so a caller that brings its own earlier deadline keeps
// it: the bound never extends what the caller asked for.
//
// A deadline that expires is final. The request may already have
// reached Feishu, so retrying it risks a duplicate card. The retry
// layer therefore treats a deadline as a terminal error and says so
// in the log.
package feishu

import (
	"context"
	"errors"
	"time"
)

var (
	// feishuCallTimeout bounds one outbound attempt: the limiter
	// wait plus the SDK call.
	feishuCallTimeout = 10 * time.Second

	// feishuSendBudget bounds one outbound send end to end, retries
	// included.
	feishuSendBudget = 30 * time.Second
)

// callTimeoutError marks an outbound attempt that ran out of time.
type callTimeoutError struct{}

func (e *callTimeoutError) Error() string {
	return "feishu: outbound call timed out"
}

// Unwrap makes errors.Is(err, context.DeadlineExceeded) true, so the
// retry layer can tell a deadline from a transient network blip.
func (e *callTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// boundedCall runs one outbound attempt under a deadline derived from
// ctx. The caller's own deadline wins: a parent that expires earlier
// is never extended.
func boundedCall(ctx context.Context, fn func(context.Context) error) error {
	_, err := boundedCallMsg(ctx, func(callCtx context.Context) (string, error) {
		return "", fn(callCtx)
	})
	return err
}

// boundedCallMsg is boundedCall for the calls that name the message
// they created.
func boundedCallMsg(ctx context.Context, fn func(context.Context) (string, error)) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, feishuCallTimeout)
	defer cancel()
	id, err := fn(callCtx)
	if err == nil {
		return id, nil
	}
	if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		return id, &callTimeoutError{}
	}
	return id, err
}
