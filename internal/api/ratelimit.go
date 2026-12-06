package api

import (
	"math"
	"sync"
	"time"

	"contractops/internal/clock"
)

// bucket is a token bucket.
type bucket struct {
	tokens float64
	last   time.Time
}

// limiter is a set of token buckets keyed by string (client id, or "ip:" +
// address for failed authentication). It is per process by design: limits are
// a courtesy and an abuse brake, not a correctness mechanism, so a restart or
// a second API instance only makes them slightly more generous.
type limiter struct {
	clk clock.Clock
	mu  sync.Mutex
	m   map[string]*bucket
}

func newLimiter(clk clock.Clock) *limiter { return &limiter{clk: clk, m: map[string]*bucket{}} }

// allow takes one token. It returns whether the call may proceed and, when it
// may not, how long to wait for the next token.
func (l *limiter) allow(key string, perMinute, burst int) (bool, time.Duration) {
	now := l.clk.Now()
	rate := float64(perMinute) / 60.0 // tokens per second
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.m[key]
	if !ok {
		if len(l.m) > 10000 { // bound memory under address churn
			l.m = map[string]*bucket{}
		}
		b = &bucket{tokens: float64(burst), last: now}
		l.m[key] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(float64(burst), b.tokens+el*rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / rate * float64(time.Second))
	if wait < time.Second {
		wait = time.Second
	}
	return false, wait
}
