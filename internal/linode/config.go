// Package linode adapts the Linode API to what the controller needs.
package linode

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/linode/linodego/v3"
)

// maxInterfaces is the API limit on a config profile's interfaces.
const maxInterfaces = 3

// SelectConfig returns the node's only config profile. With none or several it
// is unclear which one a boot uses, so it refuses.
func SelectConfig(cfgs []linodego.InstanceConfig) (linodego.InstanceConfig, error) {
	switch len(cfgs) {
	case 1:
		return cfgs[0], nil
	case 0:
		return linodego.InstanceConfig{}, errors.New("linode has no config profile")
	}
	return linodego.InstanceConfig{}, fmt.Errorf("linode has %d config profiles, expected 1", len(cfgs))
}

// VLANAddress returns the address of the VLAN interface labelled vlan, or an
// invalid prefix if there is none or it has no usable ipam_address.
func VLANAddress(cfg linodego.InstanceConfig, vlan string) netip.Prefix {
	for _, i := range cfg.Interfaces {
		if isVLAN(i.Purpose, i.Label, vlan) {
			p, _ := netip.ParsePrefix(i.IPAMAddress)
			return p
		}
	}
	return netip.Prefix{}
}

// HasVLAN reports whether the config has an interface for the VLAN, with or
// without an address.
func HasVLAN(cfg linodego.InstanceConfig, vlan string) bool {
	for _, i := range cfg.Interfaces {
		if isVLAN(i.Purpose, i.Label, vlan) {
			return true
		}
	}
	return false
}

// BuildVLANConfig returns update options that add the VLAN interface with the
// given address and leave everything else in cfg as it is. It replaces any
// existing interface for the same VLAN. cfg is not modified.
//
// Starting from GetUpdateOptions keeps every field the API would otherwise
// reset. The API wants all interfaces redefined on update.
func BuildVLANConfig(cfg linodego.InstanceConfig, vlan string, addr netip.Prefix) (linodego.InstanceConfigUpdateOptions, error) {
	if !addr.IsValid() || !addr.Addr().Is4() {
		return linodego.InstanceConfigUpdateOptions{}, fmt.Errorf("invalid VLAN address %v", addr)
	}
	if len(cfg.Interfaces) == 0 {
		return linodego.InstanceConfigUpdateOptions{}, errors.New("config has no interfaces")
	}

	opts := cfg.GetUpdateOptions()
	var ifaces []linodego.InstanceConfigInterfaceCreateOptions
	var routed bool
	for i, cur := range cfg.Interfaces {
		if isVLAN(cur.Purpose, cur.Label, vlan) {
			continue
		}
		o := opts.Interfaces[i]
		switch cur.Purpose {
		case linodego.InterfacePurposePublic:
			routed = true
		case linodego.InterfacePurposeVPC:
			routed = true
			if o.IPv6 != nil {
				// Keeps the node's IPv6 routable. Unconfirmed against the API.
				t := true
				o.IPv6.IsPublic = &t
			}
		}
		ifaces = append(ifaces, o)
	}
	if !routed {
		ifaces = append([]linodego.InstanceConfigInterfaceCreateOptions{{Purpose: linodego.InterfacePurposePublic}}, ifaces...)
	}
	ifaces = append(ifaces, linodego.InstanceConfigInterfaceCreateOptions{
		Purpose:     linodego.InterfacePurposeVLAN,
		Label:       vlan,
		IPAMAddress: addr.String(),
	})

	if len(ifaces) > maxInterfaces {
		return linodego.InstanceConfigUpdateOptions{}, fmt.Errorf("config would have %d interfaces, the limit is %d", len(ifaces), maxInterfaces)
	}
	opts.Interfaces = ifaces
	return opts, nil
}

func isVLAN(purpose linodego.ConfigInterfacePurpose, label, vlan string) bool {
	return purpose == linodego.InterfacePurposeVLAN && label == vlan
}
