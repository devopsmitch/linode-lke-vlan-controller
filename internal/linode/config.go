// Package linode adapts the Linode API to what the controller needs.
package linode

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/linode/linodego/v3"
)

// maxInterfaces is the API limit on a config profile's interfaces.
const maxInterfaces = 3

// SelectConfig picks the config profile to edit and boot, never by guessing.
// In order:
//  1. recorded, the ID this controller chose earlier, if it is non-zero
//  2. the only profile
//  3. the one profile with an active interface, which is the last booted
//
// Anything else is an error. The caller must boot the returned profile by ID,
// so the edit and the boot cannot land on different profiles.
func SelectConfig(cfgs []linodego.InstanceConfig, recorded int) (linodego.InstanceConfig, error) {
	if recorded != 0 {
		for _, c := range cfgs {
			if c.ID == recorded {
				return c, nil
			}
		}
		return linodego.InstanceConfig{}, fmt.Errorf("recorded config profile %d no longer exists", recorded)
	}
	switch len(cfgs) {
	case 0:
		return linodego.InstanceConfig{}, errors.New("linode has no config profile")
	case 1:
		return cfgs[0], nil
	}

	var booted []linodego.InstanceConfig
	for _, c := range cfgs {
		if slices.ContainsFunc(c.Interfaces, func(i linodego.InstanceConfigInterface) bool { return i.Active }) {
			booted = append(booted, c)
		}
	}
	if len(booted) != 1 {
		return linodego.InstanceConfig{}, fmt.Errorf("linode has %d config profiles and %d of them are active, cannot tell which one boots", len(cfgs), len(booted))
	}
	return booted[0], nil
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
	return buildVLANConfig(cfg, vlan, addr)
}

// Buildable reports whether the VLAN could be added to cfg, whatever the address.
func Buildable(cfg linodego.InstanceConfig, vlan string) error {
	_, err := buildVLANConfig(cfg, vlan, netip.MustParsePrefix("0.0.0.0/32"))
	return err
}

func buildVLANConfig(cfg linodego.InstanceConfig, vlan string, addr netip.Prefix) (linodego.InstanceConfigUpdateOptions, error) {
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
	// Standard LKE nodes report an empty list, which the API treats as an
	// implicit public eth0. Make it explicit so the VLAN lands on eth1.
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
