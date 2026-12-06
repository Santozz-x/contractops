package circuitbreaker_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contractops/internal/clock"
	cb "contractops/internal/resilience/circuitbreaker"
)

var (
	errInfra = errors.New("rpc down")
	errBiz   = errors.New("simulation failed")
)

func newB(clk clock.Clock, mod ...func(*cb.Config)) *cb.Breaker {
	cfg := cb.Config{FailureThreshold: 3, Window: time.Minute, OpenTimeout: 10 * time.Second, HalfOpenMaxCalls: 1,
		Counts: func(err error) bool { return errors.Is(err, errInfra) }}
	for _, m := range mod {
		m(&cfg)
	}
	return cb.New(cfg, clk)
}

func fail(b *cb.Breaker, err error) error {
	return b.Do(context.Background(), func(context.Context) error { return err })
}

func TestOpensAfterConsecutiveInfrastructureFailures(t *testing.T) {
	clk := clock.NewFake(time.Now())
	b := newB(clk)
	for i := 0; i < 3; i++ {
		if err := fail(b, errInfra); !errors.Is(err, errInfra) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if b.State() != cb.Open {
		t.Fatalf("state = %v", b.State())
	}
	called := false
	err := b.Do(context.Background(), func(context.Context) error { called = true; return nil })
	if !errors.Is(err, cb.ErrOpen) || called {
		t.Fatalf("open breaker called fn=%v err=%v", called, err)
	}
}

func TestBusinessErrorsDoNotCountAndASuccessResetsTheStreak(t *testing.T) {
	b := newB(clock.NewFake(time.Now()))
	for i := 0; i < 10; i++ {
		fail(b, errBiz)
	}
	if b.State() != cb.Closed {
		t.Fatal("non-infrastructure errors opened the breaker")
	}
	fail(b, errInfra)
	fail(b, errInfra)
	if err := fail(b, nil); err != nil {
		t.Fatal(err)
	}
	fail(b, errInfra)
	fail(b, errInfra)
	if b.State() != cb.Closed {
		t.Fatal("failures separated by a success must not add up")
	}
}

func TestOldFailuresAreForgotten(t *testing.T) {
	clk := clock.NewFake(time.Now())
	b := newB(clk, func(c *cb.Config) { c.Window = 30 * time.Second })
	fail(b, errInfra)
	fail(b, errInfra)
	clk.Advance(time.Minute)
	fail(b, errInfra)
	if b.State() != cb.Closed {
		t.Fatal("failures older than the window still counted")
	}
}

func TestHalfOpenProbeClosesOnSuccessAndReopensOnFailure(t *testing.T) {
	clk := clock.NewFake(time.Now())
	var changes []string
	b := newB(clk, func(c *cb.Config) {
		c.OnChange = func(f, to cb.State) { changes = append(changes, f.String()+">"+to.String()) }
	})
	for i := 0; i < 3; i++ {
		fail(b, errInfra)
	}
	clk.Advance(9 * time.Second)
	if err := fail(b, nil); !errors.Is(err, cb.ErrOpen) {
		t.Fatalf("probed before the open timeout: %v", err)
	}
	clk.Advance(2 * time.Second)
	if b.State() != cb.HalfOpen {
		t.Fatalf("state = %v", b.State())
	}
	if err := fail(b, errInfra); !errors.Is(err, errInfra) || b.State() != cb.Open {
		t.Fatalf("failed probe: err=%v state=%v", err, b.State())
	}
	clk.Advance(11 * time.Second)
	if err := fail(b, nil); err != nil || b.State() != cb.Closed {
		t.Fatalf("successful probe: err=%v state=%v", err, b.State())
	}
	want := []string{"closed>open", "open>half-open", "half-open>open", "open>half-open", "half-open>closed"}
	if len(changes) != len(want) {
		t.Fatalf("changes = %v", changes)
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Fatalf("changes = %v", changes)
		}
	}
}

func TestOnlyOneProbeAtATimeWhileHalfOpen(t *testing.T) {
	clk := clock.NewFake(time.Now())
	b := newB(clk)
	for i := 0; i < 3; i++ {
		fail(b, errInfra)
	}
	clk.Advance(11 * time.Second)
	release := make(chan struct{})
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.Do(context.Background(), func(context.Context) error { close(started); <-release; return nil })
	}()
	<-started
	var ran atomic.Int32
	for i := 0; i < 5; i++ {
		err := b.Do(context.Background(), func(context.Context) error { ran.Add(1); return nil })
		if !errors.Is(err, cb.ErrOpen) {
			t.Fatalf("extra call during probe: %v", err)
		}
	}
	close(release)
	wg.Wait()
	if ran.Load() != 0 || b.State() != cb.Closed {
		t.Fatalf("ran=%d state=%v", ran.Load(), b.State())
	}
}

func TestCancellationIsNotAnEndpointFailureByDefault(t *testing.T) {
	b := cb.New(cb.Config{FailureThreshold: 2}, clock.NewFake(time.Now()))
	for i := 0; i < 5; i++ {
		fail(b, context.Canceled)
	}
	if b.State() != cb.Closed {
		t.Fatal("caller cancellation opened the breaker")
	}
	fail(b, errInfra)
	fail(b, errInfra)
	if b.State() != cb.Open {
		t.Fatal("default Counts must count ordinary errors")
	}
}

func TestConcurrentUseIsRaceFree(t *testing.T) {
	b := newB(clock.NewFake(time.Now()))
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				fail(b, errInfra)
			} else {
				fail(b, nil)
			}
			_ = b.State()
		}(i)
	}
	wg.Wait()
}
