# linode-lke-vlan-controller

A Kubernetes controller that adds a Linode VLAN interface and a unique IP to every node in an LKE cluster, one node at a time. It works on standard LKE and LKE Enterprise.

Linode applies interface changes to a Linode only when it boots, so each node is drained, shut down, given the VLAN interface in its config profile, and booted again. The controller repeats this until every node has the VLAN.

> **Status: pre-release (0.x).** The decision logic, Linode and Kubernetes clients, and leader election are built and tested against fakes. Observe-only runs have been checked against a real standard LKE cluster. A full attach (shutdown, config change, boot) has **not** yet been run against the live Linode API, and LKE Enterprise has not been tested. Config and behaviour may change between minor releases.

## How it works

Every `POLL_INTERVAL_SECONDS` the leader does one pass:

1. **Observe.** Read the nodes, their Linodes, and the addresses already used on the VLAN.
2. **Decide.** For each node, a pure function of what was observed picks the next step.
3. **Act.** Carry out at most one step that changes anything, then stop. The next pass looks again.

The steps for one node are claim (label and cordon), drain, shut down, add the VLAN interface, boot, and finalize (label and uncordon). Nothing is kept in memory between passes. Each pass works out where every node is from the cluster and Linode, so a crash or a lost lease at any point is recovered by the next pass.

Safety rules:

- One node at a time. A node waits while another is in progress, down, or unhealthy.
- A node is claimed only when it can finish: a free address exists and exactly one config profile can be identified. This is checked again before the node is shut down.
- A node is finalized only after a boot this controller issued, shown by a changed `status.nodeInfo.bootID`. An interface added by hand in the Linode console is treated as not yet live and gets one normal cycle.
- Only the leader acts. Every change is preceded by a check that the leader lease was renewed recently, and a leader that cannot stop its work exits so the lease can pass on.
- Cordons set by an operator are left alone. Only a cordon this controller set is removed.
- Nodes on Linode interfaces (`interface_generation: linode`) are refused. Only config profile interfaces are supported, which is what LKE uses today.

The controller never creates a VLAN as a separate object. On Linode a VLAN exists once a Linode boots with an interface that names it.

## Configuration

All configuration comes from environment variables. Copy `.env.example` to `.env` for local runs. `.env` is gitignored.

| Variable | Default | Description |
|---|---|---|
| `LINODE_TOKEN` | required | Linode API token. Needs Linodes read/write. Never logged. |
| `VLAN_NAME` | required | Label of the VLAN to attach. |
| `VLAN_CIDR` | required | IPv4 CIDR that addresses are taken from, first free host first. |
| `EXCLUDED_IPS` | none | IPv4 addresses never handed out, separated by spaces or commas. |
| `APPLY_CHANGES` | `true` | When `false`, decisions are logged and nothing is changed. |
| `NODE_SELECTOR` | all nodes | Only nodes with all of these labels are targeted, as `key=value,key2=value2`. |
| `EXCLUDE_LABEL_KEY` | none | A node with a non-empty value for this label is skipped. |
| `DRAIN_ENABLED` | `true` | Evict pods before shutting a node down. |
| `DRAIN_TIMEOUT` | `120` | Seconds to keep draining before shutting down anyway. A warning is logged. |
| `POLL_INTERVAL_SECONDS` | `60` | Time between passes. |
| `MY_NAMESPACE` | `default` | Namespace of the controller and its Lease. |
| `MY_POD_NAME` | hostname plus a random suffix | Leader election identity. **Required in a cluster**, so two replicas cannot share one. |
| `MY_NODE_NAME` | none | Node the controller runs on, set from the downward API. Without it the controller cannot recognise its own node. |
| `LEASE_NAME` | `linode-lke-vlan-controller-leader` | Name of the leader Lease. |
| `LEASE_DURATION_SECONDS` | `30` | How long a standby waits before taking over a dead leader. |
| `RENEW_INTERVAL_SECONDS` | `10` | How often the leader renews. The lease must be at least 3 times this. |
| `BOOT_WAIT_TIMEOUT`, `LINODE_WAIT_TIMEOUT` | `600`, `300` | Read but not used yet. |

Seconds are whole positive integers. All problems in the configuration are reported together at startup.

## Running locally

Start in observe-only mode against a test cluster. The default for `APPLY_CHANGES` is `true`, and `.env.example` has it set that way, so change it first.

```shell
cp .env.example .env
# Set LINODE_TOKEN, VLAN_NAME and VLAN_CIDR, and set APPLY_CHANGES=false
make run
```

It uses your current kubeconfig context when it is not running in a cluster. Observe-only mode still takes the leader Lease, which is a write to the cluster, so use a namespace you can write to.

A pass that has something to do logs a line like this:

```
acting  node=lke-1234-abcde  action=claim  reason="will use 10.16.16.1/24"
```

Logs are JSON. A decision is logged when it changes, and again every ten poll intervals if it has not, so a stuck node stays visible without a line every pass.

## Permissions

The controller needs these Kubernetes permissions:

| Resource | Verbs | Used for |
|---|---|---|
| `nodes` | `list`, `patch` | Read nodes. Set labels, annotations and the cordon. |
| `pods` | `list`, `delete` | Count pods to drain. Delete failed pods after a reboot and its own pod on hand-off. |
| `pods/eviction` | `create` | Drain through the Eviction API, so PodDisruptionBudgets are honoured. |
| `leases` (`coordination.k8s.io`) | `get`, `create`, `update` | Leader election, in the controller's namespace. |

The Linode token needs read/write on Linodes only.

## Health check

`GET /healthz` on port `8080`. A standby is always healthy. The leader is healthy while it has completed a pass within three poll intervals, so a leader stuck in a pass is restarted.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Stopped cleanly, or handed off to another node. |
| `1` | Invalid configuration. |
| `2` | Could not connect to Kubernetes or Linode, or start the health server. |
| `3` | A step did not stop after the lease was lost. Exiting is the only way to stop it. |
| `4` | Leader election failed. |

## Versioning

[Semantic versions](https://semver.org). While the version is `0.x`, configuration and behaviour may change between minor releases. `1.0.0` marks them stable. Git tags are `v`-prefixed (`v0.1.0`). The version is set at build time and logged at startup:

```shell
go build -ldflags="-X main.version=0.1.0" .
```

## Development

```shell
make test    # go test -race ./...
make build
```

CI runs `go test -race ./...` on every push and pull request to `main`. It does not yet run `go vet` or a linter.

### Layout

`main.go` wires everything together. The packages are under `internal/`:

| Package | Responsibility |
|---|---|
| `config` | Parse environment variables. `Secret` redacts itself. |
| `ipam` | Pick the first free IPv4 host in a CIDR. |
| `plan` | Decide the next step for a node. Pure: no I/O and no clock. |
| `observe` | Build the input for `plan` from Kubernetes and Linode. Read-only. |
| `act` | Carry out one decision, checking the leader lease before every change. |
| `controller` | The reconcile loop, and `/healthz`. |
| `leader` | Leader election on a Kubernetes Lease, with the lease check used before every change. |
| `k8s` | Kubernetes calls: nodes, claim and finalize patches, eviction. |
| `linode` | Linode calls: lookup, config profile selection, building the new interface list, shutdown and boot. |

### Rules the code follows

- `plan` is a function of `plan.Observed` only.
- A pass does at most one mutating action, and every mutating call is preceded by `leader.Check`.
- Errors are wrapped with `%w` and not swallowed. If a read fails, the pass fails rather than deciding from a partial view.
- Every step is safe to repeat. State is re-read from the cluster and Linode, never remembered.
- The Linode token comes from the environment and is never written to code or logs.

### Tests

Tests never call the real Linode API or a real cluster. Linode is faked with `httptest` through the real `linodego` client, and Kubernetes with `client-go`'s fake clientset. The leader election tests use a lease store that enforces `resourceVersion` the way the API server does, because the fake clientset does not. A pool simulation drives `plan` through whole rollouts with a crash injected after every step.

For a safety rule, break the code and confirm a test fails, then restore it. Keep timing tests short and run them with `-timeout`.

### Live testing

Use a test cluster for read-only checks and observe-only runs (`APPLY_CHANGES=false`). Ask before anything that writes to the cluster or Linode, including Lease objects and powering nodes off. A token with read-only scopes cannot change a Linode. Never print the token. When checking logs for it, make sure the variable is non-empty first, or the check matches every line.

## License

MIT — see [LICENSE](LICENSE). Dependencies are licensed separately under their
own terms.

