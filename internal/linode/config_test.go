package linode

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/linode/linodego/v3"
)

const vlan = "private"

var addr = netip.MustParsePrefix("172.16.1.5/24")

func ptr[T any](v T) *T { return &v }

func public() linodego.InstanceConfigInterface {
	return linodego.InstanceConfigInterface{ID: 11, Purpose: linodego.InterfacePurposePublic, Primary: true, Active: true}
}

func vpc(ipv6 bool) linodego.InstanceConfigInterface {
	i := linodego.InstanceConfigInterface{
		ID: 12, Purpose: linodego.InterfacePurposeVPC, Active: true, VPCID: ptr(7), SubnetID: ptr(9),
		IPv4: &linodego.VPCIPv4{VPC: "10.0.0.4", NAT1To1: ptr("any")},
	}
	if ipv6 {
		i.IPv6 = &linodego.InstanceConfigInterfaceIPv6{
			SLAAC:    []linodego.InstanceConfigInterfaceIPv6SLAAC{{Range: "2600:db8::/64", Address: "2600:db8::1"}},
			Ranges:   []linodego.InstanceConfigInterfaceIPv6Range{{Range: "2600:db8:1::/64"}},
			IsPublic: ptr(false),
		}
	}
	return i
}

func vlanIface(label, ipam string) linodego.InstanceConfigInterface {
	return linodego.InstanceConfigInterface{ID: 13, Purpose: linodego.InterfacePurposeVLAN, Label: label, IPAMAddress: ipam, Active: true}
}

func config(ifaces ...linodego.InstanceConfigInterface) linodego.InstanceConfig {
	return linodego.InstanceConfig{
		ID: 42, Label: "My Config", Comments: "managed by lke", MemoryLimit: 2048,
		Kernel: "linode/grub2", RootDevice: "/dev/sda", RunLevel: "default", VirtMode: "paravirt", InitRD: ptr(5),
		Devices:    &linodego.InstanceConfigDeviceMap{SDA: &linodego.InstanceConfigDevice{DiskID: 100}, SDB: &linodego.InstanceConfigDevice{DiskID: 101}},
		Helpers:    &linodego.InstanceConfigHelpers{Distro: true, Network: true, ModulesDep: true},
		Interfaces: ifaces,
	}
}

func build(t *testing.T, cfg linodego.InstanceConfig) linodego.InstanceConfigUpdateOptions {
	t.Helper()
	opts, err := BuildVLANConfig(cfg, vlan, addr)
	if err != nil {
		t.Fatal(err)
	}
	return opts
}

func purposes(opts linodego.InstanceConfigUpdateOptions) []string {
	var out []string
	for _, i := range opts.Interfaces {
		out = append(out, string(i.Purpose)+":"+i.Label)
	}
	return out
}

func TestBuildVLANConfigKeepsEverythingElse(t *testing.T) {
	cfg := config(public())
	got := build(t, cfg)

	want := cfg.GetUpdateOptions()
	got.Interfaces, want.Interfaces = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("non-interface fields changed:\n got %+v\nwant %+v", got, want)
	}
	if got.Comments != "managed by lke" || got.MemoryLimit != 2048 || got.InitRD == nil || *got.InitRD != 5 {
		t.Errorf("always-sent fields lost: %+v", got)
	}
}

func TestBuildVLANConfigInterfaces(t *testing.T) {
	tests := []struct {
		name string
		in   []linodego.InstanceConfigInterface
		want []string
	}{
		{"public: vlan appended", []linodego.InstanceConfigInterface{public()},
			[]string{"public:", "vlan:private"}},
		{"vpc: no public injected", []linodego.InstanceConfigInterface{vpc(false)},
			[]string{"vpc:", "vlan:private"}},
		{"vpc with ipv6: no public injected", []linodego.InstanceConfigInterface{vpc(true)},
			[]string{"vpc:", "vlan:private"}},
		{"public and vpc: order kept", []linodego.InstanceConfigInterface{vpc(false), public()},
			[]string{"vpc:", "public:", "vlan:private"}},
		{"neither: public injected first", []linodego.InstanceConfigInterface{vlanIface("other", "10.9.0.2/24")},
			[]string{"public:", "vlan:other", "vlan:private"}},
		{"existing vlan replaced, not duplicated", []linodego.InstanceConfigInterface{public(), vlanIface(vlan, "172.16.1.99/24")},
			[]string{"public:", "vlan:private"}},
		{"existing vlan without address replaced", []linodego.InstanceConfigInterface{public(), vlanIface(vlan, "")},
			[]string{"public:", "vlan:private"}},
		{"other vlan kept", []linodego.InstanceConfigInterface{public(), vlanIface("other", "10.9.0.2/24")},
			[]string{"public:", "vlan:other", "vlan:private"}},
		{"vlan in the middle is replaced and ends last", []linodego.InstanceConfigInterface{vlanIface(vlan, "172.16.1.99/24"), public()},
			[]string{"public:", "vlan:private"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := purposes(build(t, config(tt.in...))); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildVLANConfigVLANInterface(t *testing.T) {
	opts := build(t, config(public()))
	v := opts.Interfaces[len(opts.Interfaces)-1]
	if v.Purpose != linodego.InterfacePurposeVLAN || v.Label != vlan || v.IPAMAddress != "172.16.1.5/24" || v.Primary {
		t.Errorf("vlan interface = %+v", v)
	}
}

func TestBuildVLANConfigVPCIPv6(t *testing.T) {
	cfg := config(vpc(true))
	opts := build(t, cfg)
	got := opts.Interfaces[0]
	if got.IPv6 == nil || got.IPv6.IsPublic == nil || !*got.IPv6.IsPublic {
		t.Fatalf("is_public not set: %+v", got.IPv6)
	}
	if len(got.IPv6.SLAAC) != 1 || len(got.IPv6.Ranges) != 1 {
		t.Errorf("ipv6 slaac/ranges lost: %+v", got.IPv6)
	}
	if got.SubnetID == nil || *got.SubnetID != 9 || got.IPv4 == nil || got.IPv4.VPC != "10.0.0.4" || got.IPv4.NAT1To1 == nil || *got.IPv4.NAT1To1 != "any" {
		t.Errorf("vpc fields lost: %+v", got)
	}
	if *cfg.Interfaces[0].IPv6.IsPublic {
		t.Error("input config was modified")
	}
}

func TestBuildVLANConfigVPCWithoutIPv6(t *testing.T) {
	got := build(t, config(vpc(false))).Interfaces[0]
	if got.IPv6 != nil {
		t.Errorf("ipv6 block invented: %+v", got.IPv6)
	}
}

func TestBuildVLANConfigKeepsPrimary(t *testing.T) {
	got := build(t, config(public())).Interfaces[0]
	if !got.Primary {
		t.Error("primary dropped from public interface")
	}
}

func TestBuildVLANConfigPayload(t *testing.T) {
	b, err := json.Marshal(build(t, config(public(), vpc(true))))
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	for _, banned := range []string{`"id"`, `"active"`, `"vpc_id"`} {
		if strings.Contains(body, banned) {
			t.Errorf("payload has read-only field %s: %s", banned, body)
		}
	}
	for _, want := range []string{`"comments":"managed by lke"`, `"memory_limit":2048`, `"ipam_address":"172.16.1.5/24"`, `"is_public":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("payload missing %s: %s", want, body)
		}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, i := range m["interfaces"].([]any) {
		if i.(map[string]any)["purpose"] == "public" {
			if v, ok := i.(map[string]any)["ipam_address"]; ok {
				t.Errorf("public interface sends ipam_address %v", v)
			}
		}
	}
}

func TestBuildVLANConfigDoesNotModifyInput(t *testing.T) {
	cfg := config(public(), vlanIface(vlan, "172.16.1.99/24"))
	before, _ := json.Marshal(cfg)
	build(t, cfg)
	if after, _ := json.Marshal(cfg); string(after) != string(before) {
		t.Errorf("input changed:\n%s\n%s", before, after)
	}
}

func TestBuildVLANConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		cfg  linodego.InstanceConfig
		addr netip.Prefix
		want string
	}{
		{"no interfaces", config(), addr, "no interfaces"},
		{"nil interfaces", linodego.InstanceConfig{}, addr, "no interfaces"},
		{"zero address", config(public()), netip.Prefix{}, "invalid VLAN address"},
		{"ipv6 address", config(public()), netip.MustParsePrefix("fd00::1/64"), "invalid VLAN address"},
		{"too many interfaces", config(public(), vpc(false), vlanIface("other", "10.9.0.2/24")), addr, "limit is 3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := BuildVLANConfig(tt.cfg, vlan, tt.addr)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestSelectConfig(t *testing.T) {
	one := config(public())
	if got, err := SelectConfig([]linodego.InstanceConfig{one}); err != nil || got.ID != 42 {
		t.Errorf("one config: %v %v", got.ID, err)
	}
	for name, in := range map[string][]linodego.InstanceConfig{"none": nil, "two": {one, one}} {
		if _, err := SelectConfig(in); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestVLANAddress(t *testing.T) {
	tests := []struct {
		name    string
		cfg     linodego.InstanceConfig
		want    string
		hasVLAN bool
	}{
		{"present", config(public(), vlanIface(vlan, "172.16.1.5/24")), "172.16.1.5/24", true},
		{"other vlan only", config(public(), vlanIface("other", "10.9.0.2/24")), "", false},
		{"none", config(public()), "", false},
		{"present without address", config(public(), vlanIface(vlan, "")), "", true},
		{"unparseable address", config(public(), vlanIface(vlan, "nonsense")), "", true},
		{"address without prefix length", config(public(), vlanIface(vlan, "172.16.1.5")), "", true},
		{"label on a non-vlan interface", config(linodego.InstanceConfigInterface{Purpose: linodego.InterfacePurposePublic, Label: vlan}), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := VLANAddress(tt.cfg, vlan)
			if tt.want == "" && got.IsValid() || tt.want != "" && got.String() != tt.want {
				t.Errorf("VLANAddress = %v, want %q", got, tt.want)
			}
			if HasVLAN(tt.cfg, vlan) != tt.hasVLAN {
				t.Errorf("HasVLAN = %v, want %v", !tt.hasVLAN, tt.hasVLAN)
			}
		})
	}
}
