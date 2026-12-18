// Package bindmount provides safe, idempotent directory bind mounts for
// filesystem backend plugins.
package bindmount

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func mountID(kind, path string) (uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID|unix.STATX_TYPE, &st); err != nil {
		return 0, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return 0, fmt.Errorf("%s: cannot identify directory mount %s", kind, path)
	}
	return st.Mnt_id, nil
}

// IsMountPoint reports whether path is a mounted directory, without following a
// symlink at path. A missing path is not a mount point.
func IsMountPoint(kind, path string) (bool, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return false, bardplugin.Errorf(bardplugin.CodeInvalidArg, "%s: invalid mount path %q", kind, path)
	}
	id, err := mountID(kind, path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	parent, err := mountID(kind, filepath.Dir(path))
	return id != parent, err
}

// Verify checks that target resolves to the same directory as src.
func Verify(kind, src, target string) error {
	a, err := os.Stat(src)
	if err != nil {
		return err
	}
	b, err := os.Stat(target)
	if err != nil {
		return err
	}
	if !os.SameFile(a, b) {
		return bardplugin.Errorf(bardplugin.CodeAlreadyExists, "%s: %s is not a bind of %s", kind, target, src)
	}
	return nil
}

// Bind creates or retries a bind mount and applies its requested restrictions.
func Bind(kind, src, target string, readonly bool, options []string) error {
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
			return bardplugin.Errorf(bardplugin.CodeInvalidArg, "%s: unsupported bind option %q", kind, opt)
		}
	}
	exists, err := IsMountPoint(kind, target)
	if err != nil {
		return err
	}
	if exists {
		if err := Verify(kind, src, target); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(target, 0o750); err != nil {
			return err
		}
		if err := unix.Mount(src, target, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("%s: bind %s: %w", kind, target, err)
		}
	}
	if readonly {
		flags |= unix.MS_RDONLY
	}
	// Remount on retries too: a prior call may have stopped after the bind or
	// requested fewer restrictions.
	if err := unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|flags, ""); err != nil {
		if !exists {
			err = errors.Join(err, unix.Unmount(target, 0))
		}
		return fmt.Errorf("%s: remount %s: %w", kind, target, err)
	}
	return nil
}

// Unbind unmounts target only when it is a bind of the source returned by
// source. An absent target is already unpublished. Resolving the source only
// after finding a mount preserves teardown idempotency after volume deletion.
func Unbind(kind, target string, source func() (string, error)) error {
	exists, err := IsMountPoint(kind, target)
	if err != nil || !exists {
		return err
	}
	src, err := source()
	if err != nil {
		return err
	}
	if err := Verify(kind, src, target); err != nil {
		return err
	}
	return unix.Unmount(target, 0)
}
