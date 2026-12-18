# Working on Bard CSI

Start with [STATUS.md](STATUS.md) for backend maturity and gaps, and
[README.md](README.md) for architecture. Historical lab results are not
evidence that the current checkout passes or that a cluster still exists.

## Backend changes

- Read [Writing a plugin](docs/writing-a-plugin.md) and the contract in
  `pkg/bardplugin` before adding a backend. Keep storage-specific behavior
  and credentials in the plugin. Core dispatches by backend type and zone;
  one StorageClass can cover many instances. Avoid overriding per-instance
  settings (e.g. RBD pool) on a shared class.
- Check optional capabilities and CSI error codes per management mode.
  Run conformance separately for modes with different behavior. A bespoke
  lifecycle test does not cover the contract. Include retries and cleanup.
- Check packaging against `Makefile`, `.github/workflows/images.yaml`,
  `deploy/examples/` and `charts/bard-csi/`. Render a configured instance,
  not just `enabled=true`. Attach requires cluster-wide `attachRequired`
  and an external-attacher; changing the immutable CSIDriver is a migration.

## Local checks

Use the Go version in `go.mod`. Start with affected packages. For the full
baseline, with live-test environment flags unset:

```sh
go build ./... && go vet ./... && go test ./...
gofmt -l .  # expect no output
```

`go test ./internal/driver -run TestSanity` uses the fake runner, not Ceph.
See [.github/workflows/ci.yaml](.github/workflows/ci.yaml) for chart checks
and CI's sanity retry settings. Report skipped or blocked tests explicitly.

## Live tests and lab reference

Use [DEV-GUIDE.md](DEV-GUIDE.md) for host fixtures, rootful kind, real-node
integration, iSCSI session handling, Ceph encryption and mount gotchas.
Use [CONTRIBUTING.md](CONTRIBUTING.md) for contribution requirements.

- Run live workflows only on an authorized target. Confirm host, kubeconfig,
  context, nodes and storage scope before mutations. Treat `CLAUDE.local.md`
  as private, dated hints. Keep keys and local configs out of logs and Git.
- Before live testing changed code, rebuild and load every affected image on
  every target node, restart the intended workloads and verify the running
  containers. A reused `:dev` tag or a successful image import is not proof.
- Use disposable fixtures. Clean up only resources created by the run and
  verify backend reclamation. For temporary mounts, unmount with a bounded
  context independent of request cancellation, check errors and use
  non-recursive removal. Recursive cleanup can wipe a still-mounted export.
