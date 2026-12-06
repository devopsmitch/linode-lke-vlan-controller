package plan

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// A fake pool driven only by Decide. It checks the properties the decision
// table exists to give: at most one kubelet down at a time, every node
// converges, and a crash between the steps of an action is recovered.

type simNode struct {
	linode        LinodeStatus
	vlan          netip.Prefix
	live          bool // the VLAN interface is up: set by a boot with the VLAN in the config
	kubeletUp     bool
	ready         bool // what the API server shows
	staleTicks    int
	bootDelay     int
	boots         int
	bootID        string
	unschedulable bool
	cordonOwned   bool
	status        string
	vlanIP        string
	recorded      string
	drainStarted  time.Time
	pods          int
}

type world struct {
	t       *testing.T
	now     time.Time
	names   []string
	nodes   map[string]*simNode
	hostsOn string
	pdb     bool // evictions never succeed
	stale   int  // ticks a dead kubelet keeps showing Ready
	policy  Policy
}

func newWorld(t *testing.T, names ...string) *world {
	w := &world{
		t: t, now: t0, names: names, nodes: map[string]*simNode{},
		policy: Policy{CIDR: netip.MustParsePrefix("172.16.1.0/24"), DrainEnabled: true, DrainTimeout: 2 * time.Minute},
	}
	for _, n := range names {
		w.nodes[n] = &simNode{linode: LinodeRunning, kubeletUp: true, ready: true, bootID: "boot-0", pods: 2}
	}
	return w
}

func (w *world) observed(name string) Observed {
	n := w.nodes[name]
	o := Observed{
		Now: w.now,
		Node: Node{
			Name: name, Ready: n.ready, Status: n.status, VLANIP: n.vlanIP, BootID: n.bootID,
			RecordedBootID: n.recorded, DrainStarted: n.drainStarted, EvictablePods: n.pods,
			Unschedulable: n.unschedulable, CordonOwned: n.cordonOwned,
			HostsController: w.hostsOn == name,
		},
		Linode:  Linode{Found: true, Generation: GenerationLegacyConfig, Status: n.linode, VLANIPAM: n.vlan, VLANIPUsable: n.vlan.IsValid(), CanApply: true},
		Cluster: Cluster{UsedIPs: map[netip.Addr]struct{}{}},
	}
	for _, other := range w.names {
		m := w.nodes[other]
		if m.vlan.IsValid() {
			o.Cluster.UsedIPs[m.vlan.Addr()] = struct{}{}
		}
		inProgress := m.status == StatusPendingBoot
		if inProgress {
			o.Cluster.InProgress = append(o.Cluster.InProgress, other)
			if m.linode != LinodeRunning || !m.ready || (m.recorded != "" && m.bootID == m.recorded) {
				o.Cluster.TakenDown = append(o.Cluster.TakenDown, other)
			}
		} else if !m.ready || m.unschedulable {
			o.Cluster.Unhealthy = append(o.Cluster.Unhealthy, other)
		}
		if other != name && m.ready && !m.unschedulable {
			o.Cluster.AlternateReadyNode = true
		}
	}
	return o
}

func (w *world) mustBeCordoned(name string, a Action) {
	if n := w.nodes[name]; n.kubeletUp && !n.unschedulable {
		w.t.Errorf("%s on %s while it is schedulable", a.Kind, name)
	}
}

func (w *world) steps(name string, a Action) []func() {
	n := w.nodes[name]
	switch a.Kind {
	case Claim:
		return []func(){
			func() { n.status, n.recorded, n.drainStarted = StatusPendingBoot, "", time.Time{} },
			func() { n.unschedulable, n.cordonOwned = true, true },
		}
	case Drain:
		return []func(){
			func() {
				w.mustBeCordoned(name, a)
				if a.StartDrain {
					n.drainStarted = w.now
				}
			},
			func() {
				if !w.pdb && n.pods > 0 {
					n.pods--
				}
			},
		}
	case Shutdown:
		return []func(){
			func() {
				w.mustBeCordoned(name, a)
				n.linode, n.kubeletUp, n.staleTicks = "shutting_down", false, w.stale
			},
		}
	case ApplyVLAN:
		return []func(){func() { n.vlan = netip.MustParsePrefix(a.IPAM) }}
	case Boot:
		return []func(){
			func() {
				if a.RecordBootID {
					n.recorded = n.bootID
				}
			},
			func() { n.linode, n.bootDelay = "booting", 2 },
		}
	case Finalize:
		return []func(){
			func() {
				if !n.kubeletUp {
					w.t.Errorf("finalize on %s while its kubelet is down", name)
				}
				if !n.live {
					w.t.Errorf("finalize on %s but its VLAN interface is not live", name)
				}
				n.vlanIP = VLANIPLabel(n.vlan)
				n.status = StatusCompleted
			},
			func() {
				if n.cordonOwned {
					n.unschedulable, n.cordonOwned = false, false
				}
			},
		}
	case HandOff:
		return []func(){func() {
			for _, other := range w.names {
				if m := w.nodes[other]; other != name && m.ready && !m.unschedulable {
					w.hostsOn = other
					return
				}
			}
		}}
	}
	return nil
}

// pass applies the first non-passive action. crashAfter limits how many steps
// of it run, simulating a crash part-way through; -1 runs them all.
func (w *world) pass(crashAfter int) {
	for _, name := range w.names {
		a := Decide(w.observed(name), w.policy)
		switch a.Kind {
		case Wait, Skip, Done:
			continue
		}
		for i, step := range w.steps(name, a) {
			if i == crashAfter {
				return
			}
			step()
		}
		return
	}
}

func (w *world) tick() {
	for _, n := range w.nodes {
		switch n.linode {
		case "shutting_down":
			n.linode = LinodeOffline
		case "booting":
			n.linode = LinodeRunning
		}
		if n.kubeletUp {
			continue
		}
		if n.ready && n.staleTicks > 0 {
			if n.staleTicks--; n.staleTicks == 0 {
				n.ready = false
			}
		}
		if n.bootDelay > 0 && n.linode != LinodeOffline && n.linode != "shutting_down" {
			if n.bootDelay--; n.bootDelay == 0 {
				n.boots++
				n.bootID = fmt.Sprintf("boot-%d", n.boots)
				n.kubeletUp, n.ready, n.live = true, true, n.vlan.IsValid()
			}
		}
	}
	w.now = w.now.Add(30 * time.Second)
}

func (w *world) down() (names []string) {
	for _, name := range w.names {
		if !w.nodes[name].kubeletUp {
			names = append(names, name)
		}
	}
	return names
}

func (w *world) done() bool {
	for _, n := range w.nodes {
		if n.status != StatusCompleted || !n.vlan.IsValid() || !n.ready || n.unschedulable {
			return false
		}
	}
	return true
}

// run passes and ticks until every node is attached or maxTicks is reached.
// A crash is injected at crashTick after crashStep steps of that tick's action.
func (w *world) run(maxTicks, crashTick, crashStep int) bool {
	for i := 0; i < maxTicks; i++ {
		if w.done() {
			return true
		}
		crash := -1
		if i == crashTick {
			crash = crashStep
		}
		w.pass(crash)
		w.tick()
		if d := w.down(); len(d) > 1 {
			w.t.Fatalf("tick %d: kubelets down on %v", i, d)
		}
	}
	return w.done()
}

func (w *world) checkIPs() {
	seen := map[netip.Addr]string{}
	for _, name := range w.names {
		a := w.nodes[name].vlan.Addr()
		if prev, dup := seen[a]; dup {
			w.t.Errorf("%s and %s share %s", prev, name, a)
		}
		seen[a] = name
	}
}

func TestSimRollsPool(t *testing.T) {
	for _, stale := range []int{0, 1, 10} {
		for _, hosts := range []string{"", "n1", "n3"} {
			for _, pdb := range []bool{false, true} {
				t.Run(fmt.Sprintf("stale=%d hosts=%q pdb=%v", stale, hosts, pdb), func(t *testing.T) {
					w := newWorld(t, "n1", "n2", "n3")
					w.stale, w.hostsOn, w.pdb = stale, hosts, pdb
					if !w.run(300, -1, 0) {
						t.Fatalf("did not converge: %+v", w.nodes)
					}
					w.checkIPs()
				})
			}
		}
	}
}

// VLAN interfaces added outside the controller: in the config, not live.
func TestSimConsoleEdits(t *testing.T) {
	edits := map[string]map[string]string{
		"one node":    {"n1": "172.16.1.9/24"},
		"all nodes":   {"n1": "172.16.1.7/24", "n2": "172.16.1.8/24", "n3": "172.16.1.9/24"},
		"host node":   {"n2": "172.16.1.9/24"},
		"dup of next": {"n1": "172.16.1.1/24"},
	}
	for name, cfg := range edits {
		for tick := -1; tick < 40; tick++ {
			for step := 0; step < 2; step++ {
				t.Run(fmt.Sprintf("%s tick=%d step=%d", name, tick, step), func(t *testing.T) {
					w := newWorld(t, "n1", "n2", "n3")
					w.stale, w.hostsOn = 10, "n2"
					for n, ip := range cfg {
						w.nodes[n].vlan = netip.MustParsePrefix(ip)
					}
					if !w.run(300, tick, step) {
						t.Fatalf("did not converge: %+v", w.nodes)
					}
					w.checkIPs()
				})
			}
		}
	}
}

func TestSimCrashAtEveryStep(t *testing.T) {
	for tick := 0; tick < 60; tick++ {
		for step := 0; step < 2; step++ {
			t.Run(fmt.Sprintf("tick=%d step=%d", tick, step), func(t *testing.T) {
				w := newWorld(t, "n1", "n2", "n3")
				w.stale, w.hostsOn = 10, "n2"
				if !w.run(300, tick, step) {
					t.Fatalf("did not converge: %+v", w.nodes)
				}
				w.checkIPs()
			})
		}
	}
}

// Nodes left in progress (for example by the Python controller) must still
// be cycled one at a time.
func TestSimTwoNodesAlreadyInProgress(t *testing.T) {
	for _, crash := range []int{-1, 0, 1} {
		for tick := 0; tick < 40; tick++ {
			t.Run(fmt.Sprintf("crash=%d tick=%d", crash, tick), func(t *testing.T) {
				w := newWorld(t, "n1", "n2", "n3")
				w.stale = 10
				for _, n := range []string{"n1", "n2"} {
					w.nodes[n].status, w.nodes[n].unschedulable, w.nodes[n].cordonOwned = StatusPendingBoot, true, true
				}
				if !w.run(300, tick, crash) {
					t.Fatalf("did not converge: %+v", w.nodes)
				}
				w.checkIPs()
			})
		}
	}
}
