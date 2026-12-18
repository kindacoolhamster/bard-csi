package sharedfsplugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func newTestBackend(t *testing.T) *Backend {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, markerName), []byte("east\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := New("east", root)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func requireCode(t *testing.T, err error, code bardplugin.ErrorCode) {
	t.Helper()
	var status *bardplugin.StatusError
	if !errors.As(err, &status) || status.Code != code {
		t.Fatalf("got %v, want status code %s", err, code)
	}
}

func createTestVolume(t *testing.T, b *Backend, name string, size int64) (*bardplugin.CreateVolumeResponse, bardplugin.VolumeRef) {
	t.Helper()
	resp, err := b.CreateVolume(context.Background(), &bardplugin.CreateVolumeRequest{
		Instance: b.instance, Name: name, CapacityBytes: size,
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp, bardplugin.VolumeRef{Instance: b.instance, Name: resp.Name}
}

func TestNewRejectsUnsafeRootAndMarker(t *testing.T) {
	for _, instance := range []string{"", "UPPER", "-east", "east-", strings.Repeat("a", 64)} {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), []byte(instance), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := New(instance, root); err == nil {
			t.Errorf("New accepted invalid instance %q", instance)
		}
	}

	t.Run("wrong marker", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), []byte("west\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := New("east", root); err == nil {
			t.Fatal("New accepted a marker for another instance")
		}
	})
	t.Run("marker symlink", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "target")
		if err := os.WriteFile(target, []byte("east"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(root, markerName)); err != nil {
			t.Fatal(err)
		}
		if _, err := New("east", root); err == nil {
			t.Fatal("New accepted a marker symlink")
		}
	})
	t.Run("public root", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), []byte("east"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := New("east", root); err == nil {
			t.Fatal("New accepted a non-private root")
		}
	})
	t.Run("root symlink", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "root")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), []byte("east"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(parent, "link")
		if err := os.Symlink(root, link); err != nil {
			t.Fatal(err)
		}
		if _, err := New("east", link); err == nil {
			t.Fatal("New accepted a root symlink")
		}
	})
}

func TestNewSucceedsWhileMutationLockHeld(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, markerName)
	if err := os.WriteFile(marker, []byte("east\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(marker, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := New("east", root); err != nil {
		t.Fatalf("startup must not contend on the mutation lock: %v", err)
	}
}

func TestPrivateDirectoriesRequireEffectiveOwner(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(root, &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid == 0 {
		st.Uid = 1
	} else {
		st.Uid = 0
	}
	if err := checkPrivateDirectory(root, &st); err == nil {
		t.Fatal("private directory owned by another user was accepted")
	}
}

func TestCreateIsAtomicAdvisoryAndIdempotent(t *testing.T) {
	b := newTestBackend(t)
	resp, ref := createTestVolume(t, b, "pvc-name", 0)
	if resp.CapacityBytes != defaultCapacity {
		t.Fatalf("default capacity = %d, want %d", resp.CapacityBytes, defaultCapacity)
	}
	if !volumeName.MatchString(resp.Name) {
		t.Fatalf("non-compact volume reference %q", resp.Name)
	}
	path, err := b.dataPath(ref)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0o777 {
		t.Fatalf("data mode = %v, want writable directory 0777", fi.Mode())
	}
	if _, err := os.Stat(filepath.Join(path, "meta.json")); !os.IsNotExist(err) {
		t.Fatal("metadata must not be exposed in the data directory")
	}
	if _, err := os.Stat(b.recordPath(ref.Name)); err != nil {
		t.Fatalf("separate metadata missing: %v", err)
	}
	again, err := b.CreateVolume(context.Background(), &bardplugin.CreateVolumeRequest{
		Instance: "east", Name: "pvc-name", CapacityBytes: defaultCapacity, FsType: "sharedfs",
	})
	if err != nil || again.Name != resp.Name || again.Location != resp.Location ||
		again.CapacityBytes != resp.CapacityBytes {
		t.Fatalf("compatible retry = %+v, %v; want %+v", again, err, resp)
	}
	_, err = b.CreateVolume(context.Background(), &bardplugin.CreateVolumeRequest{
		Instance: "east", Name: "pvc-name", CapacityBytes: defaultCapacity + 1,
	})
	requireCode(t, err, bardplugin.CodeAlreadyExists)
}

func TestCreateResumesAfterInterruptedDirectoryCreation(t *testing.T) {
	b := newTestBackend(t)
	req := &bardplugin.CreateVolumeRequest{Instance: "east", Name: "interrupted", CapacityBytes: 4096}
	ref := b.ref(req.Name)
	record := volumeRecord{
		Version: recordVersion, Instance: b.instance, ID: ref.Name,
		RequestName: req.Name, RequestedBytes: req.CapacityBytes,
		CapacityBytes: req.CapacityBytes, FsType: "sharedfs",
	}
	if err := writeRecordAtomic(b.recordPath(ref.Name)+".pending", record); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(b.dataRoot(), ref.Name)
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}

	resp, err := b.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Name != ref.Name {
		t.Fatalf("resumed name = %q, want %q", resp.Name, ref.Name)
	}
	fi, err := os.Stat(data)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o777 {
		t.Fatalf("recovered data mode = %04o, want 0777", fi.Mode().Perm())
	}
	if _, err := os.Stat(b.recordPath(ref.Name) + ".pending"); !os.IsNotExist(err) {
		t.Fatalf("pending record remains after retry: %v", err)
	}
	if _, err := os.Stat(b.recordPath(ref.Name)); err != nil {
		t.Fatalf("published record missing after retry: %v", err)
	}
}

func TestCreateRejectsUnsupportedInputs(t *testing.T) {
	b := newTestBackend(t)
	src := bardplugin.VolumeRef{Instance: "east", Name: "vol-00000000000000000000000000000000"}
	tests := []bardplugin.CreateVolumeRequest{
		{Instance: "west", Name: "v"},
		{Instance: "east", Name: "v", CapacityBytes: -1},
		{Instance: "east", Name: "v", FsType: "ext4"},
		{Instance: "east", Name: "v", SourceVolume: &src},
		{Instance: "east", Name: "v", SourceSnapshot: &src},
		{Instance: "east", Name: "v", MutableParams: map[string]string{"x": "y"}},
		{Instance: "east", Name: strings.Repeat("x", maxRequestName+1)},
	}
	for _, req := range tests {
		if _, err := b.CreateVolume(context.Background(), &req); err == nil {
			t.Errorf("CreateVolume accepted %+v", req)
		} else {
			requireCode(t, err, bardplugin.CodeInvalidArg)
		}
	}
}

func TestMetadataRejectsFIFOAndRequestHashMismatch(t *testing.T) {
	b := newTestBackend(t)
	fifo := filepath.Join(b.metadataRoot(), "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegularFile(fifo); err == nil {
		t.Fatal("FIFO metadata was accepted")
	}

	ref := b.ref("expected")
	record := volumeRecord{
		Version: recordVersion, Instance: b.instance, ID: ref.Name,
		RequestName: "different", CapacityBytes: 4096, FsType: "sharedfs",
	}
	path := b.recordPath(ref.Name) + ".pending"
	if err := writeRecordAtomic(path, record); err != nil {
		t.Fatal(err)
	}
	if _, err := b.readRecord(path, ref.Name); err == nil {
		t.Fatal("metadata whose request name does not hash to its ID was accepted")
	}
	if err := os.Rename(path, b.recordPath(ref.Name)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ListVolumes(context.Background(), nil); err == nil {
		t.Fatal("ListVolumes hid a corrupt committed record")
	}
}

func TestMarkerIsRevalidatedForOperations(t *testing.T) {
	b := newTestBackend(t)
	_, ref := createTestVolume(t, b, "v", 4096)
	if err := os.WriteFile(filepath.Join(b.root, markerName), []byte("west\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.dataPath(ref); err == nil {
		t.Fatal("dataPath accepted a changed marker")
	}
	if err := b.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{Volume: ref}); err == nil {
		t.Fatal("DeleteVolume accepted a changed marker")
	}
	if _, err := b.ListVolumes(context.Background(), nil); err == nil {
		t.Fatal("ListVolumes accepted a changed marker")
	}
}

func TestMutationLockIsNonblocking(t *testing.T) {
	b := newTestBackend(t)
	f, err := os.OpenFile(filepath.Join(b.root, markerName), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CreateVolume(context.Background(), &bardplugin.CreateVolumeRequest{
		Instance: "east", Name: "v",
	}); err == nil {
		t.Fatal("CreateVolume waited for or bypassed the shared lock")
	}
}

func TestDeleteOnlyRecordedDataAndRestarts(t *testing.T) {
	b := newTestBackend(t)
	_, ref := createTestVolume(t, b, "v", 4096)
	path, err := b.dataPath(ref)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(b.root, "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "payload"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(path, "link")); err != nil {
		t.Fatal(err)
	}
	record := b.recordPath(ref.Name)
	if err := os.Rename(record, record+".deleting"); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{Volume: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("data still exists after delete: %v", err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "keep" {
		t.Fatalf("delete followed child symlink: %q, %v", data, err)
	}
	if err := b.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{Volume: ref}); err != nil {
		t.Fatalf("idempotent delete: %v", err)
	}
}

func TestDeleteAbsentConformanceNameWithoutJoiningIt(t *testing.T) {
	b := newTestBackend(t)
	_, err := b.dataPath(b.ref("never-created"))
	requireCode(t, err, bardplugin.CodeNotFound)
	if err := b.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{
		Volume: bardplugin.VolumeRef{Instance: "east", Name: "conf-123-never-created"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []bardplugin.VolumeRef{
		{Instance: "west", Name: "conf-123-never-created"},
		{Instance: "east", Location: "elsewhere", Name: "conf-123-never-created"},
		{Instance: "east", Name: "../outside"},
		{Instance: "east", Name: "/outside"},
	} {
		requireCode(t, b.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{Volume: ref}), bardplugin.CodeInvalidArg)
	}
}

func TestDeleteRefusesUnrecordedOrSymlinkData(t *testing.T) {
	b := newTestBackend(t)
	_, ref := createTestVolume(t, b, "v", 4096)
	path := filepath.Join(b.dataRoot(), ref.Name)
	if err := os.Remove(b.recordPath(ref.Name)); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{Volume: ref}); err == nil {
		t.Fatal("DeleteVolume removed or adopted unrecorded data")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("unrecorded data was changed: %v", err)
	}

	b2 := newTestBackend(t)
	_, ref2 := createTestVolume(t, b2, "v", 4096)
	path2 := filepath.Join(b2.dataRoot(), ref2.Name)
	if err := os.Remove(path2); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(b2.root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path2); err != nil {
		t.Fatal(err)
	}
	if err := b2.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{Volume: ref2}); err == nil {
		t.Fatal("DeleteVolume accepted a data-path symlink")
	}
	if _, err := os.Lstat(path2); err != nil {
		t.Fatalf("data symlink was removed: %v", err)
	}

	b3 := newTestBackend(t)
	ref3 := b3.ref("interrupted")
	record3 := volumeRecord{
		Version: recordVersion, Instance: b3.instance, ID: ref3.Name,
		RequestName: "interrupted", CapacityBytes: 4096, FsType: "sharedfs",
	}
	pending3 := b3.recordPath(ref3.Name) + ".pending"
	if err := writeRecordAtomic(pending3, record3); err != nil {
		t.Fatal(err)
	}
	data3 := filepath.Join(b3.dataRoot(), ref3.Name)
	if err := os.Mkdir(data3, 0o700); err != nil {
		t.Fatal(err)
	}
	payload3 := filepath.Join(data3, "uncertain")
	if err := os.WriteFile(payload3, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b3.DeleteVolume(context.Background(), &bardplugin.DeleteVolumeRequest{Volume: ref3}); err == nil {
		t.Fatal("DeleteVolume removed nonempty uncommitted data")
	}
	if _, err := os.Stat(payload3); err != nil {
		t.Fatalf("uncommitted data was changed: %v", err)
	}
	if _, err := os.Stat(pending3); err != nil {
		t.Fatalf("pending ownership record was changed: %v", err)
	}
}

func TestOptionalReportingAndUnsupportedOperations(t *testing.T) {
	b := newTestBackend(t)
	resp, ref := createTestVolume(t, b, "v", 1234)
	list, err := b.ListVolumes(context.Background(), nil)
	if err != nil || len(list.Entries) != 1 || list.Entries[0].Volume != ref ||
		list.Entries[0].CapacityBytes != resp.CapacityBytes {
		t.Fatalf("ListVolumes = %+v, %v", list, err)
	}
	capacity, err := b.GetCapacity(context.Background(), &bardplugin.GetCapacityRequest{Instance: "east"})
	if err != nil || capacity.AvailableBytes <= 0 {
		t.Fatalf("GetCapacity = %+v, %v", capacity, err)
	}
	health, err := b.GetVolumeHealth(context.Background(), &bardplugin.GetVolumeHealthRequest{Volume: ref})
	if err != nil || health.Abnormal {
		t.Fatalf("healthy volume = %+v, %v", health, err)
	}
	for _, call := range []func() error{
		func() error {
			_, err := b.ExpandVolume(context.Background(), &bardplugin.ExpandVolumeRequest{Volume: ref})
			return err
		},
		func() error {
			_, err := b.CreateSnapshot(context.Background(), &bardplugin.CreateSnapshotRequest{SourceVolume: ref})
			return err
		},
		func() error {
			return b.DeleteSnapshot(context.Background(), &bardplugin.DeleteSnapshotRequest{})
		},
	} {
		requireCode(t, call(), bardplugin.CodeUnsupported)
	}
	if err := os.WriteFile(filepath.Join(b.root, markerName), []byte("wrong\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.ExpandVolume(context.Background(), &bardplugin.ExpandVolumeRequest{Volume: ref})
	requireCode(t, err, bardplugin.CodeUnsupported)
	if b.Info().Type != "sharedfs" || b.Info().Capabilities != (bardplugin.Capabilities{}) {
		t.Fatalf("unexpected info: %+v", b.Info())
	}
}
