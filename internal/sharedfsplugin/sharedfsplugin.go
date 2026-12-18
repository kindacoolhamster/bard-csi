// Package sharedfsplugin provisions directories on a pre-mounted shared POSIX
// filesystem. Metadata is kept outside the directories exposed to workloads.
package sharedfsplugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"

	"golang.org/x/sys/unix"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

const (
	markerName      = ".bard-instance"
	dataDirName     = ".bard-data"
	metadataDirName = ".bard-meta"
	defaultCapacity = int64(1 << 30)
	recordVersion   = 1
	maxRecordSize   = 64 << 10
	maxRequestName  = 128
)

var (
	instanceName = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
	volumeName   = regexp.MustCompile(`^vol-[0-9a-f]{32}$`)
)

type Backend struct {
	instance string
	root     string
	rootDev  uint64
	rootIno  uint64
}

// New opens one sharedfs instance rooted at root. The root and ownership marker
// are operator-created; the plugin only creates its private data and metadata
// directories beneath them.
func New(instance, root string) (*Backend, error) {
	if len(instance) > 63 || !instanceName.MatchString(instance) {
		return nil, fmt.Errorf("sharedfs: instance %q must be a DNS label of at most 63 characters", instance)
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == string(filepath.Separator) {
		return nil, fmt.Errorf("sharedfs: expected a dedicated absolute root directory, got %q", root)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("sharedfs: resolve root %s: %w", root, err)
	}
	if resolved != root {
		return nil, fmt.Errorf("sharedfs: root %s must not contain symlinks", root)
	}
	var st unix.Stat_t
	if err := unix.Lstat(root, &st); err != nil {
		return nil, fmt.Errorf("sharedfs: inspect root %s: %w", root, err)
	}
	if err := checkPrivateDirectory(root, &st); err != nil {
		return nil, err
	}
	b := &Backend{instance: instance, root: root, rootDev: uint64(st.Dev), rootIno: st.Ino}
	marker, err := b.openMarker()
	if err != nil {
		return nil, err
	}
	if err := b.checkMarker(marker); err != nil {
		marker.Close()
		return nil, err
	}
	if err := marker.Close(); err != nil {
		return nil, fmt.Errorf("sharedfs: close ownership marker: %w", err)
	}
	if err := b.ensureLayout(true); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Backend) Info() bardplugin.Info {
	return bardplugin.Info{Type: "sharedfs"}
}

func checkPrivateDirectory(path string, st *unix.Stat_t) error {
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("sharedfs: %s must be a directory, not a symlink or special file", path)
	}
	perm := os.FileMode(st.Mode).Perm()
	if perm&0o700 != 0o700 || perm&0o077 != 0 {
		return fmt.Errorf("sharedfs: %s must be private and owner-accessible (mode 0700, got %04o)", path, perm)
	}
	if st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("sharedfs: %s must be owned by effective uid %d (got %d)", path, os.Geteuid(), st.Uid)
	}
	return nil
}

func (b *Backend) validateRoot() error {
	resolved, err := filepath.EvalSymlinks(b.root)
	if err != nil {
		return fmt.Errorf("sharedfs: resolve root %s: %w", b.root, err)
	}
	if resolved != b.root {
		return fmt.Errorf("sharedfs: root %s now contains a symlink", b.root)
	}
	var st unix.Stat_t
	if err := unix.Lstat(b.root, &st); err != nil {
		return fmt.Errorf("sharedfs: inspect root %s: %w", b.root, err)
	}
	if err := checkPrivateDirectory(b.root, &st); err != nil {
		return err
	}
	if uint64(st.Dev) != b.rootDev || st.Ino != b.rootIno {
		return fmt.Errorf("sharedfs: root %s was replaced", b.root)
	}
	return nil
}

func (b *Backend) openMarker() (*os.File, error) {
	if err := b.validateRoot(); err != nil {
		return nil, err
	}
	path := filepath.Join(b.root, markerName)
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("sharedfs: open ownership marker %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		f.Close()
		return nil, fmt.Errorf("sharedfs: inspect ownership marker %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("sharedfs: ownership marker %s must be a plain regular file", path)
	}
	rootMount, err := mountID(b.root)
	if err != nil {
		f.Close()
		return nil, err
	}
	markerMount, err := mountID(path)
	if err != nil {
		f.Close()
		return nil, err
	}
	if markerMount != rootMount {
		f.Close()
		return nil, fmt.Errorf("sharedfs: ownership marker %s is a nested mount", path)
	}
	return f, nil
}

func (b *Backend) checkMarker(f *os.File) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("sharedfs: seek ownership marker: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, 66))
	if err != nil {
		return fmt.Errorf("sharedfs: read ownership marker: %w", err)
	}
	if string(data) != b.instance && string(data) != b.instance+"\n" {
		return fmt.Errorf("sharedfs: ownership marker does not exactly name instance %q", b.instance)
	}
	return nil
}

func (b *Backend) validate() error {
	f, err := b.openMarker()
	if err != nil {
		return err
	}
	defer f.Close()
	if err := b.checkMarker(f); err != nil {
		return err
	}
	return b.ensureLayout(false)
}

// lock serializes mutations across controller replicas using the existing
// marker on the shared filesystem. It is intentionally nonblocking.
func (b *Backend) lock() (*os.File, error) {
	f, err := b.openMarker()
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("sharedfs: lock instance %q: %w", b.instance, err)
	}
	if err := b.checkMarker(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (b *Backend) dataRoot() string {
	return filepath.Join(b.root, dataDirName)
}

func (b *Backend) metadataRoot() string {
	return filepath.Join(b.root, metadataDirName)
}

func (b *Backend) ensureLayout(create bool) error {
	rootMount, err := mountID(b.root)
	if err != nil {
		return err
	}
	for _, path := range []string{b.dataRoot(), b.metadataRoot()} {
		if create {
			if err := os.Mkdir(path, 0o700); err != nil && !os.IsExist(err) {
				return fmt.Errorf("sharedfs: create private directory %s: %w", path, err)
			}
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return fmt.Errorf("sharedfs: inspect private directory %s: %w", path, err)
		}
		if err := checkPrivateDirectory(path, &st); err != nil {
			return err
		}
		id, err := mountID(path)
		if err != nil {
			return err
		}
		if id != rootMount {
			return fmt.Errorf("sharedfs: private directory %s is a nested mount", path)
		}
	}
	return nil
}

func mountID(path string) (uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID|unix.STATX_TYPE, &st); err != nil {
		return 0, fmt.Errorf("sharedfs: inspect mount identity of %s: %w", path, err)
	}
	if st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, fmt.Errorf("sharedfs: filesystem does not report mount identity for %s", path)
	}
	return st.Mnt_id, nil
}

func (b *Backend) ref(name string) bardplugin.VolumeRef {
	sum := sha256.Sum256([]byte(b.instance + "\x00" + name))
	return bardplugin.VolumeRef{Instance: b.instance, Name: fmt.Sprintf("vol-%x", sum[:16])}
}

func (b *Backend) validateRef(ref bardplugin.VolumeRef) error {
	if ref.Instance != b.instance || ref.Location != "" || !volumeName.MatchString(ref.Name) {
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: invalid volume reference for instance %q", b.instance)
	}
	return nil
}

func safeOpaqueName(name string) bool {
	return name != "" && name != "." && filepath.IsLocal(name) && filepath.Base(name) == name
}

func (b *Backend) dataPath(ref bardplugin.VolumeRef) (string, error) {
	if err := b.validate(); err != nil {
		return "", err
	}
	if err := b.validateRef(ref); err != nil {
		return "", err
	}
	record := b.recordPath(ref.Name)
	path := filepath.Join(b.dataRoot(), ref.Name)
	state, err := inspectPaths(record, record+".pending", record+".deleting", path)
	if err != nil {
		return "", err
	}
	if !state[record] {
		if state[record+".pending"] || state[record+".deleting"] || state[path] {
			return "", fmt.Errorf("sharedfs: volume %s has no committed ownership record", ref.Name)
		}
		return "", bardplugin.Errorf(bardplugin.CodeNotFound, "sharedfs: volume %s not found", ref.Name)
	}
	if state[record+".pending"] || state[record+".deleting"] {
		return "", fmt.Errorf("sharedfs: conflicting metadata records for %s", ref.Name)
	}
	if _, err := b.readRecord(record, ref.Name); err != nil {
		if os.IsNotExist(err) {
			return "", bardplugin.Errorf(bardplugin.CodeNotFound, "sharedfs: volume %s not found", ref.Name)
		}
		return "", err
	}
	if err := b.validateVolumeDirectory(path); err != nil {
		if os.IsNotExist(err) {
			return "", bardplugin.Errorf(bardplugin.CodeNotFound, "sharedfs: volume %s data not found", ref.Name)
		}
		return "", err
	}
	return path, nil
}

type volumeRecord struct {
	Version        int    `json:"version"`
	Instance       string `json:"instance"`
	ID             string `json:"id"`
	RequestName    string `json:"requestName"`
	RequestedBytes int64  `json:"requestedBytes"`
	CapacityBytes  int64  `json:"capacityBytes"`
	FsType         string `json:"fsType"`
}

func (b *Backend) recordPath(name string) string {
	return filepath.Join(b.metadataRoot(), name+".json")
}

func readRegularFile(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil, fmt.Errorf("sharedfs: %s must be a plain regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRecordSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRecordSize {
		return nil, fmt.Errorf("sharedfs: metadata file %s is too large", path)
	}
	return data, nil
}

func (b *Backend) readRecord(path, id string) (volumeRecord, error) {
	var r volumeRecord
	data, err := readRegularFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("sharedfs: decode metadata %s: %w", path, err)
	}
	if r.Version != recordVersion || r.Instance != b.instance || r.ID != id ||
		!volumeName.MatchString(r.ID) || r.RequestName == "" ||
		len(r.RequestName) > maxRequestName || b.ref(r.RequestName).Name != r.ID ||
		r.RequestedBytes < 0 || r.CapacityBytes <= 0 || r.FsType != "sharedfs" {
		return r, fmt.Errorf("sharedfs: invalid metadata in %s", path)
	}
	return r, nil
}

func writeRecordAtomic(path string, r volumeRecord) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(data)+1 > maxRecordSize {
		return fmt.Errorf("sharedfs: metadata record is too large")
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func normalizeCreate(req *bardplugin.CreateVolumeRequest) (int64, error) {
	if req.Name == "" || len(req.Name) > maxRequestName || req.CapacityBytes < 0 {
		return 0, bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: name must be 1-%d bytes and capacity must not be negative", maxRequestName)
	}
	if req.FsType != "" && req.FsType != "sharedfs" {
		return 0, bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: unsupported filesystem %q", req.FsType)
	}
	if req.SourceSnapshot != nil || req.SourceVolume != nil {
		return 0, bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: snapshots and volume clones are not supported")
	}
	if len(req.MutableParams) != 0 {
		return 0, bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: mutable volume parameters are not supported")
	}
	if req.CapacityBytes == 0 {
		return defaultCapacity, nil
	}
	return req.CapacityBytes, nil
}

func compatibleRecord(r volumeRecord, req *bardplugin.CreateVolumeRequest, capacity int64) bool {
	return r.RequestName == req.Name && r.FsType == "sharedfs" &&
		(req.CapacityBytes == r.RequestedBytes || capacity == r.CapacityBytes)
}

func (b *Backend) CreateVolume(_ context.Context, req *bardplugin.CreateVolumeRequest) (*bardplugin.CreateVolumeResponse, error) {
	if req.Instance != b.instance {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: unknown instance %q", req.Instance)
	}
	capacity, err := normalizeCreate(req)
	if err != nil {
		return nil, err
	}
	lock, err := b.lock()
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := b.ensureLayout(false); err != nil {
		return nil, err
	}

	ref := b.ref(req.Name)
	finalRecord := b.recordPath(ref.Name)
	pendingRecord := finalRecord + ".pending"
	deletingRecord := finalRecord + ".deleting"
	finalData := filepath.Join(b.dataRoot(), ref.Name)
	state, err := inspectPaths(finalRecord, pendingRecord, deletingRecord, finalData)
	if err != nil {
		return nil, err
	}

	if state[deletingRecord] {
		return nil, bardplugin.Errorf(bardplugin.CodeAlreadyExists, "sharedfs: volume %q is being deleted", req.Name)
	}
	if state[finalRecord] {
		if state[pendingRecord] {
			return nil, fmt.Errorf("sharedfs: conflicting metadata records for %s", ref.Name)
		}
		r, err := b.readRecord(finalRecord, ref.Name)
		if err != nil {
			return nil, err
		}
		if !compatibleRecord(r, req, capacity) {
			return nil, bardplugin.Errorf(bardplugin.CodeAlreadyExists, "sharedfs: volume %q exists with an incompatible size or request", req.Name)
		}
		if err := b.validateVolumeDirectory(finalData); err != nil {
			return nil, err
		}
		return &bardplugin.CreateVolumeResponse{Name: ref.Name, CapacityBytes: r.CapacityBytes}, nil
	}

	var r volumeRecord
	if state[pendingRecord] {
		r, err = b.readRecord(pendingRecord, ref.Name)
		if err != nil {
			return nil, err
		}
		if !compatibleRecord(r, req, capacity) {
			return nil, bardplugin.Errorf(bardplugin.CodeAlreadyExists, "sharedfs: pending volume %q has an incompatible size or request", req.Name)
		}
	} else {
		if state[finalData] {
			return nil, fmt.Errorf("sharedfs: refusing to adopt unrecorded data for %s", ref.Name)
		}
		r = volumeRecord{
			Version: recordVersion, Instance: b.instance, ID: ref.Name,
			RequestName: req.Name, RequestedBytes: req.CapacityBytes,
			CapacityBytes: capacity, FsType: "sharedfs",
		}
		if err := writeRecordAtomic(pendingRecord, r); err != nil {
			return nil, fmt.Errorf("sharedfs: write pending metadata: %w", err)
		}
	}

	if !state[finalData] {
		if err := os.Mkdir(finalData, 0o700); err != nil {
			return nil, fmt.Errorf("sharedfs: create data directory: %w", err)
		}
	}
	if err := b.validateEmptyVolumeDirectory(finalData); err != nil {
		return nil, err
	}
	if err := os.Chmod(finalData, 0o777); err != nil {
		return nil, fmt.Errorf("sharedfs: make data directory writable: %w", err)
	}
	if err := os.Rename(pendingRecord, finalRecord); err != nil {
		return nil, fmt.Errorf("sharedfs: publish metadata: %w", err)
	}
	return &bardplugin.CreateVolumeResponse{Name: ref.Name, CapacityBytes: r.CapacityBytes}, nil
}

func inspectPaths(paths ...string) (map[string]bool, error) {
	state := make(map[string]bool, len(paths))
	for _, path := range paths {
		_, err := os.Lstat(path)
		switch {
		case err == nil:
			state[path] = true
		case os.IsNotExist(err):
			state[path] = false
		default:
			return nil, fmt.Errorf("sharedfs: inspect %s: %w", path, err)
		}
	}
	return state, nil
}

func (b *Backend) validateVolumeDirectory(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("sharedfs: data path %s must be a directory, not a symlink or special file", path)
	}
	parentMount, err := mountID(b.dataRoot())
	if err != nil {
		return err
	}
	id, err := mountID(path)
	if err != nil {
		return err
	}
	if id != parentMount {
		return fmt.Errorf("sharedfs: data path %s is a nested mount", path)
	}
	return nil
}

func (b *Backend) validateEmptyVolumeDirectory(path string) error {
	if err := b.validateVolumeDirectory(path); err != nil {
		return err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("sharedfs: uncommitted data directory %s is not empty", path)
	}
	return nil
}

func (b *Backend) DeleteVolume(_ context.Context, req *bardplugin.DeleteVolumeRequest) error {
	lock, err := b.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := b.ensureLayout(false); err != nil {
		return err
	}
	ref := req.Volume
	if ref.Instance != b.instance || ref.Location != "" {
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: invalid volume reference for instance %q", b.instance)
	}
	// The conformance probe uses a safe, non-digest name for a volume that never
	// existed. It is idempotently absent, but is never joined to any path.
	if !volumeName.MatchString(ref.Name) {
		if safeOpaqueName(ref.Name) {
			return nil
		}
		return bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: invalid volume reference for instance %q", b.instance)
	}

	finalRecord := b.recordPath(ref.Name)
	pendingRecord := finalRecord + ".pending"
	deletingRecord := finalRecord + ".deleting"
	finalData := filepath.Join(b.dataRoot(), ref.Name)
	state, err := inspectPaths(finalRecord, pendingRecord, deletingRecord, finalData)
	if err != nil {
		return err
	}
	records := []string{}
	for _, path := range []string{finalRecord, pendingRecord, deletingRecord} {
		if state[path] {
			records = append(records, path)
		}
	}
	if len(records) == 0 {
		if state[finalData] {
			return fmt.Errorf("sharedfs: refusing to delete unrecorded data for %s", ref.Name)
		}
		return nil
	}
	if len(records) != 1 {
		return fmt.Errorf("sharedfs: conflicting metadata records for %s", ref.Name)
	}
	if _, err := b.readRecord(records[0], ref.Name); err != nil {
		return err
	}
	if records[0] == pendingRecord {
		if state[finalData] {
			if err := b.validateEmptyVolumeDirectory(finalData); err != nil {
				return fmt.Errorf("sharedfs: refusing to delete nonempty uncommitted data for %s: %w", ref.Name, err)
			}
			if err := os.Remove(finalData); err != nil {
				return fmt.Errorf("sharedfs: remove empty uncommitted data directory: %w", err)
			}
		}
		if err := os.Remove(pendingRecord); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("sharedfs: remove pending metadata: %w", err)
		}
		return nil
	}
	if records[0] != deletingRecord {
		if err := os.Rename(records[0], deletingRecord); err != nil {
			return fmt.Errorf("sharedfs: mark %s for deletion: %w", ref.Name, err)
		}
	}
	if err := b.removeOwnedDirectory(finalData); err != nil {
		return err
	}
	if err := os.Remove(deletingRecord); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("sharedfs: remove deletion record: %w", err)
	}
	return nil
}

func (b *Backend) removeOwnedDirectory(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("sharedfs: refusing to delete non-directory data path %s", path)
	}
	parentMount, err := mountID(b.dataRoot())
	if err != nil {
		return err
	}
	id, err := mountID(path)
	if err != nil {
		return err
	}
	if id != parentMount {
		return fmt.Errorf("sharedfs: refusing to cross nested mount at %s", path)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("sharedfs: open data directory %s: %w", path, err)
	}
	if err := removeDirectoryContents(fd, id, path); err != nil {
		unix.Close(fd)
		return err
	}
	if err := unix.Close(fd); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("sharedfs: remove data directory %s: %w", path, err)
	}
	return nil
}

func removeDirectoryContents(fd int, expectedMount uint64, displayPath string) error {
	dup, err := unix.Dup(fd)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(dup), displayPath)
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return fmt.Errorf("sharedfs: read data directory %s: %w", displayPath, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		var st unix.Statx_t
		if err := unix.Statx(fd, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID|unix.STATX_TYPE, &st); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return fmt.Errorf("sharedfs: inspect %s: %w", filepath.Join(displayPath, name), err)
		}
		if st.Mask&unix.STATX_MNT_ID == 0 || st.Mnt_id != expectedMount {
			return fmt.Errorf("sharedfs: refusing to cross nested mount at %s", filepath.Join(displayPath, name))
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			childFD, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return fmt.Errorf("sharedfs: open directory %s: %w", filepath.Join(displayPath, name), err)
			}
			if err := removeDirectoryContents(childFD, expectedMount, filepath.Join(displayPath, name)); err != nil {
				unix.Close(childFD)
				return err
			}
			if err := unix.Close(childFD); err != nil {
				return err
			}
			if err := unix.Unlinkat(fd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
				return fmt.Errorf("sharedfs: remove directory %s: %w", filepath.Join(displayPath, name), err)
			}
			continue
		}
		if err := unix.Unlinkat(fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("sharedfs: remove file %s: %w", filepath.Join(displayPath, name), err)
		}
	}
	return nil
}

func (b *Backend) unsupported(operation string) error {
	return bardplugin.Errorf(bardplugin.CodeUnsupported, "sharedfs: %s is not supported", operation)
}

func (b *Backend) ExpandVolume(context.Context, *bardplugin.ExpandVolumeRequest) (*bardplugin.ExpandVolumeResponse, error) {
	return nil, b.unsupported("volume expansion")
}

func (b *Backend) CreateSnapshot(context.Context, *bardplugin.CreateSnapshotRequest) (*bardplugin.CreateSnapshotResponse, error) {
	return nil, b.unsupported("snapshots")
}

func (b *Backend) DeleteSnapshot(context.Context, *bardplugin.DeleteSnapshotRequest) error {
	return b.unsupported("snapshots")
}

func (b *Backend) NodeExpand(context.Context, *bardplugin.NodeExpandRequest) (*bardplugin.NodeExpandResponse, error) {
	return nil, b.unsupported("node expansion")
}

func availableBytes(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	if st.Bsize <= 0 || uint64(st.Bavail) > uint64(math.MaxInt64)/uint64(st.Bsize) {
		return math.MaxInt64, nil
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
