package cephplugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

// fenceRunner simulates just enough of rbd/ceph for the single-writer fence
// path: rbd status returns a seeded watcher set, rbd map yields a device that
// then reports a non-zero size, and `ceph osd blocklist add` is recorded.
type fenceRunner struct {
	calls    [][]string
	watchers string // JSON body returned for `rbd status`
	mapped   map[string]bool
	zeroSize bool // a mapped device never reports a size (waitForDevice fails)
	mapDev   string
	mapErr   error
	unmapErr error
	probeErr error
	onUnmap  func()
	// Local maps that predate this NodeStage. "" means "[]".
	showmapped string
	nbdMapped  string
	mountedDev map[string]string // findmnt --source <dev> -> target
}

func newFenceRunner(watchers string) *fenceRunner {
	return &fenceRunner{watchers: watchers, mapped: map[string]bool{}}
}

func (r *fenceRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	switch name {
	case "rbd", "rbd-nbd":
		switch {
		case has(args, "showmapped"):
			return orEmptyList(r.showmapped), nil
		case has(args, "list-mapped"):
			return orEmptyList(r.nbdMapped), nil
		case has(args, "status"):
			return r.watchers, nil
		case has(args, "map"):
			if r.mapErr != nil {
				return "", r.mapErr
			}
			dev := "/dev/nbd7"
			if r.mapDev != "" {
				dev = r.mapDev
			}
			r.mapped[dev] = true
			return dev, nil
		case has(args, "unmap"):
			if r.unmapErr != nil {
				return "", r.unmapErr
			}
			delete(r.mapped, args[1])
			if r.onUnmap != nil {
				r.onUnmap()
			}
			return "", nil
		}
		return "", nil
	case "blockdev":
		if r.probeErr != nil {
			return "", r.probeErr
		}
		if r.mapped[args[len(args)-1]] && !r.zeroSize {
			return "1073741824", nil
		}
		return "0", nil
	case "findmnt":
		if has(args, "--source") {
			return r.mountedDev[args[len(args)-1]], nil
		}
		return "", nil
	default: // ceph (blocklist), blkid, mkfs, mount, umount...
		return "", nil
	}
}

func orEmptyList(s string) string {
	if s == "" {
		return "[]"
	}
	return s
}

func has(args []string, tok string) bool {
	for _, a := range args {
		if a == tok {
			return true
		}
	}
	return false
}

func (r *fenceRunner) blocklisted() []string {
	var out []string
	for _, c := range r.calls {
		if c[0] == "ceph" && has(c, "blocklist") && has(c, "add") {
			out = append(out, c[len(c)-1])
		}
	}
	return out
}

func (r *fenceRunner) statusCalls() int {
	n := 0
	for _, c := range r.calls {
		if (c[0] == "rbd" || c[0] == "rbd-nbd") && has(c, "status") {
			n++
		}
	}
	return n
}

func (r *fenceRunner) unmapped() []string {
	var out []string
	for _, c := range r.calls {
		if (c[0] == "rbd" || c[0] == "rbd-nbd") && has(c, "unmap") {
			out = append(out, c[2])
		}
	}
	return out
}

func (r *fenceRunner) mapCalls() int {
	n := 0
	for _, c := range r.calls {
		if (c[0] == "rbd" || c[0] == "rbd-nbd") && has(c, "map") {
			n++
		}
	}
	return n
}

// newFenceBackend gives the node no krbd clients, so no seeded watcher is
// accidentally "local" on whatever host runs the tests.
func newFenceBackend(dir string, run Runner) *Backend {
	b := New(map[string]ClusterConfig{"east": {Monitors: []string{"10.0.0.10:6789"}, Pool: "replicapool", UserID: "admin"}}, "", filepath.Join(dir, "state"), run)
	b.localClients = func() (map[string]bool, error) { return map[string]bool{}, nil }
	return b
}

// A fresh stage of an exclusive volume with a foreign watcher must fence that
// watcher (blocklist its address) before taking the image over.
func TestFenceStaleWatcherOnExclusiveStage(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[{"address":"192.168.1.99:0/12345"}]}`)
	b := newFenceBackend(dir, run)

	err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{
		Volume:      bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"},
		StagingPath: filepath.Join(dir, "staging"),
		Block:       true, // skip format/mount; the fence happens before mapping either way
		Exclusive:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := run.blocklisted()
	if len(got) != 1 || got[0] != "192.168.1.99:0/12345" {
		t.Fatalf("expected the foreign watcher to be blocklisted, got %v\ncalls: %v", got, run.calls)
	}
}

// A multi-node (shared) volume must never fence: it does not even query status.
func TestNoFenceForSharedVolume(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[{"address":"192.168.1.99:0/12345"}]}`)
	b := newFenceBackend(dir, run)

	err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{
		Volume:      bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"},
		StagingPath: filepath.Join(dir, "staging"),
		Block:       true,
		Exclusive:   false, // shared writers -> no single-writer fencing
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := run.blocklisted(); len(got) != 0 {
		t.Fatalf("shared volume must not blocklist anyone, got %v", got)
	}
	if n := run.statusCalls(); n != 0 {
		t.Fatalf("shared volume must not query watchers, got %d status calls", n)
	}
}

// An idempotent re-stage on the *same* node reuses its recorded device and must
// not re-enter the fence path (it would otherwise fence its own client).
func TestNoFenceOnSameNodeRestage(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`) // no foreign watcher on first map
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "staging")
	req := &bardplugin.NodeStageRequest{
		Volume:      bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"},
		StagingPath: staging,
		Block:       true,
		Exclusive:   true,
	}
	if err := b.NodeStage(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if err := b.NodeStage(context.Background(), req); err != nil { // retry
		t.Fatal(err)
	}
	// First stage probes status once (empty -> no fence); the second reuses the
	// recorded device and never probes again.
	if n := run.statusCalls(); n != 1 {
		t.Fatalf("expected exactly one status probe across two stages, got %d", n)
	}
	if got := run.blocklisted(); len(got) != 0 {
		t.Fatalf("same-node re-stage must not blocklist, got %v", got)
	}
}

// The node's own krbd client is never the stale foreign writer the fence exists
// for, and krbd shares it across every volume this node has mapped for the user,
// so blocklisting it cuts off the node's own I/O. Only that exact client is
// skipped: another client at the same IP (a local rbd-nbd process, or a foreign
// writer behind the same NAT/VIP address) is still fenced.
func TestFenceSkipsOwnKrbdClient(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[{"address":"192.168.1.50:0/111"},{"address":"192.168.1.50:0/999"},{"address":"192.168.1.99:0/222"}]}`)
	b := newFenceBackend(dir, run)
	b.localClients = func() (map[string]bool, error) { return map[string]bool{"192.168.1.50:0/111": true}, nil }

	err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{
		Volume:      bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"},
		StagingPath: filepath.Join(dir, "staging"),
		Block:       true,
		Exclusive:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := run.blocklisted()
	if len(got) != 2 || got[0] != "192.168.1.50:0/999" || got[1] != "192.168.1.99:0/222" {
		t.Fatalf("expected every watcher but this node's krbd client fenced, got %v", got)
	}
}

// krbdClientAddrs reads each mapped device's client_addr; no rbd sysfs dir (module
// not loaded) means no clients, not an error.
func TestKrbdClientAddrs(t *testing.T) {
	dir := t.TempDir()
	old := sysBusRbdDir
	t.Cleanup(func() { sysBusRbdDir = old })
	sysBusRbdDir = filepath.Join(dir, "absent")
	if got, err := krbdClientAddrs(); err != nil || len(got) != 0 {
		t.Fatalf("absent sysfs: got %v, %v", got, err)
	}
	sysBusRbdDir = filepath.Join(dir, "devices")
	for id, addr := range map[string]string{"0": "192.168.1.234:0/1429837703\n", "1": "192.168.1.234:0/1429837703\n"} {
		if err := os.MkdirAll(filepath.Join(sysBusRbdDir, id), 0o755); err != nil {
			t.Fatal(err)
		}
		if addr != "" {
			if err := os.WriteFile(filepath.Join(sysBusRbdDir, id, "client_addr"), []byte(addr), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, err := krbdClientAddrs()
	if err != nil || len(got) != 1 || !got["192.168.1.234:0/1429837703"] {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestKrbdClientAddrsFailsOnPresentDeviceWithoutAddress(t *testing.T) {
	dir := t.TempDir()
	old := sysBusRbdDir
	t.Cleanup(func() { sysBusRbdDir = old })
	sysBusRbdDir = filepath.Join(dir, "devices")
	if err := os.MkdirAll(filepath.Join(sysBusRbdDir, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := krbdClientAddrs(); err == nil {
		t.Fatal("missing client_addr on a still-present device must fail closed")
	}
	if err := os.WriteFile(filepath.Join(sysBusRbdDir, "0", "client_addr"), []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := krbdClientAddrs(); err == nil {
		t.Fatal("blank client_addr on a still-present device must fail closed")
	}
	run := newFenceRunner(`{"watchers":[{"address":"192.168.1.234:0/1429837703"}]}`)
	b := newFenceBackend(dir, run)
	b.localClients = krbdClientAddrs
	if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{
		Volume: bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}, StagingPath: filepath.Join(dir, "stage"), Block: true, Exclusive: true,
	}); err == nil {
		t.Fatal("cannot fence while a present krbd device lacks client_addr")
	}
	if len(run.blocklisted()) != 0 || run.mapCalls() != 0 {
		t.Fatalf("unknown local clients must stop before fence/map: %v", run.calls)
	}
}

// If this node's krbd clients cannot be listed, the fence cannot tell its own
// watcher from a foreign one: fail the stage (kubelet retries) rather than risk
// fencing ourselves or skipping a real stale writer.
func TestFenceFailsClosedWhenLocalAddrsUnknown(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[{"address":"192.168.1.99:0/222"}]}`)
	b := newFenceBackend(dir, run)
	b.localClients = func() (map[string]bool, error) { return nil, errors.New("sysfs unreadable") }

	err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{
		Volume:      bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"},
		StagingPath: filepath.Join(dir, "staging"),
		Block:       true,
		Exclusive:   true,
	})
	if err == nil {
		t.Fatal("expected NodeStage to fail when local addresses are unknown")
	}
	if got := run.blocklisted(); len(got) != 0 {
		t.Fatalf("must not blocklist anyone, got %v", got)
	}
	if n := run.mapCalls(); n != 0 {
		t.Fatalf("must not map before the fence succeeds, got %d map calls", n)
	}
}

// A map whose device never becomes ready must be unmapped before NodeStage
// returns -- even when the request context is what expired -- so the retry
// starts clean instead of finding (and fencing) this node's own leftover watcher.
func TestStageUnmapsWhenDeviceNeverReady(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	run.zeroSize = true
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "staging")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := b.NodeStage(ctx, &bardplugin.NodeStageRequest{
		Volume:      bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"},
		StagingPath: staging,
		Block:       true,
		Exclusive:   true,
	})
	if err == nil {
		t.Fatal("expected NodeStage to fail when the device never sizes")
	}
	if got := run.unmapped(); len(got) != 1 || got[0] != "/dev/nbd7" {
		t.Fatalf("expected the half-staged device to be unmapped, got %v\ncalls: %v", got, run.calls)
	}
	if len(run.mapped) != 0 {
		t.Fatalf("device still mapped after failed stage: %v", run.mapped)
	}
	if dev := b.lookupDevice(staging); dev != "" {
		t.Fatalf("no device record should remain after a failed stage, got %q", dev)
	}
	if _, err := os.Stat(b.deviceRecordPath(staging) + pendingSuffix); !os.IsNotExist(err) {
		t.Fatalf("no pending ownership after successful unmap: %v", err)
	}
}

func setupKrbdSysfs(t *testing.T) {
	t.Helper()
	oldBus, oldBlock := sysBusRbdDir, sysBlockDir
	t.Cleanup(func() { sysBusRbdDir, sysBlockDir = oldBus, oldBlock })
	root := t.TempDir()
	sysBusRbdDir = filepath.Join(root, "devices")
	sysBlockDir = filepath.Join(root, "block")
	if err := os.MkdirAll(filepath.Join(sysBusRbdDir, "5"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sysBlockDir, "rbd5"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sysBlockDir, "rbd5", "diskseq"), []byte("101\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setupPendingKrbd(t *testing.T, b *Backend, staging string, vol bardplugin.VolumeRef) {
	t.Helper()
	setupKrbdSysfs(t)
	if saved, err := b.savePendingMap(staging, vol, "/dev/rbd5", mounterKRBD); err != nil || !saved {
		t.Fatalf("save pending krbd map: saved=%v err=%v", saved, err)
	}
}

func TestStageRecoversOnlyReturnedKrbdMap(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	run.showmapped = `[{"pool":"replicapool","name":"img","snap":"-","device":"/dev/rbd5"},` +
		`{"pool":"replicapool","name":"img","snap":"-","device":"/dev/rbd6"},` +
		`{"pool":"replicapool","name":"img","snap":"s1","device":"/dev/rbd7"}]`
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
	setupPendingKrbd(t, b, staging, vol)
	if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}); err != nil {
		t.Fatal(err)
	}
	if got := run.unmapped(); len(got) != 1 || got[0] != "/dev/rbd5" {
		t.Fatalf("only the returned map may be recovered, got %v", got)
	}
	if _, err := os.Stat(b.deviceRecordPath(staging) + pendingSuffix); !os.IsNotExist(err) {
		t.Fatalf("pending ownership not cleared after recording: %v", err)
	}
}

func TestStageRecoversMapRetainedAfterFailedCleanup(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	run.mapDev = "/dev/rbd5"
	run.zeroSize = true
	run.unmapErr = errors.New("unmap failed")
	run.showmapped = `[{"pool":"replicapool","name":"img","snap":"-","device":"/dev/rbd5"}]`
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
	setupKrbdSysfs(t)
	req := &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := b.NodeStage(ctx, req); err == nil {
		t.Fatal("first stage must fail on an unsized device")
	}
	if _, err := os.Stat(b.deviceRecordPath(staging) + pendingSuffix); err != nil {
		t.Fatalf("failed cleanup must retain ownership: %v", err)
	}
	run.unmapErr = nil
	run.zeroSize = false
	if err := b.NodeStage(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := run.unmapped(); len(got) != 2 || got[0] != "/dev/rbd5" || got[1] != "/dev/rbd5" {
		t.Fatalf("expected failed immediate cleanup and exact orphan recovery, got %v", got)
	}
	if n := run.mapCalls(); n != 2 {
		t.Fatalf("expected fresh map after recovery, got %d map calls", n)
	}
}

// Neither a legacy pre-map marker nor a failed fence/map grants ownership of
// preexisting maps, even when the same image is already bound as raw block.
func TestStagePreMapFailureLeavesExistingMap(t *testing.T) {
	for _, failure := range []string{"fence", "map"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			run := newFenceRunner(`{"watchers":[]}`)
			run.showmapped = `[{"pool":"replicapool","name":"img","device":"/dev/rbd5"}]`
			if failure == "map" {
				run.mapErr = errors.New("map failed")
			} else {
				run.watchers = `bad status`
			}
			b := newFenceBackend(dir, run)
			staging := filepath.Join(dir, "stage")
			if err := os.MkdirAll(b.stateDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(b.deviceRecordPath(staging)+pendingSuffix, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			req := &bardplugin.NodeStageRequest{Volume: bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}, StagingPath: staging, Block: true, Exclusive: true}
			if err := b.NodeStage(context.Background(), req); err == nil {
				t.Fatal("pre-map failure must fail stage")
			}
			run.watchers = `{"watchers":[]}`
			run.mapErr = nil
			if err := b.NodeStage(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if got := run.unmapped(); len(got) != 0 {
				t.Fatalf("preexisting raw-block bind must not be unmapped: %v", got)
			}
		})
	}
}

func TestStageDoesNotRecoverUnidentifiableNBDMap(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	run.nbdMapped = `[{"pool":"replicapool","image":"img","device":"/dev/nbd3"}]`
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	if err := os.MkdirAll(b.stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.deviceRecordPath(staging)+pendingSuffix, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
	if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}); err != nil {
		t.Fatal(err)
	}
	if got := run.unmapped(); len(got) != 0 {
		t.Fatalf("unowned NBD raw-block bind must not be unmapped: %v", got)
	}
	for _, call := range run.calls {
		if call[0] == "rbd-nbd" && has(call, "list-mapped") {
			t.Fatalf("recovery must not scan unrelated NBD maps: %v", call)
		}
	}
}

func TestStageLeavesAmbiguousPendingMaps(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *Backend, *fenceRunner, string)
	}{
		{"different-instance", func(t *testing.T, b *Backend, r *fenceRunner, stage string) {
			vol := bardplugin.VolumeRef{Instance: "west", Location: "replicapool", Name: "img"}
			if _, err := b.savePendingMap(stage, vol, "/dev/rbd5", mounterKRBD); err != nil {
				t.Fatal(err)
			}
		}},
		{"reused-device", func(t *testing.T, b *Backend, r *fenceRunner, stage string) {
			if err := os.WriteFile(filepath.Join(sysBlockDir, "rbd5", "diskseq"), []byte("102\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"different-boot", func(t *testing.T, b *Backend, r *fenceRunner, stage string) {
			path := b.deviceRecordPath(stage) + pendingSuffix
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var p pendingMap
			if err := json.Unmarshal(data, &p); err != nil {
				t.Fatal(err)
			}
			p.BootID = "previous-boot"
			data, err = json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"different-namespace", func(t *testing.T, b *Backend, r *fenceRunner, stage string) {
			r.showmapped = `[{"pool":"replicapool","namespace":"other","name":"img","device":"/dev/rbd5"}]`
		}},
		{"recorded-elsewhere", func(t *testing.T, b *Backend, r *fenceRunner, stage string) {
			if err := b.recordDevice("/other/stage", deviceRecord{Device: "/dev/rbd5"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"mounted", func(t *testing.T, b *Backend, r *fenceRunner, stage string) {
			r.mountedDev = map[string]string{"/dev/rbd5": "/some/old/mount"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			run := newFenceRunner(`{"watchers":[]}`)
			run.showmapped = `[{"pool":"replicapool","name":"img","device":"/dev/rbd5"}]`
			b := newFenceBackend(dir, run)
			staging := filepath.Join(dir, "stage")
			vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
			setupPendingKrbd(t, b, staging, vol)
			tc.change(t, b, run, staging)
			if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}); err != nil {
				t.Fatal(err)
			}
			if got := run.unmapped(); len(got) != 0 {
				t.Fatalf("ambiguous or in-use map must be retained: %v", got)
			}
		})
	}
}

// Sysfs directory inode/ctime can change after cache eviction without a new
// mapping; the gendisk's diskseq remains the ownership identity.
func TestStageRecoversWithRecreatedSysfsDirectory(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	run.showmapped = `[{"pool":"replicapool","name":"img","device":"/dev/rbd5"}]`
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
	setupPendingKrbd(t, b, staging, vol)
	if err := os.Rename(filepath.Join(sysBusRbdDir, "5"), filepath.Join(sysBusRbdDir, "old-map")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(sysBusRbdDir, "5"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}); err != nil {
		t.Fatal(err)
	}
	if got := run.unmapped(); len(got) != 1 || got[0] != "/dev/rbd5" {
		t.Fatalf("same diskseq should allow exact-map recovery despite sysfs inode change: %v", got)
	}
}

func TestPendingKrbdWithoutDiskseqLeavesMapAlone(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	run.showmapped = `[{"pool":"replicapool","name":"img","device":"/dev/rbd5"}]`
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
	setupKrbdSysfs(t)
	if err := os.Remove(filepath.Join(sysBlockDir, "rbd5", "diskseq")); err != nil {
		t.Fatal(err)
	}
	if saved, err := b.savePendingMap(staging, vol, "/dev/rbd5", mounterKRBD); err != nil || saved {
		t.Fatalf("unidentifiable mapping must not get pending ownership: saved=%v err=%v", saved, err)
	}
	if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}); err != nil {
		t.Fatal(err)
	}
	if got := run.unmapped(); len(got) != 0 {
		t.Fatalf("unidentifiable mapping must be left alone: %v", got)
	}
}

func TestStageIgnoresLegacyPendingIdentity(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	run.showmapped = `[{"pool":"replicapool","name":"img","device":"/dev/rbd5"}]`
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
	setupKrbdSysfs(t)
	if err := os.MkdirAll(b.stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	old := `{"volume":{"instance":"east","location":"replicapool","name":"img"},"device":"/dev/rbd5","mounter":"krbd","bootID":"old","inode":123,"ctime":{"Sec":1,"Nsec":1}}`
	if err := os.WriteFile(b.deviceRecordPath(staging)+pendingSuffix, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}); err != nil {
		t.Fatal(err)
	}
	if got := run.unmapped(); len(got) != 0 {
		t.Fatalf("old inode/ctime ownership cannot authorize recovery: %v", got)
	}
}

func TestStageUnreadableOwnershipFailsSafe(t *testing.T) {
	for _, invalid := range []string{"corrupt", "unreadable"} {
		t.Run(invalid, func(t *testing.T) {
			dir := t.TempDir()
			run := newFenceRunner(`{"watchers":[]}`)
			b := newFenceBackend(dir, run)
			staging := filepath.Join(dir, "stage")
			if err := os.MkdirAll(b.stateDir, 0o750); err != nil {
				t.Fatal(err)
			}
			path := b.deviceRecordPath(staging) + pendingSuffix
			if invalid == "corrupt" {
				if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(path, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}, StagingPath: staging, Block: true}); err == nil {
				t.Fatal("unreadable ownership must fail stage")
			}
			if run.mapCalls() != 0 || len(run.unmapped()) != 0 {
				t.Fatalf("unreadable ownership must not map or unmap: %v", run.calls)
			}
		})
	}
}

func TestStageUnreadableDeviceRecordPreventsRecovery(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	vol := bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"}
	setupPendingKrbd(t, b, staging, vol)
	if err := os.Mkdir(b.deviceRecordPath("/another/stage"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := b.NodeStage(context.Background(), &bardplugin.NodeStageRequest{Volume: vol, StagingPath: staging, Block: true}); err == nil {
		t.Fatal("unreadable committed record must prevent recovery")
	}
	if run.mapCalls() != 0 || len(run.unmapped()) != 0 {
		t.Fatalf("unreadable record must not map or unmap: %v", run.calls)
	}
}

func TestReleaseMapKeepsOwnershipOnFailedCleanup(t *testing.T) {
	for _, cause := range []string{"unmap", "probe"} {
		t.Run(cause, func(t *testing.T) {
			dir := t.TempDir()
			run := newFenceRunner(`{"watchers":[]}`)
			b := newFenceBackend(dir, run)
			staging := filepath.Join(dir, "stage")
			setupPendingKrbd(t, b, staging, bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"})
			if cause == "unmap" {
				run.unmapErr = errors.New("unmap failed")
			} else {
				run.probeErr = errors.New("probe failed")
			}
			b.releaseMap(context.Background(), staging, "/dev/rbd5", mounterKRBD, "", true)
			if _, err := os.Stat(b.deviceRecordPath(staging) + pendingSuffix); err != nil {
				t.Fatalf("cleanup failure must retain ownership: %v", err)
			}
		})
	}
}

func TestReleaseMapClearsOwnershipAfterKrbdDeviceDisappears(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	setupPendingKrbd(t, b, staging, bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"})
	run.probeErr = errors.New("blockdev: cannot open /dev/rbd5")
	run.onUnmap = func() {
		if err := os.RemoveAll(filepath.Join(sysBusRbdDir, "5")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(sysBlockDir, "rbd5")); err != nil {
			t.Fatal(err)
		}
	}
	b.releaseMap(context.Background(), staging, "/dev/rbd5", mounterKRBD, "", true)
	if _, err := os.Stat(b.deviceRecordPath(staging) + pendingSuffix); !os.IsNotExist(err) {
		t.Fatalf("unmapped krbd device must clear ownership after sysfs removal: %v", err)
	}
}

func TestReleaseMapRetainsOwnershipWhenOnlyOneSysfsEntryDisappears(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	setupPendingKrbd(t, b, staging, bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"})
	run.probeErr = errors.New("blockdev unavailable")
	run.onUnmap = func() {
		if err := os.RemoveAll(filepath.Join(sysBlockDir, "rbd5")); err != nil {
			t.Fatal(err)
		}
	}
	b.releaseMap(context.Background(), staging, "/dev/rbd5", mounterKRBD, "", true)
	if _, err := os.Stat(b.deviceRecordPath(staging) + pendingSuffix); err != nil {
		t.Fatalf("partial sysfs disappearance is ambiguous: %v", err)
	}
}

func TestReleaseUnidentifiableMapPreservesPreviousOwnership(t *testing.T) {
	dir := t.TempDir()
	run := newFenceRunner(`{"watchers":[]}`)
	b := newFenceBackend(dir, run)
	staging := filepath.Join(dir, "stage")
	setupPendingKrbd(t, b, staging, bardplugin.VolumeRef{Instance: "east", Location: "replicapool", Name: "img"})
	// A later NBD map has no stable identity. Even if its immediate cleanup
	// succeeds, it must not erase the earlier krbd map's pending record.
	b.releaseMap(context.Background(), staging, "/dev/nbd7", mounterNBD, "", false)
	if _, err := os.Stat(b.deviceRecordPath(staging) + pendingSuffix); err != nil {
		t.Fatalf("cleanup of a different map removed pending ownership: %v", err)
	}
}

// Overlapping NodeStage calls for one staging path (a retry that core sent after
// giving up on the first, which the plugin is still running) are serialized.
func TestNodeStageSerializedPerStagingPath(t *testing.T) {
	b := newFenceBackend(t.TempDir(), newFenceRunner(`{"watchers":[]}`))
	release := b.lockStaging("/stage/a")
	entered := make(chan struct{})
	go func() {
		defer close(entered)
		b.lockStaging("/stage/a")()
	}()
	other := make(chan struct{})
	go func() { // a different staging path is not blocked
		defer close(other)
		b.lockStaging("/stage/b")()
	}()
	select {
	case <-other:
	case <-time.After(2 * time.Second):
		t.Fatal("a different staging path was blocked")
	}
	select {
	case <-entered:
		t.Fatal("second stage of the same path entered while the first held the lock")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("second stage never entered after the first released")
	}
}
