package bindmount

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func requireCode(t *testing.T, err error, want bardplugin.ErrorCode) {
	t.Helper()
	var status *bardplugin.StatusError
	if !errors.As(err, &status) || status.Code != want {
		t.Fatalf("error = %v, want %s", err, want)
	}
}

func TestVerifyRejectsUnrelatedDirectory(t *testing.T) {
	requireCode(t, Verify("test", t.TempDir(), t.TempDir()), bardplugin.CodeAlreadyExists)
}

func TestUnbindAbsentTargetDoesNotResolveSource(t *testing.T) {
	called := false
	err := Unbind("test", filepath.Join(t.TempDir(), "absent"), func() (string, error) {
		called = true
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("source resolved for an already-unmounted target")
	}
}

func TestBindRejectsUnsupportedOptionBeforeMount(t *testing.T) {
	err := Bind("test", t.TempDir(), filepath.Join(t.TempDir(), "target"), false, []string{"made-up"})
	requireCode(t, err, bardplugin.CodeInvalidArg)
}
