package leader

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// Work that ignores cancellation: Run must give up after the stop limit and
// must not release, or a standby would take over at once.
func TestWorkThatDoesNotStop(t *testing.T) {
	cs := fake.NewClientset()
	fail := failUpdates(cs)
	unblock := make(chan struct{})
	defer close(unblock)
	var started atomic.Bool
	w := func(ctx context.Context) {
		started.Store(true)
		<-unblock // ignores ctx
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cs, cfg("a"), w) }()
	within(t, 3*time.Second, "work", func() bool { return started.Load() })

	fail.Store(true) // lease lost
	lostAt := time.Now()
	err := waitDone(t, done)
	if !errors.Is(err, ErrWorkDidNotStop) {
		t.Fatalf("Run returned %v, want ErrWorkDidNotStop", err)
	}
	// Renewals fail from lostAt, so the leader gives up within RetryPeriod +
	// renewDeadline and then waits the stop limit: the lease duration in all.
	if took := time.Since(lostAt); took > cfg("a").LeaseDuration+time.Second {
		t.Errorf("gave up after %v, later than a standby could take over", took)
	}
	fail.Store(false)
	if h := holder(t, cs); h != "a" {
		t.Errorf("lease holder %q: released while work was still running", h)
	}
}

// Work that ignores cancellation during shutdown is the same failure.
func TestShutdownWithWorkThatDoesNotStop(t *testing.T) {
	cs := fake.NewClientset()
	unblock := make(chan struct{})
	defer close(unblock)
	var started atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cs, cfg("a"), func(context.Context) { started.Store(true); <-unblock })
	}()
	within(t, 3*time.Second, "work", func() bool { return started.Load() })
	cancel()
	if err := waitDone(t, done); !errors.Is(err, ErrWorkDidNotStop) {
		t.Fatalf("Run returned %v, want ErrWorkDidNotStop", err)
	}
	if h := holder(t, cs); h != "a" {
		t.Errorf("lease holder %q: released while work was still running", h)
	}
}

// Work that stops just inside the limit is fine.
func TestWorkThatStopsSlowlyButInTime(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	var started atomic.Bool
	limit := cfg("a").stopLimit()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cs, cfg("a"), func(wctx context.Context) {
			started.Store(true)
			<-wctx.Done()
			time.Sleep(limit / 2)
		})
	}()
	within(t, 3*time.Second, "work", func() bool { return started.Load() })
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if h := holder(t, cs); h != "" {
		t.Errorf("lease not released, holder %q", h)
	}
}

func TestCheckOutsideATerm(t *testing.T) {
	if err := Check(context.Background()); !errors.Is(err, ErrNotLeader) {
		t.Errorf("Check on a plain context = %v, want ErrNotLeader", err)
	}
	g := &guard{maxAge: time.Second}
	if err := Check(context.WithValue(context.Background(), guardKey{}, g)); !errors.Is(err, ErrNotLeader) {
		t.Errorf("Check before any renewal = %v, want ErrNotLeader", err)
	}
}

func TestCheckDuringATerm(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	var during, after atomic.Value
	var wctx context.Context
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cs, cfg("a"), func(c context.Context) {
			wctx = c
			during.Store(errBox{Check(c)})
			close(ready)
			<-c.Done()
		})
	}()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("work did not start")
	}
	if err := during.Load().(errBox).err; err != nil {
		t.Errorf("Check during the term = %v, want nil", err)
	}
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	after.Store(errBox{Check(wctx)})
	if err := after.Load().(errBox).err; !errors.Is(err, ErrNotLeader) {
		t.Errorf("Check after the term = %v, want ErrNotLeader", err)
	}
}

// When renewals stop succeeding, Check refuses before the renew loop gives up.
// This is the paused-process case: the context is still live but the lease
// may already have passed on.
func TestCheckFailsWhenRenewalsGoStale(t *testing.T) {
	cs := fake.NewClientset()
	fail := failUpdates(cs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wctx atomic.Pointer[context.Context]
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cs, cfg("a"), func(c context.Context) {
			wctx.CompareAndSwap(nil, &c)
			<-c.Done()
		})
	}()
	within(t, 3*time.Second, "work", func() bool { return wctx.Load() != nil })
	c := *wctx.Load()
	if err := Check(c); err != nil {
		t.Fatalf("Check while renewing = %v", err)
	}

	fail.Store(true)
	// The renew loop cancels within RetryPeriod + renewDeadline. Check must
	// refuse no later than that, whether or not the context is cancelled yet.
	limit := cfg("a").RetryPeriod + cfg("a").renewDeadline()
	within(t, limit+500*time.Millisecond, "Check to refuse", func() bool { return Check(c) != nil })
	if err := Check(c); !errors.Is(err, ErrNotLeader) {
		t.Errorf("Check = %v, want ErrNotLeader", err)
	}
	cancel()
	waitDone(t, done)
}

// The freshness rule on its own, without waiting for real renewals.
func TestCheckAge(t *testing.T) {
	g := &guard{maxAge: time.Second}
	ctx := context.WithValue(context.Background(), guardKey{}, g)
	for _, tt := range []struct {
		age  time.Duration
		want bool
	}{
		{0, true},
		{500 * time.Millisecond, true},
		{time.Second, false},
		{5 * time.Second, false},
	} {
		at := time.Now().Add(-tt.age)
		g.renewed.Store(&at)
		if got := Check(ctx) == nil; got != tt.want {
			t.Errorf("renewal %v ago: allowed = %v, want %v", tt.age, got, tt.want)
		}
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Now()
	g.renewed.Store(&now)
	if err := Check(cctx); !errors.Is(err, ErrNotLeader) {
		t.Errorf("cancelled context = %v, want ErrNotLeader", err)
	}
}

// Once a term ends its renewal record is cleared, so a context that leaked out
// of the term cannot pass Check even if it is somehow not cancelled.
func TestRenewalRecordClearedAfterTerm(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	var wctx atomic.Pointer[context.Context]
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cs, cfg("a"), func(c context.Context) {
			wctx.CompareAndSwap(nil, &c)
			<-c.Done()
		})
	}()
	within(t, 3*time.Second, "work", func() bool { return wctx.Load() != nil })
	g := (*wctx.Load()).Value(guardKey{}).(*guard)
	if g.renewed.Load() == nil {
		t.Fatal("no renewal recorded during the term")
	}
	cancel()
	waitDone(t, done)
	if last := g.renewed.Load(); last != nil {
		t.Errorf("renewal record still set after the term ended: %v", *last)
	}
}

type errBox struct{ err error }

// stubLock accepts every write.
type stubLock struct{ resourcelock.Interface }

func (stubLock) Identity() string                                                { return "a" }
func (stubLock) Create(context.Context, resourcelock.LeaderElectionRecord) error { return nil }
func (stubLock) Update(context.Context, resourcelock.LeaderElectionRecord) error { return nil }

// Only a successful write naming this instance as holder counts as a renewal.
// client-go's own release writes an empty holder, and that must not count.
func TestOnlyOwnRenewalsCount(t *testing.T) {
	g := &guard{maxAge: time.Second}
	l := renewLock{Interface: stubLock{}, g: g}
	ctx := context.Background()

	if err := l.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: ""}); err != nil {
		t.Fatal(err)
	}
	if err := l.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "b"}); err != nil {
		t.Fatal(err)
	}
	if g.renewed.Load() != nil {
		t.Error("a write naming another holder was recorded as our renewal")
	}
	if err := l.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a"}); err != nil {
		t.Fatal(err)
	}
	if g.renewed.Load() == nil {
		t.Error("our own renewal was not recorded")
	}
}

// failLock rejects every write.
type failLock struct{ stubLock }

func (failLock) Update(context.Context, resourcelock.LeaderElectionRecord) error {
	return errors.New("boom")
}

func TestFailedRenewalNotRecorded(t *testing.T) {
	g := &guard{maxAge: time.Second}
	l := renewLock{Interface: failLock{}, g: g}
	if l.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "a"}) == nil {
		t.Fatal("expected the write error")
	}
	if g.renewed.Load() != nil {
		t.Error("a failed renewal was recorded")
	}
}

// A stale Check ends the term at once: work's context is cancelled without
// waiting for the renew loop to give up. Seen live after a paused process
// resumed: Check refused but work stayed live for up to the renew deadline.
func TestStaleCheckEndsTerm(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wctx atomic.Pointer[context.Context]
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cs, cfg("a"), func(c context.Context) {
			wctx.CompareAndSwap(nil, &c)
			<-c.Done()
		})
	}()
	within(t, 3*time.Second, "work", func() bool { return wctx.Load() != nil })
	c := *wctx.Load()
	g := c.Value(guardKey{}).(*guard)

	// Simulate waking from a pause: the last renewal is older than allowed,
	// while the renew loop has not noticed yet.
	old := time.Now().Add(-time.Hour)
	g.renewed.Store(&old)
	if err := Check(c); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Check = %v, want ErrNotLeader", err)
	}
	select {
	case <-c.Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("work context still live after a stale Check")
	}
	cancel()
	waitDone(t, done)
}
