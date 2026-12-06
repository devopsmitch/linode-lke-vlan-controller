package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func base(extra map[string]string) map[string]string {
	m := map[string]string{
		"LINODE_TOKEN": "tok",
		"VLAN_NAME":    "private",
		"VLAN_CIDR":    "172.16.1.0/24",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(env(base(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if !c.ApplyChanges || !c.DrainEnabled || c.CreateNamespaceIfMissing {
		t.Errorf("bool defaults wrong: apply=%v drain=%v create=%v", c.ApplyChanges, c.DrainEnabled, c.CreateNamespaceIfMissing)
	}
	if c.Namespace != "default" || c.LeaseName != "linode-lke-vlan-controller-leader" {
		t.Errorf("string defaults wrong: %q %q", c.Namespace, c.LeaseName)
	}
	if c.PodName == "" {
		t.Error("pod name default is empty")
	}
	want := map[string]time.Duration{
		"lease": 30 * time.Second, "renew": 10 * time.Second, "poll": time.Minute,
		"drain": 2 * time.Minute, "boot": 10 * time.Minute, "linode": 5 * time.Minute,
	}
	got := map[string]time.Duration{
		"lease": c.LeaseDuration, "renew": c.RenewInterval, "poll": c.PollInterval,
		"drain": c.DrainTimeout, "boot": c.BootWaitTimeout, "linode": c.LinodeWaitTimeout,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("durations = %v, want %v", got, want)
	}
	if len(c.NodeSelector) != 0 || len(c.ExcludedIPs) != 0 {
		t.Errorf("expected empty selector and excluded IPs")
	}
	if c.VLANCIDR.String() != "172.16.1.0/24" {
		t.Errorf("cidr = %s", c.VLANCIDR)
	}
}

func TestFromEnv(t *testing.T) {
	for k, v := range base(map[string]string{"VLAN_NAME": "from-env"}) {
		t.Setenv(k, v)
	}
	c, err := FromEnv()
	if err != nil || c.VLANName != "from-env" {
		t.Fatalf("got %+v, %v", c, err)
	}
	t.Setenv("VLAN_NAME", "")
	if _, err := FromEnv(); err == nil {
		t.Error("expected an error for the missing VLAN_NAME")
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(env(base(map[string]string{
		"MY_NAMESPACE":                "ns",
		"MY_POD_NAME":                 "pod-1",
		"MY_NODE_NAME":                "node-1",
		"APPLY_CHANGES":               "off",
		"DRAIN_ENABLED":               "No",
		"CREATE_NAMESPACE_IF_MISSING": "YES",
		"POLL_INTERVAL_SECONDS":       "5",
		"EXCLUDE_LABEL_KEY":           "lke-vlan-exclude",
		"VLAN_CIDR":                   "172.16.1.7/24",
	})))
	if err != nil {
		t.Fatal(err)
	}
	if c.Namespace != "ns" || c.PodName != "pod-1" || c.NodeName != "node-1" {
		t.Errorf("identity wrong: %+v", c)
	}
	if c.ApplyChanges || c.DrainEnabled || !c.CreateNamespaceIfMissing {
		t.Errorf("bools wrong")
	}
	if c.PollInterval != 5*time.Second || c.ExcludeLabelKey != "lke-vlan-exclude" {
		t.Errorf("overrides not applied")
	}
	if c.VLANCIDR.String() != "172.16.1.0/24" {
		t.Errorf("cidr not masked: %s", c.VLANCIDR)
	}
}

func TestNodeSelector(t *testing.T) {
	tests := []struct {
		in      string
		want    map[string]string
		wantErr bool
	}{
		{"", map[string]string{}, false},
		{"vlan=enabled", map[string]string{"vlan": "enabled"}, false},
		{" a=1 , b=2 ,", map[string]string{"a": "1", "b": "2"}, false},
		{"a=b=c", map[string]string{"a": "b=c"}, false},
		{"novalue", nil, true},
		{"a=", nil, true},
		{"=v", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			c, err := Load(env(base(map[string]string{"NODE_SELECTOR": tt.in})))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && !reflect.DeepEqual(c.NodeSelector, tt.want) {
				t.Errorf("got %v, want %v", c.NodeSelector, tt.want)
			}
		})
	}
}

func TestExcludedIPs(t *testing.T) {
	tests := []struct {
		in      string
		want    []string
		wantErr bool
	}{
		{"", nil, false},
		{"172.16.1.1", []string{"172.16.1.1"}, false},
		{"172.16.1.1 172.16.1.2", []string{"172.16.1.1", "172.16.1.2"}, false},
		{"172.16.1.1,172.16.1.2, 172.16.1.3", []string{"172.16.1.1", "172.16.1.2", "172.16.1.3"}, false},
		{"172.16.1.1 nope", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			c, err := Load(env(base(map[string]string{"EXCLUDED_IPS": tt.in})))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			var want []netip.Addr
			for _, s := range tt.want {
				want = append(want, netip.MustParseAddr(s))
			}
			if !reflect.DeepEqual(c.ExcludedIPs, want) {
				t.Errorf("got %v, want %v", c.ExcludedIPs, want)
			}
		})
	}
}

func TestExcludedIPsMustBeIPv4(t *testing.T) {
	c, err := Load(env(base(map[string]string{"EXCLUDED_IPS": "::ffff:172.16.1.1"})))
	if err != nil {
		t.Fatal(err)
	}
	// Mapped form must equal the plain address, or it would not exclude anything.
	if want := netip.MustParseAddr("172.16.1.1"); len(c.ExcludedIPs) != 1 || c.ExcludedIPs[0] != want {
		t.Errorf("got %v, want [%v]", c.ExcludedIPs, want)
	}
	for _, in := range []string{"fd00::5", "172.16.1.1 fe80::1%eth0"} {
		if _, err := Load(env(base(map[string]string{"EXCLUDED_IPS": in}))); err == nil || !strings.Contains(err.Error(), "EXCLUDED_IPS") {
			t.Errorf("%q: err = %v, want an EXCLUDED_IPS error", in, err)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"missing token", map[string]string{"LINODE_TOKEN": ""}, "LINODE_TOKEN: required"},
		{"blank vlan name", map[string]string{"VLAN_NAME": "  "}, "VLAN_NAME: required"},
		{"missing cidr", map[string]string{"VLAN_CIDR": ""}, "VLAN_CIDR: required"},
		{"ipv6 cidr", map[string]string{"VLAN_CIDR": "fd00::/64"}, "only IPv4"},
		{"bad cidr", map[string]string{"VLAN_CIDR": "nope"}, "VLAN_CIDR"},
		{"bad bool", map[string]string{"APPLY_CHANGES": "maybe"}, "APPLY_CHANGES"},
		{"bad int", map[string]string{"POLL_INTERVAL_SECONDS": "abc"}, "POLL_INTERVAL_SECONDS"},
		{"zero int", map[string]string{"DRAIN_TIMEOUT": "0"}, "DRAIN_TIMEOUT"},
		{"negative int", map[string]string{"BOOT_WAIT_TIMEOUT": "-1"}, "BOOT_WAIT_TIMEOUT"},
		{"renew equals lease", map[string]string{"RENEW_INTERVAL_SECONDS": "30"}, "at least 3 times"},
		{"lease under 3x renew", map[string]string{"RENEW_INTERVAL_SECONDS": "11"}, "at least 3 times"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Load(env(base(tt.env)))
			if err == nil {
				t.Fatalf("expected error, got %+v", c)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestLeaseMustBeThreeTimesRenew(t *testing.T) {
	ok := map[string]string{"LEASE_DURATION_SECONDS": "30", "RENEW_INTERVAL_SECONDS": "10"}
	if _, err := Load(env(base(ok))); err != nil {
		t.Errorf("30s lease with 10s renew (the defaults) must be accepted: %v", err)
	}
}

func TestPodNameIsUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 20 {
		c, err := Load(env(base(nil)))
		if err != nil {
			t.Fatal(err)
		}
		if seen[c.PodName] {
			t.Fatalf("default identity %q repeated: two local instances would both lead", c.PodName)
		}
		seen[c.PodName] = true
	}
}

func TestPodNameRequiredInCluster(t *testing.T) {
	in := base(map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"})
	if _, err := Load(env(in)); err == nil || !strings.Contains(err.Error(), "MY_POD_NAME") {
		t.Errorf("err = %v, want MY_POD_NAME required", err)
	}
	in["MY_POD_NAME"] = "ctl-7d9f-abcde"
	c, err := Load(env(in))
	if err != nil || c.PodName != "ctl-7d9f-abcde" {
		t.Errorf("got %q, %v", c.PodName, err)
	}
}

func TestLoadOneErrorPerProblem(t *testing.T) {
	_, err := Load(env(base(map[string]string{"LEASE_DURATION_SECONDS": "abc"})))
	if err == nil || strings.Contains(err.Error(), "at least 3 times") {
		t.Errorf("err = %v, want only the LEASE_DURATION_SECONDS error", err)
	}
}

func TestLoadReportsAllErrors(t *testing.T) {
	_, err := Load(env(map[string]string{"APPLY_CHANGES": "x"}))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, name := range []string{"LINODE_TOKEN", "VLAN_NAME", "VLAN_CIDR", "APPLY_CHANGES"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q missing %s", err, name)
		}
	}
}

func TestSecretRedacted(t *testing.T) {
	c, err := Load(env(base(map[string]string{"LINODE_TOKEN": "super-secret"})))
	if err != nil {
		t.Fatal(err)
	}
	j, _ := json.Marshal(c)
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("cfg", "token", c.LinodeToken, "all", c)
	out := fmt.Sprintf("%v %+v %#v %s %s %s", c.LinodeToken, c, c, c.LinodeToken, j, logs.String())
	if strings.Contains(out, "super-secret") {
		t.Errorf("token leaked: %s", out)
	}
	if c.LinodeToken.Reveal() != "super-secret" {
		t.Error("Reveal lost the value")
	}
}
