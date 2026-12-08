# Project guidelines

Go controller that adds a Linode VLAN interface and a unique IP to every LKE node, one node at a time. Works on standard LKE and LKE Enterprise. A rewrite of the Python `pylinode-vlan-attacher`.

## Git
- Brief, one-line commit messages where possible.
- Imperative, capitalized, no trailing period, no type prefixes (e.g. `Add reconcile loop and wire up main`).
- One logical change per commit, with its tests.
- Branches: v0 commits go straight to `main`. After v0, work happens on `feat/` and `fix/` branches (git flow style) and merges to `main`. Prefixes belong on branch names, not commit messages.
- Never push. The maintainer pushes.
- `tmp/` is gitignored reference material, don't commit it.

## Versioning
- Semantic versions, starting at `0.1.0`. Git tags are `v`-prefixed (`v0.1.0`).
- The binary version has no `v` (`-X main.version=0.1.0`), logged at startup.
- While `0.x`, the config and behaviour are unstable and may change between minor releases. `1.0.0` marks them stable.
- Tag releases on `main`. Tags trigger the release workflow.

## Comments
- Brief: one or two lines.
- Only explain what isn't obvious from reading the code (why, constraints, gotchas).
- Doc comments on exported identifiers start with the identifier name.

## Code
- `plan` is pure: no I/O, no clock. A decision is a function of `plan.Observed`.
- A pass does at most one mutating action. Every mutating call is preceded by `leader.Check`.
- Return errors wrapped with `%w`; don't swallow them. If a read fails, fail the pass rather than decide from a partial view.
- Every step must be safe to repeat. The next pass re-derives state from the cluster and Linode, never from memory.

## Tests
- Write tests alongside each change; aim for good coverage.
- Table-driven where it fits, `_test.go` next to the code.
- Use interfaces and `httptest` (through the real linodego client) to fake Linode, and client-go's fake clientset for Kubernetes. Tests never hit the real API or a cluster.
- Keep timing tests short and run them with `-timeout`.
- For a safety rule, break the code and confirm a test fails, then restore it.
- `make test` runs `go test -race ./...`.

## Live testing
- The test cluster is for read-only checks and observe-only runs (`APPLY_CHANGES=false`). Ask before anything that writes to the cluster or Linode, including Lease objects and powering nodes off.
- Never print the token. When checking logs for it, make sure the token variable is non-empty first.

## Layout and tooling
- `main.go` at the root, packages under `internal/`.
- Makefile with `build`, `test`, `run`, `clean`.
- Config comes from env (see `.env.example`). `.env` is gitignored.
- Secrets (the Linode token) come from env, never from code or logs. `config.Secret` redacts itself.

