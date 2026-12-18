package cephplugin

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

// TestRealCephCloneOfStaticImageIsReaped proves against REAL Ceph that a restore or
// clone of a statically provisioned (admin-owned) image is an ordinary CSI volume:
// librbd copies the parent's image-meta onto every clone, bard.static included, so
// the clone's DeleteVolume used to no-op and leak the image. Skipped unless
// BARD_CEPH_TEST=1:
//
//	BARD_CEPH_TEST=1 CEPH_MON=192.168.1.225:3300 CEPH_POOL=k8s-csi-test \
//	CEPH_USER=k8s-csi-test CEPH_KEY=AQ...== \
//	go test ./internal/cephplugin/ -run TestRealCephCloneOfStaticImageIsReaped -v
func TestRealCephCloneOfStaticImageIsReaped(t *testing.T) {
	if os.Getenv("BARD_CEPH_TEST") != "1" {
		t.Skip("set BARD_CEPH_TEST=1 (and CEPH_MON/POOL/USER/KEY) to run against real Ceph")
	}
	mon, pool, user, key := os.Getenv("CEPH_MON"), os.Getenv("CEPH_POOL"), os.Getenv("CEPH_USER"), os.Getenv("CEPH_KEY")
	if mon == "" || pool == "" || user == "" || key == "" {
		t.Fatal("CEPH_MON, CEPH_POOL, CEPH_USER and CEPH_KEY must all be set")
	}
	const instance = "real"
	be := New(map[string]ClusterConfig{instance: {Monitors: []string{mon}, Pool: pool, UserID: user}}, "", "", nil)
	secrets := map[string]string{"userID": user, "userKey": key}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	conn, cleanup, err := be.connArgs(be.clusters[instance], instance, secrets)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	params := map[string]string{"pool": pool}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("clonemeta-%x", nonce)

	cleanupVolume := func(ref bardplugin.VolumeRef) {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
		defer cancel()
		spec := ref.Location + "/" + ref.Name
		if err := be.imageMetaRemove(cleanupCtx, conn, spec, imgMetaStatic); err != nil {
			t.Errorf("cleanup: remove static mark from %s: %v", spec, err)
		}
		var lastErr error
		for {
			if err := be.DeleteVolume(cleanupCtx, &bardplugin.DeleteVolumeRequest{Volume: ref, Secrets: secrets}); err != nil {
				lastErr = err
			} else if _, err := be.imageInfo(cleanupCtx, conn, spec); errors.Is(err, errImageNotFound) {
				return
			} else {
				lastErr = fmt.Errorf("delete reported success but image check returned %v", err)
			}
			select {
			case <-cleanupCtx.Done():
				t.Errorf("cleanup: volume %s not deleted: %v (last error: %v)", spec, cleanupCtx.Err(), lastErr)
				return
			case <-time.After(2 * time.Second):
			}
		}
	}

	srcSpec := pool + "/" + shortName(volNamePrefix, name)
	if _, err := be.imageInfo(ctx, conn, srcSpec); !errors.Is(err, errImageNotFound) {
		t.Fatalf("refusing to create over existing or unreadable source %s: %v", srcSpec, err)
	}
	srcRef := bardplugin.VolumeRef{Instance: instance, Location: pool, Name: shortName(volNamePrefix, name)}
	defer cleanupVolume(srcRef)
	src, err := be.CreateVolume(ctx, &bardplugin.CreateVolumeRequest{Name: name, CapacityBytes: 16 << 20, Instance: instance, Parameters: params, Secrets: secrets})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if src.Location+"/"+src.Name != srcSpec {
		t.Fatalf("unexpected source identity %s/%s, expected %s", src.Location, src.Name, srcSpec)
	}
	if err := be.imageMetaSet(ctx, conn, srcSpec, imgMetaStatic, "true"); err != nil {
		t.Fatal(err)
	}
	if err := be.imageMetaSet(ctx, conn, srcSpec, "bard.pvname", "pv-of-the-source"); err != nil {
		t.Fatal(err)
	}
	snap, err := be.CreateSnapshot(ctx, &bardplugin.CreateSnapshotRequest{Name: name + "-snap", SourceVolume: srcRef, Secrets: secrets})
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	snapRef := bardplugin.VolumeRef{Instance: instance, Location: snap.Location, Name: snap.Name}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := be.DeleteSnapshot(cleanupCtx, &bardplugin.DeleteSnapshotRequest{Snapshot: snapRef, Secrets: secrets}); err != nil {
			t.Errorf("cleanup: snapshot %s/%s: %v", snapRef.Location, snapRef.Name, err)
		}
	}()

	for _, tc := range []struct {
		kind string
		req  *bardplugin.CreateVolumeRequest
	}{
		{"restore", &bardplugin.CreateVolumeRequest{Name: name + "-restore", SourceSnapshot: &snapRef}},
		{"clone", &bardplugin.CreateVolumeRequest{Name: name + "-clone", SourceVolume: &srcRef}},
	} {
		tc.req.CapacityBytes, tc.req.Instance, tc.req.Parameters, tc.req.Secrets = 16<<20, instance, params, secrets
		cpSpec := pool + "/" + shortName(volNamePrefix, tc.req.Name)
		if _, err := be.imageInfo(ctx, conn, cpSpec); !errors.Is(err, errImageNotFound) {
			t.Fatalf("refusing to create over existing or unreadable clone %s: %v", cpSpec, err)
		}
		// Register cleanup before CreateVolume: an error after rbd clone may
		// leave an image even though the call returned no volume handle.
		cpRef := bardplugin.VolumeRef{Instance: instance, Location: pool, Name: shortName(volNamePrefix, tc.req.Name)}
		defer cleanupVolume(cpRef)
		cp, err := be.CreateVolume(ctx, tc.req)
		if err != nil {
			t.Fatalf("%s: CreateVolume: %v", tc.kind, err)
		}
		if cp.Location+"/"+cp.Name != cpSpec {
			t.Fatalf("%s: unexpected clone identity %s/%s, expected %s", tc.kind, cp.Location, cp.Name, cpSpec)
		}
		for _, k := range []string{imgMetaStatic, "bard.pvname"} {
			if v, err := be.imageMetaGetChecked(ctx, conn, cpSpec, k); err != nil || v != "" {
				t.Errorf("%s: inherited %s=%q (err %v)", tc.kind, k, v, err)
			}
		}
		if v, _ := be.imageMetaGetChecked(ctx, conn, cpSpec, imgMetaSource); v != sourceDesc(tc.req) {
			t.Errorf("%s: bard.source=%q, want %q", tc.kind, v, sourceDesc(tc.req))
		}
		var delErr error
		for i := 0; i < 30; i++ {
			if delErr = be.DeleteVolume(ctx, &bardplugin.DeleteVolumeRequest{Volume: cpRef, Secrets: secrets}); delErr == nil {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s: DeleteVolume: %v (context: %v)", tc.kind, delErr, ctx.Err())
			case <-time.After(2 * time.Second):
			}
		}
		if delErr != nil {
			t.Fatalf("%s: DeleteVolume: %v", tc.kind, delErr)
		}
		if _, err := be.imageInfo(ctx, conn, cpSpec); !errors.Is(err, errImageNotFound) {
			t.Fatalf("%s: DeleteVolume reported success but the image remains (err %v) -- leaked", tc.kind, err)
		}
	}
	// The admin-owned source is still protected.
	if err := be.DeleteVolume(ctx, &bardplugin.DeleteVolumeRequest{Volume: srcRef, Secrets: secrets}); err != nil {
		t.Fatalf("DeleteVolume of the static source: %v", err)
	}
	if _, err := be.imageInfo(ctx, conn, srcSpec); err != nil {
		t.Fatalf("the static source must survive DeleteVolume: %v", err)
	}
}
