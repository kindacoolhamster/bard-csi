package sharedfsplugin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func nodeTestVolume(t *testing.T) (*Backend, bardplugin.VolumeRef) {
	t.Helper()
	b := newTestBackend(t)
	_, ref := createTestVolume(t, b, "node-test", 4096)
	return b, ref
}

func TestNodeRejectsBlockAndOtherFilesystems(t *testing.T) {
	b := &Backend{}
	for _, test := range []struct {
		name   string
		fsType string
		block  bool
	}{
		{name: "block", block: true},
		{name: "other filesystem", fsType: "ext4"},
	} {
		t.Run(test.name, func(t *testing.T) {
			requireCode(t, b.NodeStage(t.Context(), &bardplugin.NodeStageRequest{
				FsType: test.fsType, Block: test.block,
			}), bardplugin.CodeInvalidArg)
			requireCode(t, b.NodePublish(t.Context(), &bardplugin.NodePublishRequest{
				FsType: test.fsType, Block: test.block,
			}), bardplugin.CodeInvalidArg)
		})
	}
}

func TestNodeStageRejectsUnsupportedBindOption(t *testing.T) {
	b, ref := nodeTestVolume(t)
	for _, fsType := range []string{"", "sharedfs"} {
		err := b.NodeStage(t.Context(), &bardplugin.NodeStageRequest{
			Volume: ref, StagingPath: filepath.Join(t.TempDir(), "stage"),
			FsType: fsType, MountFlags: []string{"made-up"},
		})
		requireCode(t, err, bardplugin.CodeInvalidArg)
	}
}

func TestNodePublishRejectsWrongStagingBind(t *testing.T) {
	b, ref := nodeTestVolume(t)
	err := b.NodePublish(t.Context(), &bardplugin.NodePublishRequest{
		Volume: ref, StagingPath: t.TempDir(), TargetPath: filepath.Join(t.TempDir(), "target"),
	})
	requireCode(t, err, bardplugin.CodeAlreadyExists)
}

func TestNodePublishRejectsVolumeDirectoryAsStagingBase(t *testing.T) {
	b, ref := nodeTestVolume(t)
	src, err := b.dataPath(ref)
	if err != nil {
		t.Fatal(err)
	}
	err = b.NodePublish(t.Context(), &bardplugin.NodePublishRequest{
		Volume: ref, StagingPath: src, TargetPath: filepath.Join(t.TempDir(), "target"),
		MountFlags: []string{"made-up"}, // No mount if publish incorrectly accepts the base as its source.
	})
	requireCode(t, err, bardplugin.CodeAlreadyExists)
}

func TestNodeRejectsUnsafeStagingBase(t *testing.T) {
	b, ref := nodeTestVolume(t)
	root := t.TempDir()
	dir := filepath.Join(root, "dir")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, stagedVolumeDir)
	if err := os.Mkdir(child, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, path string
		code       bardplugin.ErrorCode
	}{
		{"empty", "", bardplugin.CodeInvalidArg},
		{"relative", "stage", bardplugin.CodeInvalidArg},
		{"unclean", root + "/dir/../dir", bardplugin.CodeInvalidArg},
		{"root", "/", bardplugin.CodeInvalidArg},
		{"symlink", link, bardplugin.CodeInvalidArg},
		{"symlink ancestor", filepath.Join(link, "absent"), bardplugin.CodeInvalidArg},
		{"unrelated mount", "/proc", bardplugin.CodeAlreadyExists},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Invalid options/volume keep the negative test unprivileged even
			// if the staging base is not checked.
			requireCode(t, b.NodeStage(t.Context(), &bardplugin.NodeStageRequest{
				Volume: ref, StagingPath: tt.path, MountFlags: []string{"made-up"},
			}), tt.code)
			requireCode(t, b.NodePublish(t.Context(), &bardplugin.NodePublishRequest{
				Volume: ref, StagingPath: tt.path, MountFlags: []string{"made-up"},
			}), tt.code)
			requireCode(t, b.NodeUnstage(t.Context(), &bardplugin.NodeUnstageRequest{
				StagingPath: tt.path,
			}), tt.code)
		})
	}
	if _, err := os.Stat(child); err != nil {
		t.Fatalf("unsafe staging path disturbed the child: %v", err)
	}
}

func TestNodeUnstageRemovesOnlyPrivateChild(t *testing.T) {
	b := &Backend{}
	stage := t.TempDir()
	child := filepath.Join(stage, stagedVolumeDir)
	if err := os.Mkdir(child, 0o750); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(stage, "keep")
	if err := os.WriteFile(sibling, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(child, "keep")
	if err := os.WriteFile(payload, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	req := &bardplugin.NodeUnstageRequest{StagingPath: stage}
	if err := b.NodeUnstage(t.Context(), req); err == nil {
		t.Error("unstage accepted a non-empty private child")
	}
	if err := os.Remove(payload); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.NodeUnstage(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(child); !os.IsNotExist(err) {
			t.Fatalf("private child still present: stat error = %v", err)
		}
		if _, err := os.Stat(sibling); err != nil {
			t.Fatalf("unstage disturbed the staging base: %v", err)
		}
	}
}

func TestNodeTeardownAbsentPathIsIdempotent(t *testing.T) {
	b := &Backend{}
	ref := bardplugin.VolumeRef{Instance: "not-resolved", Name: "../not-resolved"}
	absent := filepath.Join(t.TempDir(), "absent")
	if err := b.NodeUnpublish(t.Context(), &bardplugin.NodeUnpublishRequest{Volume: ref, TargetPath: absent}); err != nil {
		t.Fatal(err)
	}
	if err := b.NodeUnstage(t.Context(), &bardplugin.NodeUnstageRequest{Volume: ref, StagingPath: absent}); err != nil {
		t.Fatal(err)
	}
}
