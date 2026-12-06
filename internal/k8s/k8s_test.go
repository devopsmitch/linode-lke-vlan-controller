package k8s

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var (
	ctx = context.Background()
	now = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
)

func node(name string, mods ...func(*corev1.Node)) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{BootID: "boot-" + name},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	for _, m := range mods {
		m(n)
	}
	return n
}

func pod(ns, name, nodeName string, mods ...func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
		Spec:       corev1.PodSpec{NodeName: nodeName},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, m := range mods {
		m(p)
	}
	return p
}

func newClient(objs ...runtime.Object) (*Client, *fake.Clientset) {
	cs := fake.NewClientset(objs...)
	return New(cs, Options{Holder: "pod-1", PodNamespace: "kube-system", PodName: "controller-0"}), cs
}

func getNode(t *testing.T, cs *fake.Clientset, name string) *corev1.Node {
	t.Helper()
	n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNodes(t *testing.T) {
	c, _ := newClient(
		node("b", func(n *corev1.Node) {
			n.Spec.ProviderID, n.Spec.Unschedulable = "linode://7", true
			n.Labels = map[string]string{LabelStatus: "pending_boot", LabelVLANIP: "172.16.1.5_24", "x": "y"}
			n.Annotations = map[string]string{
				AnnCordonedBy: "pod-1", AnnBootID: "old", AnnConfigID: "42", AnnDrainStarted: "2025-01-01T11:59:00Z",
			}
		}),
		node("a", func(n *corev1.Node) {
			n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
		}),
		node("c", func(n *corev1.Node) { n.Status.Conditions = nil }),
		node("d", func(n *corev1.Node) {
			n.Annotations = map[string]string{AnnConfigID: "abc", AnnDrainStarted: "yesterday"}
		}),
		node("e", func(n *corev1.Node) { n.Annotations = map[string]string{AnnConfigID: "-5"} }),
	)
	got, err := c.Nodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[0].Name != "a" || got[1].Name != "b" {
		t.Fatalf("not sorted by name: %v", got)
	}
	a, b, cc, d, e := got[0], got[1], got[2], got[3], got[4]
	if a.Ready || cc.Ready {
		t.Error("NotReady and missing Ready condition must both be not ready")
	}
	if !b.Ready || !b.Unschedulable || !b.CordonOwned || b.ProviderID != "linode://7" || b.BootID != "boot-b" ||
		b.Status != "pending_boot" || b.VLANIP != "172.16.1.5_24" || b.RecordedBootID != "old" || b.ConfigID != 42 ||
		!b.DrainStarted.Equal(now.Add(-time.Minute)) || b.Labels["x"] != "y" {
		t.Errorf("node b = %+v", b)
	}
	if d.ConfigID != 0 || !d.DrainStarted.IsZero() || e.ConfigID != 0 {
		t.Errorf("bad annotation values must read as absent: %+v %+v", d, e)
	}
	if a.CordonOwned {
		t.Error("a node without the annotation is not ours")
	}
}

func TestNodesError(t *testing.T) {
	c, cs := newClient()
	cs.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
	if _, err := c.Nodes(ctx); err == nil {
		t.Error("expected an error")
	}
}

func TestClaim(t *testing.T) {
	stale := func(n *corev1.Node) {
		n.Labels = map[string]string{"keep": "me", LabelStatus: "completed"}
		n.Annotations = map[string]string{"keep": "me", AnnBootID: "old", AnnDrainStarted: "2024-01-01T00:00:00Z", AnnCordonedBy: "someone"}
	}
	t.Run("with cordon", func(t *testing.T) {
		c, cs := newClient(node("n1", stale))
		if err := c.Claim(ctx, "n1", 42, true); err != nil {
			t.Fatal(err)
		}
		n := getNode(t, cs, "n1")
		if n.Labels[LabelStatus] != "pending_boot" || n.Labels["keep"] != "me" || !n.Spec.Unschedulable {
			t.Errorf("labels %v unschedulable %v", n.Labels, n.Spec.Unschedulable)
		}
		if n.Annotations[AnnConfigID] != "42" || n.Annotations[AnnCordonedBy] != "pod-1" || n.Annotations["keep"] != "me" {
			t.Errorf("annotations %v", n.Annotations)
		}
		if _, ok := n.Annotations[AnnBootID]; ok {
			t.Error("stale boot ID not cleared")
		}
		if _, ok := n.Annotations[AnnDrainStarted]; ok {
			t.Error("stale drain start not cleared")
		}
	})
	t.Run("without cordon leaves an operator's cordon alone", func(t *testing.T) {
		c, cs := newClient(node("n1", stale, func(n *corev1.Node) { n.Spec.Unschedulable = true }))
		if err := c.Claim(ctx, "n1", 42, false); err != nil {
			t.Fatal(err)
		}
		n := getNode(t, cs, "n1")
		if !n.Spec.Unschedulable {
			t.Error("cordon changed")
		}
		if _, ok := n.Annotations[AnnCordonedBy]; ok {
			t.Error("a claim that did not cordon must not claim ownership of the cordon")
		}
	})
	t.Run("is one patch and can be repeated", func(t *testing.T) {
		c, cs := newClient(node("n1"))
		for range 2 {
			if err := c.Claim(ctx, "n1", 42, true); err != nil {
				t.Fatal(err)
			}
		}
		if n := countActions(cs, "patch", "nodes"); n != 2 {
			t.Errorf("%d patches for 2 claims", n)
		}
	})
	t.Run("refuses bad input before any request", func(t *testing.T) {
		c, cs := newClient(node("n1"))
		for _, id := range []int{0, -1} {
			if c.Claim(ctx, "n1", id, true) == nil {
				t.Errorf("config %d accepted", id)
			}
		}
		anon := New(cs, Options{})
		if anon.Claim(ctx, "n1", 42, true) == nil {
			t.Error("cordon without a holder accepted")
		}
		if len(cs.Actions()) != 0 {
			t.Errorf("requests were made: %v", cs.Actions())
		}
	})
	t.Run("unknown node", func(t *testing.T) {
		c, _ := newClient()
		err := c.Claim(ctx, "missing", 42, true)
		if !apierrors.IsNotFound(err) {
			t.Errorf("err = %v, want a NotFound that callers can still detect", err)
		}
	})
}

func TestDrainAndBootAnnotations(t *testing.T) {
	c, cs := newClient(node("n1"))
	if err := c.StartDrain(ctx, "n1", now); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordBootID(ctx, "n1", "boot-9"); err != nil {
		t.Fatal(err)
	}
	n := getNode(t, cs, "n1")
	if n.Annotations[AnnDrainStarted] != "2025-01-01T12:00:00Z" || n.Annotations[AnnBootID] != "boot-9" {
		t.Errorf("annotations %v", n.Annotations)
	}
	got, _ := c.Nodes(ctx)
	if !got[0].DrainStarted.Equal(now) || got[0].RecordedBootID != "boot-9" {
		t.Errorf("round trip: %+v", got[0])
	}
	if c.RecordBootID(ctx, "n1", "") == nil {
		t.Error("an empty boot ID must be refused")
	}
}

func TestFinalize(t *testing.T) {
	vlan := netip.MustParsePrefix("172.16.1.5/24")
	cycle := func(n *corev1.Node) {
		n.Spec.Unschedulable = true
		n.Labels = map[string]string{LabelStatus: "pending_boot", "keep": "me"}
		n.Annotations = map[string]string{AnnCordonedBy: "pod-1", AnnBootID: "b", AnnDrainStarted: "t", AnnConfigID: "42", "keep": "me"}
	}
	t.Run("uncordon", func(t *testing.T) {
		c, cs := newClient(node("n1", cycle))
		if err := c.Finalize(ctx, "n1", vlan, true); err != nil {
			t.Fatal(err)
		}
		n := getNode(t, cs, "n1")
		if n.Labels[LabelVLANIP] != "172.16.1.5_24" || n.Labels[LabelStatus] != "completed" || n.Labels["keep"] != "me" || n.Spec.Unschedulable {
			t.Errorf("labels %v unschedulable %v", n.Labels, n.Spec.Unschedulable)
		}
		for _, k := range []string{AnnCordonedBy, AnnBootID, AnnDrainStarted} {
			if _, ok := n.Annotations[k]; ok {
				t.Errorf("%s not cleared", k)
			}
		}
		if n.Annotations[AnnConfigID] != "42" || n.Annotations["keep"] != "me" {
			t.Errorf("annotations %v", n.Annotations)
		}
	})
	t.Run("without uncordon keeps the cordon and its owner", func(t *testing.T) {
		c, cs := newClient(node("n1", cycle, func(n *corev1.Node) { delete(n.Annotations, AnnCordonedBy) }))
		if err := c.Finalize(ctx, "n1", vlan, false); err != nil {
			t.Fatal(err)
		}
		if n := getNode(t, cs, "n1"); !n.Spec.Unschedulable {
			t.Error("operator's cordon removed")
		}
	})
	t.Run("invalid address", func(t *testing.T) {
		c, cs := newClient(node("n1"))
		if c.Finalize(ctx, "n1", netip.Prefix{}, true) == nil || len(cs.Actions()) != 0 {
			t.Error("accepted an invalid address")
		}
	})
}

func countActions(cs *fake.Clientset, verb, resource string) int {
	n := 0
	for _, a := range cs.Actions() {
		if a.Matches(verb, resource) {
			n++
		}
	}
	return n
}

// recordEvictions makes eviction requests return errs[podName] (nil for success).
func recordEvictions(cs *fake.Clientset, errs map[string]error) *[]*policyv1.Eviction {
	var got []*policyv1.Eviction
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ev := a.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		got = append(got, ev)
		return true, nil, errs[ev.Name]
	})
	return &got
}

func TestEvictablePods(t *testing.T) {
	deleting := func(p *corev1.Pod) { p.DeletionTimestamp = &metav1.Time{Time: now} }
	owned := func(kind string) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.OwnerReferences = []metav1.OwnerReference{{Kind: kind, Name: "x"}} }
	}
	c, _ := newClient(
		pod("a", "web", "n1"),
		pod("a", "web-2", "n1", owned("ReplicaSet")),
		pod("a", "terminating", "n1", deleting),
		pod("a", "pending", "n1", func(p *corev1.Pod) { p.Status.Phase = corev1.PodPending }),
		pod("kube-system", "ds", "n1", owned("DaemonSet")),
		pod("kube-system", "static", "n1", func(p *corev1.Pod) { p.Annotations = map[string]string{mirrorPodAnnotation: "x"} }),
		pod("a", "done", "n1", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }),
		pod("a", "failed", "n1", func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }),
		pod("kube-system", "controller-0", "n1"),
		pod("other", "controller-0", "n1"), // same name, different namespace: evictable
		pod("a", "elsewhere", "n2"),
	)
	got, err := c.EvictablePods(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	// web, web-2, terminating, pending, other/controller-0
	if got != 5 {
		t.Errorf("EvictablePods = %d, want 5", got)
	}
}

func TestPodsAreListedByNodeWithAFieldSelector(t *testing.T) {
	c, cs := newClient(pod("a", "web", "n1"), pod("a", "other", "n2"))
	var sel string
	cs.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sel = a.(k8stesting.ListAction).GetListRestrictions().Fields.String()
		return false, nil, nil
	})
	n, _ := c.EvictablePods(ctx, "n1")
	for _, want := range []string{"spec.nodeName=n1", "status.phase!=Succeeded", "status.phase!=Failed"} {
		if !strings.Contains(sel, want) {
			t.Errorf("selector %q lacks %q", sel, want)
		}
	}
	// The fake ignores selectors. A pod on another node must still not count.
	if n != 1 {
		t.Errorf("counted %d pods, want 1: pods on other nodes must be ignored even if the selector is dropped", n)
	}
}

func TestEvict(t *testing.T) {
	deleting := func(p *corev1.Pod) { p.DeletionTimestamp = &metav1.Time{Time: now} }
	pods := []runtime.Object{
		pod("a", "ok", "n1"),
		pod("a", "pdb", "n1"),
		pod("a", "gone", "n1"),
		pod("a", "replaced", "n1"),
		pod("a", "broken", "n1"),
		pod("a", "terminating", "n1", deleting),
		pod("kube-system", "controller-0", "n1"),
		pod("a", "elsewhere", "n2"),
	}
	t.Run("outcomes are counted and one failure does not stop the rest", func(t *testing.T) {
		c, cs := newClient(pods...)
		evs := recordEvictions(cs, map[string]error{
			"pdb":      apierrors.NewTooManyRequests("pdb", 5),
			"gone":     apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "gone"),
			"replaced": apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "replaced", errors.New("uid")),
			"broken":   apierrors.NewInternalError(errors.New("boom")),
		})
		res, err := c.Evict(ctx, "n1")
		if res != (EvictResult{Evicted: 1, Blocked: 1}) {
			t.Errorf("result = %+v", res)
		}
		if err == nil || !strings.Contains(err.Error(), "a/broken") || strings.Contains(err.Error(), "a/pdb") {
			t.Errorf("err = %v, want only the broken pod", err)
		}
		names := map[string]bool{}
		for _, e := range *evs {
			names[e.Namespace+"/"+e.Name] = true
		}
		for _, want := range []string{"a/ok", "a/pdb", "a/gone", "a/replaced", "a/broken"} {
			if !names[want] {
				t.Errorf("no eviction for %s", want)
			}
		}
		for _, not := range []string{"a/terminating", "kube-system/controller-0", "a/elsewhere"} {
			if names[not] {
				t.Errorf("evicted %s", not)
			}
		}
	})
	t.Run("each eviction is pinned to the pod's UID", func(t *testing.T) {
		c, cs := newClient(pods[0])
		evs := recordEvictions(cs, nil)
		if _, err := c.Evict(ctx, "n1"); err != nil {
			t.Fatal(err)
		}
		e := (*evs)[0]
		if e.DeleteOptions == nil || e.DeleteOptions.Preconditions == nil || e.DeleteOptions.Preconditions.UID == nil || *e.DeleteOptions.Preconditions.UID != "uid-ok" {
			t.Errorf("eviction = %+v", e)
		}
	})
	t.Run("list failure", func(t *testing.T) {
		c, cs := newClient(pods...)
		cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
		if _, err := c.Evict(ctx, "n1"); err == nil {
			t.Error("expected an error")
		}
		if _, err := c.EvictablePods(ctx, "n1"); err == nil {
			t.Error("expected an error")
		}
	})
	t.Run("stops when the context is cancelled", func(t *testing.T) {
		c, cs := newClient(pods...)
		evs := recordEvictions(cs, nil)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := c.Evict(cctx, "n1"); err == nil || len(*evs) != 0 {
			t.Errorf("err = %v, evictions = %d", err, len(*evs))
		}
	})
}

func TestDeleteFailedPods(t *testing.T) {
	failed := func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }
	c, cs := newClient(
		pod("a", "f1", "n1", failed),
		pod("a", "f2", "n1", failed),
		pod("a", "running", "n1"),
		pod("a", "other-node", "n2", failed),
	)
	var sel string
	var deleted []string
	cs.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sel = a.(k8stesting.ListAction).GetListRestrictions().Fields.String()
		return false, nil, nil
	})
	cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		d := a.(k8stesting.DeleteAction)
		pre := d.GetDeleteOptions().Preconditions
		if pre == nil || pre.UID == nil {
			t.Errorf("delete of %s has no UID precondition", d.GetName())
		}
		deleted = append(deleted, d.GetName())
		if d.GetName() == "f2" {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "f2")
		}
		return false, nil, nil
	})
	n, err := c.DeleteFailedPods(ctx, "n1")
	if err != nil || n != 1 {
		t.Errorf("deleted %d, err %v", n, err)
	}
	if !strings.Contains(sel, "status.phase=Failed") || !strings.Contains(sel, "spec.nodeName=n1") {
		t.Errorf("selector = %q", sel)
	}
	if len(deleted) != 2 {
		t.Errorf("deleted %v, want f1 and f2 only", deleted)
	}
	for _, name := range deleted {
		if name == "running" || name == "other-node" {
			t.Errorf("deleted %s", name)
		}
	}

	cs.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("boom"))
	})
	c2, cs2 := newClient(pod("a", "f1", "n1", failed))
	cs2.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("boom"))
	})
	if n, err := c2.DeleteFailedPods(ctx, "n1"); err == nil || n != 0 {
		t.Errorf("deleted %d, err %v", n, err)
	}
	cs2.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
	if _, err := c2.DeleteFailedPods(ctx, "n1"); err == nil {
		t.Error("list failure not reported")
	}
}

func TestPatchFailure(t *testing.T) {
	c, cs := newClient(node("n1"))
	cs.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
	if c.Claim(ctx, "n1", 1, true) == nil || c.StartDrain(ctx, "n1", now) == nil || c.RecordBootID(ctx, "n1", "b") == nil ||
		c.Finalize(ctx, "n1", netip.MustParsePrefix("10.0.0.1/24"), true) == nil {
		t.Error("API failures must be returned")
	}
}

func TestConnectWithoutAnyConfig(t *testing.T) {
	t.Setenv("KUBECONFIG", t.TempDir()+"/missing")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := Connect(); err == nil {
		t.Error("expected an error with no kubeconfig and no cluster")
	}
}

func TestDeleteOwnPod(t *testing.T) {
	c, cs := newClient(pod("kube-system", "controller-0", "n1"), pod("kube-system", "other", "n1"))
	if err := c.DeleteOwnPod(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().Pods("kube-system").Get(ctx, "controller-0", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("own pod still exists: %v", err)
	}
	if _, err := cs.CoreV1().Pods("kube-system").Get(ctx, "other", metav1.GetOptions{}); err != nil {
		t.Errorf("deleted the wrong pod: %v", err)
	}
	if err := c.DeleteOwnPod(ctx); err != nil {
		t.Errorf("already gone must not be an error: %v", err)
	}
	if New(cs, Options{}).DeleteOwnPod(ctx) == nil {
		t.Error("expected an error without a pod name")
	}
	cs.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("boom"))
	})
	if c.DeleteOwnPod(ctx) == nil {
		t.Error("API failure not returned")
	}
}
