// Package controller runs the reconcile loop: observe, decide, act.
package controller

import (
	"context"
	"errors"
	"fmt"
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

	// RepeatEvery is how often an unchanged decision is logged again. A
	// changed one is logged at once. Zero logs every decision every pass.
	RepeatEvery time.Duration

	seen        map[string]seenDecision // by node name, owned by the loop goroutine
	lastSummary seenDecision
}

type seenDecision struct {
	key    string
	logged time.Time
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
	var acted string
	defer func() { l.summary(pass, acted, now) }()
	for _, t := range pass.Targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		a := plan.Decide(t.Observed, l.Policy)
		log := l.logger().With("node", t.Observed.Node.Name, "action", string(a.Kind))
		passive := a.Kind == plan.Done || a.Kind == plan.Skip || a.Kind == plan.Wait
		if l.changed(t, a, now) {
			switch {
			case t.Err != nil:
				log.Warn("linode not found for node", "err", t.Err)
			case a.Kind == plan.Wait:
				log.Info("waiting", "reason", a.Reason, "blocked", a.Blocked)
			case a.Kind == plan.Done:
				log.Info("done")
			case a.Kind == plan.Skip:
				log.Info("skipped", "reason", a.Reason)
			default:
				log.Info("acting", "reason", a.Reason, "ipam", a.IPAM)
			}
		}
		err := l.Act.Do(ctx, t, a, pass.Targets)
		if errors.Is(err, act.ErrHandOff) {
			return err
		}
		if err != nil {
			log.Error("action failed", "err", err)
			l.forget(t) // log the next attempt too
		}
		if !passive {
			acted = t.Observed.Node.Name + " " + string(a.Kind)
			return err
		}
	}
	return nil
}

// changed reports whether a node's decision should be logged: it differs from
// the last one logged for that node, or RepeatEvery has passed since.
func (l *Loop) changed(t observe.Target, a plan.Action, now time.Time) bool {
	if l.seen == nil {
		l.seen = map[string]seenDecision{}
	}
	name := t.Observed.Node.Name
	key := fmt.Sprintf("%s|%s|%s|%s|%v", a.Kind, a.Reason, a.Blocked, a.IPAM, t.Err)
	last, ok := l.seen[name]
	if ok && last.key == key && now.Sub(last.logged) < l.RepeatEvery {
		return false
	}
	l.seen[name] = seenDecision{key: key, logged: now}
	return true
}

func (l *Loop) forget(t observe.Target) { delete(l.seen, t.Observed.Node.Name) }

// summary logs one line per pass. It is at Info when the pass acted and the
// summary differs from the last one logged (or RepeatEvery has passed), else
// at Debug, so a settled or observe-only cluster stays quiet.
func (l *Loop) summary(pass *observe.Pass, acted string, now time.Time) {
	var waiting, done int
	for _, t := range pass.Targets {
		switch plan.Decide(t.Observed, l.Policy).Kind {
		case plan.Wait:
			waiting++
		case plan.Done:
			done++
		}
	}
	level := slog.LevelDebug
	key := fmt.Sprintf("%d|%d|%d|%s", len(pass.Targets), done, waiting, acted)
	last := l.lastSummary
	if acted != "" && (last.key != key || now.Sub(last.logged) >= l.RepeatEvery) {
		level = slog.LevelInfo
		l.lastSummary = seenDecision{key: key, logged: now}
	}
	l.logger().Log(context.Background(), level, "pass", "nodes", len(pass.Targets), "done", done, "waiting", waiting, "acted", acted)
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
