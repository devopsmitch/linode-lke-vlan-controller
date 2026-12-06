package act

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/k8s"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/leader"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/observe"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

var (
	ctx   = context.Background()
	now   = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	boom  = errors.New("boom")
	quiet = slog.New(slog.NewTextHandler(io.Discard, nil))
)

// fakes records every call in order, so tests can check both what was called
// and that nothing ran after a failure.
type fakes struct {
	calls []string
	fail  map[string]error // by call name
	used  map[netip.Addr]struct{}
	evict k8s.EvictResult
	pods  int
}

func (f *fakes) rec(name string, args ...any) error {
	f.calls = append(f.calls, strings.TrimSpace(name+" "+fmt.Sprint(args...)))
	return f.fail[name]
}

func (f *fakes) Claim(_ context.Context, node string, cfg int, cordon bool) error {
	return f.rec("Claim", node, " ", cfg, " ", cordon)
}
func (f *fakes) StartDrain(_ context.Context, node string, t time.Time) error {
	return f.rec("StartDrain", node, " ", t.Format(time.RFC3339))
}
func (f *fakes) RecordBootID(_ context.Context, node, id string) error {
	return f.rec("RecordBootID", node, " ", id)
}
func (f *fakes) Finalize(_ context.Context, node string, v netip.Prefix, uncordon bool) error {
	return f.rec("Finalize", node, " ", v, " ", uncordon)
}
func (f *fakes) Evict(_ context.Context, node string) (k8s.EvictResult, error) {
	return f.evict, f.rec("Evict", node)
}
func (f *fakes) DeleteFailedPods(_ context.Context, node string) (int, error) {
	return f.pods, f.rec("DeleteFailedPods", node)
}
func (f *fakes) DeleteOwnPod(context.Context) error { return f.rec("DeleteOwnPod") }
func (f *fakes) UsedAddresses(_ context.Context, ids []int) (map[netip.Addr]struct{}, error) {
	return f.used, f.rec("UsedAddresses", ids)
}
func (f *fakes) ApplyVLAN(_ context.Context, id, cfg int, a netip.Prefix) error {
	return f.rec("ApplyVLAN", id, " ", cfg, " ", a)
}
func (f *fakes) Shutdown(_ context.Context, id int) error { return f.rec("Shutdown", id) }
func (f *fakes) Boot(_ context.Context, id, cfg int) error {
	return f.rec("Boot", id, " ", cfg)
}

// mutating is every call that changes something. UsedAddresses only reads.
var mutating = []string{"Claim", "StartDrain", "RecordBootID", "Finalize", "Evict", "DeleteFailedPods", "DeleteOwnPod", "ApplyVLAN", "Shutdown", "Boot"}

func allow(context.Context) error { return nil }

func actor(f *fakes) *Actor {
	return &Actor{Kube: f, Linode: f, Check: allow, Apply: true, Logger: quiet}
}

func tgt(mods ...func(*observe.Target)) observe.Target {
	t := observe.Target{LinodeID: 7, ConfigID: 70}
	t.Observed.Now = now
	t.Observed.Node = plan.Node{Name: "n1", BootID: "boot-1", Ready: true}
	for _, m := range mods {
		m(&t)
	}
	return t
}

func TestActions(t *testing.T) {
	vlan := netip.MustParsePrefix("172.16.1.5/24")
	tests := []struct {
		name  string
		t     observe.Target
		a     plan.Action
		calls []string
	}{
		{"claim cordons a schedulable node", tgt(), plan.Action{Kind: plan.Claim},
			[]string{"Claim n1 70 true"}},
		{"claim leaves an operator's cordon alone", tgt(func(t *observe.Target) { t.Observed.Node.Unschedulable = true }),
			plan.Action{Kind: plan.Claim}, []string{"Claim n1 70 false"}},
		{"drain", tgt(), plan.Action{Kind: plan.Drain}, []string{"Evict n1"}},
		{"drain records its start first", tgt(), plan.Action{Kind: plan.Drain, StartDrain: true},
			[]string{"StartDrain n1 2025-01-01T12:00:00Z", "Evict n1"}},
		{"shutdown", tgt(), plan.Action{Kind: plan.Shutdown}, []string{"Shutdown 7"}},
		{"apply vlan re-reads used addresses first", tgt(), plan.Action{Kind: plan.ApplyVLAN, IPAM: "172.16.1.5/24"},
			[]string{"UsedAddresses [7]", "ApplyVLAN 7 70 172.16.1.5/24"}},
		{"boot", tgt(), plan.Action{Kind: plan.Boot}, []string{"Boot 7 70"}},
		{"boot records the boot ID first", tgt(), plan.Action{Kind: plan.Boot, RecordBootID: true},
			[]string{"RecordBootID n1 boot-1", "Boot 7 70"}},
		{"finalize uncordons our cordon", tgt(func(t *observe.Target) {
			t.Observed.Node.CordonOwned = true
			t.Observed.Linode.VLANIPAM = vlan
		}), plan.Action{Kind: plan.Finalize},
			[]string{"DeleteFailedPods n1", "Finalize n1 172.16.1.5/24 true"}},
		{"finalize keeps an operator's cordon", tgt(func(t *observe.Target) { t.Observed.Linode.VLANIPAM = vlan }),
			plan.Action{Kind: plan.Finalize}, []string{"DeleteFailedPods n1", "Finalize n1 172.16.1.5/24 false"}},
		{"skip", tgt(), plan.Action{Kind: plan.Skip}, nil},
		{"done", tgt(), plan.Action{Kind: plan.Done}, nil},
		{"wait", tgt(), plan.Action{Kind: plan.Wait, Reason: "x"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakes{}
			if err := actor(f).Do(ctx, tt.t, tt.a, []observe.Target{tt.t}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.calls, tt.calls) {
				t.Errorf("calls = %q\nwant    %q", f.calls, tt.calls)
			}
		})
	}
}

func TestHandOff(t *testing.T) {
	f := &fakes{}
	err := actor(f).Do(ctx, tgt(), plan.Action{Kind: plan.HandOff}, nil)
	if !errors.Is(err, ErrHandOff) || !slices.Equal(f.calls, []string{"DeleteOwnPod"}) {
		t.Errorf("err %v, calls %q", err, f.calls)
	}
	f = &fakes{fail: map[string]error{"DeleteOwnPod": boom}}
	if err := actor(f).Do(ctx, tgt(), plan.Action{Kind: plan.HandOff}, nil); !errors.Is(err, boom) || errors.Is(err, ErrHandOff) {
		t.Errorf("a failed delete must not report a hand-off: %v", err)
	}
}

// Every action that writes. A refused Check must stop all of them before any call.
var writing = []plan.Action{
	{Kind: plan.Claim},
	{Kind: plan.Drain, StartDrain: true},
	{Kind: plan.Shutdown},
	{Kind: plan.ApplyVLAN, IPAM: "172.16.1.5/24"},
	{Kind: plan.Boot, RecordBootID: true},
	{Kind: plan.Finalize},
	{Kind: plan.HandOff},
}

func TestRefusedCheckBlocksEveryWrite(t *testing.T) {
	for _, a := range writing {
		t.Run(string(a.Kind), func(t *testing.T) {
			f := &fakes{}
			ac := actor(f)
			ac.Check = func(context.Context) error { return leader.ErrNotLeader }
			target := tgt(func(t *observe.Target) { t.Observed.Linode.VLANIPAM = netip.MustParsePrefix("172.16.1.5/24") })
			err := ac.Do(ctx, target, a, []observe.Target{target})
			if !errors.Is(err, leader.ErrNotLeader) {
				t.Errorf("err = %v, want ErrNotLeader", err)
			}
			for _, c := range f.calls {
				for _, m := range mutating {
					if strings.HasPrefix(c, m+" ") || c == m {
						t.Errorf("mutating call %q made with a refused Check", c)
					}
				}
			}
		})
	}
}

// The lease can be lost between the two calls of a two-step action. The second
// call must then not happen.
func TestCheckBeforeEachCallNotJustTheFirst(t *testing.T) {
	for _, a := range []plan.Action{{Kind: plan.Drain, StartDrain: true}, {Kind: plan.Boot, RecordBootID: true}, {Kind: plan.Finalize}} {
		t.Run(string(a.Kind), func(t *testing.T) {
			f := &fakes{}
			ac := actor(f)
			n := 0
			ac.Check = func(context.Context) error {
				if n++; n > 1 {
					return leader.ErrNotLeader
				}
				return nil
			}
			err := ac.Do(ctx, tgt(func(t *observe.Target) { t.Observed.Linode.VLANIPAM = netip.MustParsePrefix("172.16.1.5/24") }), a, nil)
			if !errors.Is(err, leader.ErrNotLeader) {
				t.Errorf("err = %v, want ErrNotLeader", err)
			}
			if len(f.calls) != 1 {
				t.Errorf("calls = %q, want only the first", f.calls)
			}
		})
	}
}

// The default checker is leader.Check, which refuses outside a leader term.
func TestDefaultCheckIsLeaderCheck(t *testing.T) {
	f := &fakes{}
	ac := actor(f)
	ac.Check = nil
	if err := ac.Do(ctx, tgt(), plan.Action{Kind: plan.Shutdown}, nil); !errors.Is(err, leader.ErrNotLeader) {
		t.Errorf("err = %v, want ErrNotLeader from leader.Check", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %q made outside a leader term", f.calls)
	}
}

func TestObserveOnly(t *testing.T) {
	for _, a := range writing {
		t.Run(string(a.Kind), func(t *testing.T) {
			f := &fakes{}
			ac := actor(f)
			ac.Apply = false
			if err := ac.Do(ctx, tgt(), a, nil); err != nil {
				t.Errorf("err = %v", err)
			}
			if len(f.calls) != 0 {
				t.Errorf("calls %q made in observe-only mode", f.calls)
			}
		})
	}
}

func TestFailureStopsTheAction(t *testing.T) {
	vlan := func(t *observe.Target) { t.Observed.Linode.VLANIPAM = netip.MustParsePrefix("172.16.1.5/24") }
	tests := []struct {
		name  string
		a     plan.Action
		fail  string
		calls []string
	}{
		{"claim", plan.Action{Kind: plan.Claim}, "Claim", []string{"Claim n1 70 true"}},
		{"drain start not recorded: no eviction", plan.Action{Kind: plan.Drain, StartDrain: true}, "StartDrain",
			[]string{"StartDrain n1 2025-01-01T12:00:00Z"}},
		{"evict", plan.Action{Kind: plan.Drain}, "Evict", []string{"Evict n1"}},
		{"shutdown", plan.Action{Kind: plan.Shutdown}, "Shutdown", []string{"Shutdown 7"}},
		{"used addresses unreadable: no write", plan.Action{Kind: plan.ApplyVLAN, IPAM: "172.16.1.5/24"}, "UsedAddresses",
			[]string{"UsedAddresses [7]"}},
		{"apply", plan.Action{Kind: plan.ApplyVLAN, IPAM: "172.16.1.5/24"}, "ApplyVLAN",
			[]string{"UsedAddresses [7]", "ApplyVLAN 7 70 172.16.1.5/24"}},
		{"boot ID not recorded: no boot", plan.Action{Kind: plan.Boot, RecordBootID: true}, "RecordBootID",
			[]string{"RecordBootID n1 boot-1"}},
		{"boot", plan.Action{Kind: plan.Boot}, "Boot", []string{"Boot 7 70"}},
		{"finalize", plan.Action{Kind: plan.Finalize}, "Finalize", []string{"DeleteFailedPods n1", "Finalize n1 172.16.1.5/24 false"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakes{fail: map[string]error{tt.fail: boom}}
			target := tgt(vlan)
			err := actor(f).Do(ctx, target, tt.a, []observe.Target{target})
			if !errors.Is(err, boom) {
				t.Errorf("err = %v, want the failure", err)
			}
			if !slices.Equal(f.calls, tt.calls) {
				t.Errorf("calls = %q\nwant    %q", f.calls, tt.calls)
			}
		})
	}
}

// Failed pods left by a reboot are cleanup: failing to delete them must not
// stop the node being finalized.
func TestFinalizeDespiteFailedPodCleanup(t *testing.T) {
	f := &fakes{fail: map[string]error{"DeleteFailedPods": boom}}
	target := tgt(func(t *observe.Target) { t.Observed.Linode.VLANIPAM = netip.MustParsePrefix("172.16.1.5/24") })
	if err := actor(f).Do(ctx, target, plan.Action{Kind: plan.Finalize}, nil); err != nil {
		t.Fatalf("err = %v", err)
	}
	if !slices.Contains(f.calls, "Finalize n1 172.16.1.5/24 false") {
		t.Errorf("calls = %q, Finalize missing", f.calls)
	}
}

func TestApplyRefusesAnAddressTakenSincePassBegan(t *testing.T) {
	addr := "172.16.1.5/24"
	t.Run("now in the used list", func(t *testing.T) {
		f := &fakes{used: map[netip.Addr]struct{}{netip.MustParseAddr("172.16.1.5"): {}}}
		err := actor(f).Do(ctx, tgt(), plan.Action{Kind: plan.ApplyVLAN, IPAM: addr}, []observe.Target{tgt()})
		if err == nil || slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "ApplyVLAN") }) {
			t.Errorf("err %v, calls %q", err, f.calls)
		}
	})
	t.Run("on another node in this pass", func(t *testing.T) {
		f := &fakes{}
		other := tgt(func(t *observe.Target) {
			t.LinodeID, t.Observed.Node.Name = 8, "n2"
			t.Observed.Linode.VLANIPAM = netip.MustParsePrefix(addr)
		})
		err := actor(f).Do(ctx, tgt(), plan.Action{Kind: plan.ApplyVLAN, IPAM: addr}, []observe.Target{tgt(), other})
		if err == nil || !strings.Contains(err.Error(), "n2") {
			t.Errorf("err = %v, want it to name n2", err)
		}
		if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "ApplyVLAN") }) {
			t.Error("wrote an address another node holds")
		}
	})
	t.Run("the node's own current address is fine", func(t *testing.T) {
		f := &fakes{}
		self := tgt(func(t *observe.Target) { t.Observed.Linode.VLANIPAM = netip.MustParsePrefix(addr) })
		if err := actor(f).Do(ctx, self, plan.Action{Kind: plan.ApplyVLAN, IPAM: addr}, []observe.Target{self}); err != nil {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("every Linode in the pass is re-read", func(t *testing.T) {
		f := &fakes{}
		other := tgt(func(t *observe.Target) { t.LinodeID, t.Observed.Node.Name = 8, "n2" })
		none := tgt(func(t *observe.Target) { t.LinodeID, t.Observed.Node.Name = 0, "n3" })
		if err := actor(f).Do(ctx, tgt(), plan.Action{Kind: plan.ApplyVLAN, IPAM: addr}, []observe.Target{tgt(), other, none}); err != nil {
			t.Fatal(err)
		}
		if f.calls[0] != "UsedAddresses [7 8]" {
			t.Errorf("re-read %q, want Linodes 7 and 8 (n3 has none)", f.calls[0])
		}
	})
}

func TestBadInput(t *testing.T) {
	f := &fakes{}
	if actor(f).Do(ctx, tgt(), plan.Action{Kind: plan.ApplyVLAN, IPAM: "nonsense"}, nil) == nil {
		t.Error("invalid address accepted")
	}
	if actor(f).Do(ctx, tgt(func(t *observe.Target) { t.ConfigID = 0 }), plan.Action{Kind: plan.Claim}, nil) == nil {
		t.Error("claim without a config profile accepted")
	}
	if actor(f).Do(ctx, tgt(), plan.Action{Kind: "nope"}, nil) == nil {
		t.Error("unknown action accepted")
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %q made for bad input", f.calls)
	}
}

func TestDefaultLogger(t *testing.T) {
	ac := &Actor{Kube: &fakes{}, Linode: &fakes{}, Check: allow}
	if err := ac.Do(ctx, tgt(), plan.Action{Kind: plan.Wait, Warning: "w"}, nil); err != nil {
		t.Error(err)
	}
	if ac.Do(ctx, tgt(), plan.Action{Kind: plan.Shutdown, Warning: "drain timed out"}, nil) != nil {
		t.Error("a warning must not stop the action")
	}
}
