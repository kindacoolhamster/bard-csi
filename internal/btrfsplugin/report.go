package btrfsplugin

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func (b *Backend) GetCapacity(_ context.Context, req *bardplugin.GetCapacityRequest) (*bardplugin.GetCapacityResponse, error) {
	if req.Instance != "" && req.Instance != b.instance {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: unknown instance %q", req.Instance)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(b.root, &fs); err != nil {
		return nil, err
	}
	return &bardplugin.GetCapacityResponse{AvailableBytes: int64(fs.Bavail) * int64(fs.Bsize)}, nil
}

func (b *Backend) GetVolumeHealth(_ context.Context, req *bardplugin.GetVolumeHealthRequest) (*bardplugin.GetVolumeHealthResponse, error) {
	dir, err := b.path(req.Volume, volume)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(filepath.Join(dir, "data"))
	if os.IsNotExist(err) || (err == nil && !fi.IsDir()) {
		return &bardplugin.GetVolumeHealthResponse{Abnormal: true, Message: "Btrfs volume directory missing"}, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := readRecord(dir); err != nil {
		return nil, err
	}
	return &bardplugin.GetVolumeHealthResponse{Message: "Btrfs volume accessible"}, nil
}

func (b *Backend) list(prefix string, add func(bardplugin.VolumeRef, record)) error {
	entries, err := os.ReadDir(b.root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !objectName.MatchString(name) {
			continue
		}
		r, err := readRecord(filepath.Join(b.root, name))
		if err != nil {
			return err
		}
		add(bardplugin.VolumeRef{Instance: b.instance, Name: name}, r)
	}
	return nil
}

func (b *Backend) ListVolumes(context.Context, *bardplugin.ListVolumesRequest) (*bardplugin.ListVolumesResponse, error) {
	out := &bardplugin.ListVolumesResponse{}
	err := b.list(volume, func(ref bardplugin.VolumeRef, r record) {
		out.Entries = append(out.Entries, bardplugin.VolumeListEntry{Volume: ref, CapacityBytes: r.Capacity})
	})
	return out, err
}

func (b *Backend) ListSnapshots(context.Context, *bardplugin.ListSnapshotsRequest) (*bardplugin.ListSnapshotsResponse, error) {
	out := &bardplugin.ListSnapshotsResponse{}
	err := b.list(snapshot, func(ref bardplugin.VolumeRef, r record) {
		out.Entries = append(out.Entries, bardplugin.SnapshotListEntry{
			Snapshot: ref, SourceVolume: bardplugin.VolumeRef{Instance: b.instance, Name: r.Source},
			SizeBytes: r.Capacity, CreationTimeUnix: r.Created, ReadyToUse: true,
		})
	})
	return out, err
}
