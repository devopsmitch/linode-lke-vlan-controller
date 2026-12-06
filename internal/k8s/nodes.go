package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

// Labels are kept from the Python controller so existing affinity rules and
// alerts keep working. Annotations are new.
const (
	LabelStatus = "lke-vlan-controller-status"
	LabelVLANIP = "vlan-ip"

	AnnCordonedBy   = "vlan-controller/cordoned-by"
	AnnBootID       = "vlan-controller/boot-id"
	AnnDrainStarted = "vlan-controller/drain-started"
	AnnConfigID     = "vlan-controller/config-id"
)

// Node is what the controller reads from a Kubernetes Node.
type Node struct {
	Name          string
	ProviderID    string
	Labels        map[string]string
	Ready         bool
	Unschedulable bool
	BootID        string // status.nodeInfo.bootID

	Status string // LabelStatus
	VLANIP string // LabelVLANIP

	CordonOwned    bool      // this controller set the cordon
	RecordedBootID string    // boot-id annotation
	ConfigID       int       // config-id annotation, 0 if absent or invalid
	DrainStarted   time.Time // drain-started annotation, zero if absent or invalid
}

// Nodes returns every node in the cluster, sorted by name.
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	list, err := c.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	out := make([]Node, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, fromAPI(&list.Items[i]))
	}
	slices.SortFunc(out, func(a, b Node) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func fromAPI(n *corev1.Node) Node {
	out := Node{
		Name:           n.Name,
		ProviderID:     n.Spec.ProviderID,
		Labels:         maps.Clone(n.Labels),
		Unschedulable:  n.Spec.Unschedulable,
		BootID:         n.Status.NodeInfo.BootID,
		Status:         n.Labels[LabelStatus],
		VLANIP:         n.Labels[LabelVLANIP],
		CordonOwned:    n.Annotations[AnnCordonedBy] != "",
		RecordedBootID: n.Annotations[AnnBootID],
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			out.Ready = c.Status == corev1.ConditionTrue
			break
		}
	}
	if id, err := strconv.Atoi(n.Annotations[AnnConfigID]); err == nil && id > 0 {
		out.ConfigID = id
	}
	// A missing or corrupt value only restarts the drain timer.
	if t, err := time.Parse(time.RFC3339, n.Annotations[AnnDrainStarted]); err == nil {
		out.DrainStarted = t
	}
	return out
}

// Claim marks the node as in progress, records the config profile that will be
// edited and booted, and clears leftovers from an earlier cycle. With cordon it
// also cordons the node and records that the cordon is ours. Without it the node
// is left as it is, so a cordon set by an operator is never taken over. It is one
// atomic patch and safe to repeat.
func (c *Client) Claim(ctx context.Context, node string, configID int, cordon bool) error {
	if configID <= 0 {
		return errors.New("claim needs a config profile ID")
	}
	if cordon && c.opts.Holder == "" {
		return errors.New("claim with cordon needs a holder")
	}
	ann := map[string]any{
		AnnConfigID:     strconv.Itoa(configID),
		AnnBootID:       nil,
		AnnDrainStarted: nil,
		AnnCordonedBy:   nil,
	}
	p := patch{labels: map[string]any{LabelStatus: plan.StatusPendingBoot}, annotations: ann}
	if cordon {
		ann[AnnCordonedBy] = c.opts.Holder
		p.unschedulable = ptr(true)
	}
	return c.patchNode(ctx, node, p)
}

// StartDrain records when draining began. The drain timeout counts from here.
func (c *Client) StartDrain(ctx context.Context, node string, now time.Time) error {
	return c.patchNode(ctx, node, patch{annotations: map[string]any{AnnDrainStarted: now.UTC().Format(time.RFC3339)}})
}

// RecordBootID stores the boot being ended. Call it just before booting.
func (c *Client) RecordBootID(ctx context.Context, node, bootID string) error {
	if bootID == "" {
		return errors.New("empty boot ID")
	}
	return c.patchNode(ctx, node, patch{annotations: map[string]any{AnnBootID: bootID}})
}

// Finalize marks the node done: vlan-ip and completed labels, annotations from
// the cycle cleared, and with uncordon the node made schedulable again. It is
// one atomic patch. config-id stays so the profile is still identifiable when
// the node has several.
func (c *Client) Finalize(ctx context.Context, node string, vlan netip.Prefix, uncordon bool) error {
	if !vlan.IsValid() {
		return errors.New("finalize needs the VLAN address")
	}
	p := patch{
		labels:      map[string]any{LabelVLANIP: plan.VLANIPLabel(vlan), LabelStatus: plan.StatusCompleted},
		annotations: map[string]any{AnnBootID: nil, AnnDrainStarted: nil},
	}
	if uncordon {
		p.annotations[AnnCordonedBy] = nil
		p.unschedulable = ptr(false)
	}
	return c.patchNode(ctx, node, p)
}

type patch struct {
	labels, annotations map[string]any // a nil value deletes the key
	unschedulable       *bool
}

func (c *Client) patchNode(ctx context.Context, name string, p patch) error {
	meta := map[string]any{}
	if len(p.labels) > 0 {
		meta["labels"] = p.labels
	}
	if len(p.annotations) > 0 {
		meta["annotations"] = p.annotations
	}
	body := map[string]any{}
	if len(meta) > 0 {
		body["metadata"] = meta
	}
	if p.unschedulable != nil {
		body["spec"] = map[string]any{"unschedulable": *p.unschedulable}
	}
	// A merge patch has no resourceVersion and so no conflicts. Only the leader writes.
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_, err = c.cs.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType, b, metav1.PatchOptions{FieldManager: fieldManager})
	if err != nil {
		return fmt.Errorf("patch node %s: %w", name, err)
	}
	return nil
}

func ptr[T any](v T) *T { return &v }
