// Package btrfsplugin provisions subvolumes on a single storage node.
// Only the data subvolume is published; the CSI record lives beside it,
// outside the workload's reach and outside every snapshot.
package btrfsplugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

type Backend struct {
	instance string
	root     string
	run      func(context.Context, ...string) error
}

func New(instance, root string) (*Backend, error) {
	if instance == "" || strings.Contains(instance, "|") || len(instance) > 63 {
		return nil, fmt.Errorf("btrfs: invalid instance %q", instance)
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return nil, fmt.Errorf("btrfs: expected absolute, dedicated root directory, got %q", root)
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("btrfs: %s must be a directory writable only by its owner", root)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(root, &fs); err != nil {
		return nil, err
	}
	if fs.Type != unix.BTRFS_SUPER_MAGIC {
		return nil, fmt.Errorf("btrfs: %s is not on Btrfs", root)
	}
	return &Backend{instance: instance, root: root, run: runBtrfs}, nil
}

func runBtrfs(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "btrfs", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("btrfs %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (b *Backend) Info() bardplugin.Info {
	return bardplugin.Info{Type: "btrfs", Capabilities: bardplugin.Capabilities{
		NodeLocal: true, Snapshots: true, Expand: true,
	}}
}

const (
	volume   = "vol-"
	snapshot = "snap-"
)

var objectName = regexp.MustCompile(`^(vol|snap)-[0-9a-f]{32}$`)

func (b *Backend) ref(prefix, name string) bardplugin.VolumeRef {
	sum := sha256.Sum256([]byte(b.instance + "\x00" + name))
	return bardplugin.VolumeRef{Instance: b.instance, Name: fmt.Sprintf("%s%x", prefix, sum[:16])}
}

func (b *Backend) path(ref bardplugin.VolumeRef, prefix string) (string, error) {
	if ref.Instance != b.instance || ref.Location != "" || !strings.HasPrefix(ref.Name, prefix) || !objectName.MatchString(ref.Name) {
		return "", bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: invalid %s reference for instance %q", prefix, b.instance)
	}
	return filepath.Join(b.root, ref.Name), nil
}

// Serialize mutations across controller restarts/overlapping replicas, including
// the existence check before snapshot (which otherwise nests into an existing dir).
func (b *Backend) lock() (*os.File, error) {
	f, err := os.Open(b.root)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("btrfs: lock instance: %w", err)
	}
	return f, nil
}

type record struct {
	Source    string `json:"source,omitempty"`
	Requested int64  `json:"requested"`
	Capacity  int64  `json:"capacity"`
	Created   int64  `json:"created"`
}

func readRecord(dir string) (record, error) {
	var r record
	fi, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return r, bardplugin.Errorf(bardplugin.CodeNotFound, "btrfs: %s not found", dir)
		}
		return r, err
	}
	if !fi.IsDir() {
		return r, fmt.Errorf("btrfs: not a directory: %s", dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("btrfs: read metadata for %s: %w", dir, err)
	}
	if r.Capacity <= 0 || r.Created <= 0 || (r.Source != "" && !objectName.MatchString(r.Source)) {
		return r, fmt.Errorf("btrfs: invalid metadata for %s", dir)
	}
	return r, nil
}

func writeRecord(dir string, r record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(path+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func (b *Backend) limit(ctx context.Context, dir string, size int64) error {
	return b.run(ctx, "qgroup", "limit", strconv.FormatInt(size, 10), filepath.Join(dir, "data"))
}

// Publish by rename only after the quota is set. A retry can finish a
// pending snapshot without taking a second, later point-in-time copy.
func (b *Backend) create(ctx context.Context, dir, src string, size int64, readonly bool) (record, error) {
	var r record
	lock, err := b.lock()
	if err != nil {
		return r, err
	}
	defer lock.Close()
	pending := dir + ".pending"
	source := ""
	if src != "" {
		source = filepath.Base(src)
	}
	for _, path := range []string{dir, pending} {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return r, err
		}
		r, err = readRecord(path)
		if path == pending && os.IsNotExist(err) {
			// Interrupted between mkdir and the first atomic metadata write.
			// Never adopt an unrecorded data subvolume.
			if _, dataErr := os.Lstat(filepath.Join(pending, "data")); os.IsNotExist(dataErr) {
				break
			}
		}
		if err != nil {
			return r, err
		}
		if r.Source != source || (size != r.Requested && size != r.Capacity) {
			return r, bardplugin.Errorf(bardplugin.CodeAlreadyExists, "btrfs: %s exists with another size or source", dir)
		}
		if path == dir {
			_, err := os.Stat(filepath.Join(dir, "data"))
			return r, err
		}
	}
	if r.Created == 0 {
		r = record{Source: source, Requested: size, Capacity: size, Created: time.Now().Unix()}
		if src != "" {
			parent, err := readRecord(src)
			if err != nil {
				return r, err
			}
			r.Capacity = max(size, parent.Capacity)
		}
		if err := os.Mkdir(pending, 0o700); err != nil && !os.IsExist(err) {
			return r, err
		}
		if err := writeRecord(pending, r); err != nil {
			return r, err
		}
	}
	data := filepath.Join(pending, "data")
	if fi, err := os.Lstat(data); os.IsNotExist(err) {
		args := []string{"subvolume", "create"}
		if src != "" {
			args = []string{"subvolume", "snapshot"}
			if readonly {
				args = append(args, "-r")
			}
			args = append(args, filepath.Join(src, "data"))
		}
		if err := b.run(ctx, append(args, data)...); err != nil {
			return r, err
		}
	} else if err != nil {
		return r, err
	} else if !fi.IsDir() {
		return r, fmt.Errorf("btrfs: invalid pending subvolume %s", data)
	}
	if !readonly {
		if err := b.limit(ctx, pending, r.Capacity); err != nil {
			return r, err
		}
	}
	return r, os.Rename(pending, dir)
}

func (b *Backend) CreateVolume(ctx context.Context, req *bardplugin.CreateVolumeRequest) (*bardplugin.CreateVolumeResponse, error) {
	if req.Instance != b.instance || req.Name == "" || req.CapacityBytes < 0 || (req.SourceSnapshot != nil && req.SourceVolume != nil) {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: invalid instance, name, capacity or sources")
	}
	if req.FsType != "" && req.FsType != "btrfs" {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: unsupported filesystem %q", req.FsType)
	}
	var src string
	var err error
	switch {
	case req.SourceSnapshot != nil:
		src, err = b.path(*req.SourceSnapshot, snapshot)
	case req.SourceVolume != nil:
		src, err = b.path(*req.SourceVolume, volume)
	}
	if err != nil {
		return nil, err
	}
	size := req.CapacityBytes
	if size == 0 && src == "" {
		size = 1 << 30
	}
	ref := b.ref(volume, req.Name)
	dir := filepath.Join(b.root, ref.Name)
	if dir == src {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: cannot clone a volume onto itself")
	}
	r, err := b.create(ctx, dir, src, size, false)
	if err != nil {
		return nil, err
	}
	return &bardplugin.CreateVolumeResponse{Name: ref.Name, CapacityBytes: r.Capacity}, nil
}

func (b *Backend) CreateSnapshot(ctx context.Context, req *bardplugin.CreateSnapshotRequest) (*bardplugin.CreateSnapshotResponse, error) {
	if req.Name == "" {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: missing snapshot name")
	}
	src, err := b.path(req.SourceVolume, volume)
	if err != nil {
		return nil, err
	}
	ref := b.ref(snapshot, req.Name)
	r, err := b.create(ctx, filepath.Join(b.root, ref.Name), src, 0, true)
	if err != nil {
		return nil, err
	}
	return &bardplugin.CreateSnapshotResponse{Name: ref.Name, SizeBytes: r.Capacity, CreationTimeUnix: r.Created, ReadyToUse: true}, nil
}

func (b *Backend) delete(ctx context.Context, ref bardplugin.VolumeRef, prefix string) error {
	// An unknown handle cannot have been issued here. Never resolve such
	// names as paths, even to check whether the volume exists.
	if ref.Instance == b.instance && ref.Location == "" && !objectName.MatchString(ref.Name) {
		if filepath.IsLocal(ref.Name) && filepath.Base(ref.Name) == ref.Name && ref.Name != "." {
			return nil
		}
	}
	dir, err := b.path(ref, prefix)
	if err != nil {
		return err
	}
	lock, err := b.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	for _, path := range []string{dir, dir + ".pending"} {
		fi, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("btrfs: invalid object directory %s", path)
		}
		data := filepath.Join(path, "data")
		if fi, err := os.Lstat(data); err == nil {
			if !fi.IsDir() {
				return fmt.Errorf("btrfs: expected a subvolume directory at %s", data)
			}
			if _, err := readRecord(path); err != nil {
				return err
			}
			if err := b.run(ctx, "subvolume", "delete", "--commit-after", data); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		for _, file := range []string{"meta.json.new", "meta.json"} {
			if err := os.Remove(filepath.Join(path, file)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func (b *Backend) DeleteVolume(ctx context.Context, req *bardplugin.DeleteVolumeRequest) error {
	return b.delete(ctx, req.Volume, volume)
}

func (b *Backend) DeleteSnapshot(ctx context.Context, req *bardplugin.DeleteSnapshotRequest) error {
	return b.delete(ctx, req.Snapshot, snapshot)
}

func (b *Backend) ExpandVolume(ctx context.Context, req *bardplugin.ExpandVolumeRequest) (*bardplugin.ExpandVolumeResponse, error) {
	if req.NewSizeBytes <= 0 {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "btrfs: expansion requires a positive size")
	}
	dir, err := b.path(req.Volume, volume)
	if err != nil {
		return nil, err
	}
	lock, err := b.lock()
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	r, err := readRecord(dir)
	if err != nil {
		return nil, err
	}
	if req.NewSizeBytes > r.Capacity {
		r.Capacity = req.NewSizeBytes
		if err := b.limit(ctx, dir, r.Capacity); err != nil {
			return nil, err
		}
		if err := writeRecord(dir, r); err != nil {
			return nil, err
		}
	}
	return &bardplugin.ExpandVolumeResponse{CapacityBytes: r.Capacity}, nil
}
