# SharedFS on an existing shared filesystem

The experimental SharedFS plugin provisions one directory per volume beneath an
**existing shared POSIX filesystem**. Use it for a cluster filesystem or another
filesystem already mounted at the same dedicated, real path on the controller
and every eligible node. Bard does not mount, configure, or create that
filesystem.

The backend is RWX and has no credentials or attach step. Requested capacities
are advisory: it neither reserves space nor enforces quotas, and a missing or
zero request is reported as an advisory 1 GiB default. New volume directories
start at mode `0777` so workloads running under arbitrary UIDs can write; an
application may tighten those permissions. The plugin reports the underlying
filesystem's available capacity, volume health, and its volume list. It does
not support raw block, expansion, snapshots, or clones.

## Storage-root contract

Before deploying, the operator must:

1. Mount the shared filesystem at `/var/lib/bard-sharedfs` on the controller and
   every node that may run the Bard node pod. It must be the same filesystem at
   the same real path everywhere, not a symlink.
2. Dedicate that directory and all of its contents to one SharedFS instance.
   Do not put unrelated files or nested mounts beneath it.
3. Make the root writable only by its owner (the plugin requires root-owned
   mode `0700` for this example). The image runs as UID 0 so it can write this
   private directory. The controller container is not privileged; only the node
   container is privileged, so bind mounts can propagate into kubelet.
4. On one client, verify the path is the intended mounted shared filesystem,
   then create the marker there exactly once. Do not create a separate marker
   in a local directory on each host. The regular `.bard-instance` file must
   contain the exact instance plus one newline, and every other client must see
   that same file:

   ```sh
   set -eu
   root=/var/lib/bard-sharedfs
   marker=$root/.bard-instance
   if ! findmnt --mountpoint "$root" >/dev/null; then
     echo "$root is not the expected mountpoint; refusing to write a marker" >&2
     exit 1
   fi
   if [ -e "$marker" ] || [ -L "$marker" ]; then
     echo "$marker already exists; refusing to overwrite it" >&2
     exit 1
   fi
   sudo chown root:root "$root"
   sudo chmod 0700 "$root"
   sudo sh -c 'umask 077; set -C; printf "%s\n" "$2" >"$1"' \
     sh "$marker" sharedfs-example
   ```
5. Use workers with Linux `statx` mount-ID support. The node plugin compares
   mount IDs when detecting and verifying its bind mounts rather than trusting
   path text alone.

The filesystem must provide coherent, distributed POSIX advisory locks
(`flock`) and atomic rename across all clients. A local lock check cannot prove
cross-node coherence. Because this example runs the plugin as root, the
filesystem must not apply root squash to this path.

One plugin process serves exactly one instance, and Bard dispatches each backend
type through one registered socket. This wiring therefore supports one
`sharedfs` instance per Bard deployment; multiple SharedFS sockets for the same
backend type are not independently selectable.

## Helm example

[values.yaml](values.yaml) uses the chart's generic plugin wiring. Its
`hostPath` type is deliberately `Directory`, never `DirectoryOrCreate`: a
missing shared mount must fail the pod rather than silently provision local
storage. Change the example zone to match
`topology.kubernetes.io/zone` on eligible nodes, and constrain the chart's
controller and node scheduling if only some nodes mount the filesystem.

Build the development image, then preview the manifests before installation:

```sh
podman build -f Dockerfile.plugin-sharedfs \
  -t ghcr.io/kindacoolhamster/bard-plugin-sharedfs:dev .
helm template bard charts/bard-csi -n kube-system \
  -f deploy/examples/sharedfs/values.yaml
```

The StorageClass sets `csi.storage.k8s.io/fstype: sharedfs`; the plugin also
requires the CSI request filesystem type to be empty or `sharedfs`. Use
`bard-sharedfs` with `ReadWriteMany`, `ReadOnlyMany`, `ReadWriteOnce`, or
`ReadWriteOncePod` filesystem PVCs. Do not set `volumeMode: Block`, request
expansion, or create snapshots/data-source clones.

## Conformance against disposable storage only

Conformance creates and deletes real directories. Point it **only at a new,
empty, disposable SharedFS root**, never an existing instance or any directory
containing data. The repository script creates a private disposable fixture
with `mktemp -d`, installs the required marker, passes an explicit staging
directory, and tears down without recursive deletion. Build the two binaries
and run its unprivileged control-plane checks:

```sh
go build -o bin/bard-plugin-sharedfs \
  ./cmd/bard-plugin-sharedfs
go build -o bin/bard-plugin-conformance \
  ./cmd/bard-plugin-conformance
bash hack/conformance-sharedfs-test.sh
```

Node bind-mount checks are opt-in and need a caller that already has mount
permission (normally root); the script never invokes `sudo` itself:

```sh
sudo bash hack/conformance-sharedfs-test.sh -node
```

The script fails teardown if anything remains beneath the storage root except
its marker, then removes only files and empty directories it owns. This is a
local acceptance command; it does not establish distributed-lock or multi-node
filesystem behavior.

## Kubernetes validation

Direct plugin conformance: 16 passed, 0 warnings, 7 skipped. On single-node
K3s v1.36.3+k3s1, a 16 MiB RWX PVC used delayed binding and CSIStorageCapacity.
Two nonroot pods wrote to it; a third pod mounted the same claim explicitly
read-only, could read, and got `EROFS` on writes. A 2 MiB payload matched
byte-for-byte after pod recreation. Writes succeeded after controller and node
restarts, and kubelet completed three natural unstage cycles. Raw block was
rejected with `InvalidArgument`; PVC deletion reclaimed both data and metadata.

The staging bind mount lives in a private child of `globalmount`, not on
`globalmount` itself. On NFS, kubelet mistook the pre-mounted host root for
another reference to the staged volume, blocking unstage.

The run used the SharedFS image built from this checkout, a pre-mounted,
disposable localhost-only NFSv4.2 export, and a core with a separate CSI name
and topology key and file-based configuration. It did not test upgrades,
multi-node coherence, or `ReadOnlyMany` PVCs.
