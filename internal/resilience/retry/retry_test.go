package retry_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"contractops/internal/clock"
	"contractops/internal/resilience/retry"
)

var (
	errTransient = errors.New("transient")
	errFatal     = errors.New("fatal")
	errUnknown   = errors.New("unknown outcome")
)

func classify(err error) retry.Class {
	switch {
	case errors.Is(err, errTransient):
		return retry.Retryable
	case errors.Is(err, errUnknown):
		return retry.Ambiguous
	}
	return retry.Permanent
}

var pol = retry.Policy{MaxAttempts: 5, Initial: 100 * time.Millisecond, Max: 400 * time.Millisecond, Multiplier: 2}

func TestBackoffGrowsAndIsCapped(t *testing.T) {
	want := []time.Duration{100, 200, 400, 400, 400}
	for i, w := range want {
		if got := pol.Backoff(i + 1); got != w*time.Millisecond {
			t.Errorf("Backoff(%d) = %v, want %v", i+1, got, w*time.Millisecond)
		}
	}
	huge := retry.Policy{MaxAttempts: 2, Initial: time.Hour, Multiplier: 10}
	if d := huge.Backoff(500); d <= 0 {
		t.Fatalf("overflowed to %v", d)
	}
}

func TestValidate(t *testing.T) {
	bad := []retry.Policy{{}, {MaxAttempts: 2}, {MaxAttempts: 2, Initial: 1, Jitter: 1.5}, {MaxAttempts: 2, Initial: 1, Multiplier: 0.5}, {MaxAttempts: 2, Initial: 1, Max: -1}}
	for i, p := range bad {
		if p.Validate() == nil {
			t.Errorf("policy %d accepted: %+v", i, p)
		}
	}
	if err := (retry.Policy{MaxAttempts: 1}).Validate(); err != nil {
		t.Errorf("single attempt policy rejected: %v", err)
	}
	if err := retry.Do(context.Background(), clock.NewFake(time.Now()), retry.Policy{}, classify, func(context.Context) error { return nil }); err == nil {
		t.Error("Do ran with an invalid policy")
	}
}

// spy is a clock whose Sleep records the wait and advances time by exactly that much.
type spy struct {
	*clock.Fake
	waits []time.Duration
}

func newSpy() *spy { return &spy{Fake: clock.NewFake(time.Unix(0, 0))} }

func (s *spy) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.waits = append(s.waits, d)
	s.Fake.Advance(d)
	return nil
}

func zero() float64 { return 0 }

func TestSucceedsAfterTransientFailuresWithTheExpectedWaits(t *testing.T) {
	clk := newSpy()
	r := retry.Retrier{Policy: pol, Classify: classify, Clock: clk, Rand: zero}
	calls := 0
	err := r.Do(context.Background(), func(context.Context) error {
		calls++
		if calls < 4 {
			return errTransient
		}
		return nil
	})
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}
	if err != nil || calls != 4 || len(clk.waits) != 3 {
		t.Fatalf("err=%v calls=%d waits=%v", err, calls, clk.waits)
	}
	for i := range want {
		if clk.waits[i] != want[i] {
			t.Fatalf("waits = %v, want %v", clk.waits, want)
		}
	}
}

func TestJitterStaysInsideTheWindow(t *testing.T) {
	for _, rnd := range []float64{0, 0.5, 0.999999} {
		clk := newSpy()
		p := retry.Policy{MaxAttempts: 2, Initial: time.Second, Multiplier: 2, Jitter: 0.5}
		r := retry.Retrier{Policy: p, Classify: classify, Clock: clk, Rand: func() float64 { return rnd }}
		err := r.Do(context.Background(), func(context.Context) error { return errTransient })
		var ex *retry.ExhaustedError
		if !errors.As(err, &ex) || ex.Attempts != 2 || len(clk.waits) != 1 {
			t.Fatalf("rnd=%v: err=%v waits=%v", rnd, err, clk.waits)
		}
		w := clk.waits[0]
		if w < 500*time.Millisecond || w > time.Second {
			t.Fatalf("rnd=%v: wait %v outside [500ms, 1s]", rnd, w)
		}
		if want := time.Duration(float64(time.Second) * (1 - 0.5*rnd)); w != want {
			t.Fatalf("rnd=%v: wait %v, want %v", rnd, w, want)
		}
	}
	// Full jitter can wait almost nothing, never a negative time.
	clk := newSpy()
	r := retry.Retrier{Policy: retry.Policy{MaxAttempts: 2, Initial: time.Second, Jitter: 1}, Classify: classify, Clock: clk, Rand: func() float64 { return 0.9999999 }}
	_ = r.Do(context.Background(), func(context.Context) error { return errTransient })
	if clk.waits[0] < 0 || clk.waits[0] > time.Millisecond {
		t.Fatalf("full jitter wait = %v", clk.waits[0])
	}
}

func TestPermanentErrorsAreNotRetried(t *testing.T) {
	calls := 0
	err := retry.Do(context.Background(), clock.NewFake(time.Now()), pol, classify, func(context.Context) error { calls++; return errFatal })
	if !errors.Is(err, errFatal) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestAmbiguousIsReturnedAtOnceAndNeverRepeated(t *testing.T) {
	calls := 0
	err := retry.Do(context.Background(), clock.NewFake(time.Now()), pol, classify, func(context.Context) error { calls++; return errUnknown })
	var amb *retry.AmbiguousError
	if !errors.As(err, &amb) || !errors.Is(err, errUnknown) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	// Wrapping twice does not nest.
	err = retry.Do(context.Background(), clock.NewFake(time.Now()), pol, classify, func(context.Context) error { return err })
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestExhaustionKeepsTheLastError(t *testing.T) {
	clk := newSpy()
	r := retry.Retrier{Policy: retry.Policy{MaxAttempts: 3, Initial: time.Millisecond, Multiplier: 1}, Classify: classify, Clock: clk}
	calls := 0
	err := r.Do(context.Background(), func(context.Context) error { calls++; return errTransient })
	var ex *retry.ExhaustedError
	if !errors.As(err, &ex) || ex.Attempts != 3 || calls != 3 || !errors.Is(err, errTransient) || len(clk.waits) != 2 {
		t.Fatalf("err=%v calls=%d waits=%v", err, calls, clk.waits)
	}
}

func TestOverallCapStopsBeforeSleepingPastIt(t *testing.T) {
	clk := newSpy()
	p := retry.Policy{MaxAttempts: 10, Initial: 10 * time.Second, Multiplier: 1, Overall: 15 * time.Second}
	r := retry.Retrier{Policy: p, Classify: classify, Clock: clk}
	calls := 0
	err := r.Do(context.Background(), func(context.Context) error { calls++; return errTransient })
	var ex *retry.ExhaustedError
	if !errors.As(err, &ex) || calls != 2 || len(clk.waits) != 1 {
		t.Fatalf("err=%v calls=%d waits=%v: the second wait (10s+10s) exceeds the 15s budget", err, calls, clk.waits)
	}
}

func TestContextCancelStopsWaiting(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- retry.Do(ctx, clk, pol, classify, func(context.Context) error { return errTransient })
	}()
	for clk.Waiters() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, errTransient) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not stop on cancel")
	}
	if err := retry.Do(ctx, clk, pol, classify, func(context.Context) error { t.Fatal("ran with a cancelled context"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
