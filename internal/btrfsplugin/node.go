package btrfsplugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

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

func mountID(path string) (uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID|unix.STATX_TYPE, &st); err != nil {
		return 0, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return 0, fmt.Errorf("btrfs: cannot identify directory mount %s", path)
	}
	return st.Mnt_id, nil
}

func mounted(path string) (bool, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return false, bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: invalid mount path %q", path)
	}
	id, err := mountID(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	parent, err := mountID(filepath.Dir(path))
	return id != parent, err
}

func verifyBind(src, target string) error {
	a, err := os.Stat(src)
	if err != nil {
		return err
	}
	b, err := os.Stat(target)
	if err != nil {
		return err
	}
	if !os.SameFile(a, b) {
		return bardplugin.Errorf(bardplugin.CodeAlreadyExists, "btrfs: %s is not a bind of %s", target, src)
	}
	return nil
}

func bind(src, target string, readonly bool, options []string) error {
	var fs unix.Statfs_t
	if err := unix.Statfs(src, &fs); err != nil {
		return err
	}
	flags := uintptr(fs.Flags) & (unix.MS_RDONLY | unix.MS_NODEV | unix.MS_NOSUID | unix.MS_NOEXEC | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME)
	for _, opt := range strings.Split(strings.Join(options, ","), ",") {
		switch opt {
		case "", "defaults", "rw":
		case "ro":
			readonly = true
		case "noexec":
			flags |= unix.MS_NOEXEC
		case "nodev":
			flags |= unix.MS_NODEV
		case "nosuid":
			flags |= unix.MS_NOSUID
		case "noatime":
			flags = flags&^unix.MS_RELATIME | unix.MS_NOATIME
		default:
			return bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: unsupported bind option %q", opt)
		}
	}
	if readonly {
		flags |= unix.MS_RDONLY
	}
	exists, err := mounted(target)
	if err != nil {
		return err
	}
	if exists {
		if err := verifyBind(src, target); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(target, 0o750); err != nil {
			return err
		}
		if err := unix.Mount(src, target, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("btrfs: bind %s: %w", target, err)
		}
	}
	// A bind inherits the source flags. Apply the requested restrictions on
	// retries too, including after a crash between mount and remount.
	if err := unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|flags, ""); err != nil {
		if !exists {
			err = errors.Join(err, unix.Unmount(target, 0))
		}
		return fmt.Errorf("btrfs: remount %s: %w", target, err)
	}
	return nil
}

func (b *Backend) NodeStage(_ context.Context, req *bardplugin.NodeStageRequest) error {
	if req.Block || (req.FsType != "" && req.FsType != "btrfs") {
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: only Btrfs filesystem volumes are supported")
	}
	src, err := b.dataPath(req.Volume)
	if err != nil {
		return err
	}
	return bind(src, req.StagingPath, req.Readonly, req.MountFlags)
}

func (b *Backend) NodePublish(_ context.Context, req *bardplugin.NodePublishRequest) error {
	if req.Block || (req.FsType != "" && req.FsType != "btrfs") {
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: only Btrfs filesystem volumes are supported")
	}
	src, err := b.dataPath(req.Volume)
	if err != nil {
		return err
	}
	if err := verifyBind(src, req.StagingPath); err != nil {
		return err
	}
	return bind(req.StagingPath, req.TargetPath, req.Readonly, req.MountFlags)
}

func (b *Backend) unbind(ref bardplugin.VolumeRef, path string) error {
	exists, err := mounted(path)
	if err != nil || !exists {
		return err
	}
	src, err := b.dataPath(ref)
	if err != nil {
		return err
	}
	if err := verifyBind(src, path); err != nil {
		return err
	}
	return unix.Unmount(path, 0)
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
