package linode

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/linode/linodego/v3"
)

// API is the part of linodego.Client the controller uses.
type API interface {
	InstanceAPI
	ListInstanceConfigs(ctx context.Context, linodeID int, opts *linodego.ListOptions) ([]linodego.InstanceConfig, error)
	GetInstanceConfig(ctx context.Context, linodeID int, configID int) (*linodego.InstanceConfig, error)
	UpdateInstanceConfig(ctx context.Context, linodeID int, configID int, opts linodego.InstanceConfigUpdateOptions) (*linodego.InstanceConfig, error)
	ShutdownInstance(ctx context.Context, id int) error
	BootInstance(ctx context.Context, linodeID int, opts linodego.InstanceBootOptions) error
	ListVLANs(ctx context.Context, opts *linodego.ListOptions) ([]linodego.VLAN, error)
}

var _ API = (*linodego.Client)(nil)

// maxRetries bounds linodego's retries of busy, rate limited and timed out
// requests. Its default is 1000. Callers also pass a context deadline.
const maxRetries = 5

// Client does the Linode API calls for one VLAN.
type Client struct {
	api  API
	vlan string
}

// New returns a Client that talks to the Linode API with token.
func New(token, vlan string) (*Client, error) {
	c, err := linodego.NewClient(nil)
	if err != nil {
		return nil, fmt.Errorf("create linode client: %w", err)
	}
	c.SetToken(token).SetRetries().SetRetryCount(maxRetries)
	return NewFromAPI(&c, vlan), nil
}

func NewFromAPI(api API, vlan string) *Client { return &Client{api: api, vlan: vlan} }

// Snapshot is what the controller needs to know about one node's Linode.
type Snapshot struct {
	ID         int
	Status     linodego.InstanceStatus
	Generation linodego.InterfaceGeneration

	// ConfigID is the config profile to edit and boot, 0 if none could be chosen.
	ConfigID int
	// VLAN is the address of our VLAN interface in that profile, invalid if it has none.
	VLAN netip.Prefix
	// ApplyErr is why the VLAN cannot be added, nil if it can.
	ApplyErr error
}

// Snapshot reads the Linode behind a node. recordedConfig is the profile ID
// recorded at Claim, or 0. It returns ErrNotFound or ErrMismatch from Resolve.
func (c *Client) Snapshot(ctx context.Context, nodeName, providerID string, recordedConfig int) (*Snapshot, error) {
	inst, err := resolve(ctx, c.api, nodeName, providerID)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{ID: inst.ID, Status: inst.Status, Generation: inst.InterfaceGeneration}
	if s.Generation != linodego.GenerationLegacyConfig {
		s.ApplyErr = fmt.Errorf("interface generation is %q", s.Generation)
		return s, nil
	}

	cfgs, err := c.api.ListInstanceConfigs(ctx, inst.ID, nil)
	if err != nil {
		return nil, fmt.Errorf("list configs of linode %d: %w", inst.ID, err)
	}
	cfg, err := SelectConfig(cfgs, recordedConfig)
	if err != nil {
		s.ApplyErr = err
		return s, nil
	}
	s.ConfigID = cfg.ID
	s.VLAN = VLANAddress(cfg, c.vlan)
	s.ApplyErr = Buildable(cfg, c.vlan)
	return s, nil
}

// UsedAddresses returns every address on the VLAN that is taken: those in the
// configs of all Linodes that are members of the VLAN, and of the extra Linodes
// given (cluster nodes that may be offline and so missing from the member
// list). If any call fails it returns an error and no addresses, because
// allocating from a partial list could hand out an address twice.
func (c *Client) UsedAddresses(ctx context.Context, extra []int) (map[netip.Addr]struct{}, error) {
	vlans, err := c.api.ListVLANs(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list vlans: %w", err)
	}
	ids := slices.Clone(extra)
	for _, v := range vlans {
		if v.Label == c.vlan {
			ids = append(ids, v.Linodes...)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)

	used := map[netip.Addr]struct{}{}
	for _, id := range ids {
		cfgs, err := c.api.ListInstanceConfigs(ctx, id, nil)
		if err != nil {
			return nil, fmt.Errorf("list configs of linode %d: %w", id, err)
		}
		for _, cfg := range cfgs {
			for _, i := range cfg.Interfaces {
				if !isVLAN(i.Purpose, i.Label, c.vlan) {
					continue
				}
				// Unparseable values can't clash. A bare address is kept: it is the safer reading.
				if p, err := netip.ParsePrefix(i.IPAMAddress); err == nil {
					used[p.Addr()] = struct{}{}
				} else if a, err := netip.ParseAddr(i.IPAMAddress); err == nil {
					used[a] = struct{}{}
				}
			}
		}
	}
	return used, nil
}

// ApplyVLAN adds the VLAN interface to the given config profile. It refuses
// unless the Linode is offline: the VPC interface on LKE Enterprise cannot be
// changed while running, and plan only asks for this after a shutdown.
func (c *Client) ApplyVLAN(ctx context.Context, linodeID, configID int, addr netip.Prefix) error {
	inst, err := c.api.GetInstance(ctx, linodeID)
	if err != nil {
		return fmt.Errorf("get linode %d: %w", linodeID, err)
	}
	if inst.Status != linodego.InstanceOffline {
		return fmt.Errorf("linode %d is %s, refusing to edit its config", linodeID, inst.Status)
	}
	if inst.InterfaceGeneration != linodego.GenerationLegacyConfig {
		return fmt.Errorf("linode %d interface generation is %q", linodeID, inst.InterfaceGeneration)
	}
	cfg, err := c.api.GetInstanceConfig(ctx, linodeID, configID)
	if err != nil {
		return fmt.Errorf("get config %d of linode %d: %w", configID, linodeID, err)
	}
	opts, err := BuildVLANConfig(*cfg, c.vlan, addr)
	if err != nil {
		return fmt.Errorf("build config %d of linode %d: %w", configID, linodeID, err)
	}
	got, err := c.api.UpdateInstanceConfig(ctx, linodeID, configID, opts)
	if err != nil {
		return fmt.Errorf("update config %d of linode %d: %w", configID, linodeID, err)
	}
	if have := VLANAddress(*got, c.vlan); have != addr {
		return fmt.Errorf("config %d of linode %d has VLAN address %v after update, want %v", configID, linodeID, have, addr)
	}
	return nil
}

func (c *Client) Shutdown(ctx context.Context, linodeID int) error {
	if err := c.api.ShutdownInstance(ctx, linodeID); err != nil {
		return fmt.Errorf("shut down linode %d: %w", linodeID, err)
	}
	return nil
}

// Boot boots the Linode into the given profile. It never lets the API choose.
func (c *Client) Boot(ctx context.Context, linodeID, configID int) error {
	if configID <= 0 {
		return errors.New("boot needs an explicit config profile ID")
	}
	if err := c.api.BootInstance(ctx, linodeID, linodego.InstanceBootOptions{ConfigID: &configID}); err != nil {
		return fmt.Errorf("boot linode %d: %w", linodeID, err)
	}
	return nil
}
