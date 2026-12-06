package linode

import (
	"encoding/json"
	"net/netip"
	"os"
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
		{"empty list (standard LKE): public made explicit", nil,
			[]string{"public:", "vlan:private"}},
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

// A config as returned by a standard LKE node (account details removed).
func TestBuildVLANConfigRealLKENode(t *testing.T) {
	b, err := os.ReadFile("testdata/lke_standard_config.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg linodego.InstanceConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	opts := build(t, cfg)
	out, err := json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"interfaces":   `[{"purpose":"public"},{"ipam_address":"172.16.1.5/24","label":"private","purpose":"vlan"}]`,
		"devices":      `{"sda":{"disk_id":100}}`,
		"helpers":      `{"updatedb_disabled":true,"distro":true,"modules_dep":true,"network":true,"devtmpfs_automount":true}`,
		"kernel":       `"linode/grub2"`,
		"root_device":  `"/dev/sda"`,
		"run_level":    `"default"`,
		"virt_mode":    `"paravirt"`,
		"memory_limit": `0`,
		"comments":     `""`,
	}
	for k, w := range want {
		if g := string(got[k]); g != w {
			t.Errorf("%s = %s, want %s", k, g, w)
		}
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

func profile(id int, active bool) linodego.InstanceConfig {
	c := config(public())
	c.ID = id
	c.Interfaces[0].Active = active
	return c
}

func TestSelectConfig(t *testing.T) {
	tests := []struct {
		name     string
		cfgs     []linodego.InstanceConfig
		recorded int
		want     int // 0 means an error is expected
	}{
		{"only profile", []linodego.InstanceConfig{profile(1, false)}, 0, 1},
		{"only profile, active", []linodego.InstanceConfig{profile(1, true)}, 0, 1},
		{"recorded wins over active", []linodego.InstanceConfig{profile(1, true), profile(2, false)}, 2, 2},
		{"recorded wins with one profile", []linodego.InstanceConfig{profile(1, false)}, 1, 1},
		{"recorded wins when none active", []linodego.InstanceConfig{profile(1, false), profile(2, false)}, 2, 2},
		{"several, one active", []linodego.InstanceConfig{profile(1, false), profile(2, true)}, 0, 2},
		{"several, none active", []linodego.InstanceConfig{profile(1, false), profile(2, false)}, 0, 0},
		{"several, all active", []linodego.InstanceConfig{profile(1, true), profile(2, true)}, 0, 0},
		{"none", nil, 0, 0},
		{"recorded profile deleted", []linodego.InstanceConfig{profile(1, true)}, 9, 0},
		{"recorded with none", nil, 9, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SelectConfig(tt.cfgs, tt.recorded)
			if tt.want == 0 {
				if err == nil {
					t.Errorf("got profile %d, want error", got.ID)
				}
				return
			}
			if err != nil || got.ID != tt.want {
				t.Errorf("got %d, %v; want %d", got.ID, err, tt.want)
			}
		})
	}
}

func TestSelectConfigActiveOnAnyInterface(t *testing.T) {
	booted := config(public(), vlanIface(vlan, ""))
	booted.ID = 2
	booted.Interfaces[0].Active = false
	booted.Interfaces[1].Active = true
	got, err := SelectConfig([]linodego.InstanceConfig{profile(1, false), booted}, 0)
	if err != nil || got.ID != 2 {
		t.Errorf("got %d, %v", got.ID, err)
	}
}

func TestVLANAddress(t *testing.T) {
	tests := []struct {
		name string
		cfg  linodego.InstanceConfig
		want string
	}{
		{"present", config(public(), vlanIface(vlan, "172.16.1.5/24")), "172.16.1.5/24"},
		{"other vlan only", config(public(), vlanIface("other", "10.9.0.2/24")), ""},
		{"none", config(public()), ""},
		{"present without address", config(public(), vlanIface(vlan, "")), ""},
		{"unparseable address", config(public(), vlanIface(vlan, "nonsense")), ""},
		{"address without prefix length", config(public(), vlanIface(vlan, "172.16.1.5")), ""},
		{"label on a non-vlan interface", config(linodego.InstanceConfigInterface{Purpose: linodego.InterfacePurposePublic, Label: vlan}), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := VLANAddress(tt.cfg, vlan)
			if tt.want == "" && got.IsValid() || tt.want != "" && got.String() != tt.want {
				t.Errorf("VLANAddress = %v, want %q", got, tt.want)
			}
		})
	}
}

func TestBuildable(t *testing.T) {
	if err := Buildable(config(public()), vlan); err != nil {
		t.Errorf("public config: %v", err)
	}
	if err := Buildable(config(public(), vpc(false), vlanIface("other", "10.9.0.2/24")), vlan); err == nil {
		t.Error("expected an error for a config with no room for the VLAN")
	}
}
