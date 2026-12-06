package plan

import (
	"net/netip"
	"strings"
	"time"
)

// Values of the lke-vlan-controller-status node label.
const (
	StatusPendingBoot   = "pending_boot"
	StatusPendingReboot = "pending_reboot" // legacy, read only
	StatusCompleted     = "completed"
)

type Generation string

const GenerationLegacyConfig Generation = "legacy_config"

type LinodeStatus string

const (
	LinodeRunning LinodeStatus = "running"
	LinodeOffline LinodeStatus = "offline"
)

// Observed is everything Decide needs about one node. It holds no I/O handles.
type Observed struct {
	Now     time.Time
	Node    Node
	Linode  Linode
	Cluster Cluster
}

type Node struct {
	Name     string
	Excluded bool
	Ready    bool

	Status string // lke-vlan-controller-status label
	VLANIP string // vlan-ip label

	BootID         string // status.nodeInfo.bootID now
	RecordedBootID string // annotation written just before Boot, empty if none
	DrainStarted   time.Time

	Unschedulable bool
	CordonOwned   bool // the cordon was set by this controller (annotation)

	// EvictablePods excludes DaemonSet, mirror and finished pods. On the node
	// hosting this controller it also excludes the controller's own pod.
	EvictablePods   int
	HostsController bool
}

func (n Node) InProgress() bool {
	return n.Status == StatusPendingBoot || n.Status == StatusPendingReboot
}

type Linode struct {
	Found    bool
	Status   LinodeStatus
	VLANIPAM netip.Prefix // set only when the config has our VLAN with an ipam_address

	// VLANIPUsable is true when the config's VLAN address is inside the CIDR,
	// not excluded and not held by another node. Otherwise it is rewritten.
	VLANIPUsable bool

	// Generation is the Linode's interface_generation. Only config profile
	// interfaces are supported today. Leave empty if unknown.
	Generation Generation

	// CanApply is true when the VLAN can be added to the node's interfaces and
	// one config profile can be identified (linode.SelectConfig). A node is
	// never claimed while this is false. Claim records the chosen profile ID
	// while the Linode is still running, because `active` may not survive a
	// shutdown.
	CanApply bool
}

func (l Linode) HasVLAN() bool { return l.VLANIPAM.IsValid() }

type Cluster struct {
	InProgress []string // nodes with an in-progress status, may include this node
	Unhealthy  []string // target nodes not in progress that are NotReady or cordoned, may include this node
	UsedIPs    map[netip.Addr]struct{}

	// TakenDown lists in-progress nodes that are physically down: Linode not
	// running, or booted but still NotReady or still on the recorded bootID.
	// May include this node.
	TakenDown []string

	// AlternateReadyNode is true when a schedulable Ready node other than this one exists.
	AlternateReadyNode bool
}

type Policy struct {
	CIDR         netip.Prefix
	DrainEnabled bool
	DrainTimeout time.Duration
}

// VLANIPLabel formats p as the vlan-ip label value, e.g. 10.0.0.5_24.
func VLANIPLabel(p netip.Prefix) string {
	return strings.ReplaceAll(p.String(), "/", "_")
}
