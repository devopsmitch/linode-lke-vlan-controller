package linode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/linode/linodego/v3"
)

// fakeLinode is a minimal Linode API: instances, config profiles and VLANs.
type fakeLinode struct {
	mu        sync.Mutex
	instances map[int]map[string]any
	configs   map[int][]map[string]any // by linode ID
	vlans     []map[string]any
	failPath  map[string]int // "METHOD /path" -> status

	calls  []string
	bodies map[string]string
	filter string
}

func newFake() *fakeLinode {
	return &fakeLinode{instances: map[int]map[string]any{}, configs: map[int][]map[string]any{}, failPath: map[string]int{}, bodies: map[string]string{}}
}

func (f *fakeLinode) addNode(id int, label, status string, ifaces ...map[string]any) {
	f.instances[id] = map[string]any{"id": id, "label": label, "status": status, "interface_generation": "legacy_config"}
	if ifaces == nil {
		ifaces = []map[string]any{}
	}
	f.configs[id] = []map[string]any{{
		"id": id * 10, "label": "Boot Config", "comments": "", "memory_limit": 0, "kernel": "linode/grub2",
		"root_device": "/dev/sda", "run_level": "default", "virt_mode": "paravirt", "initrd": nil,
		"devices":    map[string]any{"sda": map[string]any{"disk_id": 5, "volume_id": nil}, "sdb": nil},
		"helpers":    map[string]any{"network": true, "distro": true, "modules_dep": true, "updatedb_disabled": true, "devtmpfs_automount": true},
		"interfaces": ifaces,
	}}
}

func page(items any) map[string]any {
	return map[string]any{"data": items, "page": 1, "pages": 1, "results": 1}
}

func (f *fakeLinode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	f.calls = append(f.calls, key)
	body, _ := io.ReadAll(r.Body)
	f.bodies[key] = string(body)
	if st, ok := f.failPath[key]; ok {
		w.WriteHeader(st)
		io.WriteString(w, `{"errors":[{"reason":"boom"}]}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v4"), "/"), "/")
	id := 0
	if len(parts) > 2 {
		json.Unmarshal([]byte(parts[2]), &id)
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/v4/linode/instances":
		f.filter = r.Header.Get("X-Filter")
		var want struct{ Label string }
		json.Unmarshal([]byte(f.filter), &want)
		var out []map[string]any
		for _, i := range f.instances {
			if want.Label == "" || i["label"] == want.Label {
				out = append(out, i)
			}
		}
		json.NewEncoder(w).Encode(page(out))
	case r.Method == "GET" && len(parts) == 3 && parts[1] == "instances":
		if i, ok := f.instances[id]; ok {
			json.NewEncoder(w).Encode(i)
			return
		}
		w.WriteHeader(404)
		io.WriteString(w, `{"errors":[{"reason":"Not found"}]}`)
	case r.Method == "GET" && len(parts) == 4 && parts[3] == "configs":
		json.NewEncoder(w).Encode(page(f.configs[id]))
	case len(parts) == 5 && parts[3] == "configs":
		cid := 0
		json.Unmarshal([]byte(parts[4]), &cid)
		for i, c := range f.configs[id] {
			if c["id"] != float64(cid) && c["id"] != cid {
				continue
			}
			if r.Method == "PUT" {
				var upd map[string]any
				json.Unmarshal(body, &upd)
				for k, v := range upd {
					c[k] = v
				}
				f.configs[id][i] = c
			}
			json.NewEncoder(w).Encode(c)
			return
		}
		w.WriteHeader(404)
	case r.Method == "GET" && r.URL.Path == "/v4/networking/vlans":
		json.NewEncoder(w).Encode(page(f.vlans))
	case r.Method == "POST" && len(parts) == 4 && (parts[3] == "boot" || parts[3] == "shutdown"):
		io.WriteString(w, `{}`)
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"errors":[{"reason":"unhandled `+key+`"}]}`)
	}
}

func (f *fakeLinode) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := linodego.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.UseURL(srv.URL + "/v4"); err != nil {
		t.Fatal(err)
	}
	c.SetToken("test").SetRetryCount(0)
	return NewFromAPI(&c, vlan)
}

func (f *fakeLinode) called(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func vlanJSON(label, ipam string) map[string]any {
	return map[string]any{"purpose": "vlan", "label": label, "ipam_address": ipam, "primary": false, "active": true, "id": 3}
}

func TestSnapshot(t *testing.T) {
	ctx := context.Background()
	t.Run("node without the VLAN", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running")
		s, err := f.client(t).Snapshot(ctx, "node-a", "linode://7", 0)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != 7 || s.Status != linodego.InstanceRunning || s.ConfigID != 70 || s.VLAN.IsValid() || s.ApplyErr != nil {
			t.Errorf("%+v", s)
		}
	})
	t.Run("node with the VLAN", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running", map[string]any{"purpose": "public", "active": true}, vlanJSON(vlan, "172.16.1.5/24"))
		s, err := f.client(t).Snapshot(ctx, "node-a", "linode://7", 0)
		if err != nil || s.VLAN != netip.MustParsePrefix("172.16.1.5/24") {
			t.Errorf("%+v, %v", s, err)
		}
	})
	t.Run("lookup by label", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running")
		f.addNode(8, "node-b", "running")
		s, err := f.client(t).Snapshot(ctx, "node-b", "", 0)
		if err != nil || s.ID != 8 {
			t.Errorf("%+v, %v", s, err)
		}
	})
	t.Run("linode interfaces are reported, not read", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running")
		f.instances[7]["interface_generation"] = "linode"
		s, err := f.client(t).Snapshot(ctx, "node-a", "linode://7", 0)
		if err != nil || s.ApplyErr == nil || s.ConfigID != 0 || s.Generation != "linode" {
			t.Errorf("%+v, %v", s, err)
		}
		if f.called("GET /v4/linode/instances/7/configs") != 0 {
			t.Error("read configs of a node that has none")
		}
	})
	t.Run("two profiles and none active: not applicable", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running")
		f.configs[7] = append(f.configs[7], map[string]any{"id": 71, "interfaces": []any{}})
		s, err := f.client(t).Snapshot(ctx, "node-a", "linode://7", 0)
		if err != nil || s.ApplyErr == nil || s.ConfigID != 0 {
			t.Errorf("%+v, %v", s, err)
		}
	})
	t.Run("two profiles, recorded one is used", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running")
		f.configs[7] = append(f.configs[7], map[string]any{"id": 71, "interfaces": []any{}})
		s, err := f.client(t).Snapshot(ctx, "node-a", "linode://7", 71)
		if err != nil || s.ApplyErr != nil || s.ConfigID != 71 {
			t.Errorf("%+v, %v", s, err)
		}
	})
	t.Run("no room for the VLAN: not applicable", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running",
			map[string]any{"purpose": "public"}, map[string]any{"purpose": "vpc", "subnet_id": 1}, vlanJSON("other", "10.9.0.2/24"))
		s, err := f.client(t).Snapshot(ctx, "node-a", "linode://7", 0)
		if err != nil || s.ApplyErr == nil {
			t.Errorf("%+v, %v", s, err)
		}
	})
	t.Run("errors", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "running")
		f.failPath["GET /v4/linode/instances/7/configs"] = 500
		if _, err := f.client(t).Snapshot(ctx, "node-a", "linode://7", 0); err == nil {
			t.Error("config list failure must be an error, not an unusable snapshot")
		}
		if _, err := f.client(t).Snapshot(ctx, "node-a", "linode://99", 0); err == nil {
			t.Error("missing linode")
		}
	})
}

func TestUsedAddresses(t *testing.T) {
	ctx := context.Background()
	setup := func() *fakeLinode {
		f := newFake()
		f.addNode(1, "n1", "running", vlanJSON(vlan, "172.16.1.1/24"))
		f.addNode(2, "n2", "offline", vlanJSON(vlan, "172.16.1.2/24"))
		f.addNode(3, "n3", "running", vlanJSON("other", "10.9.0.7/24"))
		f.addNode(4, "n4", "running")
		f.vlans = []map[string]any{{"label": vlan, "linodes": []int{1}}, {"label": "other", "linodes": []int{3}}}
		return f
	}
	str := func(m map[netip.Addr]struct{}) []string {
		var out []string
		for a := range m {
			out = append(out, a.String())
		}
		return out
	}

	t.Run("members and extra linodes", func(t *testing.T) {
		got, err := setup().client(t).UsedAddresses(ctx, []int{2, 4})
		if err != nil || len(got) != 2 {
			t.Fatalf("%v, %v", str(got), err)
		}
		for _, want := range []string{"172.16.1.1", "172.16.1.2"} {
			if _, ok := got[netip.MustParseAddr(want)]; !ok {
				t.Errorf("missing %s in %v", want, str(got))
			}
		}
	})
	t.Run("offline node missing from the member list is found through extra", func(t *testing.T) {
		got, _ := setup().client(t).UsedAddresses(ctx, nil)
		if _, ok := got[netip.MustParseAddr("172.16.1.2")]; ok {
			t.Error("n2 is not a member, so it can only be found via extra")
		}
	})
	t.Run("other VLANs are ignored", func(t *testing.T) {
		got, _ := setup().client(t).UsedAddresses(ctx, []int{3})
		if _, ok := got[netip.MustParseAddr("10.9.0.7")]; ok {
			t.Error("address of another VLAN counted")
		}
	})
	t.Run("a linode listed twice is read once", func(t *testing.T) {
		f := setup()
		if _, err := f.client(t).UsedAddresses(ctx, []int{1, 1}); err != nil {
			t.Fatal(err)
		}
		if n := f.called("GET /v4/linode/instances/1/configs"); n != 1 {
			t.Errorf("read configs of linode 1 %d times", n)
		}
	})
	t.Run("bare and unparseable addresses", func(t *testing.T) {
		f := newFake()
		f.addNode(1, "n1", "running", vlanJSON(vlan, "172.16.1.9"))
		f.addNode(2, "n2", "running", vlanJSON(vlan, "garbage"))
		got, err := f.client(t).UsedAddresses(ctx, []int{1, 2})
		if err != nil || len(got) != 1 {
			t.Fatalf("%v, %v", str(got), err)
		}
		if _, ok := got[netip.MustParseAddr("172.16.1.9")]; !ok {
			t.Error("bare address not counted as used")
		}
	})
	t.Run("any failure returns no addresses", func(t *testing.T) {
		for _, fail := range []string{"GET /v4/networking/vlans", "GET /v4/linode/instances/1/configs", "GET /v4/linode/instances/2/configs"} {
			f := setup()
			f.failPath[fail] = 500
			got, err := f.client(t).UsedAddresses(ctx, []int{2})
			if err == nil || got != nil {
				t.Errorf("%s: got %v, %v; want an error and no addresses", fail, str(got), err)
			}
		}
	})
}

func TestApplyVLAN(t *testing.T) {
	ctx := context.Background()
	addr := netip.MustParsePrefix("172.16.1.5/24")

	t.Run("updates the profile over the wire", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "offline")
		if err := f.client(t).ApplyVLAN(ctx, 7, 70, addr); err != nil {
			t.Fatal(err)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(f.bodies["PUT /v4/linode/instances/7/configs/70"]), &body); err != nil {
			t.Fatal(err)
		}
		if got, want := string(body["interfaces"]), `[{"purpose":"public"},{"ipam_address":"172.16.1.5/24","label":"private","purpose":"vlan"}]`; got != want {
			t.Errorf("interfaces = %s\nwant         %s", got, want)
		}
		for _, k := range []string{"kernel", "root_device", "helpers", "devices", "memory_limit", "comments", "init_rd"} {
			if _, ok := body[k]; !ok {
				t.Errorf("update lacks %q: %v", k, body)
			}
		}
		if string(body["init_rd"]) != "null" || string(body["helpers"]) == "" {
			t.Errorf("init_rd = %s", body["init_rd"])
		}
	})
	t.Run("refuses a Linode that is not offline", func(t *testing.T) {
		for _, st := range []string{"running", "booting", "shutting_down", "provisioning"} {
			f := newFake()
			f.addNode(7, "node-a", st)
			if err := f.client(t).ApplyVLAN(ctx, 7, 70, addr); err == nil {
				t.Errorf("%s: expected an error", st)
			}
			if f.called("PUT") != 0 {
				t.Errorf("%s: config was written", st)
			}
		}
	})
	t.Run("refuses linode interfaces", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "offline")
		f.instances[7]["interface_generation"] = "linode"
		if err := f.client(t).ApplyVLAN(ctx, 7, 70, addr); err == nil || f.called("PUT") != 0 {
			t.Errorf("err = %v, puts = %d", err, f.called("PUT"))
		}
	})
	t.Run("errors are returned", func(t *testing.T) {
		for _, fail := range []string{"GET /v4/linode/instances/7", "GET /v4/linode/instances/7/configs/70", "PUT /v4/linode/instances/7/configs/70"} {
			f := newFake()
			f.addNode(7, "node-a", "offline")
			f.failPath[fail] = 500
			if err := f.client(t).ApplyVLAN(ctx, 7, 70, addr); err == nil {
				t.Errorf("%s: expected an error", fail)
			}
		}
	})
	t.Run("unknown profile", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "offline")
		if err := f.client(t).ApplyVLAN(ctx, 7, 999, addr); err == nil {
			t.Error("expected an error")
		}
	})
	t.Run("the API did not keep our address", func(t *testing.T) {
		f := newFake()
		f.addNode(7, "node-a", "offline")
		f.failPath = nil
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PUT" {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":70,"interfaces":[{"purpose":"public"}]}`)
				return
			}
			f.ServeHTTP(w, r)
		}))
		defer srv.Close()
		c, _ := linodego.NewClient(nil)
		c.UseURL(srv.URL + "/v4")
		c.SetToken("t").SetRetryCount(0)
		if err := NewFromAPI(&c, vlan).ApplyVLAN(ctx, 7, 70, addr); err == nil {
			t.Error("a silently dropped VLAN interface must be an error")
		}
	})
}

func TestShutdownAndBoot(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.addNode(7, "node-a", "running")
	c := f.client(t)

	if err := c.Shutdown(ctx, 7); err != nil || f.called("POST /v4/linode/instances/7/shutdown") != 1 {
		t.Errorf("shutdown: %v, calls %v", err, f.calls)
	}
	if err := c.Boot(ctx, 7, 70); err != nil {
		t.Fatal(err)
	}
	if got := f.bodies["POST /v4/linode/instances/7/boot"]; got != `{"config_id":70}` {
		t.Errorf("boot body = %s", got)
	}
	for _, id := range []int{0, -1} {
		before := f.called("POST")
		if err := c.Boot(ctx, 7, id); err == nil || f.called("POST") != before {
			t.Errorf("boot with config %d must be refused before any request", id)
		}
	}
	f.failPath["POST /v4/linode/instances/7/boot"] = 500
	f.failPath["POST /v4/linode/instances/7/shutdown"] = 500
	if c.Boot(ctx, 7, 70) == nil || c.Shutdown(ctx, 7) == nil {
		t.Error("API failures must be returned")
	}
}
