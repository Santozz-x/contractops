// Package clock is the single source of time for ContractOps. Production code
// takes a Clock instead of calling time.Now or time.Sleep, so tests can drive
// time deterministically (retry back-off, lease expiry, debounce windows).
package clock

import (
	"context"
	"time"
)

// Clock provides the current time and cancellable sleeping.
type Clock interface {
	// Now returns the current time.
	Now() time.Time
	// Sleep blocks for d or until ctx is done. It returns ctx.Err() when the
	// context ended first and nil when the full duration elapsed. A
	// non-positive d returns immediately (after checking ctx).
	Sleep(ctx context.Context, d time.Duration) error
	// After returns a channel that receives the time once d has elapsed.
	After(d time.Duration) <-chan time.Time
}

// Real is the wall clock.
type Real struct{}

// Now implements Clock.
func (Real) Now() time.Time { return time.Now() }

// Sleep implements Clock.
func (Real) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// After implements Clock.
func (Real) After(d time.Duration) <-chan time.Time { return time.After(d) }
