# Btrfs on a single storage node

This plugin carves subvolumes from an **existing Btrfs filesystem**. It does
not format a disk or mount the filesystem. This differs from formatting a
network block volume with `fsType: btrfs`: storage and snapshots stay on the
local node. There is no replication or failover.

Use only on a **single-node cluster**. The controller and node sidecars need
the same host directory. Bard dispatches by zone, not by individual host;
`nodeLocal` rejects multi-node access modes but does not pin the controller
or make the storage available on another node.

## Host proof without Kubernetes

From the repository root on Linux with Btrfs, loop devices, `btrfs-progs`,
`util-linux`, `curl` and `jq`:

```sh
go build -o bin/bard-plugin-btrfs ./cmd/bard-plugin-btrfs
go build -o bin/bard-plugin-conformance ./cmd/bard-plugin-conformance
sudo bash hack/conformance-btrfs-test.sh
```

The harness creates a private mount namespace and a 256 MiB sparse image in
`/tmp`. It runs the plugin and conformance tool over a Unix socket, then
checks quota rejection, expansion while published, point-in-time restore,
read-only publication, clone contents and cleanup. It accepts no disk path.

## Kubernetes validation

On single-node k3s v1.36.3, a 20 MiB write hit the 16 MiB quota and succeeded
after expansion to 32 MiB without restarting the pod. A snapshot restore and
a PVC clone retained different versions of the data across source deletion,
driver restarts and remounts. Raw block and ReadWriteMany requests were rejected.
Deleting the PVCs and snapshot reclaimed all test subvolumes.

This run used a disposable loopback filesystem and the plugin image built
from this checkout. To coexist with another Bard installation, the test core
used a separate CSI name and topology key, with file configuration instead of
the shared BackendCluster CRs. It did not test an upgrade of an existing release.

## Helm example

[values.yaml](values.yaml) uses the generic sidecar configuration. It assumes
the following prerequisites:

- A dedicated root-owned directory `/var/lib/bard-btrfs` (mode `0700`) on
  mounted Btrfs with **full qgroup quotas** enabled and rescan complete.
  Check `findmnt -T /var/lib/bard-btrfs` and `btrfs qgroup show /var/lib/bard-btrfs`.
  Quotas are filesystem-wide; enable them only on a filesystem you administer.
  Use a separate directory per instance. Keep it mounted for the life of the PVs.
- Linux with mount ID support (`statx`, 5.8+). Both sidecars run privileged
  for quota and mount operations. Only the node sidecar mounts the kubelet tree.
- The `BackendCluster` zone in the values file must match the node's
  `topology.kubernetes.io/zone` label before driver registration. Use the
  existing zone on an installed node. The example uses `local`.
- The external snapshot CRDs and controller, a Bard core built from this
  checkout, and the matching `bard-plugin-btrfs:dev` image available on the
  node. The published v0.1.0 release predates this backend.

Preview the manifests before combining them with your other chart values
(Helm replaces lists, including `storageClasses`):

```sh
helm template bard charts/bard-csi -n kube-system -f deploy/examples/btrfs/values.yaml
```

Use `bard-btrfs` for filesystem PVCs (`ReadWriteOnce` or `ReadWriteOncePod`)
and `bard-btrfs-snapshot` for snapshots. The class sets the CSI filesystem
type explicitly. Raw block and multi-node modes are unsupported.

## Storage semantics

- The private object directory contains `meta.json` and a `data` subvolume.
  Only `data` is bind-mounted into pods. A `.pending` directory is a resumable
  create, not a published volume. Do not edit these directories by hand.
- Each writable subvolume has a referenced-byte qgroup limit, not a space
  reservation. Snapshots share extents; free space and `df` reflect the
  backing filesystem, not a PVC's limit. Expansion raises the limit in place.
- The controller takes one lock per storage root for creates, deletes and
  expansion. Overlapping operations can return a temporary lock error and
  take longer while the CSI sidecars retry.
- Snapshots are native, read-only and crash-consistent. Quiesce applications
  for application consistency. Restores and PVC clones are writable snapshots
  with at least the source capacity. Nested subvolumes are not snapshotted
  recursively and can block deletion; keep them out of PVCs.
