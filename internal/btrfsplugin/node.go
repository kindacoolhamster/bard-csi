package btrfsplugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kindacoolhamster/bard-csi/internal/bindmount"
	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func (b *Backend) dataPath(ref bardplugin.VolumeRef) (string, error) {
	dir, err := b.path(ref, volume)
	if err != nil {
		return "", err
	}
	if _, err := readRecord(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "data")
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("btrfs: expected a subvolume directory at %s", path)
	}
	return path, nil
}

func (b *Backend) NodeStage(_ context.Context, req *bardplugin.NodeStageRequest) error {
	if req.Block || (req.FsType != "" && req.FsType != "btrfs") {
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: only Btrfs filesystem volumes are supported")
	}
	src, err := b.dataPath(req.Volume)
	if err != nil {
		return err
	}
	return bindmount.Bind("btrfs", src, req.StagingPath, req.Readonly, req.MountFlags)
}

func (b *Backend) NodePublish(_ context.Context, req *bardplugin.NodePublishRequest) error {
	if req.Block || (req.FsType != "" && req.FsType != "btrfs") {
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: only Btrfs filesystem volumes are supported")
	}
	src, err := b.dataPath(req.Volume)
	if err != nil {
		return err
	}
	if err := bindmount.Verify("btrfs", src, req.StagingPath); err != nil {
		return err
	}
	return bindmount.Bind("btrfs", req.StagingPath, req.TargetPath, req.Readonly, req.MountFlags)
}

func (b *Backend) unbind(ref bardplugin.VolumeRef, path string) error {
	return bindmount.Unbind("btrfs", path, func() (string, error) {
		return b.dataPath(ref)
	})
}

func (b *Backend) NodeUnstage(_ context.Context, req *bardplugin.NodeUnstageRequest) error {
	return b.unbind(req.Volume, req.StagingPath)
}

func (b *Backend) NodeUnpublish(_ context.Context, req *bardplugin.NodeUnpublishRequest) error {
	return b.unbind(req.Volume, req.TargetPath)
}

func (b *Backend) NodeExpand(_ context.Context, req *bardplugin.NodeExpandRequest) (*bardplugin.NodeExpandResponse, error) {
	dir, err := b.path(req.Volume, volume)
	if err != nil {
		return nil, err
	}
	r, err := readRecord(dir)
	if err != nil {
		return nil, err
	}
	return &bardplugin.NodeExpandResponse{CapacityBytes: r.Capacity}, nil
}
