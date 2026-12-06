package leader

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	ns    = "ctl"
	lease = "vlan-leader"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// cfg gives a standby takeover after 3s and the leader 1.5s to give up.
func cfg(id string) Config {
	return Config{Namespace: ns, Name: lease, Identity: id, LeaseDuration: 3 * time.Second, RetryPeriod: 200 * time.Millisecond, Logger: quiet}
}

// within fails the test if cond is not true before d.
func within(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func holder(t *testing.T, cs *fake.Clientset) string {
	t.Helper()
	l, err := cs.CoordinationV1().Leases(ns).Get(context.Background(), lease, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	if l.Spec.HolderIdentity == nil {
		return ""
	}
	return *l.Spec.HolderIdentity
}

func setHolder(t *testing.T, cs *fake.Clientset, id string, d time.Duration) {
	t.Helper()
	now := metav1.NewMicroTime(time.Now())
	secs := int32(d / time.Second)
	spec := coordinationv1.LeaseSpec{HolderIdentity: &id, LeaseDurationSeconds: &secs, RenewTime: &now, AcquireTime: &now}
	leases := cs.CoordinationV1().Leases(ns)
	l, err := leases.Get(context.Background(), lease, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = leases.Create(context.Background(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns}, Spec: spec}, metav1.CreateOptions{})
	} else if err == nil {
		l.Spec = spec
		_, err = leases.Update(context.Background(), l, metav1.UpdateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// failUpdates makes lease updates fail while it is set, simulating an API
// server this instance can no longer reach.
func failUpdates(cs *fake.Clientset) *atomic.Bool {
	var on atomic.Bool
	cs.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if on.Load() {
			return true, nil, apierrors.NewServiceUnavailable("unreachable")
		}
		return false, nil, nil
	})
	return &on
}

// worker records how often work starts and whether one is running.
type worker struct {
	starts  atomic.Int32
	running atomic.Int32
	// body runs while the term is held; default waits for the context.
	body func(ctx context.Context)
}

func (w *worker) run(ctx context.Context) {
	w.starts.Add(1)
	w.running.Add(1)
	defer w.running.Add(-1)
	if w.body != nil {
		w.body(ctx)
		return
	}
	<-ctx.Done()
}

func start(t *testing.T, ctx context.Context, cs *fake.Clientset, c Config, w *worker) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cs, c, w.run) }()
	return done
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func TestConfigValidation(t *testing.T) {
	good := cfg("a")
	tests := map[string]func(*Config){
		"no namespace":            func(c *Config) { c.Namespace = "" },
		"no name":                 func(c *Config) { c.Name = "" },
		"no identity":             func(c *Config) { c.Identity = "" },
		"zero retry":              func(c *Config) { c.RetryPeriod = 0 },
		"lease under 3x retry":    func(c *Config) { c.RetryPeriod = 2 * time.Second },
		"lease not whole seconds": func(c *Config) { c.LeaseDuration = 3500 * time.Millisecond },
		"lease shorter than 1s":   func(c *Config) { c.LeaseDuration, c.RetryPeriod = 900*time.Millisecond, 100*time.Millisecond },
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			c := good
			mod(&c)
			if err := Run(context.Background(), fake.NewClientset(), c, func(context.Context) {}); err == nil {
				t.Error("expected a config error")
			}
		})
	}
	if err := good.validate(); err != nil {
		t.Errorf("test config rejected: %v", err)
	}
	defaults := Config{Namespace: ns, Name: lease, Identity: "a", LeaseDuration: 30 * time.Second, RetryPeriod: 10 * time.Second}
	if err := defaults.validate(); err != nil {
		t.Errorf("production defaults rejected: %v", err)
	}
}

// The renew deadline must leave work time to stop before a standby can take over.
func TestTimingLeavesRoomToStop(t *testing.T) {
	for _, c := range []Config{cfg("a"), {LeaseDuration: 30 * time.Second, RetryPeriod: 10 * time.Second}} {
		giveUp := c.RetryPeriod + c.renewDeadline()
		if margin := c.LeaseDuration - giveUp; margin < c.RetryPeriod/2 {
			t.Errorf("lease %v retry %v: leader gives up after %v, only %v before takeover", c.LeaseDuration, c.RetryPeriod, giveUp, margin)
		}
	}
}

func TestAcquiresAndRunsWork(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	w := &worker{}
	done := start(t, ctx, cs, cfg("a"), w)

	within(t, 3*time.Second, "work to start", func() bool { return w.running.Load() == 1 })
	if h := holder(t, cs); h != "a" {
		t.Errorf("holder = %q", h)
	}
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	if w.running.Load() != 0 {
		t.Error("work still running after Run returned")
	}
}

// A standby must not act while another holder's lease is valid.
func TestStandbyWaitsForExpiry(t *testing.T) {
	cs := fake.NewClientset()
	setHolder(t, cs, "other", 3*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &worker{}
	began := time.Now()
	done := start(t, ctx, cs, cfg("a"), w)

	time.Sleep(2 * time.Second)
	if w.starts.Load() != 0 {
		t.Fatal("standby started work while the other lease was valid")
	}
	within(t, 4*time.Second, "takeover after expiry", func() bool { return w.running.Load() == 1 })
	if took := time.Since(began); took < 3*time.Second {
		t.Errorf("took over after %v, before the 3s lease expired", took)
	}
	cancel()
	waitDone(t, done)
}

// A standby keeps waiting while the holder keeps renewing.
func TestStandbyNeverPreemptsRenewingLeader(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leader, standby := &worker{}, &worker{}
	d1 := start(t, ctx, cs, cfg("a"), leader)
	within(t, 3*time.Second, "leader", func() bool { return leader.running.Load() == 1 })
	d2 := start(t, ctx, cs, cfg("b"), standby)

	time.Sleep(5 * time.Second) // longer than a full lease
	if standby.starts.Load() != 0 || holder(t, cs) != "a" {
		t.Errorf("standby took over from a live leader: holder %q, standby starts %d", holder(t, cs), standby.starts.Load())
	}
	cancel()
	waitDone(t, d1)
	waitDone(t, d2)
}

// Losing the lease cancels work, and a new holder only gets it after work stopped.
func TestLostLeaseStopsWorkBeforeTakeover(t *testing.T) {
	cs := fake.NewClientset()
	fail := failUpdates(cs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stoppedAt atomic.Int64
	w := &worker{body: func(ctx context.Context) {
		<-ctx.Done()
		stoppedAt.Store(time.Now().UnixNano())
	}}
	done := start(t, ctx, cs, cfg("a"), w)
	within(t, 3*time.Second, "work", func() bool { return w.running.Load() == 1 })

	lostAt := time.Now()
	fail.Store(true)
	within(t, 3*time.Second, "work to stop after renewals fail", func() bool { return w.running.Load() == 0 })
	gap := time.Unix(0, stoppedAt.Load()).Sub(lostAt)
	// A standby may take over 3s after the last renewal. Work must be gone well before.
	if gap >= 2500*time.Millisecond {
		t.Errorf("work stopped %v after renewals began failing, too close to the 3s takeover", gap)
	}
	cancel()
	waitDone(t, done)
}

// After losing the lease and getting it back, work starts again.
func TestReacquiresAfterLoss(t *testing.T) {
	cs := fake.NewClientset()
	fail := failUpdates(cs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &worker{}
	done := start(t, ctx, cs, cfg("a"), w)
	within(t, 3*time.Second, "first term", func() bool { return w.starts.Load() == 1 })

	fail.Store(true)
	within(t, 3*time.Second, "work to stop", func() bool { return w.running.Load() == 0 })
	fail.Store(false)
	within(t, 6*time.Second, "second term", func() bool { return w.starts.Load() == 2 && w.running.Load() == 1 })
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
}

// Shutdown waits for an in-flight step to finish before the lease is released.
func TestShutdownWaitsForWorkBeforeRelease(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	var holderWhenWorkReturned atomic.Value
	w := &worker{body: func(wctx context.Context) {
		<-wctx.Done()
		time.Sleep(500 * time.Millisecond) // a step that ignores cancellation for a while
		holderWhenWorkReturned.Store(holder(t, cs))
	}}
	done := start(t, ctx, cs, cfg("a"), w)
	within(t, 3*time.Second, "work", func() bool { return w.running.Load() == 1 })

	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	if h := holderWhenWorkReturned.Load(); h != "a" {
		t.Errorf("lease holder was %q while work was still running: released too early", h)
	}
	if h := holder(t, cs); h != "" {
		t.Errorf("lease not released on shutdown, holder %q", h)
	}
}

// After a clean release a standby takes over at once, not after the full lease.
func TestReleaseLetsStandbyTakeOverQuickly(t *testing.T) {
	cs := fake.NewClientset()
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	a, b := &worker{}, &worker{}
	da := start(t, ctxA, cs, cfg("a"), a)
	within(t, 3*time.Second, "a leads", func() bool { return a.running.Load() == 1 })
	db := start(t, ctxB, cs, cfg("b"), b)

	cancelA()
	waitDone(t, da)
	releasedAt := time.Now()
	within(t, 2*time.Second, "b to take over after the release", func() bool { return b.running.Load() == 1 })
	if took := time.Since(releasedAt); took >= 3*time.Second {
		t.Errorf("standby needed %v, the release did not take effect", took)
	}
	cancelB()
	waitDone(t, db)
}

// Work that returns on its own is a hand-off: release and return.
func TestHandOff(t *testing.T) {
	cs := fake.NewClientset()
	w := &worker{body: func(context.Context) {}}
	done := start(t, context.Background(), cs, cfg("a"), w)
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	if w.starts.Load() != 1 {
		t.Errorf("work started %d times, want 1", w.starts.Load())
	}
	if h := holder(t, cs); h != "" {
		t.Errorf("lease not released on hand-off, holder %q", h)
	}
}

// Never two workers at once, across a whole sequence of terms.
func TestWorkNeverOverlapsAcrossTerms(t *testing.T) {
	cs := fake.NewClientset()
	fail := failUpdates(cs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var max atomic.Int32
	w := &worker{}
	w.body = func(ctx context.Context) {
		if n := w.running.Load(); n > max.Load() {
			max.Store(n)
		}
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond)
	}
	done := start(t, ctx, cs, cfg("a"), w)
	for i := 1; i <= 3; i++ {
		within(t, 6*time.Second, "a term", func() bool { return w.starts.Load() == int32(i) && w.running.Load() == 1 })
		fail.Store(true)
		within(t, 3*time.Second, "work to stop", func() bool { return w.running.Load() == 0 })
		fail.Store(false)
	}
	cancel()
	waitDone(t, done)
	if max.Load() > 1 {
		t.Errorf("%d workers ran at once", max.Load())
	}
}

// Errors reading or creating the lease make Run retry, never return.
func TestAPIErrorsDoNotEndRun(t *testing.T) {
	cs := fake.NewClientset()
	var failing atomic.Bool
	failing.Store(true)
	for _, verb := range []string{"get", "create"} {
		cs.PrependReactor(verb, "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failing.Load() {
				return true, nil, errors.New("boom")
			}
			return false, nil, nil
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &worker{}
	done := start(t, ctx, cs, cfg("a"), w)

	time.Sleep(time.Second)
	select {
	case err := <-done:
		t.Fatalf("Run returned during API errors: %v", err)
	default:
	}
	failing.Store(false)
	within(t, 3*time.Second, "work after the API recovers", func() bool { return w.running.Load() == 1 })
	cancel()
	waitDone(t, done)
}

func TestReleaseNeverClearsAnotherHolder(t *testing.T) {
	ctx := context.Background()
	t.Run("lease held by someone else is left alone", func(t *testing.T) {
		cs := fake.NewClientset()
		setHolder(t, cs, "b", 30*time.Second)
		if err := release(ctx, cs, cfg("a")); err != nil {
			t.Fatal(err)
		}
		if h := holder(t, cs); h != "b" {
			t.Errorf("holder = %q, want b", h)
		}
	})
	t.Run("no lease is fine", func(t *testing.T) {
		if err := release(ctx, fake.NewClientset(), cfg("a")); err != nil {
			t.Error(err)
		}
	})
	t.Run("own lease is cleared and expires at once", func(t *testing.T) {
		cs := fake.NewClientset()
		setHolder(t, cs, "a", 30*time.Second)
		if err := release(ctx, cs, cfg("a")); err != nil {
			t.Fatal(err)
		}
		l, _ := cs.CoordinationV1().Leases(ns).Get(ctx, lease, metav1.GetOptions{})
		if *l.Spec.HolderIdentity != "" || *l.Spec.LeaseDurationSeconds != 1 {
			t.Errorf("lease = %+v", l.Spec)
		}
	})
	t.Run("lease taken between read and write: the write is refused, not forced", func(t *testing.T) {
		cs := fake.NewClientset()
		setHolder(t, cs, "a", 30*time.Second)
		var sentRV string
		cs.PrependReactor("update", "leases", func(a k8stesting.Action) (bool, runtime.Object, error) {
			sentRV = a.(k8stesting.UpdateAction).GetObject().(*coordinationv1.Lease).ResourceVersion
			// Another instance has written meanwhile, so the API server refuses.
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, lease, errors.New("modified"))
		})
		cs.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
			b, rv := "a", "42"
			return true, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns, ResourceVersion: rv}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &b}}, nil
		})
		err := release(ctx, cs, cfg("a"))
		if err == nil || !strings.Contains(err.Error(), "kept changing") {
			t.Errorf("err = %v", err)
		}
		if sentRV != "42" {
			t.Errorf("update sent resourceVersion %q, want the one just read", sentRV)
		}
	})
	t.Run("errors are returned", func(t *testing.T) {
		cs := fake.NewClientset()
		cs.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
		if release(ctx, cs, cfg("a")) == nil {
			t.Error("expected an error")
		}
	})
}

// A failed release at shutdown is logged, not fatal: the lease then expires.
func TestFailedReleaseDoesNotFailRun(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	w := &worker{}
	var mu sync.Mutex
	failGet := false
	cs.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if failGet {
			return true, nil, errors.New("boom")
		}
		return false, nil, nil
	})
	done := start(t, ctx, cs, cfg("a"), w)
	within(t, 3*time.Second, "work", func() bool { return w.running.Load() == 1 })
	mu.Lock()
	failGet = true
	mu.Unlock()
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Errorf("Run returned %v", err)
	}
}
