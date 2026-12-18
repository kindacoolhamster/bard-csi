package sharedfsplugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/kindacoolhamster/bard-csi/internal/bindmount"
	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

// Keep the bind below the kubelet staging path: a bind at the staging path
// itself makes kubelet count the host filesystem mount as a volume reference.
const stagedVolumeDir = ".bard-sharedfs"

func stagingBindPath(base string) (string, error) {
	if !filepath.IsAbs(base) || filepath.Clean(base) != base || base == "/" {
		return "", bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: invalid staging path %q", base)
	}
	path := "/"
	for part := range strings.SplitSeq(base[1:], "/") {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: staging path component %q is not a directory", path)
		}
	}
	mounted, err := bindmount.IsMountPoint("sharedfs", base)
	if err != nil {
		return "", err
	}
	if mounted {
		return "", bardplugin.Errorf(bardplugin.CodeAlreadyExists, "sharedfs: staging path %q is already a mount point", base)
	}
	return filepath.Join(base, stagedVolumeDir), nil
}

func validateNodeVolume(fsType string, block bool) error {
	if block || (fsType != "" && fsType != "sharedfs") {
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: only sharedfs filesystem volumes are supported")
	}
	return nil
}

func (b *Backend) NodeStage(_ context.Context, req *bardplugin.NodeStageRequest) error {
	if err := validateNodeVolume(req.FsType, req.Block); err != nil {
		return err
	}
	stage, err := stagingBindPath(req.StagingPath)
	if err != nil {
		return err
	}
	src, err := b.dataPath(req.Volume)
	if err != nil {
		return err
	}
	return bindmount.Bind("sharedfs", src, stage, req.Readonly, req.MountFlags)
}

func (b *Backend) NodePublish(_ context.Context, req *bardplugin.NodePublishRequest) error {
	if err := validateNodeVolume(req.FsType, req.Block); err != nil {
		return err
	}
	stage, err := stagingBindPath(req.StagingPath)
	if err != nil {
		return err
	}
	src, err := b.dataPath(req.Volume)
	if err != nil {
		return err
	}
	mounted, err := bindmount.IsMountPoint("sharedfs", stage)
	if err != nil {
		return err
	}
	if !mounted {
		return bardplugin.Errorf(bardplugin.CodeAlreadyExists, "sharedfs: %q is not a staging bind", stage)
	}
	if err := bindmount.Verify("sharedfs", src, stage); err != nil {
		return err
	}
	return bindmount.Bind("sharedfs", stage, req.TargetPath, req.Readonly, req.MountFlags)
}

func (b *Backend) unbind(ref bardplugin.VolumeRef, path string) error {
	return bindmount.Unbind("sharedfs", path, func() (string, error) {
		return b.dataPath(ref)
	})
}

func (b *Backend) NodeUnstage(_ context.Context, req *bardplugin.NodeUnstageRequest) error {
	stage, err := stagingBindPath(req.StagingPath)
	if err != nil {
		return err
	}
	if err := b.unbind(req.Volume, stage); err != nil {
		return err
	}
	if err := unix.Rmdir(stage); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("sharedfs: remove staging directory %q: %w", stage, err)
	}
	return nil
}

func (b *Backend) NodeUnpublish(_ context.Context, req *bardplugin.NodeUnpublishRequest) error {
	return b.unbind(req.Volume, req.TargetPath)
}
