package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/act"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/observe"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

var (
	ctx   = context.Background()
	t0    = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	boom  = errors.New("boom")
	quiet = slog.New(slog.NewTextHandler(io.Discard, nil))
)

// fakeActor records what it was asked to do and can fail or hand off per node.
type fakeActor struct {
	mu    sync.Mutex
	done  []string // "node action"
	pass  [][]observe.Target
	fail  map[string]error
	block chan struct{} // if set, Do waits on it
}

func (f *fakeActor) Do(ctx context.Context, t observe.Target, a plan.Action, pass []observe.Target) error {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.done = append(f.done, t.Observed.Node.Name+" "+string(a.Kind))
	f.pass = append(f.pass, pass)
	return f.fail[t.Observed.Node.Name]
}

func (f *fakeActor) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.done)
}

// target builds a node whose decision is known: excluded gives Skip, a missing
// Linode gives Skip, otherwise the Linode status picks the action.
func target(name string, mods ...func(*observe.Target)) observe.Target {
	t := observe.Target{LinodeID: 1, ConfigID: 10}
	t.Observed.Node = plan.Node{Name: name, Ready: true, BootID: "b"}
	t.Observed.Linode = plan.Linode{Found: true, Generation: plan.GenerationLegacyConfig, Status: plan.LinodeRunning, CanApply: true}
	t.Observed.Cluster = plan.Cluster{AlternateReadyNode: true}
	for _, m := range mods {
		m(&t)
	}
	return t
}

func excluded(t *observe.Target) { t.Observed.Node.Excluded = true }
func waiting(t *observe.Target)  { t.Observed.Linode.Status = "booting" }

func observed(targets ...observe.Target) Observer {
	return func(context.Context, time.Time) (*observe.Pass, error) {
		return &observe.Pass{Targets: targets}, nil
	}
}

func loop(obs Observer, a Actor) *Loop {
	return &Loop{Observe: obs, Act: a, Policy: plan.Policy{CIDR: mustCIDR()}, Interval: 20 * time.Millisecond,
		Logger: quiet, Now: func() time.Time { return t0 }}
}

func TestPassActsOnEveryNodeInOrderFromOneView(t *testing.T) {
	a := &fakeActor{}
	targets := []observe.Target{target("n1", excluded), target("n2", waiting), target("n3")}
	observes := 0
	l := loop(func(context.Context, time.Time) (*observe.Pass, error) {
		observes++
		return &observe.Pass{Targets: targets}, nil
	}, a)

	if err := l.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"n1 skip", "n2 wait", "n3 claim"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted %q, want %q", a.calls(), want)
	}
	if observes != 1 {
		t.Errorf("observed %d times in one pass, want 1", observes)
	}
	for i, p := range a.pass {
		if len(p) != 3 {
			t.Errorf("call %d got a pass of %d targets, want all 3", i, len(p))
		}
	}
}

// A failing node does not block the others for good: plan keeps sending its
// action, but a node that waits or is skipped does not use up the pass.
func TestFailingNodeDoesNotBlockPassiveOnes(t *testing.T) {
	a := &fakeActor{fail: map[string]error{"n2": boom}}
	l := loop(observed(target("n1", waiting), target("n2"), target("n3")), a)
	err := l.Pass(ctx)
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want the failure", err)
	}
	if want := []string{"n1 wait", "n2 claim"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted on %q, want %q", a.calls(), want)
	}
}

func TestObserveFailureActsOnNothing(t *testing.T) {
	a := &fakeActor{}
	l := loop(func(context.Context, time.Time) (*observe.Pass, error) { return nil, boom }, a)
	if err := l.Pass(ctx); !errors.Is(err, boom) {
		t.Errorf("err = %v", err)
	}
	if len(a.calls()) != 0 {
		t.Errorf("acted on %q from a failed observe", a.calls())
	}
}

func TestHandOffStopsThePassAtOnce(t *testing.T) {
	a := &fakeActor{fail: map[string]error{"n2": act.ErrHandOff}}
	l := loop(observed(target("n1", waiting), target("n2"), target("n3")), a)
	if err := l.Pass(ctx); !errors.Is(err, act.ErrHandOff) {
		t.Fatalf("err = %v, want ErrHandOff", err)
	}
	if want := []string{"n1 wait", "n2 claim"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted %q, want nothing after the hand-off", a.calls())
	}
	if err := l.Run(ctx); !errors.Is(err, act.ErrHandOff) {
		t.Errorf("Run = %v, want ErrHandOff", err)
	}
}

// A hand-off returned by a passive action (act never does this, but the loop
// must not depend on it) still ends the pass.
func TestHandOffFromAnyActionEndsThePass(t *testing.T) {
	a := &fakeActor{fail: map[string]error{"n1": act.ErrHandOff}}
	l := loop(observed(target("n1", waiting), target("n2")), a)
	if err := l.Pass(ctx); !errors.Is(err, act.ErrHandOff) {
		t.Errorf("err = %v, want ErrHandOff", err)
	}
	if want := []string{"n1 wait"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted %q, want nothing after the hand-off", a.calls())
	}
}

func TestCancelledPassStopsBetweenNodes(t *testing.T) {
	a := &fakeActor{}
	cctx, cancel := context.WithCancel(ctx)
	targets := []observe.Target{target("n1", waiting), target("n2")}
	l := loop(observed(targets...), a)
	l.Act = actorFunc(func(c context.Context, tg observe.Target, ac plan.Action, p []observe.Target) error {
		cancel() // the lease is lost while handling n1
		return a.Do(c, tg, ac, p)
	})
	if err := l.Pass(cctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if want := []string{"n1 wait"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted %q, want only n1", a.calls())
	}
}

type actorFunc func(context.Context, observe.Target, plan.Action, []observe.Target) error

func (f actorFunc) Do(c context.Context, t observe.Target, a plan.Action, p []observe.Target) error {
	return f(c, t, a, p)
}

func TestRunRetriesAfterFailureAndStopsOnCancel(t *testing.T) {
	var mu sync.Mutex
	n := 0
	a := &fakeActor{}
	l := loop(func(context.Context, time.Time) (*observe.Pass, error) {
		mu.Lock()
		defer mu.Unlock()
		if n++; n <= 2 {
			return nil, boom
		}
		return &observe.Pass{Targets: []observe.Target{target("n1")}}, nil
	}, a)
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- l.Run(cctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for len(a.calls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(a.calls()) == 0 {
		t.Fatal("no pass succeeded after two failed ones")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil on cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

func TestPassRecordsHealthOnlyWhenComplete(t *testing.T) {
	h := &Health{MaxAge: time.Minute, Now: func() time.Time { return t0 }}
	h.leading.Store(true)
	l := loop(observed(target("n1")), &fakeActor{})
	l.Health = h

	l.Observe = func(context.Context, time.Time) (*observe.Pass, error) { return nil, boom }
	l.Pass(ctx)
	if h.last.Load() != nil {
		t.Error("a failed observe counted as a completed pass")
	}
	l.Observe = observed(target("n1"))
	l.Act = &fakeActor{fail: map[string]error{"n1": boom}}
	l.Pass(ctx)
	if h.last.Load() == nil {
		t.Error("a pass that observed and decided did not count, though one action failed")
	}
}

func get(h http.Handler) (int, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	return rec.Code, rec.Body.String()
}

func TestHealth(t *testing.T) {
	now := t0
	h := &Health{MaxAge: time.Minute, Now: func() time.Time { return now }}

	if code, body := get(h); code != 200 || !strings.Contains(body, "standby") {
		t.Errorf("standby: %d %q", code, body)
	}
	h.Leading(true)
	if code, _ := get(h); code != 200 {
		t.Errorf("new leader before its first pass: %d, want 200 (it gets MaxAge to finish one)", code)
	}
	now = t0.Add(61 * time.Second)
	if code, _ := get(h); code != 503 {
		t.Errorf("leader with no pass for 61s: %d, want 503", code)
	}
	h.passed(now)
	if code, body := get(h); code != 200 || !strings.Contains(body, "leading") {
		t.Errorf("after a pass: %d %q", code, body)
	}
	now = now.Add(time.Minute)
	if code, _ := get(h); code != 200 {
		t.Errorf("exactly MaxAge since the pass: %d, want 200", code)
	}
	now = now.Add(time.Second)
	if code, _ := get(h); code != 503 {
		t.Errorf("past MaxAge: %d, want 503", code)
	}
	h.Leading(false)
	if code, _ := get(h); code != 200 {
		t.Errorf("back to standby: %d, want 200", code)
	}
	h.Leading(true)
	if code, _ := get(h); code != 200 {
		t.Errorf("new term: %d, want 200, the clock restarts", code)
	}
}

func TestHealthDefaultClock(t *testing.T) {
	h := &Health{MaxAge: time.Minute}
	h.Leading(true)
	if code, _ := get(h); code != 200 {
		t.Errorf("%d", code)
	}
	l := &Loop{Observe: observed(), Act: &fakeActor{}, Health: h}
	if err := l.Pass(ctx); err != nil || h.last.Load() == nil {
		t.Errorf("default clock and logger: %v", err)
	}
}

func mustCIDR() netip.Prefix { return netip.MustParsePrefix("172.16.1.0/24") }

// Seen live in observe-only mode: two healthy nodes both decided Claim in one
// pass, because each saw the cluster before the other's action. Applied, that
// would cordon both nodes of a two-node pool. A pass must do at most one thing.
func TestAtMostOneMutatingActionPerPass(t *testing.T) {
	a := &fakeActor{}
	l := loop(observed(target("n1"), target("n2"), target("n3")), a)
	if err := l.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"n1 claim"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted %q, want only the first node", a.calls())
	}
}

// Nodes that need nothing do not use up the pass.
func TestPassSkipsPassiveNodesToFindTheAction(t *testing.T) {
	a := &fakeActor{}
	l := loop(observed(target("n1", excluded), target("n2", waiting), target("n3"), target("n4")), a)
	if err := l.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"n1 skip", "n2 wait", "n3 claim"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted %q, want %q", a.calls(), want)
	}
}

// A failed action still ends the pass. The next pass re-observes first.
func TestFailedActionEndsThePass(t *testing.T) {
	a := &fakeActor{fail: map[string]error{"n1": boom}}
	l := loop(observed(target("n1"), target("n2")), a)
	if err := l.Pass(ctx); !errors.Is(err, boom) {
		t.Errorf("err = %v", err)
	}
	if want := []string{"n1 claim"}; !slices.Equal(a.calls(), want) {
		t.Errorf("acted %q, want nothing after a failure in the same pass", a.calls())
	}
}

// logged runs passes with a capturing logger and returns each pass's lines.
type capture struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *capture) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.buf.String()
	c.buf.Reset()
	return s
}

func logLoop(obs Observer, a Actor, level slog.Level) (*Loop, *capture, *time.Time) {
	c := &capture{}
	now := t0
	l := loop(obs, a)
	l.Logger = slog.New(slog.NewTextHandler(c, &slog.HandlerOptions{Level: level}))
	l.Now = func() time.Time { return now }
	l.RepeatEvery = time.Minute
	return l, c, &now
}

func count(s, sub string) int { return strings.Count(s, sub) }

func TestUnchangedDecisionsAreNotRepeated(t *testing.T) {
	l, c, now := logLoop(observed(target("n1", waiting), target("n2", waiting)), &fakeActor{}, slog.LevelInfo)
	l.Pass(ctx)
	if got := c.take(); count(got, "msg=waiting") != 2 {
		t.Fatalf("first pass logged:\n%s", got)
	}
	*now = now.Add(30 * time.Second)
	l.Pass(ctx)
	if got := c.take(); got != "" {
		t.Errorf("unchanged pass logged at Info:\n%s", got)
	}
	*now = now.Add(31 * time.Second) // more than RepeatEvery since it was logged
	l.Pass(ctx)
	if got := c.take(); count(got, "msg=waiting") != 2 {
		t.Errorf("not repeated after RepeatEvery:\n%s", got)
	}
}

func TestChangedDecisionIsLoggedAtOnce(t *testing.T) {
	targets := []observe.Target{target("n1", waiting)}
	l, c, now := logLoop(func(context.Context, time.Time) (*observe.Pass, error) {
		return &observe.Pass{Targets: targets}, nil
	}, &fakeActor{}, slog.LevelInfo)
	l.Pass(ctx)
	c.take()

	targets[0].Observed.Linode.Status = "shutting_down" // a new wait reason
	*now = now.Add(time.Second)
	l.Pass(ctx)
	if got := c.take(); !strings.Contains(got, "shutting_down") {
		t.Errorf("a changed reason was not logged:\n%s", got)
	}
}

func TestActionsAndFailuresAlwaysLogged(t *testing.T) {
	a := &fakeActor{fail: map[string]error{"n1": boom}}
	l, c, now := logLoop(observed(target("n1")), a, slog.LevelInfo)
	for i := range 3 {
		*now = now.Add(time.Second)
		l.Pass(ctx)
		got := c.take()
		if !strings.Contains(got, "msg=acting") || !strings.Contains(got, "action failed") {
			t.Errorf("pass %d: a failing action must be logged every time, so retries are visible:\n%s", i, got)
		}
	}
}

func TestRepeatEveryZeroLogsEveryPass(t *testing.T) {
	l, c, now := logLoop(observed(target("n1", waiting)), &fakeActor{}, slog.LevelInfo)
	l.RepeatEvery = 0
	l.Pass(ctx)
	*now = now.Add(time.Second)
	l.Pass(ctx)
	if got := c.take(); count(got, "msg=waiting") != 2 {
		t.Errorf("RepeatEvery 0 must log every pass:\n%s", got)
	}
}

func TestSummary(t *testing.T) {
	t.Run("a pass that acts is summarised at Info", func(t *testing.T) {
		l, c, _ := logLoop(observed(target("n1", excluded), target("n2", waiting), target("n3")), &fakeActor{}, slog.LevelInfo)
		l.Pass(ctx)
		got := c.take()
		if !strings.Contains(got, "msg=pass nodes=3 done=0 waiting=1") || !strings.Contains(got, `acted="n3 claim"`) {
			t.Errorf("summary missing or wrong:\n%s", got)
		}
	})
	// Observe-only mode repeats the same action every pass, because it is never
	// applied. The summary must not repeat with it.
	t.Run("the same acting pass is not summarised again until RepeatEvery", func(t *testing.T) {
		l, c, now := logLoop(observed(target("n1")), &fakeActor{}, slog.LevelInfo)
		l.Pass(ctx)
		c.take()
		*now = now.Add(30 * time.Second)
		l.Pass(ctx)
		if got := c.take(); strings.Contains(got, "msg=pass") {
			t.Errorf("repeated summary at Info:\n%s", got)
		}
		*now = now.Add(31 * time.Second)
		l.Pass(ctx)
		if got := c.take(); !strings.Contains(got, "msg=pass") {
			t.Errorf("summary not repeated after RepeatEvery:\n%s", got)
		}
	})
	t.Run("a different acting pass is summarised at once", func(t *testing.T) {
		targets := []observe.Target{target("n1"), target("n2", waiting)}
		l, c, now := logLoop(func(context.Context, time.Time) (*observe.Pass, error) {
			return &observe.Pass{Targets: targets}, nil
		}, &fakeActor{}, slog.LevelInfo)
		l.Pass(ctx)
		c.take()
		// Same counts, but a different node acts.
		targets = []observe.Target{target("n1", waiting), target("n2")}
		*now = now.Add(time.Second)
		l.Pass(ctx)
		if got := c.take(); !strings.Contains(got, `acted="n2 claim"`) {
			t.Errorf("changed summary not logged:\n%s", got)
		}
	})
	t.Run("a settled pass is only at Debug", func(t *testing.T) {
		l, c, now := logLoop(observed(target("n1", waiting)), &fakeActor{}, slog.LevelInfo)
		l.Pass(ctx)
		c.take()
		*now = now.Add(time.Second)
		l.Pass(ctx)
		if got := c.take(); strings.Contains(got, "msg=pass") {
			t.Errorf("settled pass summarised at Info:\n%s", got)
		}
		l.Logger = slog.New(slog.NewTextHandler(c, &slog.HandlerOptions{Level: slog.LevelDebug}))
		l.Pass(ctx)
		if got := c.take(); !strings.Contains(got, "msg=pass") || !strings.Contains(got, `acted=""`) {
			t.Errorf("settled pass not summarised at Debug:\n%s", got)
		}
	})
}

func TestDoneAndSkipAreLoggedOnce(t *testing.T) {
	done := target("n1", func(t *observe.Target) {
		t.Observed.Linode.VLANIPAM = netip.MustParsePrefix("172.16.1.5/24")
		t.Observed.Node.Status, t.Observed.Node.VLANIP = plan.StatusCompleted, "172.16.1.5_24"
	})
	l, c, now := logLoop(observed(done, target("n2", excluded)), &fakeActor{}, slog.LevelInfo)
	l.Pass(ctx)
	got := c.take()
	if !strings.Contains(got, "msg=done") || !strings.Contains(got, "msg=skipped") {
		t.Errorf("first pass:\n%s", got)
	}
	*now = now.Add(time.Second)
	l.Pass(ctx)
	if got := c.take(); got != "" {
		t.Errorf("unchanged done/skip repeated:\n%s", got)
	}
}
