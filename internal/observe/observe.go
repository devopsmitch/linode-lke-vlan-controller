// Package observe builds plan.Observed from the Kubernetes and Linode APIs.
// It only reads.
package observe

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"time"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/k8s"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/linode"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

// Kube and Linode are the reads observe needs. *k8s.Client and *linode.Client
// satisfy them; tests use fakes.
type Kube interface {
	Nodes(ctx context.Context) ([]k8s.Node, error)
	EvictablePods(ctx context.Context, node string) (int, error)
}

type Linode interface {
	Snapshot(ctx context.Context, nodeName, providerID string, recordedConfig int) (*linode.Snapshot, error)
	UsedAddresses(ctx context.Context, extra []int) (map[netip.Addr]struct{}, error)
}

var (
	_ Kube   = (*k8s.Client)(nil)
	_ Linode = (*linode.Client)(nil)
)

type Options struct {
	NodeSelector    map[string]string // a node must carry all of these labels to be a target
	ExcludeLabelKey string            // a node with a non-empty value for this label is excluded
	ExcludedIPs     []netip.Addr      // never allocated
	CIDR            netip.Prefix
	// ControllerNode is the node this controller's pod runs on (MY_NODE_NAME).
	ControllerNode string
}

// Target is one node's view, ready for plan.Decide.
type Target struct {
	Observed plan.Observed
	// LinodeID and ConfigID are what act needs to carry out the decision.
	LinodeID int
	ConfigID int
	// Err is why the Linode could not be read, nil if it was. A node with Err
	// is reported with Linode.Found false, so plan skips it.
	Err error
}

// Pass is one consistent read of the cluster.
type Pass struct {
	Targets []Target
}

// Observe reads every target node and the shared cluster state once. It fails
// as a whole if the node list or the used addresses cannot be read: deciding
// with a partial view could hand out an address twice or cycle a second node.
// A single node's Linode failing is reported on that node only.
func Observe(ctx context.Context, kube Kube, lin Linode, opts Options, now time.Time) (*Pass, error) {
	nodes, err := kube.Nodes(ctx)
	if err != nil {
		return nil, err
	}

	var targets []k8s.Node
	for _, n := range nodes {
		if matches(n.Labels, opts.NodeSelector) {
			targets = append(targets, n)
		}
	}

	snaps := make([]*linode.Snapshot, len(targets))
	errs := make([]error, len(targets))
	var ids []int
	for i, n := range targets {
		s, err := lin.Snapshot(ctx, n.Name, n.ProviderID, n.ConfigID)
		if err != nil {
			if !errors.Is(err, linode.ErrNotFound) && !errors.Is(err, linode.ErrMismatch) {
				// An API failure, not a missing Linode. Treating it as "no
				// Linode" would let plan skip a node that is mid-cycle.
				return nil, fmt.Errorf("linode for node %s: %w", n.Name, err)
			}
			errs[i] = err
			continue
		}
		snaps[i] = s
		ids = append(ids, s.ID)
	}

	used, err := lin.UsedAddresses(ctx, ids)
	if err != nil {
		return nil, err
	}

	cl := cluster(targets, snaps, opts, used)
	pass := &Pass{}
	for i, n := range targets {
		t := Target{Err: errs[i]}
		c := cl
		// Any schedulable Ready node can take the controller pod, target or not.
		c.AlternateReadyNode = alternate(nodes, n.Name)
		t.Observed = plan.Observed{Now: now, Cluster: c, Node: planNode(n, opts)}
		if s := snaps[i]; s != nil {
			t.LinodeID, t.ConfigID = s.ID, s.ConfigID
			t.Observed.Linode = planLinode(s, opts, snaps)
			// Only a claimed node's pods matter, and listing pods is the
			// costly read, so skip it for everyone else.
			if t.Observed.Node.InProgress() && !t.Observed.Node.Excluded {
				pods, err := kube.EvictablePods(ctx, n.Name)
				if err != nil {
					return nil, err
				}
				t.Observed.Node.EvictablePods = pods
			}
		}
		pass.Targets = append(pass.Targets, t)
	}
	return pass, nil
}

func planNode(n k8s.Node, opts Options) plan.Node {
	return plan.Node{
		Name:            n.Name,
		Excluded:        opts.ExcludeLabelKey != "" && n.Labels[opts.ExcludeLabelKey] != "",
		Ready:           n.Ready,
		Status:          n.Status,
		VLANIP:          n.VLANIP,
		BootID:          n.BootID,
		RecordedBootID:  n.RecordedBootID,
		DrainStarted:    n.DrainStarted,
		Unschedulable:   n.Unschedulable,
		CordonOwned:     n.CordonOwned,
		HostsController: opts.ControllerNode != "" && n.Name == opts.ControllerNode,
	}
}

func planLinode(s *linode.Snapshot, opts Options, all []*linode.Snapshot) plan.Linode {
	return plan.Linode{
		Found:        true,
		Status:       plan.LinodeStatus(s.Status),
		Generation:   plan.Generation(s.Generation),
		VLANIPAM:     s.VLAN,
		VLANIPUsable: usable(s, opts, all),
		CanApply:     s.ApplyErr == nil,
	}
}

// usable reports whether the node's existing VLAN address can be kept: inside
// the CIDR, not excluded, and not also held by another node's Linode.
func usable(s *linode.Snapshot, opts Options, all []*linode.Snapshot) bool {
	if !s.VLAN.IsValid() || s.VLAN.Bits() != opts.CIDR.Bits() || !opts.CIDR.Contains(s.VLAN.Addr()) {
		return false
	}
	for _, x := range opts.ExcludedIPs {
		if x == s.VLAN.Addr() {
			return false
		}
	}
	for _, o := range all {
		if o != nil && o.ID != s.ID && o.VLAN.IsValid() && o.VLAN.Addr() == s.VLAN.Addr() {
			return false
		}
	}
	return true
}

// cluster builds the view every target shares. Excluded nodes take no part:
// they are neither cycled nor counted as unhealthy.
func cluster(targets []k8s.Node, snaps []*linode.Snapshot, opts Options, used map[netip.Addr]struct{}) plan.Cluster {
	c := plan.Cluster{UsedIPs: maps.Clone(used)}
	if c.UsedIPs == nil {
		c.UsedIPs = map[netip.Addr]struct{}{}
	}
	for _, a := range opts.ExcludedIPs {
		c.UsedIPs[a] = struct{}{}
	}
	for i, n := range targets {
		if opts.ExcludeLabelKey != "" && n.Labels[opts.ExcludeLabelKey] != "" {
			continue
		}
		inProgress := n.Status == plan.StatusPendingBoot || n.Status == plan.StatusPendingReboot
		switch {
		case inProgress:
			c.InProgress = append(c.InProgress, n.Name)
			if takenDown(n, snaps[i]) {
				c.TakenDown = append(c.TakenDown, n.Name)
			}
		case !n.Ready || (n.Unschedulable && n.CordonOwned):
			// A cordon an operator set does not count: it is not our cycle
			// and does not take capacity the way a NotReady node does.
			c.Unhealthy = append(c.Unhealthy, n.Name)
		}
	}
	return c
}

// takenDown reports whether an in-progress node is physically down: its Linode
// is not running, or it was booted by us and has not yet come back.
func takenDown(n k8s.Node, s *linode.Snapshot) bool {
	if s == nil || s.Status != "running" {
		return true
	}
	if !n.Ready {
		return true
	}
	return n.RecordedBootID != "" && n.BootID == n.RecordedBootID
}

// alternate reports whether a schedulable Ready node other than self exists.
func alternate(nodes []k8s.Node, self string) bool {
	for _, n := range nodes {
		if n.Name != self && n.Ready && !n.Unschedulable {
			return true
		}
	}
	return false
}

func matches(labels, sel map[string]string) bool {
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return true
}
