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
	Skip Kind = "skip"
	Done Kind = "done"
	Wait Kind = "wait"
	// Claim sets the status label, cordons, records the config profile ID and
	// clears the bootID and drain-start annotations. It is safe to repeat, and
	// clears the annotations before it sets the label so a crash cannot leave a
	// stale one on a claimed node.
	Claim     Kind = "claim"
	Drain     Kind = "drain" // evict remaining pods
	Shutdown  Kind = "shutdown"
	ApplyVLAN Kind = "apply-vlan"
	Boot      Kind = "boot" // always by the recorded config profile ID
	// Finalize sets vlan-ip and completed, uncordons our own cordon, and clears
	// the annotations last.
	Finalize Kind = "finalize"
	HandOff  Kind = "hand-off" // release lease and delete own pod
)

// Blocked reasons double as metric label values.
const (
	BlockedClusterUnhealthy = "cluster_unhealthy"
	BlockedCIDRExhausted    = "cidr_exhausted"
	BlockedNoAlternateNode  = "no_alternate_node"
	BlockedCannotApply      = "cannot_apply"
	BlockedBootIDUnknown    = "boot_id_unknown"
	BlockedUnsupportedGen   = "unsupported_interface_generation"
)

type Action struct {
	Kind    Kind
	Reason  string
	Blocked string // set on Wait when progress is stopped by a condition worth alerting on
	IPAM    string // ApplyVLAN: address with prefix length, e.g. 172.16.1.5/24

	// StartDrain on Drain: record the drain start time. The timeout counts from here.
	StartDrain bool

	// RecordBootID on Boot: patch the node's current bootID (the boot being
	// ended, since the Linode is offline) into the annotation before calling the
	// Linode API, and do not boot if that fails. An annotation on a running
	// Linode therefore proves a boot was issued.
	RecordBootID bool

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
	case l.Generation != GenerationLegacyConfig:
		a := wait("unsupported interface generation %q", l.Generation)
		a.Blocked = BlockedUnsupportedGen
		return a
	case l.Status != LinodeRunning && l.Status != LinodeOffline:
		return wait("linode %s", l.Status)
	case l.HasVLAN():
		return decideAttached(o, p)
	}
	return decideDetached(o, p)
}

// decideAttached handles a Linode whose config already has the VLAN. That does
// not mean the interface is live, because it only is after a boot. Finalize
// therefore needs proof that this controller shut the node down and it has since
// rebooted. Anything else (a console edit, a Linode left offline) gets a normal cycle.
func decideAttached(o Observed, p Policy) Action {
	n, l := o.Node, o.Linode
	switch {
	case n.Ready && n.Status == StatusCompleted && n.VLANIP == VLANIPLabel(l.VLANIPAM):
		if n.Unschedulable && n.CordonOwned { // a crash in Finalize can leave our cordon behind
			return Action{Kind: Finalize}
		}
		return Action{Kind: Done}
	case !n.InProgress():
		if l.Status == LinodeOffline {
			return wait("linode offline, not claimed by controller")
		}
		return decideClaim(o, p)
	case l.Status == LinodeOffline:
		if !l.VLANIPUsable {
			return updateConfig(o, p)
		}
		// Never block here: an unrecorded boot only costs one extra cycle,
		// while a blocked Boot leaves the Linode offline.
		return Action{Kind: Boot, RecordBootID: n.BootID != "" && n.BootID != n.RecordedBootID}
	case n.RecordedBootID == "":
		return decideShutdown(o, p)
	case !n.Ready:
		return wait("node not ready")
	case n.BootID == "" || n.BootID == n.RecordedBootID:
		// A stale Ready from before the reboot still reports the old boot ID.
		return wait("node has not rebooted")
	}
	return Action{Kind: Finalize}
}

func decideDetached(o Observed, p Policy) Action {
	n, l := o.Node, o.Linode
	switch {
	case n.InProgress() && l.Status == LinodeOffline:
		return updateConfig(o, p)
	case n.InProgress():
		return decideShutdown(o, p)
	case l.Status == LinodeOffline:
		return wait("linode offline, not claimed by controller")
	}
	return decideClaim(o, p)
}

// decideClaim handles a running node that is not in progress and needs a cycle.
func decideClaim(o Observed, p Policy) Action {
	n, c := o.Node, o.Cluster
	if other := others(c.InProgress, n.Name); len(other) > 0 {
		return wait("node in progress: %s", strings.Join(other, ", "))
	}
	if bad := others(c.Unhealthy, n.Name); len(bad) > 0 {
		a := wait("unhealthy nodes: %s", strings.Join(bad, ", "))
		a.Blocked = BlockedClusterUnhealthy
		return a
	}
	if !n.Ready {
		return wait("node not ready")
	}
	addr, blocked, ok := preflight(o, p)
	if !ok {
		return blocked
	}
	if n.HostsController && !c.AlternateReadyNode {
		return blockedNoAlternate()
	}
	return Action{Kind: Claim, Reason: "will use " + addr}
}

// preflight proves the node can finish before it is claimed, drained or shut
// down, and returns the address it would get. Shutdown is the point of no
// return, so it also runs for a node that is already in progress: the CIDR may
// have filled, or the profile may be unclear. A usable VLAN address already in
// the config needs no allocation.
func preflight(o Observed, p Policy) (addr string, blocked Action, ok bool) {
	if !o.Linode.CanApply {
		a := wait("cannot apply VLAN")
		a.Blocked = BlockedCannotApply
		return "", a, false
	}
	if o.Linode.HasVLAN() && o.Linode.VLANIPUsable {
		return o.Linode.VLANIPAM.String(), Action{}, true
	}
	return allocate(o, p)
}

func updateConfig(o Observed, p Policy) Action {
	addr, blocked, ok := allocate(o, p)
	if !ok {
		return blocked
	}
	return Action{Kind: ApplyVLAN, IPAM: addr}
}

// allocate picks the VLAN address for the node. When it can't, blocked
// explains why and the node must not be shut down.
func allocate(o Observed, p Policy) (addr string, blocked Action, ok bool) {
	if !o.Linode.CanApply {
		a := wait("cannot apply VLAN")
		a.Blocked = BlockedCannotApply
		return "", a, false
	}
	ip, err := ipam.Next(p.CIDR, o.Cluster.UsedIPs)
	if err != nil {
		a := wait("%v", err)
		if errors.Is(err, ipam.ErrExhausted) {
			a.Blocked = BlockedCIDRExhausted
		}
		return "", a, false
	}
	return fmt.Sprintf("%s/%d", ip, p.CIDR.Bits()), Action{}, true
}

// decideShutdown handles a claimed node whose Linode is running and has no VLAN.
func decideShutdown(o Observed, p Policy) Action {
	n, c := o.Node, o.Cluster
	if _, blocked, ok := preflight(o, p); !ok {
		return blocked
	}
	if n.HostsController && !c.AlternateReadyNode {
		return blockedNoAlternate()
	}

	var warning string
	// A NotReady node has nothing left to drain and removing it costs no capacity.
	if n.Ready {
		if !n.Unschedulable {
			// Evicted pods would land straight back on a schedulable node.
			return Action{Kind: Claim, Reason: "node not cordoned"}
		}
		if down := others(c.TakenDown, n.Name); len(down) > 0 {
			a := wait("node taken down: %s", strings.Join(down, ", "))
			a.Blocked = BlockedClusterUnhealthy
			return a
		}
		// Several nodes in progress: the lowest name goes first.
		if first := others(c.InProgress, n.Name); len(first) > 0 && first[0] < n.Name {
			return wait("node in progress: %s", first[0])
		}
		if bad := others(c.Unhealthy, n.Name); len(bad) > 0 {
			a := wait("unhealthy nodes: %s", strings.Join(bad, ", "))
			a.Blocked = BlockedClusterUnhealthy
			return a
		}
		if p.DrainEnabled && n.EvictablePods > 0 {
			reason := fmt.Sprintf("%d pods left", n.EvictablePods)
			switch {
			case n.DrainStarted.IsZero():
				return Action{Kind: Drain, Reason: reason, StartDrain: true}
			case o.Now.Sub(n.DrainStarted) < p.DrainTimeout:
				return Action{Kind: Drain, Reason: reason}
			}
			warning = "drain timed out with " + reason
		}
	}

	if n.HostsController {
		return Action{Kind: HandOff, Warning: warning}
	}
	// Checked before shutting down: Boot needs it and cannot run without it.
	if n.BootID == "" {
		return blockedBootID()
	}
	return Action{Kind: Shutdown, Warning: warning}
}

func wait(format string, args ...any) Action {
	return Action{Kind: Wait, Reason: fmt.Sprintf(format, args...)}
}

func blockedBootID() Action {
	a := wait("boot id unknown")
	a.Blocked = BlockedBootIDUnknown
	return a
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
