package observe

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/linode/linodego/v3"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/k8s"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/linode"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

var (
	ctx  = context.Background()
	now  = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	cidr = netip.MustParsePrefix("172.16.1.0/24")
)

type fakeKube struct {
	nodes    []k8s.Node
	nodesErr error
	pods     map[string]int
	podsErr  error
	podCalls []string
}

func (f *fakeKube) Nodes(context.Context) ([]k8s.Node, error) { return f.nodes, f.nodesErr }

func (f *fakeKube) EvictablePods(_ context.Context, node string) (int, error) {
	f.podCalls = append(f.podCalls, node)
	return f.pods[node], f.podsErr
}

type fakeLinode struct {
	snaps    map[string]*linode.Snapshot // by node name; absent means ErrNotFound
	snapErr  map[string]error
	used     map[netip.Addr]struct{}
	usedErr  error
	extra    []int          // what UsedAddresses was given
	recorded map[string]int // config ID passed to Snapshot, by node name
}

func (f *fakeLinode) Snapshot(_ context.Context, name, _ string, recorded int) (*linode.Snapshot, error) {
	if f.recorded == nil {
		f.recorded = map[string]int{}
	}
	f.recorded[name] = recorded
	if err := f.snapErr[name]; err != nil {
		return nil, err
	}
	s, ok := f.snaps[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", linode.ErrNotFound, name)
	}
	return s, nil
}

func (f *fakeLinode) UsedAddresses(_ context.Context, extra []int) (map[netip.Addr]struct{}, error) {
	f.extra = extra
	return f.used, f.usedErr
}

func node(name string, mods ...func(*k8s.Node)) k8s.Node {
	n := k8s.Node{Name: name, Ready: true, BootID: "boot-" + name, Labels: map[string]string{}}
	for _, m := range mods {
		m(&n)
	}
	return n
}

func snap(id int, mods ...func(*linode.Snapshot)) *linode.Snapshot {
	s := &linode.Snapshot{ID: id, Status: linodego.InstanceRunning, Generation: linodego.GenerationLegacyConfig, ConfigID: id * 10}
	for _, m := range mods {
		m(s)
	}
	return s
}

func inProgress(n *k8s.Node) {
	n.Status = plan.StatusPendingBoot
	n.Unschedulable, n.CordonOwned = true, true
}
func notReady(n *k8s.Node) { n.Ready = false }
func label(k, v string) func(*k8s.Node) {
	return func(n *k8s.Node) { n.Labels[k] = v }
}
func status(st linodego.InstanceStatus) func(*linode.Snapshot) {
	return func(s *linode.Snapshot) { s.Status = st }
}
func vlan(p string) func(*linode.Snapshot) {
	return func(s *linode.Snapshot) { s.VLAN = netip.MustParsePrefix(p) }
}

// three returns nodes n1..n3, each with a running Linode 1..3.
func three(mods map[string][]func(*k8s.Node)) (*fakeKube, *fakeLinode) {
	k := &fakeKube{pods: map[string]int{}}
	l := &fakeLinode{snaps: map[string]*linode.Snapshot{}}
	for i, name := range []string{"n1", "n2", "n3"} {
		k.nodes = append(k.nodes, node(name, mods[name]...))
		l.snaps[name] = snap(i + 1)
	}
	return k, l
}

func run(t *testing.T, k *fakeKube, l *fakeLinode, o Options) *Pass {
	t.Helper()
	if o.CIDR == (netip.Prefix{}) {
		o.CIDR = cidr
	}
	p, err := Observe(ctx, k, l, o, now)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func target(t *testing.T, p *Pass, name string) Target {
	t.Helper()
	for _, tg := range p.Targets {
		if tg.Observed.Node.Name == name {
			return tg
		}
	}
	t.Fatalf("no target %s", name)
	return Target{}
}

func names(p *Pass) []string {
	var out []string
	for _, t := range p.Targets {
		out = append(out, t.Observed.Node.Name)
	}
	return out
}

func TestTargetsAndFields(t *testing.T) {
	k, l := three(map[string][]func(*k8s.Node){
		"n1": {label("vlan", "on")},
		"n3": {label("vlan", "on"), inProgress, func(n *k8s.Node) {
			n.RecordedBootID, n.VLANIP, n.ConfigID = "boot-old", "172.16.1.5_24", 42
			n.DrainStarted = now.Add(-time.Minute)
		}},
	})
	p := run(t, k, l, Options{NodeSelector: map[string]string{"vlan": "on"}, ControllerNode: "n3"})

	if got := names(p); !slices.Equal(got, []string{"n1", "n3"}) {
		t.Fatalf("targets = %v, want n1 n3 (n2 lacks the selector label)", got)
	}
	if _, ok := l.recorded["n2"]; ok {
		t.Error("read the Linode of a node that is not a target")
	}
	if l.recorded["n3"] != 42 {
		t.Errorf("recorded config passed to Snapshot = %d, want 42", l.recorded["n3"])
	}

	n3 := target(t, p, "n3")
	want := plan.Node{
		Name: "n3", Ready: true, Status: plan.StatusPendingBoot, VLANIP: "172.16.1.5_24",
		BootID: "boot-n3", RecordedBootID: "boot-old", DrainStarted: now.Add(-time.Minute),
		Unschedulable: true, CordonOwned: true, HostsController: true,
	}
	if n3.Observed.Node != want {
		t.Errorf("node = %+v\nwant   %+v", n3.Observed.Node, want)
	}
	if n3.LinodeID != 3 || n3.ConfigID != 30 || !n3.Observed.Now.Equal(now) {
		t.Errorf("linode %d config %d now %v", n3.LinodeID, n3.ConfigID, n3.Observed.Now)
	}
	if ln := n3.Observed.Linode; !ln.Found || ln.Status != plan.LinodeRunning || ln.Generation != plan.GenerationLegacyConfig || !ln.CanApply {
		t.Errorf("linode = %+v", ln)
	}
	if target(t, p, "n1").Observed.Node.HostsController {
		t.Error("n1 marked as hosting the controller")
	}
}

func TestCanApplyFollowsApplyErr(t *testing.T) {
	k, l := three(nil)
	l.snaps["n2"].ApplyErr = errors.New("two profiles, none active")
	p := run(t, k, l, Options{})
	if target(t, p, "n2").Observed.Linode.CanApply || !target(t, p, "n1").Observed.Linode.CanApply {
		t.Error("CanApply must be false exactly when the snapshot has an ApplyErr")
	}
}

func TestExcludedNodesTakeNoPart(t *testing.T) {
	k, l := three(map[string][]func(*k8s.Node){
		"n2": {label("skip", "yes"), inProgress, notReady},
		"n3": {label("skip", "")}, // empty value is not an exclusion
	})
	p := run(t, k, l, Options{ExcludeLabelKey: "skip"})
	if !target(t, p, "n2").Observed.Node.Excluded || target(t, p, "n3").Observed.Node.Excluded {
		t.Error("exclusion must follow a non-empty label value")
	}
	c := target(t, p, "n1").Observed.Cluster
	if slices.Contains(c.InProgress, "n2") || slices.Contains(c.Unhealthy, "n2") || slices.Contains(c.TakenDown, "n2") {
		t.Errorf("excluded node counted in the cluster view: %+v", c)
	}
	if slices.Contains(k.podCalls, "n2") {
		t.Error("listed pods on an excluded node")
	}
	if got := plan.Decide(target(t, p, "n2").Observed, plan.Policy{CIDR: cidr}); got.Kind != plan.Skip {
		t.Errorf("excluded node decision = %+v, want Skip", got)
	}
}

func TestMissingOrMismatchedLinode(t *testing.T) {
	k, l := three(nil)
	delete(l.snaps, "n3") // ErrNotFound
	l.snapErr = map[string]error{"n2": fmt.Errorf("%w: label differs", linode.ErrMismatch)}
	p := run(t, k, l, Options{})

	for _, name := range []string{"n2", "n3"} {
		tg := target(t, p, name)
		if tg.Err == nil || tg.Observed.Linode.Found {
			t.Errorf("%s: err %v, found %v", name, tg.Err, tg.Observed.Linode.Found)
		}
		if got := plan.Decide(tg.Observed, plan.Policy{CIDR: cidr}); got.Kind != plan.Skip {
			t.Errorf("%s decision = %+v, want Skip", name, got)
		}
	}
	if !errors.Is(target(t, p, "n2").Err, linode.ErrMismatch) || !errors.Is(target(t, p, "n3").Err, linode.ErrNotFound) {
		t.Error("the Linode error must be kept on the target")
	}
	if !slices.Equal(l.extra, []int{1}) {
		t.Errorf("UsedAddresses given %v, want only the found Linode", l.extra)
	}
}

// Deciding from a partial view could give an address twice or cycle a second
// node, so these failures fail the whole pass.
func TestWholePassFails(t *testing.T) {
	boom := errors.New("boom")
	tests := map[string]func(*fakeKube, *fakeLinode){
		"node list":                 func(k *fakeKube, _ *fakeLinode) { k.nodesErr = boom },
		"used addresses":            func(_ *fakeKube, l *fakeLinode) { l.usedErr = boom },
		"linode API, not a missing": func(_ *fakeKube, l *fakeLinode) { l.snapErr = map[string]error{"n2": boom} },
		"pods of an in-progress node": func(k *fakeKube, _ *fakeLinode) {
			k.nodes[1].Status = plan.StatusPendingBoot
			k.podsErr = boom
		},
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			k, l := three(nil)
			mod(k, l)
			p, err := Observe(ctx, k, l, Options{CIDR: cidr}, now)
			if !errors.Is(err, boom) || p != nil {
				t.Errorf("got %v, %v; want the error and no pass", p, err)
			}
		})
	}
}

func TestUsedIPs(t *testing.T) {
	k, l := three(nil)
	l.used = map[netip.Addr]struct{}{netip.MustParseAddr("172.16.1.9"): {}}
	p := run(t, k, l, Options{ExcludedIPs: []netip.Addr{netip.MustParseAddr("172.16.1.1")}})

	if !slices.Equal(l.extra, []int{1, 2, 3}) {
		t.Errorf("UsedAddresses given %v, want every node's Linode (offline ones may be missing from the VLAN list)", l.extra)
	}
	used := target(t, p, "n1").Observed.Cluster.UsedIPs
	for _, a := range []string{"172.16.1.9", "172.16.1.1"} {
		if _, ok := used[netip.MustParseAddr(a)]; !ok {
			t.Errorf("%s missing from UsedIPs", a)
		}
	}
	if len(l.used) != 1 {
		t.Error("the Linode client's map was modified")
	}
}

func TestPodsListedOnlyForInProgress(t *testing.T) {
	k, l := three(map[string][]func(*k8s.Node){
		"n2": {inProgress},
		"n3": {inProgress, label("skip", "yes")},
	})
	k.pods["n2"] = 4
	p := run(t, k, l, Options{ExcludeLabelKey: "skip"})
	if !slices.Equal(k.podCalls, []string{"n2"}) {
		t.Errorf("pods listed for %v, want only n2", k.podCalls)
	}
	if got := target(t, p, "n2").Observed.Node.EvictablePods; got != 4 {
		t.Errorf("EvictablePods = %d, want 4", got)
	}
}

func TestVLANIPUsable(t *testing.T) {
	tests := []struct {
		name  string
		own   string // n1's VLAN address, "" for none
		other string // n2's VLAN address
		excl  string
		want  bool
	}{
		{"none", "", "", "", false},
		{"inside the CIDR", "172.16.1.5/24", "", "", true},
		{"outside the CIDR", "10.0.0.5/24", "", "", false},
		{"wrong prefix length", "172.16.1.5/25", "", "", false},
		{"excluded", "172.16.1.5/24", "", "172.16.1.5", false},
		{"held by another node", "172.16.1.5/24", "172.16.1.5/24", "", false},
		{"another node has a different one", "172.16.1.5/24", "172.16.1.6/24", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, l := three(nil)
			if tt.own != "" {
				vlan(tt.own)(l.snaps["n1"])
			}
			if tt.other != "" {
				vlan(tt.other)(l.snaps["n2"])
			}
			o := Options{}
			if tt.excl != "" {
				o.ExcludedIPs = []netip.Addr{netip.MustParseAddr(tt.excl)}
			}
			if got := target(t, run(t, k, l, o), "n1").Observed.Linode.VLANIPUsable; got != tt.want {
				t.Errorf("usable = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUnhealthyAndInProgress(t *testing.T) {
	k := &fakeKube{nodes: []k8s.Node{
		node("a"),
		node("b", notReady),
		node("c", func(n *k8s.Node) { n.Unschedulable = true }),                      // an operator's cordon
		node("d", func(n *k8s.Node) { n.Unschedulable, n.CordonOwned = true, true }), // ours, left by a crash in Finalize
		node("e", inProgress, notReady),
	}}
	l := &fakeLinode{snaps: map[string]*linode.Snapshot{}}
	for i, n := range k.nodes {
		l.snaps[n.Name] = snap(i + 1)
	}
	c := target(t, run(t, k, l, Options{}), "a").Observed.Cluster
	if !slices.Equal(c.Unhealthy, []string{"b", "d"}) {
		t.Errorf("unhealthy = %v, want b (NotReady) and d (our cordon), not c (operator's cordon)", c.Unhealthy)
	}
	if !slices.Equal(c.InProgress, []string{"e"}) {
		t.Errorf("in progress = %v, want e", c.InProgress)
	}
}

func TestTakenDown(t *testing.T) {
	tests := []struct {
		name string
		node func(*k8s.Node)
		snap func(*linode.Snapshot) // nil snapshot func with missing=true removes the Linode
		gone bool
		want bool
	}{
		{"running and Ready, not yet booted by us", func(*k8s.Node) {}, nil, false, false},
		{"offline", func(*k8s.Node) {}, status(linodego.InstanceOffline), false, true},
		{"shutting down", func(*k8s.Node) {}, status(linodego.InstanceShuttingDown), false, true},
		{"NotReady", notReady, nil, false, true},
		{"booted, still on the old boot", func(n *k8s.Node) { n.RecordedBootID = "boot-n2" }, nil, false, true},
		{"booted and back", func(n *k8s.Node) { n.RecordedBootID = "boot-old" }, nil, false, false},
		{"no Linode found", func(*k8s.Node) {}, nil, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, l := three(map[string][]func(*k8s.Node){"n2": {inProgress, tt.node}})
			if tt.snap != nil {
				tt.snap(l.snaps["n2"])
			}
			if tt.gone {
				delete(l.snaps, "n2")
			}
			c := target(t, run(t, k, l, Options{}), "n1").Observed.Cluster
			if got := slices.Contains(c.TakenDown, "n2"); got != tt.want {
				t.Errorf("taken down = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAlternateReadyNode(t *testing.T) {
	t.Run("a schedulable node outside the selector counts", func(t *testing.T) {
		k, l := three(map[string][]func(*k8s.Node){"n1": {label("vlan", "on")}})
		p := run(t, k, l, Options{NodeSelector: map[string]string{"vlan": "on"}})
		if !target(t, p, "n1").Observed.Cluster.AlternateReadyNode {
			t.Error("the controller pod can move to any Ready schedulable node")
		}
	})
	t.Run("cordoned and NotReady nodes do not count", func(t *testing.T) {
		k, l := three(map[string][]func(*k8s.Node){
			"n2": {func(n *k8s.Node) { n.Unschedulable = true }},
			"n3": {notReady},
		})
		if target(t, run(t, k, l, Options{}), "n1").Observed.Cluster.AlternateReadyNode {
			t.Error("no other node can take the pod")
		}
	})
	t.Run("worked out per node", func(t *testing.T) {
		k, l := three(map[string][]func(*k8s.Node){"n2": {notReady}, "n3": {notReady}})
		p := run(t, k, l, Options{})
		if target(t, p, "n1").Observed.Cluster.AlternateReadyNode {
			t.Error("n1: the others are NotReady")
		}
		if !target(t, p, "n2").Observed.Cluster.AlternateReadyNode {
			t.Error("n2: n1 is Ready and schedulable")
		}
	})
	t.Run("a single node has none", func(t *testing.T) {
		k := &fakeKube{nodes: []k8s.Node{node("solo")}}
		l := &fakeLinode{snaps: map[string]*linode.Snapshot{"solo": snap(1)}}
		if target(t, run(t, k, l, Options{}), "solo").Observed.Cluster.AlternateReadyNode {
			t.Error("a node is not its own alternate")
		}
	})
}

// The view observe builds leads plan to the expected decisions.
func TestDrivesPlan(t *testing.T) {
	k, l := three(map[string][]func(*k8s.Node){"n2": {inProgress, notReady}})
	l.snaps["n2"].Status = linodego.InstanceOffline
	delete(l.snaps, "n3")
	l.used = map[netip.Addr]struct{}{netip.MustParseAddr("172.16.1.1"): {}}
	p := run(t, k, l, Options{ExcludedIPs: []netip.Addr{netip.MustParseAddr("172.16.1.2")}})
	pol := plan.Policy{CIDR: cidr, DrainEnabled: true, DrainTimeout: 2 * time.Minute}

	tests := map[string]plan.Action{
		"n1": {Kind: plan.Wait, Reason: "node in progress: n2"},
		"n2": {Kind: plan.ApplyVLAN, IPAM: "172.16.1.3/24"}, // .1 used, .2 excluded
		"n3": {Kind: plan.Skip, Reason: "no linode found"},
	}
	for name, want := range tests {
		if got := plan.Decide(target(t, p, name).Observed, pol); got != want {
			t.Errorf("%s: got %+v\nwant   %+v", name, got, want)
		}
	}
}
