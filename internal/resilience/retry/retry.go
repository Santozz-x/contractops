// Package retry repeats an idempotent step with exponential back-off and
// jitter. It is deliberately unable to repeat a step whose outcome is unknown:
// a caller classifies such an error as Ambiguous and Do returns at once.
package retry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"contractops/internal/clock"
)

// Class says what may be done after an error.
type Class int

const (
	// Permanent: do not retry.
	Permanent Class = iota
	// Retryable: safe to repeat the same idempotent step.
	Retryable
	// Ambiguous: the outcome is unknown; the caller must reconcile and never repeat a side-effecting step.
	Ambiguous
)

// Classifier maps an error to a Class.
type Classifier func(error) Class

// Policy configures Do. It mirrors config.RetryPolicy.
type Policy struct {
	MaxAttempts int           // total tries, >= 1
	Initial     time.Duration // wait before the second try
	Max         time.Duration // cap of one wait
	Multiplier  float64       // growth per try, >= 1
	// Jitter is the fraction of each wait that is randomised, 0..1. The wait is
	// uniform in [d*(1-Jitter), d]; 1 is "full jitter".
	Jitter float64
	// Overall caps the total time including waits (0 = rely on ctx).
	Overall time.Duration
}

// Validate reports an unusable policy.
func (p Policy) Validate() error {
	switch {
	case p.MaxAttempts < 1:
		return errors.New("retry: MaxAttempts must be >= 1")
	case p.MaxAttempts > 1 && p.Initial <= 0:
		return errors.New("retry: Initial must be > 0 when retrying")
	case p.Max < 0 || p.Overall < 0:
		return errors.New("retry: Max and Overall must not be negative")
	case p.Multiplier != 0 && p.Multiplier < 1:
		return errors.New("retry: Multiplier must be >= 1")
	case p.Jitter < 0 || p.Jitter > 1:
		return errors.New("retry: Jitter must be within 0..1")
	}
	return nil
}

// AmbiguousError wraps an error whose outcome is unknown.
type AmbiguousError struct{ Err error }

func (e *AmbiguousError) Error() string { return "outcome unknown: " + e.Err.Error() }
func (e *AmbiguousError) Unwrap() error { return e.Err }

// ExhaustedError is returned when retries ran out. Err is the last error.
type ExhaustedError struct {
	Attempts int
	Err      error
}

func (e *ExhaustedError) Error() string {
	return fmt.Sprintf("gave up after %d attempts: %v", e.Attempts, e.Err)
}
func (e *ExhaustedError) Unwrap() error { return e.Err }

// Retrier runs steps under a Policy with an injected clock and random source.
type Retrier struct {
	Policy   Policy
	Classify Classifier
	Clock    clock.Clock
	// Rand returns a float in [0,1). nil = math/rand/v2.
	Rand func() float64
}

// Backoff returns the wait before try number n+1 (n >= 1 tries done), before jitter.
func (p Policy) Backoff(n int) time.Duration {
	m := p.Multiplier
	if m == 0 {
		m = 2
	}
	d := float64(p.Initial) * math.Pow(m, float64(n-1))
	if p.Max > 0 && d > float64(p.Max) {
		d = float64(p.Max)
	}
	if d > float64(math.MaxInt64/2) {
		d = float64(math.MaxInt64 / 2)
	}
	return time.Duration(d)
}

// Do runs fn until it succeeds, fails permanently, is ambiguous, runs out of
// attempts or time, or ctx is done. An ambiguous failure is returned wrapped in
// *AmbiguousError; exhaustion in *ExhaustedError.
func (r Retrier) Do(ctx context.Context, fn func(context.Context) error) error {
	if err := r.Policy.Validate(); err != nil {
		return err
	}
	rnd := r.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	start := r.Clock.Now()
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		switch r.Classify(err) {
		case Permanent:
			return err
		case Ambiguous:
			var already *AmbiguousError
			if errors.As(err, &already) {
				return err
			}
			return &AmbiguousError{Err: err}
		}
		if n >= r.Policy.MaxAttempts {
			return &ExhaustedError{Attempts: n, Err: err}
		}
		wait := r.Policy.Backoff(n)
		wait = time.Duration(float64(wait) * (1 - r.Policy.Jitter*rnd()))
		if r.Policy.Overall > 0 && r.Clock.Now().Sub(start)+wait > r.Policy.Overall {
			return &ExhaustedError{Attempts: n, Err: err}
		}
		if serr := r.Clock.Sleep(ctx, wait); serr != nil {
			return err
		}
	}
}

// Do is Retrier.Do with the default random source.
func Do(ctx context.Context, clk clock.Clock, p Policy, classify Classifier, fn func(context.Context) error) error {
	return Retrier{Policy: p, Classify: classify, Clock: clk}.Do(ctx, fn)
}
