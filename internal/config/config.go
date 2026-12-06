// Package config parses controller settings from environment variables.
package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/ipam"
)

// Secret redacts itself in fmt, JSON and slog output. Use Reveal to read it.
type Secret string

func (Secret) String() string               { return "[redacted]" }
func (Secret) GoString() string             { return `"[redacted]"` }
func (Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue("[redacted]") }
func (s Secret) Reveal() string             { return string(s) }

type Config struct {
	LinodeToken Secret
	VLANName    string
	VLANCIDR    netip.Prefix

	Namespace string
	PodName   string
	NodeName  string

	LeaseName     string
	LeaseDuration time.Duration
	RenewInterval time.Duration
	PollInterval  time.Duration

	ApplyChanges             bool
	CreateNamespaceIfMissing bool

	DrainEnabled bool
	DrainTimeout time.Duration

	NodeSelector    map[string]string
	ExcludeLabelKey string
	ExcludedIPs     []netip.Addr

	BootWaitTimeout   time.Duration
	LinodeWaitTimeout time.Duration
}

// FromEnv loads the configuration from the process environment.
func FromEnv() (*Config, error) { return Load(os.Getenv) }

// Load parses the configuration using getenv. All problems are reported together.
func Load(getenv func(string) string) (*Config, error) {
	l := loader{get: getenv}
	c := &Config{
		LinodeToken: Secret(l.required("LINODE_TOKEN")),
		VLANName:    l.required("VLAN_NAME"),

		Namespace: l.str("MY_NAMESPACE", "default"),
		PodName:   l.podName(),
		NodeName:  l.str("MY_NODE_NAME", ""),

		LeaseName:     l.str("LEASE_NAME", "linode-lke-vlan-controller-leader"),
		LeaseDuration: l.seconds("LEASE_DURATION_SECONDS", 30),
		RenewInterval: l.seconds("RENEW_INTERVAL_SECONDS", 10),
		PollInterval:  l.seconds("POLL_INTERVAL_SECONDS", 60),

		ApplyChanges:             l.boolean("APPLY_CHANGES", true),
		CreateNamespaceIfMissing: l.boolean("CREATE_NAMESPACE_IF_MISSING", false),

		DrainEnabled: l.boolean("DRAIN_ENABLED", true),
		DrainTimeout: l.seconds("DRAIN_TIMEOUT", 120),

		NodeSelector:    l.selector("NODE_SELECTOR"),
		ExcludeLabelKey: l.str("EXCLUDE_LABEL_KEY", ""),
		ExcludedIPs:     l.addrs("EXCLUDED_IPS"),

		BootWaitTimeout:   l.seconds("BOOT_WAIT_TIMEOUT", 600),
		LinodeWaitTimeout: l.seconds("LINODE_WAIT_TIMEOUT", 300),
	}

	if raw := l.required("VLAN_CIDR"); raw != "" {
		p, err := ipam.Parse(raw)
		if err != nil {
			l.errs = append(l.errs, fmt.Errorf("VLAN_CIDR: %w", err))
		}
		c.VLANCIDR = p
	}

	// Leave room for a missed renewal and for the old leader to stop before a
	// standby may take over. See the leader package.
	if c.RenewInterval > 0 && c.LeaseDuration > 0 && c.LeaseDuration < 3*c.RenewInterval {
		l.errs = append(l.errs, errors.New("LEASE_DURATION_SECONDS must be at least 3 times RENEW_INTERVAL_SECONDS"))
	}

	if err := errors.Join(l.errs...); err != nil {
		return nil, err
	}
	return c, nil
}

type loader struct {
	get  func(string) string
	errs []error
}

func (l *loader) fail(name, format string, args ...any) {
	l.errs = append(l.errs, fmt.Errorf("%s: %s", name, fmt.Sprintf(format, args...)))
}

func (l *loader) str(name, def string) string {
	if v := strings.TrimSpace(l.get(name)); v != "" {
		return v
	}
	return def
}

// podName is this instance's leader election identity, so it must be unique.
// In a cluster it must come from MY_POD_NAME. A PID is no good: every
// container's process is PID 1. Locally, hostname plus a random suffix.
func (l *loader) podName() string {
	if v := l.str("MY_POD_NAME", ""); v != "" {
		return v
	}
	if l.get("KUBERNETES_SERVICE_HOST") != "" {
		l.fail("MY_POD_NAME", "required when running in a cluster")
		return ""
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "local"
	}
	return host + "-" + rand.Text()[:8]
}

func (l *loader) required(name string) string {
	v := l.str(name, "")
	if v == "" {
		l.fail(name, "required")
	}
	return v
}

func (l *loader) seconds(name string, def int) time.Duration {
	n := def
	if v := l.str(name, ""); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n <= 0 {
			l.fail(name, "%q is not a positive integer", v)
			return 0
		}
	}
	return time.Duration(n) * time.Second
}

func (l *loader) boolean(name string, def bool) bool {
	switch v := strings.ToLower(l.str(name, "")); v {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		l.fail(name, "%q is not a boolean", v)
		return def
	}
}

// selector parses "key=value,key2=value2".
func (l *loader) selector(name string) map[string]string {
	out := map[string]string{}
	for part := range strings.SplitSeq(l.str(name, ""), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			l.fail(name, "entry %q must be key=value", part)
			continue
		}
		out[k] = v
	}
	return out
}

// addrs parses IPv4 addresses separated by commas or whitespace.
func (l *loader) addrs(name string) []netip.Addr {
	var out []netip.Addr
	for _, s := range strings.FieldsFunc(l.str(name, ""), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	}) {
		a, err := netip.ParseAddr(s)
		if err == nil {
			a = a.Unmap()
		}
		if err != nil || !a.Is4() {
			l.fail(name, "%q is not an IPv4 address", s)
			continue
		}
		out = append(out, a)
	}
	return out
}
