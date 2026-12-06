package plan

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

var (
	t0     = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	policy = Policy{
		CIDR:         netip.MustParsePrefix("172.16.1.0/24"),
		DrainEnabled: true,
		DrainTimeout: 2 * time.Minute,
	}
	attached = netip.MustParsePrefix("172.16.1.5/24")
)

func ips(addrs ...string) map[netip.Addr]struct{} {
	m := map[netip.Addr]struct{}{}
	for _, s := range addrs {
		m[netip.MustParseAddr(s)] = struct{}{}
	}
	return m
}

// healthy is an unclaimed node with no VLAN on a healthy cluster.
func healthy() Observed {
	return Observed{
		Now:     t0,
		Node:    Node{Name: "n1", Ready: true, BootID: "boot-1"},
		Linode:  Linode{Found: true, Generation: GenerationLegacyConfig, Status: LinodeRunning, CanApply: true},
		Cluster: Cluster{AlternateReadyNode: true},
	}
}

// claimed is n1 after Claim: in progress, no drain started, no VLAN yet.
func claimed() Observed {
	o := healthy()
	o.Node.Status = StatusPendingBoot
	o.Node.Unschedulable, o.Node.CordonOwned = true, true
	o.Cluster.InProgress = []string{"n1"}
	return o
}

// bootIssued marks a Boot as issued from boot-1, as recorded just before it.
func bootIssued(o Observed) Observed {
	o.Node.RecordedBootID = "boot-1"
	return o
}

func drainStarted(o Observed, ago time.Duration) Observed {
	o.Node.DrainStarted = t0.Add(-ago)
	return o
}

// withVLAN turns o into a node whose Linode config already has the VLAN.
func withVLAN(o Observed) Observed {
	o.Linode.VLANIPAM = attached
	o.Linode.VLANIPUsable = true
	return o
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name string
		obs  func() Observed
		want Action
	}{
		{"excluded", func() Observed { o := healthy(); o.Node.Excluded = true; return o },
			Action{Kind: Skip, Reason: "excluded"}},
		{"no linode", func() Observed { o := healthy(); o.Linode = Linode{}; return o },
			Action{Kind: Skip, Reason: "no linode found"}},
		{"excluded wins over no linode", func() Observed { o := healthy(); o.Node.Excluded = true; o.Linode = Linode{}; return o },
			Action{Kind: Skip, Reason: "excluded"}},

		// Rule 1a
		{"linode booting", func() Observed { o := healthy(); o.Linode.Status = "booting"; return o },
			Action{Kind: Wait, Reason: "linode booting"}},
		{"linode shutting down, no vlan", func() Observed { o := claimed(); o.Linode.Status = "shutting_down"; return o },
			Action{Kind: Wait, Reason: "linode shutting_down"}},
		{"linode shutting down, vlan", func() Observed { o := withVLAN(claimed()); o.Linode.Status = "shutting_down"; return o },
			Action{Kind: Wait, Reason: "linode shutting_down"}},
		{"linode provisioning", func() Observed { o := healthy(); o.Linode.Status = "provisioning"; return o },
			Action{Kind: Wait, Reason: "linode provisioning"}},
		{"linode unknown status", func() Observed { o := healthy(); o.Linode.Status = "whatever"; return o },
			Action{Kind: Wait, Reason: "linode whatever"}},
		{"linode empty status", func() Observed { o := healthy(); o.Linode.Status = ""; return o },
			Action{Kind: Wait, Reason: "linode "}},

		// Rule 2
		{"done", func() Observed {
			o := withVLAN(healthy())
			o.Node.Status, o.Node.VLANIP = StatusCompleted, "172.16.1.5_24"
			return o
		}, Action{Kind: Done}},
		{"completed but vlan-ip label differs from config: cycle again", func() Observed {
			o := withVLAN(healthy())
			o.Node.Status, o.Node.VLANIP = StatusCompleted, "172.16.1.9_24"
			return o
		}, Action{Kind: Claim, Reason: "will use 172.16.1.5/24"}},

		// Rule 3: late-Ready node gets its label (problem 2)
		{"vlan in config, running, ready, never claimed: cycle to make it live", func() Observed { return withVLAN(healthy()) },
			Action{Kind: Claim, Reason: "will use 172.16.1.5/24"}},
		{"vlan, running, ready, boot id changed", func() Observed {
			o := withVLAN(bootIssued(claimed()))
			o.Node.BootID = "boot-2"
			return o
		}, Action{Kind: Finalize}},
		{"legacy pending_reboot with no recorded boot is cycled", func() Observed {
			o := withVLAN(claimed())
			o.Node.Status = StatusPendingReboot
			return o
		}, Action{Kind: Shutdown}},

		// Rule 3a: stale Ready right after boot
		{"vlan, running, stale ready, same boot id", func() Observed { return withVLAN(bootIssued(claimed())) },
			Action{Kind: Wait, Reason: "node has not rebooted"}},
		{"vlan, running, ready, boot id unreadable", func() Observed {
			o := withVLAN(bootIssued(claimed()))
			o.Node.BootID = ""
			return o
		}, Action{Kind: Wait, Reason: "node has not rebooted"}},

		// Rule 4: Linode left offline (problem 1)
		{"vlan, offline, claimed: boot and record boot id", func() Observed {
			o := withVLAN(claimed())
			o.Linode.Status = LinodeOffline
			return o
		}, Action{Kind: Boot, RecordBootID: true}},
		{"vlan, offline, claimed, node already NotReady", func() Observed {
			o := withVLAN(claimed())
			o.Linode.Status = LinodeOffline
			o.Node.Ready = false
			return o
		}, Action{Kind: Boot, RecordBootID: true}},
		{"vlan, offline, boot id already recorded: boot, no re-record", func() Observed {
			o := bootIssued(withVLAN(claimed()))
			o.Linode.Status = LinodeOffline
			return o
		}, Action{Kind: Boot}},
		{"vlan, offline, boot id unknown: boot anyway, never leave it offline", func() Observed {
			o := withVLAN(claimed())
			o.Linode.Status = LinodeOffline
			o.Node.BootID = ""
			return o
		}, Action{Kind: Boot}},
		{"vlan, offline, not claimed", func() Observed {
			o := withVLAN(healthy())
			o.Linode.Status = LinodeOffline
			return o
		}, Action{Kind: Wait, Reason: "linode offline, not claimed by controller"}},

		// Rule 5
		{"vlan, running, not ready, boot issued: wait", func() Observed {
			o := bootIssued(withVLAN(claimed()))
			o.Node.Ready = false
			return o
		}, Action{Kind: Wait, Reason: "node not ready"}},
		{"vlan, running, not ready, boot never issued: shut down", func() Observed {
			o := withVLAN(claimed())
			o.Node.Ready = false
			return o
		}, Action{Kind: Shutdown}},

		// Rule 7
		{"no vlan, offline, claimed: first free ip", func() Observed {
			o := claimed()
			o.Linode.Status = LinodeOffline
			o.Node.Ready = false
			o.Cluster.UsedIPs = ips("172.16.1.1", "172.16.1.2")
			return o
		}, Action{Kind: ApplyVLAN, IPAM: "172.16.1.3/24"}},
		{"no vlan, offline, not claimed", func() Observed {
			o := healthy()
			o.Linode.Status = LinodeOffline
			return o
		}, Action{Kind: Wait, Reason: "linode offline, not claimed by controller"}},

		// Rule 8
		{"claimed, pods left, drain not started: drain and record start", func() Observed { o := claimed(); o.Node.EvictablePods = 3; return o },
			Action{Kind: Drain, Reason: "3 pods left", StartDrain: true}},
		{"claimed, pods left, drain started: drain", func() Observed {
			o := drainStarted(claimed(), 30*time.Second)
			o.Node.EvictablePods = 3
			return o
		}, Action{Kind: Drain, Reason: "3 pods left"}},
		{"claimed, no pods: shutdown", func() Observed { return claimed() },
			Action{Kind: Shutdown}},
		{"claimed, pods left, drain timed out: shutdown with warning", func() Observed {
			o := drainStarted(claimed(), 2*time.Minute)
			o.Node.EvictablePods = 2
			return o
		}, Action{Kind: Shutdown, Warning: "drain timed out with 2 pods left"}},
		{"claimed, pods left, just inside timeout: drain", func() Observed {
			o := drainStarted(claimed(), 2*time.Minute-time.Second)
			o.Node.EvictablePods = 2
			return o
		}, Action{Kind: Drain, Reason: "2 pods left"}},

		// Rule 9
		{"another node in progress", func() Observed {
			o := healthy()
			o.Cluster.InProgress = []string{"n2"}
			return o
		}, Action{Kind: Wait, Reason: "node in progress: n2"}},
		{"two others in progress, sorted", func() Observed {
			o := healthy()
			o.Cluster.InProgress = []string{"n3", "n2"}
			return o
		}, Action{Kind: Wait, Reason: "node in progress: n2, n3"}},

		// Rule 10
		{"cluster unhealthy", func() Observed {
			o := healthy()
			o.Cluster.Unhealthy = []string{"n2"}
			return o
		}, Action{Kind: Wait, Reason: "unhealthy nodes: n2", Blocked: BlockedClusterUnhealthy}},
		{"self in unhealthy list is ignored", func() Observed {
			o := healthy()
			o.Cluster.Unhealthy = []string{"n1"}
			return o
		}, Action{Kind: Claim, Reason: "will use 172.16.1.1/24"}},
		{"in progress beats unhealthy", func() Observed {
			o := healthy()
			o.Cluster.InProgress = []string{"n2"}
			o.Cluster.Unhealthy = []string{"n3"}
			return o
		}, Action{Kind: Wait, Reason: "node in progress: n2"}},

		// Rules 11 and 12
		{"hosts controller, alternate exists: claim first", func() Observed {
			o := healthy()
			o.Node.HostsController = true
			return o
		}, Action{Kind: Claim, Reason: "will use 172.16.1.1/24"}},
		{"hosts controller, claimed, drained: hand off", func() Observed {
			o := claimed()
			o.Node.HostsController = true
			return o
		}, Action{Kind: HandOff}},
		{"hosts controller, claimed, pods left: drain first", func() Observed {
			o := claimed()
			o.Node.HostsController = true
			o.Node.EvictablePods = 1
			return o
		}, Action{Kind: Drain, Reason: "1 pods left", StartDrain: true}},
		{"hosts controller, no alternate, unclaimed", func() Observed {
			o := healthy()
			o.Node.HostsController = true
			o.Cluster.AlternateReadyNode = false
			return o
		}, Action{Kind: Wait, Reason: "controller node has no Ready alternate", Blocked: BlockedNoAlternateNode}},
		{"hosts controller, no alternate, already claimed", func() Observed {
			o := claimed()
			o.Node.HostsController = true
			o.Cluster.AlternateReadyNode = false
			return o
		}, Action{Kind: Wait, Reason: "controller node has no Ready alternate", Blocked: BlockedNoAlternateNode}},

		// Rule 13
		{"claim", func() Observed { return healthy() }, Action{Kind: Claim, Reason: "will use 172.16.1.1/24"}},
		{"unclaimed node not ready: wait", func() Observed { o := healthy(); o.Node.Ready = false; return o },
			Action{Kind: Wait, Reason: "node not ready"}},
		{"unclaimed node without boot id can still be claimed", func() Observed { o := healthy(); o.Node.BootID = ""; return o },
			Action{Kind: Claim, Reason: "will use 172.16.1.1/24"}},
		{"completed label but vlan gone: claim again", func() Observed {
			o := healthy()
			o.Node.Status, o.Node.VLANIP = StatusCompleted, "172.16.1.5_24"
			return o
		}, Action{Kind: Claim, Reason: "will use 172.16.1.1/24"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Decide(tt.obs(), policy)
			if got != tt.want {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestDecidePolicy(t *testing.T) {
	t.Run("cidr exhausted", func(t *testing.T) {
		o := claimed()
		o.Linode.Status = LinodeOffline
		o.Cluster.UsedIPs = ips("10.0.0.1", "10.0.0.2")
		p := policy
		p.CIDR = netip.MustParsePrefix("10.0.0.0/30")
		want := Action{Kind: Wait, Reason: "no free address in CIDR", Blocked: BlockedCIDRExhausted}
		if got := Decide(o, p); got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})
	t.Run("drain disabled skips drain", func(t *testing.T) {
		o := claimed()
		o.Node.EvictablePods = 3
		p := policy
		p.DrainEnabled = false
		if got := Decide(o, p); got != (Action{Kind: Shutdown}) {
			t.Errorf("got %+v, want shutdown", got)
		}
	})
}

// Cases where a node must not get stuck cordoned or offline.
func TestDecideStuckStates(t *testing.T) {
	exhausted := policy
	exhausted.CIDR = netip.MustParsePrefix("10.0.0.0/30")
	full := ips("10.0.0.1", "10.0.0.2")

	tests := []struct {
		name string
		obs  func() Observed
		pol  Policy
		want Action
	}{
		{"claim refused when cidr exhausted", func() Observed {
			o := healthy()
			o.Cluster.UsedIPs = full
			return o
		}, exhausted, Action{Kind: Wait, Reason: "no free address in CIDR", Blocked: BlockedCIDRExhausted}},
		{"claim refused when config cannot be built", func() Observed {
			o := healthy()
			o.Linode.CanApply = false
			return o
		}, policy, Action{Kind: Wait, Reason: "cannot apply VLAN", Blocked: BlockedCannotApply}},
		{"update refused when config cannot be built", func() Observed {
			o := claimed()
			o.Linode.Status = LinodeOffline
			o.Linode.CanApply = false
			return o
		}, policy, Action{Kind: Wait, Reason: "cannot apply VLAN", Blocked: BlockedCannotApply}},
		{"update blocked when cidr exhausted", func() Observed {
			o := claimed()
			o.Linode.Status = LinodeOffline
			o.Cluster.UsedIPs = full
			return o
		}, exhausted, Action{Kind: Wait, Reason: "no free address in CIDR", Blocked: BlockedCIDRExhausted}},

		{"not ready claimed node shuts down without draining", func() Observed {
			o := claimed()
			o.Node.Ready = false
			o.Node.EvictablePods = 4
			return o
		}, policy, Action{Kind: Shutdown}},
		{"not ready claimed node shuts down even if others unhealthy", func() Observed {
			o := claimed()
			o.Node.Ready = false
			o.Cluster.Unhealthy = []string{"n2"}
			return o
		}, policy, Action{Kind: Shutdown}},

		{"shutdown waits while another node is down", func() Observed {
			o := claimed()
			o.Cluster.Unhealthy = []string{"n2"}
			return o
		}, policy, Action{Kind: Wait, Reason: "unhealthy nodes: n2", Blocked: BlockedClusterUnhealthy}},
		{"drain waits while another node is down", func() Observed {
			o := claimed()
			o.Node.EvictablePods = 3
			o.Cluster.Unhealthy = []string{"n2"}
			return o
		}, policy, Action{Kind: Wait, Reason: "unhealthy nodes: n2", Blocked: BlockedClusterUnhealthy}},
		{"waiting on others does not consume the drain timeout", func() Observed {
			o := claimed()
			o.Node.EvictablePods = 3
			return o
		}, policy, Action{Kind: Drain, Reason: "3 pods left", StartDrain: true}},
		{"hand off waits while another node is down", func() Observed {
			o := claimed()
			o.Node.HostsController = true
			o.Cluster.Unhealthy = []string{"n2"}
			return o
		}, policy, Action{Kind: Wait, Reason: "unhealthy nodes: n2", Blocked: BlockedClusterUnhealthy}},
		{"pdb-blocked drain ends at timeout and warns", func() Observed {
			o := drainStarted(claimed(), 10*time.Minute)
			o.Node.EvictablePods = 1
			return o
		}, policy, Action{Kind: Shutdown, Warning: "drain timed out with 1 pods left"}},
		{"shutdown refused when boot id unknown", func() Observed {
			o := claimed()
			o.Node.BootID = ""
			return o
		}, policy, Action{Kind: Wait, Reason: "boot id unknown", Blocked: BlockedBootIDUnknown}},
		{"leftover boot id on an unclaimed node is ignored: cycle", func() Observed {
			o := withVLAN(healthy())
			o.Node.RecordedBootID = "boot-1"
			return o
		}, policy, Action{Kind: Claim, Reason: "will use 172.16.1.5/24"}},
		{"unrelated reboot between claim and shutdown cannot finalize early", func() Observed {
			o := withVLAN(bootIssued(claimed()))
			o.Node.BootID = "boot-1"
			return o
		}, policy, Action{Kind: Wait, Reason: "node has not rebooted"}},
		{"hand off after drain timeout still warns", func() Observed {
			o := drainStarted(claimed(), 10*time.Minute)
			o.Node.HostsController = true
			o.Node.EvictablePods = 1
			return o
		}, policy, Action{Kind: HandOff, Warning: "drain timed out with 1 pods left"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Decide(tt.obs(), tt.pol); got != tt.want {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// Findings from the pool simulation and code review.
func TestDecideReviewFindings(t *testing.T) {
	cordonLeft := func() Observed {
		o := withVLAN(healthy())
		o.Node.Status, o.Node.VLANIP = StatusCompleted, "172.16.1.5_24"
		o.Node.Unschedulable, o.Node.CordonOwned = true, true
		return o
	}
	tests := []struct {
		name string
		obs  func() Observed
		want Action
	}{
		{"completed node with our cordon left behind is finalized", cordonLeft, Action{Kind: Finalize}},
		{"completed node cordoned by an operator is done", func() Observed {
			o := cordonLeft()
			o.Node.CordonOwned = false
			return o
		}, Action{Kind: Done}},

		{"claimed node not cordoned is cordoned before draining", func() Observed {
			o := claimed()
			o.Node.Unschedulable = false
			o.Node.EvictablePods = 2
			return o
		}, Action{Kind: Claim, Reason: "node not cordoned"}},
		{"not ready claimed node need not be cordoned to shut down", func() Observed {
			o := claimed()
			o.Node.Unschedulable, o.Node.Ready = false, false
			return o
		}, Action{Kind: Shutdown}},

		{"update config does not record boot id", func() Observed {
			o := claimed()
			o.Linode.Status = LinodeOffline
			return o
		}, Action{Kind: ApplyVLAN, IPAM: "172.16.1.1/24"}},
		{"boot records boot id from an older cycle's value", func() Observed {
			o := withVLAN(claimed())
			o.Linode.Status = LinodeOffline
			o.Node.RecordedBootID = "boot-0"
			return o
		}, Action{Kind: Boot, RecordBootID: true}},

		{"ready in-progress node waits while another is taken down", func() Observed {
			o := claimed()
			o.Cluster.InProgress = []string{"n1", "n2"}
			o.Cluster.TakenDown = []string{"n2"}
			return o
		}, Action{Kind: Wait, Reason: "node taken down: n2", Blocked: BlockedClusterUnhealthy}},
		{"two in progress, higher name waits", func() Observed {
			o := claimed()
			o.Node.Name = "n2"
			o.Cluster.InProgress = []string{"n1", "n2"}
			return o
		}, Action{Kind: Wait, Reason: "node in progress: n1"}},
		{"two in progress, lowest name goes", func() Observed {
			o := claimed()
			o.Cluster.InProgress = []string{"n1", "n2"}
			return o
		}, Action{Kind: Shutdown}},
		{"not ready node ignores tie-break and taken-down nodes", func() Observed {
			o := claimed()
			o.Node.Name, o.Node.Ready = "n2", false
			o.Cluster.InProgress = []string{"n1", "n2"}
			o.Cluster.TakenDown = []string{"n1"}
			return o
		}, Action{Kind: Shutdown}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Decide(tt.obs(), policy); got != tt.want {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// A VLAN interface added outside the controller, for example in the Linode
// console. It is in the config but only live after a boot, which we can only
// prove for boots we issued.
func TestDecideConsoleEdits(t *testing.T) {
	exhausted := policy
	exhausted.CIDR = netip.MustParsePrefix("10.0.0.0/30")
	full := ips("10.0.0.1", "10.0.0.2")

	tests := []struct {
		name string
		obs  func() Observed
		pol  Policy
		want Action
	}{
		{"running, never claimed: cycle", func() Observed { return withVLAN(healthy()) },
			policy, Action{Kind: Claim, Reason: "will use 172.16.1.5/24"}},
		{"running, never claimed, usable ip: no allocation needed even if cidr is full", func() Observed {
			o := withVLAN(healthy())
			o.Cluster.UsedIPs = full
			return o
		}, exhausted, Action{Kind: Claim, Reason: "will use 172.16.1.5/24"}},
		{"running, never claimed, unusable ip, cidr full: blocked", func() Observed {
			o := withVLAN(healthy())
			o.Linode.VLANIPUsable = false
			o.Cluster.UsedIPs = full
			return o
		}, exhausted, Action{Kind: Wait, Reason: "no free address in CIDR", Blocked: BlockedCIDRExhausted}},
		{"edited while we drain it: keep draining", func() Observed {
			o := withVLAN(claimed())
			o.Node.EvictablePods = 2
			return o
		}, policy, Action{Kind: Drain, Reason: "2 pods left", StartDrain: true}},
		{"edited, user rebooted, never claimed: cycle", func() Observed {
			o := withVLAN(healthy())
			o.Node.BootID = "boot-2"
			return o
		}, policy, Action{Kind: Claim, Reason: "will use 172.16.1.5/24"}},
		{"left offline, never claimed: do not boot", func() Observed {
			o := withVLAN(healthy())
			o.Linode.Status = LinodeOffline
			return o
		}, policy, Action{Kind: Wait, Reason: "linode offline, not claimed by controller"}},
		{"unusable ip, claimed, offline: rewrite", func() Observed {
			o := withVLAN(claimed())
			o.Linode.VLANIPUsable = false
			o.Linode.Status = LinodeOffline
			return o
		}, policy, Action{Kind: ApplyVLAN, IPAM: "172.16.1.1/24"}},
		{"usable ip, claimed, offline: keep it and boot", func() Observed {
			o := withVLAN(claimed())
			o.Linode.Status = LinodeOffline
			return o
		}, policy, Action{Kind: Boot, RecordBootID: true}},
		{"edited after we issued boot, still on old boot: wait", func() Observed {
			o := bootIssued(withVLAN(claimed()))
			return o
		}, policy, Action{Kind: Wait, Reason: "node has not rebooted"}},
		{"rebooted after we issued boot: finalize", func() Observed {
			o := bootIssued(withVLAN(claimed()))
			o.Node.BootID = "boot-2"
			return o
		}, policy, Action{Kind: Finalize}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Decide(tt.obs(), tt.pol); got != tt.want {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// Shutdown is the point of no return, so a node that is already in progress
// (claimed earlier, or by the Python controller) is checked again before it is
// drained or shut down.
func TestDecideChecksBeforeShutdown(t *testing.T) {
	full := policy
	full.CIDR = netip.MustParsePrefix("10.0.0.0/30")
	used := ips("10.0.0.1", "10.0.0.2")

	cannotApply := Action{Kind: Wait, Reason: "cannot apply VLAN", Blocked: BlockedCannotApply}
	exhausted := Action{Kind: Wait, Reason: "no free address in CIDR", Blocked: BlockedCIDRExhausted}
	tests := []struct {
		name string
		obs  func() Observed
		pol  Policy
		want Action
	}{
		{"in progress, cannot apply: no shutdown", func() Observed {
			o := claimed()
			o.Linode.CanApply = false
			return o
		}, policy, cannotApply},
		{"in progress, cannot apply: no drain either", func() Observed {
			o := claimed()
			o.Linode.CanApply = false
			o.Node.EvictablePods = 3
			return o
		}, policy, cannotApply},
		{"in progress and NotReady, cannot apply: no shutdown", func() Observed {
			o := claimed()
			o.Linode.CanApply, o.Node.Ready = false, false
			return o
		}, policy, cannotApply},
		{"in progress, cidr exhausted since claim: no shutdown", func() Observed {
			o := claimed()
			o.Cluster.UsedIPs = used
			return o
		}, full, exhausted},
		{"in progress, vlan already usable, cidr full: shutdown needs no new address", func() Observed {
			o := withVLAN(claimed())
			o.Cluster.UsedIPs = used
			return o
		}, full, Action{Kind: Shutdown}},
		{"in progress, vlan already usable, cannot apply: no shutdown", func() Observed {
			o := withVLAN(claimed())
			o.Linode.CanApply = false
			return o
		}, policy, cannotApply},
		{"unclaimed, vlan already usable, cannot apply: no claim", func() Observed {
			o := withVLAN(healthy())
			o.Linode.CanApply = false
			return o
		}, policy, cannotApply},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Decide(tt.obs(), tt.pol); got != tt.want {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestDecideUnsupportedGeneration(t *testing.T) {
	want := func(gen Generation) Action {
		return Action{Kind: Wait, Reason: fmt.Sprintf("unsupported interface generation %q", gen), Blocked: BlockedUnsupportedGen}
	}
	for _, gen := range []Generation{"linode", "", "something_new"} {
		t.Run("unsupported "+string(gen), func(t *testing.T) {
			for name, o := range map[string]Observed{
				"unclaimed": healthy(),
				"claimed":   claimed(),
				"vlan":      withVLAN(healthy()),
			} {
				o.Linode.Generation = gen
				if got := Decide(o, policy); got != want(gen) {
					t.Errorf("%s: got %+v, want %+v", name, got, want(gen))
				}
			}
		})
	}
	t.Run("excluded and missing nodes are still skipped", func(t *testing.T) {
		o := healthy()
		o.Node.Excluded, o.Linode.Generation = true, "linode"
		if got := Decide(o, policy); got.Kind != Skip {
			t.Errorf("excluded: got %+v", got)
		}
		o = healthy()
		o.Linode = Linode{Generation: "linode"}
		if got := Decide(o, policy); got.Kind != Skip {
			t.Errorf("not found: got %+v", got)
		}
	})
}

func TestDecideInvalidCIDRIsNotReportedAsExhausted(t *testing.T) {
	o := claimed()
	o.Linode.Status = LinodeOffline
	got := Decide(o, Policy{})
	if got.Kind != Wait || got.Blocked != "" {
		t.Errorf("got %+v, want plain Wait", got)
	}
}

func TestVLANIPLabel(t *testing.T) {
	if got := VLANIPLabel(attached); got != "172.16.1.5_24" {
		t.Errorf("got %q", got)
	}
}
