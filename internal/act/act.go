// Package act carries out one plan.Action against the Kubernetes and Linode APIs.
package act

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"time"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/k8s"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/leader"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/linode"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/observe"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

// Kube and Linode are the calls act makes. *k8s.Client and *linode.Client
// satisfy them; tests use fakes.
type Kube interface {
	Claim(ctx context.Context, node string, configID int, cordon bool) error
	StartDrain(ctx context.Context, node string, now time.Time) error
	RecordBootID(ctx context.Context, node, bootID string) error
	Finalize(ctx context.Context, node string, vlan netip.Prefix, uncordon bool) error
	Evict(ctx context.Context, node string) (k8s.EvictResult, error)
	DeleteFailedPods(ctx context.Context, node string) (int, error)
	DeleteOwnPod(ctx context.Context) error
}

type Linode interface {
	UsedAddresses(ctx context.Context, extra []int) (map[netip.Addr]struct{}, error)
	ApplyVLAN(ctx context.Context, linodeID, configID int, addr netip.Prefix) error
	Shutdown(ctx context.Context, linodeID int) error
	Boot(ctx context.Context, linodeID, configID int) error
}

var (
	_ Kube   = (*k8s.Client)(nil)
	_ Linode = (*linode.Client)(nil)
)

// Checker reports whether a mutating call may go ahead. In production it is
// leader.Check; tests replace it.
type Checker func(context.Context) error

type Actor struct {
	Kube   Kube
	Linode Linode
	Check  Checker
	// Apply false is observe-only: every mutating action is logged, not done.
	Apply  bool
	Logger *slog.Logger
}

// ErrHandOff is returned once this controller's pod has been deleted. The
// caller must stop working and let the lease go.
var ErrHandOff = errors.New("handed off: own pod deleted")

// Do carries out a for target t. All targets of the pass are passed too, so
// ApplyVLAN can check the address it is about to write against every node.
//
// Every mutating call is preceded by Check, so a leader that may have lost its
// lease never writes. A call that fails leaves the node as it was observed, and
// the next pass decides again.
func (a *Actor) Do(ctx context.Context, t observe.Target, act plan.Action, pass []observe.Target) error {
	log := a.logger().With("node", t.Observed.Node.Name, "action", string(act.Kind))
	switch act.Kind {
	case plan.Skip, plan.Done, plan.Wait:
		return nil
	}
	if act.Warning != "" {
		log.Warn(act.Warning)
	}
	if !a.Apply {
		// Debug: the loop already logs each decision, once per change.
		log.Debug("observe only, not applied", "reason", act.Reason, "ipam", act.IPAM)
		return nil
	}

	n := t.Observed.Node
	switch act.Kind {
	case plan.Claim:
		if t.ConfigID <= 0 {
			return errors.New("claim needs the config profile ID")
		}
		// Cordon only a node that is schedulable: an operator's cordon stays theirs.
		return a.call(ctx, func() error { return a.Kube.Claim(ctx, n.Name, t.ConfigID, !n.Unschedulable) })

	case plan.Drain:
		if act.StartDrain {
			if err := a.call(ctx, func() error { return a.Kube.StartDrain(ctx, n.Name, t.Observed.Now) }); err != nil {
				return err
			}
		}
		var res k8s.EvictResult
		err := a.call(ctx, func() (err error) { res, err = a.Kube.Evict(ctx, n.Name); return err })
		log.Info("evicted", "evicted", res.Evicted, "blocked", res.Blocked)
		return err

	case plan.Shutdown:
		return a.call(ctx, func() error { return a.Linode.Shutdown(ctx, t.LinodeID) })

	case plan.ApplyVLAN:
		addr, err := netip.ParsePrefix(act.IPAM)
		if err != nil {
			return fmt.Errorf("plan gave an invalid address %q: %w", act.IPAM, err)
		}
		if err := a.addressStillFree(ctx, addr, t, pass); err != nil {
			return err
		}
		return a.call(ctx, func() error { return a.Linode.ApplyVLAN(ctx, t.LinodeID, t.ConfigID, addr) })

	case plan.Boot:
		// The boot ID is written first and the boot skipped if that fails:
		// without it, Finalize cannot tell the new boot from the old one.
		if act.RecordBootID {
			if err := a.call(ctx, func() error { return a.Kube.RecordBootID(ctx, n.Name, n.BootID) }); err != nil {
				return err
			}
		}
		return a.call(ctx, func() error { return a.Linode.Boot(ctx, t.LinodeID, t.ConfigID) })

	case plan.Finalize:
		// Best effort: failed pods left by the reboot do not block Finalize. A
		// refused check here also refuses the Finalize call below.
		if err := a.call(ctx, func() error {
			d, err := a.Kube.DeleteFailedPods(ctx, n.Name)
			if d > 0 {
				log.Info("deleted failed pods", "count", d)
			}
			return err
		}); err != nil {
			log.Warn("could not delete failed pods", "err", err)
		}
		vlan := t.Observed.Linode.VLANIPAM
		return a.call(ctx, func() error { return a.Kube.Finalize(ctx, n.Name, vlan, n.CordonOwned) })

	case plan.HandOff:
		if err := a.call(ctx, func() error { return a.Kube.DeleteOwnPod(ctx) }); err != nil {
			return err
		}
		return ErrHandOff
	}
	return fmt.Errorf("unknown action %q", act.Kind)
}

// call runs one mutating API call, only if this instance may still write.
func (a *Actor) call(ctx context.Context, f func() error) error {
	check := a.Check
	if check == nil {
		check = leader.Check
	}
	if err := check(ctx); err != nil {
		return err
	}
	return f()
}

// addressStillFree re-reads the used addresses just before ApplyVLAN. plan
// chose addr from the pass's view; if another writer took it since, writing it
// would give two nodes the same address.
func (a *Actor) addressStillFree(ctx context.Context, addr netip.Prefix, t observe.Target, pass []observe.Target) error {
	var ids []int
	for _, o := range pass {
		if o.LinodeID != 0 {
			ids = append(ids, o.LinodeID)
		}
	}
	used, err := a.Linode.UsedAddresses(ctx, ids)
	if err != nil {
		return fmt.Errorf("re-read used addresses: %w", err)
	}
	if _, taken := used[addr.Addr()]; taken {
		return fmt.Errorf("address %s was taken since this pass began", addr.Addr())
	}
	for _, o := range pass {
		if o.LinodeID != t.LinodeID && o.Observed.Linode.VLANIPAM.IsValid() && o.Observed.Linode.VLANIPAM.Addr() == addr.Addr() {
			return fmt.Errorf("address %s is on node %s", addr.Addr(), o.Observed.Node.Name)
		}
	}
	return nil
}

func (a *Actor) logger() *slog.Logger {
	if a.Logger != nil {
		return a.Logger
	}
	return slog.Default()
}
