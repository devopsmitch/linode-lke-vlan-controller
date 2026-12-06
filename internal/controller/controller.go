// Package controller runs the reconcile loop: observe, decide, act.
package controller

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/act"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/observe"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

// Observer and Actor are the observe and act steps. *act.Actor satisfies
// Actor; observe.Observe is adapted in main.
type Observer func(ctx context.Context, now time.Time) (*observe.Pass, error)

type Actor interface {
	Do(ctx context.Context, t observe.Target, a plan.Action, pass []observe.Target) error
}

type Loop struct {
	Observe  Observer
	Act      Actor
	Policy   plan.Policy
	Interval time.Duration
	Logger   *slog.Logger
	Now      func() time.Time // defaults to time.Now

	// Health records when a pass last completed, for /healthz.
	Health *Health
}

// Run reconciles every Interval until ctx is cancelled or a hand-off happens.
// It returns act.ErrHandOff after a hand-off and nil when ctx is cancelled. A
// failed pass is logged and retried on the next tick: every step can be
// redone, so a failure never needs more than the next pass.
func (l *Loop) Run(ctx context.Context) error {
	t := time.NewTicker(l.Interval)
	defer t.Stop()
	for {
		if err := l.Pass(ctx); errors.Is(err, act.ErrHandOff) {
			return err
		} else if err != nil && ctx.Err() == nil {
			l.logger().Error("reconcile pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Pass observes once, decides for every target and carries out at most one
// mutating action. Every decision in a pass comes from the same view, which
// cannot see what an earlier action in the pass changed, so acting twice could
// claim two nodes at once. The next pass re-observes and decides again.
func (l *Loop) Pass(ctx context.Context) error {
	now := l.now()
	pass, err := l.Observe(ctx, now)
	if err != nil {
		return err
	}
	defer func() {
		if l.Health != nil {
			l.Health.passed(l.now())
		}
	}()
	for _, t := range pass.Targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		a := plan.Decide(t.Observed, l.Policy)
		log := l.logger().With("node", t.Observed.Node.Name, "action", string(a.Kind))
		passive := a.Kind == plan.Done || a.Kind == plan.Skip || a.Kind == plan.Wait
		switch {
		case t.Err != nil:
			log.Warn("linode not found for node", "err", t.Err)
		case a.Kind == plan.Wait:
			log.Info("waiting", "reason", a.Reason, "blocked", a.Blocked)
		case !passive:
			log.Info("acting", "reason", a.Reason, "ipam", a.IPAM)
		}
		err := l.Act.Do(ctx, t, a, pass.Targets)
		if errors.Is(err, act.ErrHandOff) {
			return err
		}
		if err != nil {
			log.Error("action failed", "err", err)
		}
		if !passive {
			return err
		}
	}
	return nil
}

func (l *Loop) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Loop) logger() *slog.Logger {
	if l.Logger != nil {
		return l.Logger
	}
	return slog.Default()
}

// Health serves /healthz. It fails when no pass has completed within MaxAge,
// so a leader stuck in a pass is restarted. A standby is healthy: it has no
// passes to run.
type Health struct {
	MaxAge time.Duration
	Now    func() time.Time

	last    atomic.Pointer[time.Time]
	leading atomic.Bool
}

func (h *Health) passed(t time.Time) { h.last.Store(&t) }

// Leading marks whether this instance is the leader. A new term restarts the
// clock, so the first pass has a full MaxAge to complete.
func (h *Health) Leading(v bool) {
	if v {
		t := h.now()
		h.last.Store(&t)
	}
	h.leading.Store(v)
}

func (h *Health) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	if !h.leading.Load() {
		w.Write([]byte("ok: standby\n"))
		return
	}
	last := h.last.Load()
	if last == nil || h.now().Sub(*last) > h.MaxAge {
		http.Error(w, "no reconcile pass completed recently", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok: leading\n"))
}

func (h *Health) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}
