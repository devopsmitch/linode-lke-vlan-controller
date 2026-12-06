// Package plan decides the next step for a node. It is pure: no I/O, no clock.
package plan

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/ipam"
)

type Kind string

const (
	Skip         Kind = "skip"
	Done         Kind = "done"
	Wait         Kind = "wait"
	Claim        Kind = "claim" // label, cordon, record bootID and drain start
	Drain        Kind = "drain" // evict pods; record drain start if absent
	Shutdown     Kind = "shutdown"
	UpdateConfig Kind = "update-config"
	Boot         Kind = "boot"
	Finalize     Kind = "finalize"
	HandOff      Kind = "hand-off" // release lease and delete own pod
)

// Blocked reasons double as metric label values.
const (
	BlockedClusterUnhealthy = "cluster_unhealthy"
	BlockedCIDRExhausted    = "cidr_exhausted"
	BlockedNoAlternateNode  = "no_alternate_node"
)

type Action struct {
	Kind    Kind
	Reason  string
	Blocked string // set on Wait when progress is stopped by a condition worth alerting on
	IPAM    string // UpdateConfig: address with prefix length, e.g. 172.16.1.5/24

	Warning string // non-empty: emit a warning event
}

// Decide returns the single next action for the node.
func Decide(o Observed, p Policy) Action {
	n, l := o.Node, o.Linode
	switch {
	case n.Excluded:
		return Action{Kind: Skip, Reason: "excluded"}
	case !l.Found:
		return Action{Kind: Skip, Reason: "no linode found"}
	case l.Status != LinodeRunning && l.Status != LinodeOffline:
		return wait("linode %s", l.Status)
	case l.HasVLAN():
		return decideAttached(o)
	}
	return decideDetached(o, p)
}

func decideAttached(o Observed) Action {
	n, l := o.Node, o.Linode
	switch {
	case n.Ready && n.Status == StatusCompleted && n.VLANIP == VLANIPLabel(l.VLANIPAM):
		return Action{Kind: Done}
	case l.Status == LinodeOffline && n.InProgress():
		return Action{Kind: Boot}
	case l.Status == LinodeOffline:
		return wait("linode offline, not claimed by controller")
	case !n.Ready:
		return wait("node not ready")
	case n.RecordedBootID != "" && (n.BootID == "" || n.BootID == n.RecordedBootID):
		// A stale Ready from before the reboot still reports the old boot ID.
		return wait("node has not rebooted")
	}
	return Action{Kind: Finalize}
}

func decideDetached(o Observed, p Policy) Action {
	n, l, c := o.Node, o.Linode, o.Cluster

	if n.InProgress() {
		if l.Status == LinodeOffline {
			return updateConfig(o, p)
		}
		return decideShutdown(o, p)
	}
	if l.Status == LinodeOffline {
		return wait("linode offline, not claimed by controller")
	}

	if other := others(c.InProgress, n.Name); len(other) > 0 {
		return wait("node in progress: %s", strings.Join(other, ", "))
	}
	if bad := others(c.Unhealthy, n.Name); len(bad) > 0 {
		a := wait("unhealthy nodes: %s", strings.Join(bad, ", "))
		a.Blocked = BlockedClusterUnhealthy
		return a
	}
	if !n.Ready || n.BootID == "" {
		return wait("node not ready")
	}
	if n.HostsController && !c.AlternateReadyNode {
		return blockedNoAlternate()
	}
	return Action{Kind: Claim}
}

func updateConfig(o Observed, p Policy) Action {
	ip, err := ipam.Next(p.CIDR, o.Cluster.UsedIPs)
	if err != nil {
		a := wait("%v", err)
		if errors.Is(err, ipam.ErrExhausted) {
			a.Blocked = BlockedCIDRExhausted
		}
		return a
	}
	return Action{Kind: UpdateConfig, IPAM: fmt.Sprintf("%s/%d", ip, p.CIDR.Bits())}
}

// decideShutdown handles a claimed node whose Linode is running and has no VLAN.
func decideShutdown(o Observed, p Policy) Action {
	n, c := o.Node, o.Cluster
	if !n.Ready {
		return wait("node not ready")
	}
	if n.HostsController && !c.AlternateReadyNode {
		return blockedNoAlternate()
	}

	draining := p.DrainEnabled && n.EvictablePods > 0
	timedOut := draining && !n.DrainStarted.IsZero() && o.Now.Sub(n.DrainStarted) >= p.DrainTimeout
	if draining && !timedOut {
		return Action{Kind: Drain, Reason: fmt.Sprintf("%d pods left", n.EvictablePods)}
	}
	a := Action{Kind: Shutdown}
	if n.HostsController {
		a.Kind = HandOff
	}
	if timedOut {
		a.Warning = fmt.Sprintf("drain timed out with %d pods left", n.EvictablePods)
	}
	return a
}

func wait(format string, args ...any) Action {
	return Action{Kind: Wait, Reason: fmt.Sprintf(format, args...)}
}

func blockedNoAlternate() Action {
	a := wait("controller node has no Ready alternate")
	a.Blocked = BlockedNoAlternateNode
	return a
}

// others returns names without self, sorted.
func others(names []string, self string) []string {
	var out []string
	for _, n := range names {
		if n != self {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
