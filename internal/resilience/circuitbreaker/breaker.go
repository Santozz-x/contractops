// Package circuitbreaker stops calls to an endpoint that keeps failing so the
// caller fails fast instead of piling up timeouts. A breaker never decides the
// fate of a transaction: an open breaker is a reason to wait, not to fail an
// operation that was already sent.
package circuitbreaker

import (
	"context"
	"errors"
	"sync"
	"time"

	"contractops/internal/clock"
)

// ErrOpen is returned without calling the function when the breaker is open.
var ErrOpen = errors.New("circuitbreaker: open")

// State of a breaker.
type State int

const (
	Closed State = iota
	Open
	HalfOpen
)

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	}
	return "half-open"
}

// Config tunes a Breaker. It mirrors config.BreakerPolicy.
type Config struct {
	// FailureThreshold is the number of counted failures within Window that opens the breaker.
	FailureThreshold int
	// Window is how long a failure is remembered.
	Window time.Duration
	// OpenTimeout is how long the breaker stays open before probing.
	OpenTimeout time.Duration
	// HalfOpenMaxCalls is how many probes may be in flight while half-open.
	HalfOpenMaxCalls int
	// Counts says whether an error is an infrastructure failure. nil = every
	// error except context cancellation counts. Simulation errors, rejections
	// and the like must NOT count: they say nothing about the endpoint.
	Counts func(error) bool
	// OnChange, when set, is told about every state change (for logs/metrics).
	OnChange func(from, to State)
}

// Breaker is safe for concurrent use.
type Breaker struct {
	cfg Config
	clk clock.Clock

	mu       sync.Mutex
	state    State
	failures []time.Time
	openedAt time.Time
	probing  int
}

// New returns a closed breaker. Zero values fall back to sane defaults.
func New(cfg Config, clk clock.Clock) *Breaker {
	if cfg.FailureThreshold < 1 {
		cfg.FailureThreshold = 5
	}
	if cfg.Window <= 0 {
		cfg.Window = time.Minute
	}
	if cfg.OpenTimeout <= 0 {
		cfg.OpenTimeout = 30 * time.Second
	}
	if cfg.HalfOpenMaxCalls < 1 {
		cfg.HalfOpenMaxCalls = 1
	}
	if cfg.Counts == nil {
		cfg.Counts = func(err error) bool { return !errors.Is(err, context.Canceled) }
	}
	return &Breaker{cfg: cfg, clk: clk}
}

func (b *Breaker) set(to State) {
	if b.state == to {
		return
	}
	from := b.state
	b.state = to
	if b.cfg.OnChange != nil {
		b.cfg.OnChange(from, to)
	}
}

// State reports the current state (an expired Open reads as HalfOpen).
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Open && b.clk.Now().Sub(b.openedAt) >= b.cfg.OpenTimeout {
		return HalfOpen
	}
	return b.state
}

// admit decides whether a call may proceed and whether it is a probe.
func (b *Breaker) admit() (probe bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		if b.clk.Now().Sub(b.openedAt) < b.cfg.OpenTimeout {
			return false, ErrOpen
		}
		b.set(HalfOpen)
		b.probing = 0
		fallthrough
	case HalfOpen:
		if b.probing >= b.cfg.HalfOpenMaxCalls {
			return false, ErrOpen
		}
		b.probing++
		return true, nil
	}
	return false, nil
}

func (b *Breaker) record(probe bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clk.Now()
	failed := err != nil && b.cfg.Counts(err)
	if probe {
		if b.probing > 0 {
			b.probing--
		}
		if b.state != HalfOpen {
			return // state moved on while the probe was running
		}
		if failed {
			b.openedAt = now
			b.set(Open)
			return
		}
		if err == nil {
			b.failures = b.failures[:0]
			b.set(Closed)
		}
		return
	}
	if b.state != Closed {
		return
	}
	if !failed {
		if err == nil {
			b.failures = b.failures[:0] // consecutive failures only
		}
		return
	}
	cut := now.Add(-b.cfg.Window)
	kept := b.failures[:0]
	for _, t := range b.failures {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	b.failures = append(kept, now)
	if len(b.failures) >= b.cfg.FailureThreshold {
		b.openedAt = now
		b.failures = b.failures[:0]
		b.set(Open)
	}
}

// Do runs fn if the breaker admits it. It returns ErrOpen without calling fn
// when the breaker is open.
func (b *Breaker) Do(ctx context.Context, fn func(context.Context) error) error {
	probe, err := b.admit()
	if err != nil {
		return err
	}
	err = fn(ctx)
	b.record(probe, err)
	return err
}
