package btrfsplugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func testBackend(t *testing.T) *Backend {
	t.Helper()
	return &Backend{instance: "local", root: t.TempDir(), run: func(_ context.Context, args ...string) error {
		path := args[len(args)-1]
		switch args[1] {
		case "create", "snapshot":
			return os.Mkdir(path, 0o755)
		case "limit":
			_, err := os.Stat(path)
			return err
		case "delete":
			return os.Remove(path)
		default:
			t.Fatalf("unexpected btrfs command: %v", args)
			return nil
		}
	}}
}

func requireCode(t *testing.T, err error, want bardplugin.ErrorCode) {
	t.Helper()
	var status *bardplugin.StatusError
	if !errors.As(err, &status) || status.Code != want {
		t.Fatalf("want %s, got %v", want, err)
	}
}

func createVolume(t *testing.T, b *Backend, name string) bardplugin.VolumeRef {
	t.Helper()
	v, err := b.CreateVolume(t.Context(), &bardplugin.CreateVolumeRequest{Instance: b.instance, Name: name, CapacityBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	return bardplugin.VolumeRef{Instance: b.instance, Name: v.Name}
}

func TestResumeCloneAfterQuotaFailure(t *testing.T) {
	b := testBackend(t)
	src := createVolume(t, b, "source")
	req := &bardplugin.CreateVolumeRequest{Instance: b.instance, Name: "copy", SourceVolume: &src, CapacityBytes: 8192}
	run := b.run
	quotaErr := errors.New("quotas disabled")
	b.run = func(ctx context.Context, args ...string) error {
		if args[0] == "qgroup" {
			return quotaErr
		}
		return run(ctx, args...)
	}
	if _, err := b.CreateVolume(t.Context(), req); !errors.Is(err, quotaErr) {
		t.Fatalf("quota failure must fail the create: %v", err)
	}
	list, err := b.ListVolumes(t.Context(), nil)
	if err != nil || len(list.Entries) != 1 || list.Entries[0].Volume != src {
		t.Fatalf("pending volume visible: %+v, %v", list, err)
	}
	// Simulate restart after the point-in-time copy was taken. Only quota
	// application can run: the original may no longer exist.
	restarted := &Backend{instance: b.instance, root: b.root, run: func(ctx context.Context, args ...string) error {
		if args[0] != "qgroup" || args[2] != "8192" {
			t.Fatalf("unexpected retry operation: %v", args)
		}
		return run(ctx, args...)
	}}
	wrong := *req
	wrong.SourceVolume = nil
	_, err = restarted.CreateVolume(t.Context(), &wrong)
	requireCode(t, err, bardplugin.CodeAlreadyExists)
	v, err := restarted.CreateVolume(t.Context(), req)
	if err != nil || v.CapacityBytes != 8192 {
		t.Fatalf("resume: %+v, %v", v, err)
	}
}

func TestSnapshotReplayAndSourceConflict(t *testing.T) {
	b := testBackend(t)
	a := createVolume(t, b, "a")
	other := createVolume(t, b, "other")
	req := &bardplugin.CreateSnapshotRequest{Name: "cut", SourceVolume: a}
	first, err := b.CreateSnapshot(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteVolume(t.Context(), &bardplugin.DeleteVolumeRequest{Volume: a}); err != nil {
		t.Fatal(err)
	}
	again, err := b.CreateSnapshot(t.Context(), req)
	if err != nil || *again != *first {
		t.Fatalf("replay after source deletion: %+v, %v", again, err)
	}
	req.SourceVolume = other
	_, err = b.CreateSnapshot(t.Context(), req)
	requireCode(t, err, bardplugin.CodeAlreadyExists)
	snap := bardplugin.VolumeRef{Instance: b.instance, Name: first.Name}
	restore, err := b.CreateVolume(t.Context(), &bardplugin.CreateVolumeRequest{Instance: b.instance, Name: "new", SourceSnapshot: &snap})
	if err != nil || restore.CapacityBytes != first.SizeBytes {
		t.Fatalf("restore: %+v, %v", restore, err)
	}
}

func TestDeleteOnlyOwnedVolume(t *testing.T) {
	b := testBackend(t)
	v := createVolume(t, b, "v")
	b.run = func(context.Context, ...string) error {
		t.Fatal("unexpected btrfs operation")
		return nil
	}
	for _, bad := range []bardplugin.VolumeRef{
		{Instance: "other", Name: v.Name},
		{Instance: b.instance, Name: "../" + v.Name},
		{Instance: b.instance, Location: "other", Name: v.Name},
		b.ref(snapshot, "cut"),
	} {
		requireCode(t, b.DeleteVolume(t.Context(), &bardplugin.DeleteVolumeRequest{Volume: bad}), bardplugin.CodeInvalidArg)
	}
	if err := b.DeleteVolume(t.Context(), &bardplugin.DeleteVolumeRequest{Volume: bardplugin.VolumeRef{Instance: b.instance, Name: "unknown"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(b.root, v.Name, "meta.json")); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteVolume(t.Context(), &bardplugin.DeleteVolumeRequest{Volume: v}); err == nil {
		t.Fatal("unrecorded subvolume must not be deleted")
	}
}

func TestExpandNeverShrinks(t *testing.T) {
	b := testBackend(t)
	v := createVolume(t, b, "v")
	for _, n := range []int64{8192, 8192, 4096} {
		out, err := b.ExpandVolume(t.Context(), &bardplugin.ExpandVolumeRequest{Volume: v, NewSizeBytes: n})
		if err != nil || out.CapacityBytes != 8192 || out.NodeExpansionRequired {
			t.Fatalf("expand to %d: %+v, %v", n, out, err)
		}
	}
}
