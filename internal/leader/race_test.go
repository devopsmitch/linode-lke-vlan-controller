package leader

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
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

// leaseStore is one Lease with API server semantics: create fails if it
// exists, and update fails unless it carries the current resourceVersion.
// The fake clientset does neither, so without this two racing instances could
// both appear to win.
type leaseStore struct {
	mu    sync.Mutex
	lease *coordinationv1.Lease
	rv    int
	down  bool // every request fails, as if the API server were unreachable
}

var leaseGR = schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}

// install routes the clientset's lease calls to s. Clients that share s see
// one API server. unreachable, if set, fails only that client's calls.
func (s *leaseStore) install(cs *fake.Clientset, unreachable *atomic.Bool) {
	cs.PrependReactor("*", "leases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.down || (unreachable != nil && unreachable.Load()) {
			return true, nil, apierrors.NewServiceUnavailable("unreachable")
		}
		switch a.GetVerb() {
		case "get":
			if s.lease == nil {
				return true, nil, apierrors.NewNotFound(leaseGR, lease)
			}
			return true, s.lease.DeepCopy(), nil
		case "create":
			if s.lease != nil {
				return true, nil, apierrors.NewAlreadyExists(leaseGR, lease)
			}
			return true, s.put(a.(k8stesting.CreateAction).GetObject().(*coordinationv1.Lease)), nil
		case "update":
			l := a.(k8stesting.UpdateAction).GetObject().(*coordinationv1.Lease)
			if s.lease == nil {
				return true, nil, apierrors.NewNotFound(leaseGR, l.Name)
			}
			if l.ResourceVersion != s.lease.ResourceVersion {
				return true, nil, apierrors.NewConflict(leaseGR, l.Name, errors.New("the object has been modified"))
			}
			return true, s.put(l), nil
		case "delete":
			s.lease = nil
			return true, nil, nil
		}
		return true, nil, fmt.Errorf("unexpected lease action %s", a.GetVerb())
	})
}

func (s *leaseStore) put(l *coordinationv1.Lease) *coordinationv1.Lease {
	s.rv++
	c := l.DeepCopy()
	c.ResourceVersion = strconv.Itoa(s.rv)
	s.lease = c
	return c.DeepCopy()
}

func (s *leaseStore) holder() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease == nil || s.lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *s.lease.Spec.HolderIdentity
}

func (s *leaseStore) setDown(v bool) {
	s.mu.Lock()
	s.down = v
	s.mu.Unlock()
}

func (s *leaseStore) delete() {
	s.mu.Lock()
	s.lease = nil
	s.mu.Unlock()
}

// The store itself must behave like an API server, or the tests below prove nothing.
func TestLeaseStoreRejectsStaleWrites(t *testing.T) {
	ctx := context.Background()
	s := &leaseStore{}
	a, b := fake.NewClientset(), fake.NewClientset()
	s.install(a, nil)
	s.install(b, nil)
	id := "x"
	if _, err := a.CoordinationV1().Leases(ns).Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &id}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CoordinationV1().Leases(ns).Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns}}, metav1.CreateOptions{}); !apierrors.IsAlreadyExists(err) {
		t.Errorf("second create: %v, want AlreadyExists", err)
	}
	la, _ := a.CoordinationV1().Leases(ns).Get(ctx, lease, metav1.GetOptions{})
	lb, _ := b.CoordinationV1().Leases(ns).Get(ctx, lease, metav1.GetOptions{})
	if _, err := a.CoordinationV1().Leases(ns).Update(ctx, la, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CoordinationV1().Leases(ns).Update(ctx, lb, metav1.UpdateOptions{}); !apierrors.IsConflict(err) {
		t.Errorf("stale update: %v, want Conflict", err)
	}
}

// instance is one controller replica sharing a leaseStore with the others.
type instance struct {
	id          string
	cancel      context.CancelFunc
	done        chan error
	unreachable atomic.Bool
}

// cluster runs instances and checks that at most one worker ever runs.
type cluster struct {
	t       *testing.T
	store   *leaseStore
	running atomic.Int32
	maxSeen atomic.Int32
	starts  atomic.Int32
	whoMu   sync.Mutex
	who     string
}

func newCluster(t *testing.T) *cluster { return &cluster{t: t, store: &leaseStore{}} }

func (c *cluster) work(id string) func(context.Context) {
	return func(ctx context.Context) {
		n := c.running.Add(1)
		for {
			m := c.maxSeen.Load()
			if n <= m || c.maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		c.starts.Add(1)
		c.whoMu.Lock()
		c.who = id
		c.whoMu.Unlock()
		<-ctx.Done()
		c.running.Add(-1)
	}
}

func (c *cluster) start(id string) *instance {
	cs := fake.NewClientset()
	in := &instance{id: id, done: make(chan error, 1)}
	c.store.install(cs, &in.unreachable)
	ctx, cancel := context.WithCancel(context.Background())
	in.cancel = cancel
	go func() { in.done <- Run(ctx, cs, cfg(id), c.work(id)) }()
	return in
}

func (c *cluster) stop(ins ...*instance) {
	for _, in := range ins {
		in.cancel()
	}
	for _, in := range ins {
		if err := waitDone(c.t, in.done); err != nil {
			c.t.Errorf("%s: Run returned %v", in.id, err)
		}
	}
	if m := c.maxSeen.Load(); m > 1 {
		c.t.Errorf("%d workers ran at the same time", m)
	}
}

func (c *cluster) leader() string {
	c.whoMu.Lock()
	defer c.whoMu.Unlock()
	return c.who
}

func TestRaceToCreateLease(t *testing.T) {
	for _, n := range []int{2, 5} {
		t.Run(strconv.Itoa(n)+" instances", func(t *testing.T) {
			c := newCluster(t)
			var ins []*instance
			for i := range n {
				ins = append(ins, c.start(fmt.Sprintf("i%d", i)))
			}
			within(t, 3*time.Second, "a leader", func() bool { return c.running.Load() == 1 })
			time.Sleep(time.Second) // give a second winner time to appear
			if c.starts.Load() != 1 {
				t.Errorf("work started %d times, want 1", c.starts.Load())
			}
			if h := c.store.holder(); h != c.leader() {
				t.Errorf("lease holder %q but %q is working", h, c.leader())
			}
			c.stop(ins...)
		})
	}
}

// With the API server down nobody leads, and a leader stops before its lease
// could have passed on.
func TestAPIDownForEveryone(t *testing.T) {
	c := newCluster(t)
	a, b := c.start("a"), c.start("b")
	within(t, 3*time.Second, "a leader", func() bool { return c.running.Load() == 1 })

	c.store.setDown(true)
	within(t, 3*time.Second, "the leader to stop", func() bool { return c.running.Load() == 0 })
	time.Sleep(4 * time.Second) // longer than the lease
	if c.running.Load() != 0 {
		t.Error("someone led while the API server was down")
	}
	c.store.setDown(false)
	within(t, 5*time.Second, "a leader after recovery", func() bool { return c.running.Load() == 1 })
	c.stop(a, b)
}

// The leader cut off from the API server while a standby can still reach it.
func TestPartitionedLeader(t *testing.T) {
	c := newCluster(t)
	a := c.start("a")
	within(t, 3*time.Second, "a leads", func() bool { return c.leader() == "a" && c.running.Load() == 1 })
	b := c.start("b")
	time.Sleep(500 * time.Millisecond)

	a.unreachable.Store(true)
	within(t, 6*time.Second, "b to take over", func() bool { return c.leader() == "b" && c.running.Load() == 1 })
	a.unreachable.Store(false)
	time.Sleep(2 * time.Second)
	if c.leader() != "b" || c.store.holder() != "b" {
		t.Errorf("a took the lease back from a live leader: worker %q, holder %q", c.leader(), c.store.holder())
	}
	c.stop(a, b)
}

func TestLeaseDeletedMidTerm(t *testing.T) {
	c := newCluster(t)
	a, b := c.start("a"), c.start("b")
	within(t, 3*time.Second, "a leader", func() bool { return c.running.Load() == 1 })

	c.store.delete()
	// A new lease must be created and exactly one instance lead.
	within(t, 6*time.Second, "a lease and a leader again", func() bool {
		return c.store.holder() != "" && c.running.Load() == 1 && c.store.holder() == c.leader()
	})
	c.stop(a, b)
}

// Instances lose and regain the API server and restart at random. At no point
// may two workers run at once.
func TestChurn(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	c := newCluster(t)
	rng := rand.New(rand.NewPCG(1, 2)) // fixed seed: a failure can be replayed
	ins := []*instance{c.start("a"), c.start("b"), c.start("c")}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		i := rng.IntN(len(ins))
		switch rng.IntN(3) {
		case 0:
			ins[i].unreachable.Store(!ins[i].unreachable.Load())
		case 1:
			ins[i].cancel()
			if err := waitDone(t, ins[i].done); err != nil {
				t.Fatalf("%s: %v", ins[i].id, err)
			}
			ins[i] = c.start(ins[i].id)
		}
		time.Sleep(time.Duration(200+rng.IntN(800)) * time.Millisecond)
	}
	for _, in := range ins {
		in.unreachable.Store(false)
	}
	within(t, 8*time.Second, "a leader once things settle", func() bool { return c.running.Load() == 1 })
	c.stop(ins...)
	t.Logf("%d terms across the run", c.starts.Load())
}

// Both instances read the same expired lease before either writes: the exact
// interleaving resourceVersion exists to catch. Exactly one write may win.
func TestBothReadExpiredLeaseThenWrite(t *testing.T) {
	c := newCluster(t)
	// An expired lease held by a dead instance.
	dead, one := "dead", int32(1)
	old := metav1.NewMicroTime(time.Now().Add(-time.Minute))
	c.store.put(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &dead, LeaseDurationSeconds: &one, RenewTime: &old, AcquireTime: &old},
	})

	// Hold both instances' first update until both have read the lease.
	var reads, gated atomic.Int32
	release := make(chan struct{})
	gate := func(cs *fake.Clientset) {
		cs.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
			reads.Add(1)
			return false, nil, nil
		})
		cs.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
			if gated.Add(1) <= 2 {
				<-release
			}
			return false, nil, nil
		})
	}
	start := func(id string) *instance {
		cs := fake.NewClientset()
		in := &instance{id: id, done: make(chan error, 1)}
		c.store.install(cs, &in.unreachable)
		gate(cs) // prepended after install, so it runs first
		ctx, cancel := context.WithCancel(context.Background())
		in.cancel = cancel
		go func() { in.done <- Run(ctx, cs, cfg(id), c.work(id)) }()
		return in
	}
	a, b := start("a"), start("b")
	within(t, 3*time.Second, "both to read the expired lease and try to write", func() bool { return gated.Load() >= 2 })
	close(release)

	within(t, 3*time.Second, "a leader", func() bool { return c.running.Load() >= 1 })
	time.Sleep(time.Second)
	if m := c.maxSeen.Load(); m > 1 {
		t.Errorf("%d instances led at once from one expired lease", m)
	}
	if n := c.starts.Load(); n != 1 {
		t.Errorf("work started %d times from one expired lease, want 1", n)
	}
	c.stop(a, b)
}
