// Package leader runs work only while this instance holds a Kubernetes Lease.
package leader

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

type Config struct {
	Namespace string
	Name      string // the Lease object
	Identity  string // unique per instance, normally the pod name

	// LeaseDuration is how long a standby waits after the last renewal before
	// it takes over.
	LeaseDuration time.Duration
	// RetryPeriod is how often the leader renews and a standby retries.
	RetryPeriod time.Duration

	Logger *slog.Logger // defaults to slog.Default()
}

func (c Config) validate() error {
	var errs []error
	if c.Namespace == "" || c.Name == "" || c.Identity == "" {
		errs = append(errs, errors.New("namespace, name and identity are required"))
	}
	if c.RetryPeriod <= 0 || c.LeaseDuration < 3*c.RetryPeriod {
		errs = append(errs, fmt.Errorf("lease duration %v must be at least 3 times the retry period %v", c.LeaseDuration, c.RetryPeriod))
	}
	// The Lease stores whole seconds. A truncated duration would let a standby
	// take over before this instance gives up.
	if c.LeaseDuration < time.Second || c.LeaseDuration%time.Second != 0 {
		errs = append(errs, fmt.Errorf("lease duration %v must be a whole number of seconds", c.LeaseDuration))
	}
	return errors.Join(errs...)
}

// renewDeadline is how long the leader keeps trying to renew before it gives
// up and cancels work. After its last renewal the leader gives up within
// RetryPeriod + renewDeadline, and a standby takes over no sooner than
// LeaseDuration. With LeaseDuration >= 3*RetryPeriod that leaves work at least
// RetryPeriod/2 to stop (5s with the defaults).
func (c Config) renewDeadline() time.Duration { return c.LeaseDuration / 2 }

// stopLimit is how long work may take to return once cancelled. Beyond it a
// standby may already be leading, so Run gives up with ErrWorkDidNotStop.
func (c Config) stopLimit() time.Duration {
	return c.LeaseDuration - c.RetryPeriod - c.renewDeadline()
}

var (
	// ErrWorkDidNotStop means work kept running after the lease was lost. The
	// caller must exit the process, which is the only way to stop it.
	ErrWorkDidNotStop = errors.New("work did not stop after losing the lease")
	// ErrNotLeader is returned by Check outside a term, or once the lease may
	// have passed to another instance.
	ErrNotLeader = errors.New("not the leader")
)

// Check reports whether a mutating call may go ahead. It fails closed: it
// needs the context work was given, and the last successful renewal must be
// within the renew deadline. That covers a process that was paused (GC, CPU
// starvation) for long enough that its renew loop has not yet noticed the
// lease is gone. Call it immediately before every mutating API call.
func Check(ctx context.Context) error {
	g, _ := ctx.Value(guardKey{}).(*guard)
	if g == nil {
		return ErrNotLeader
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrNotLeader, err)
	}
	last := g.renewed.Load()
	if last == nil {
		return ErrNotLeader
	}
	if age := time.Since(*last); age >= g.maxAge {
		// The lease may already be someone else's. End the term now rather
		// than wait for the renew loop, which can take up to the renew deadline.
		if g.stop != nil {
			g.stop()
		}
		return fmt.Errorf("%w: last renewal %v ago", ErrNotLeader, age.Round(time.Millisecond))
	}
	return nil
}

type guardKey struct{}

// guard records when this instance last renewed its own lease.
type guard struct {
	renewed atomic.Pointer[time.Time]
	maxAge  time.Duration
	stop    context.CancelFunc // ends the term
}

// renewLock records each successful write of our own lease. The time is taken
// before the request is sent, so it is never later than when a standby could
// first observe the renewal.
type renewLock struct {
	resourcelock.Interface
	g *guard
}

func (l renewLock) Create(ctx context.Context, r resourcelock.LeaderElectionRecord) error {
	return l.record(r, func() error { return l.Interface.Create(ctx, r) })
}

func (l renewLock) Update(ctx context.Context, r resourcelock.LeaderElectionRecord) error {
	return l.record(r, func() error { return l.Interface.Update(ctx, r) })
}

func (l renewLock) record(r resourcelock.LeaderElectionRecord, write func() error) error {
	sent := time.Now()
	if err := write(); err != nil {
		return err
	}
	if r.HolderIdentity == l.Identity() {
		l.g.renewed.Store(&sent)
	}
	return nil
}

// Run blocks until ctx is done or work hands off.
//
// work runs only while this instance holds the lease. Its context is cancelled
// as soon as the lease is lost or ctx is done, and every mutating call must
// use that context. If work returns because its context was cancelled and ctx
// is still live, Run competes for the lease again and restarts work. If work
// returns while its context is still live, that is a hand-off: Run releases the
// lease and returns.
//
// The lease is released only after work has returned, so a standby never takes
// over while one of our steps is still running. client-go's ReleaseOnCancel
// releases without waiting, so it is not used. If work does not return within
// the stop limit, Run returns ErrWorkDidNotStop without releasing, and the
// caller must exit.
func Run(ctx context.Context, cs kubernetes.Interface, cfg Config, work func(context.Context)) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	for {
		handOff, err := term(ctx, cs, cfg, work)
		if err != nil {
			return err
		}
		if handOff || ctx.Err() != nil {
			return nil
		}
	}
}

// term runs one leadership term: wait for the lease, run work, release.
func term(ctx context.Context, cs kubernetes.Interface, cfg Config, work func(context.Context)) (handOff bool, err error) {
	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	// Held while work runs. client-go starts OnStartedLeading in a goroutine
	// that can be scheduled after Run has returned, so the mutex, not a
	// channel, is what proves work has stopped.
	var mu sync.Mutex
	g := &guard{maxAge: cfg.renewDeadline(), stop: stop}
	le, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: renewLock{g: g, Interface: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Namespace: cfg.Namespace, Name: cfg.Name},
			Client:     cs.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: cfg.Identity},
		}},
		LeaseDuration: cfg.LeaseDuration,
		RenewDeadline: cfg.renewDeadline(),
		RetryPeriod:   cfg.RetryPeriod,
		Name:          cfg.Name,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(lctx context.Context) {
				mu.Lock()
				defer mu.Unlock()
				if lctx.Err() != nil {
					return // started after the term ended
				}
				cfg.Logger.Info("acquired lease", "lease", cfg.Name, "identity", cfg.Identity)
				work(context.WithValue(lctx, guardKey{}, g))
				if lctx.Err() == nil {
					handOff = true
				} else {
					cfg.Logger.Warn("stopped leading", "lease", cfg.Name, "identity", cfg.Identity)
				}
				stop()
			},
			OnStoppedLeading: func() {},
		},
	})
	if err != nil {
		return false, fmt.Errorf("leader election: %w", err)
	}

	le.Run(runCtx)
	stop()
	if !waitLock(&mu, cfg.stopLimit()) {
		// Work is still running and a standby may take over at any moment.
		// Releasing now would hand over at once, so leave the lease to expire.
		cfg.Logger.Error("work did not stop after losing the lease", "lease", cfg.Name, "identity", cfg.Identity, "limit", cfg.stopLimit())
		return false, ErrWorkDidNotStop
	}
	defer mu.Unlock()
	g.renewed.Store(nil)

	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.renewDeadline())
	defer cancel()
	if err := release(rctx, cs, cfg); err != nil {
		cfg.Logger.Warn("could not release lease, standby takes over when it expires", "lease", cfg.Name, "err", err)
	}
	return handOff, nil
}

// waitLock locks mu, giving up after d. On false mu stays locked by a
// goroutine that will hold it once work returns, which no longer matters
// because the caller is about to exit.
func waitLock(mu *sync.Mutex, d time.Duration) bool {
	locked := make(chan struct{})
	go func() {
		mu.Lock()
		close(locked)
	}()
	select {
	case <-locked:
		return true
	case <-time.After(d):
		return false
	}
}

// release gives the lease up if this instance still holds it. The update
// carries the resourceVersion read just before, so it fails rather than
// overwrite a lease another instance has taken meanwhile.
func release(ctx context.Context, cs kubernetes.Interface, cfg Config) error {
	leases := cs.CoordinationV1().Leases(cfg.Namespace)
	for range 3 {
		l, err := leases.Get(ctx, cfg.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity != cfg.Identity {
			return nil
		}
		empty, one, now := "", int32(1), metav1.NewMicroTime(time.Now())
		l.Spec.HolderIdentity, l.Spec.LeaseDurationSeconds, l.Spec.RenewTime = &empty, &one, &now
		_, err = leases.Update(ctx, l, metav1.UpdateOptions{})
		if apierrors.IsConflict(err) {
			continue
		}
		if err == nil {
			cfg.Logger.Info("released lease", "lease", cfg.Name, "identity", cfg.Identity)
		}
		return err
	}
	return errors.New("lease kept changing while releasing it")
}
