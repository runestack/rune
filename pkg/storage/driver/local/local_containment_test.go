package local_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/types"
)

func mustMkdir(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(p, 0o750); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustSymlink(t *testing.T, target, link string) string {
	t.Helper()
	mustMkdir(t, filepath.Dir(link))
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func resolved(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A local volume's handle becomes a container bind source. Only a
// directory inside the managed volume root may be mounted, however the
// handle tries to reach outside it.
func TestManagedMount_Containment(t *testing.T) {
	d, root := newManagedDriver(t)
	outside := t.TempDir()
	good := mustMkdir(t, filepath.Join(root, "prod", "data"))
	mustMkdir(t, filepath.Join(root, ".snapshots", "prod", "snap"))

	cases := map[string]string{
		"outside the root":           outside,
		"the root itself":            root,
		"dot-dot out of the root":    filepath.Join(root, "prod", "..", "..", filepath.Base(outside)),
		"symlink to outside":         mustSymlink(t, outside, filepath.Join(root, "prod", "escape")),
		"through a symlinked parent": filepath.Join(mustSymlink(t, outside, filepath.Join(root, "trial", "link")), "x"),
		"the snapshot store":         filepath.Join(root, ".snapshots", "prod", "snap"),
		"host root":                  "/",
	}
	mustMkdir(t, filepath.Join(outside, "x"))
	for name, h := range cases {
		if _, err := d.Mount(context.Background(), driver.OpContext{}, driver.MountOpts{Handle: driver.VolumeHandle(h)}); err == nil {
			t.Errorf("%s: Mount(%q) succeeded, want refusal", name, h)
		}
	}

	got, err := d.Mount(context.Background(), driver.OpContext{}, driver.MountOpts{Handle: driver.VolumeHandle(good)})
	if err != nil {
		t.Fatalf("Mount of a real volume dir: %v", err)
	}
	if string(got) != resolved(t, good) {
		t.Errorf("Mount returned %q, want the resolved path %q", got, resolved(t, good))
	}
}

// Delete must not follow a symlinked path component out of the root.
func TestManagedDelete_DoesNotFollowSymlinkOut(t *testing.T) {
	d, root := newManagedDriver(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, "x")
	mustMkdir(t, filepath.Join(victim, "keep"))
	link := mustSymlink(t, outside, filepath.Join(root, "prod", "link"))

	if err := d.Delete(context.Background(), driver.OpContext{}, driver.VolumeHandle(filepath.Join(link, "x"))); err == nil {
		t.Error("Delete through a symlink out of the root succeeded")
	}
	if _, err := os.Stat(filepath.Join(victim, "keep")); err != nil {
		t.Errorf("data outside the root was removed: %v", err)
	}
}

// Snapshot copies from the handle and restore copies from the snapshot;
// neither may read outside its own store.
func TestManagedSnapshotRestore_Containment(t *testing.T) {
	d, root := newManagedDriver(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := &types.Snapshot{Name: "s", Namespace: "prod"}
	if _, err := d.Snapshot(context.Background(), driver.OpContext{}, driver.SnapshotRequest{Handle: driver.VolumeHandle(outside), Snapshot: snap}); err == nil {
		t.Error("Snapshot of a handle outside the root succeeded")
	}
	vol := &types.Volume{Name: "restored", Namespace: "prod"}
	if _, err := d.RestoreFromSnapshot(context.Background(), driver.OpContext{Volume: vol}, driver.RestoreRequest{SourceHandle: driver.SnapshotHandle(outside)}); err == nil {
		t.Error("Restore from a source outside the snapshot store succeeded")
	}
	if _, err := os.Stat(filepath.Join(root, "prod", "restored", "secret")); err == nil {
		t.Error("restore copied data from outside the snapshot store")
	}
}

// local-host binds operator paths, but only allowlisted ones, and the
// handle that is bound is checked, not just the path seen at provision.
func TestHostMount_Allowlist(t *testing.T) {
	allowed := t.TempDir()
	d := newHostDriver(t, allowed)
	outside := t.TempDir()

	for name, h := range map[string]string{
		"outside the allowlist": outside,
		"symlink out of it":     mustSymlink(t, outside, filepath.Join(allowed, "escape")),
	} {
		if _, err := d.Mount(context.Background(), driver.OpContext{}, driver.MountOpts{Handle: driver.VolumeHandle(h)}); err == nil {
			t.Errorf("%s: Mount(%q) succeeded, want refusal", name, h)
		}
	}
	good := mustMkdir(t, filepath.Join(allowed, "data"))
	if _, err := d.Mount(context.Background(), driver.OpContext{}, driver.MountOpts{Handle: driver.VolumeHandle(good)}); err != nil {
		t.Errorf("Mount of an allowlisted dir: %v", err)
	}
}

// An allowlist entry reached through a symlink still admits its own
// directories.
func TestHostMount_SymlinkedAllowlistEntry(t *testing.T) {
	real := t.TempDir()
	alias := mustSymlink(t, real, filepath.Join(t.TempDir(), "alias"))
	d := newHostDriver(t, alias)
	good := mustMkdir(t, filepath.Join(real, "data"))
	if _, err := d.Mount(context.Background(), driver.OpContext{}, driver.MountOpts{Handle: driver.VolumeHandle(filepath.Join(alias, "data"))}); err != nil {
		t.Errorf("Mount via a symlinked allowlist entry: %v", err)
	}
	_ = good
}

// Usage walks the handle; outside the driver's own paths it would size
// arbitrary host directories.
func TestUsage_Containment(t *testing.T) {
	m, _ := newManagedDriver(t)
	allowed := t.TempDir()
	h := newHostDriver(t, allowed)
	outside := t.TempDir()
	for name, d := range map[string]driver.Driver{"local": m, "local-host": h} {
		ur := as[driver.UsageReporter](t, d)
		if _, _, err := ur.Usage(context.Background(), driver.OpContext{}, driver.VolumeHandle(outside)); err == nil {
			t.Errorf("%s: Usage outside its paths succeeded", name)
		}
	}
}

// A handle must be this volume's own directory, not another volume's or a
// whole namespace inside the same root.
func TestManaged_PinnedToOwnDirectory(t *testing.T) {
	d, root := newManagedDriver(t)
	own := mustMkdir(t, filepath.Join(root, "prod", "data"))
	other := mustMkdir(t, filepath.Join(root, "other", "victim"))
	opctx := driver.OpContext{Volume: &types.Volume{Name: "data", Namespace: "prod"}}

	for name, h := range map[string]string{
		"another volume":   other,
		"a namespace":      filepath.Join(root, "prod"),
		"another ns entry": filepath.Join(root, "other"),
	} {
		if _, err := d.Mount(context.Background(), opctx, driver.MountOpts{Handle: driver.VolumeHandle(h)}); err == nil {
			t.Errorf("Mount %s (%q) succeeded", name, h)
		}
		if err := d.Delete(context.Background(), opctx, driver.VolumeHandle(h)); err == nil {
			t.Errorf("Delete %s (%q) succeeded", name, h)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another volume was deleted: %v", err)
	}
	if _, err := d.Mount(context.Background(), opctx, driver.MountOpts{Handle: driver.VolumeHandle(own)}); err != nil {
		t.Errorf("Mount of the volume's own directory: %v", err)
	}
}

// DeleteSnapshot removes only one snapshot's directory, never through a
// symlink the snapshot preserved from a volume, and never the store.
func TestManagedDeleteSnapshot_Containment(t *testing.T) {
	d, root := newManagedDriver(t)
	snaps := filepath.Join(root, ".snapshots")
	outside := t.TempDir()
	victim := mustMkdir(t, filepath.Join(outside, "keep"))
	mustMkdir(t, filepath.Join(snaps, "prod", "s1"))
	mustSymlink(t, outside, filepath.Join(snaps, "prod", "s1", "link"))
	s1 := &types.Snapshot{Name: "s1", Namespace: "prod"}

	for name, h := range map[string]string{
		"through a preserved symlink": filepath.Join(snaps, "prod", "s1", "link", "keep"),
		"the whole store":             snaps,
		"a namespace":                 filepath.Join(snaps, "prod"),
		"outside the store":           outside,
	} {
		if err := d.DeleteSnapshot(context.Background(), driver.OpContext{Snapshot: s1}, driver.SnapshotHandle(h)); err == nil {
			t.Errorf("DeleteSnapshot %s (%q) succeeded", name, h)
		}
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("data outside the store was removed: %v", err)
	}
	if err := d.DeleteSnapshot(context.Background(), driver.OpContext{Snapshot: s1}, driver.SnapshotHandle(filepath.Join(snaps, "prod", "s1"))); err != nil {
		t.Errorf("DeleteSnapshot of a real snapshot: %v", err)
	}
}

// Names become path segments of destinations; one that walks out of the
// root is refused before anything is written or removed.
func TestManaged_TraversalNames(t *testing.T) {
	d, root := newManagedDriver(t)
	src := mustMkdir(t, filepath.Join(root, "prod", "data"))
	bad := "../../../escape"
	ctx := context.Background()

	if _, err := d.Provision(ctx, driver.OpContext{Volume: &types.Volume{Name: bad, Namespace: "prod", AccessMode: types.AccessModeRWO}}, driver.ProvisionRequest{}); err == nil {
		t.Error("Provision with a traversal name succeeded")
	}
	srcCtx := driver.OpContext{Volume: &types.Volume{Name: "data", Namespace: "prod"}}
	if _, err := d.Snapshot(ctx, srcCtx, driver.SnapshotRequest{Handle: driver.VolumeHandle(src), Snapshot: &types.Snapshot{Name: bad, Namespace: "prod"}}); err == nil {
		t.Error("Snapshot with a traversal name succeeded")
	}
	snap, err := d.Snapshot(ctx, srcCtx, driver.SnapshotRequest{Handle: driver.VolumeHandle(src), Snapshot: &types.Snapshot{Name: "s1", Namespace: "prod"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.RestoreFromSnapshot(ctx, driver.OpContext{Volume: &types.Volume{Name: bad, Namespace: "prod"}}, driver.RestoreRequest{SourceHandle: snap}); err == nil {
		t.Error("Restore with a traversal name succeeded")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape")); err == nil {
		t.Error("something was written outside the root")
	}
}

// A forged snapshot handle naming another namespace's snapshot is
// refused for restore and delete: each is tied to its own snapshot.
func TestManaged_SnapshotPinnedToItsSource(t *testing.T) {
	d, root := newManagedDriver(t)
	ctx := context.Background()
	src := mustMkdir(t, filepath.Join(root, "other", "data"))
	theirs, err := d.Snapshot(ctx, driver.OpContext{Volume: &types.Volume{Name: "data", Namespace: "other"}},
		driver.SnapshotRequest{Handle: driver.VolumeHandle(src), Snapshot: &types.Snapshot{Name: "theirs", Namespace: "other"}})
	if err != nil {
		t.Fatal(err)
	}
	mine := &types.Snapshot{Name: "mine", Namespace: "prod"}

	target := driver.OpContext{Volume: &types.Volume{Name: "restored", Namespace: "prod"}}
	if _, err := d.RestoreFromSnapshot(ctx, target, driver.RestoreRequest{Source: mine, SourceHandle: theirs}); err == nil {
		t.Error("restore from another namespace's snapshot succeeded")
	}
	if err := d.DeleteSnapshot(ctx, driver.OpContext{Snapshot: mine}, theirs); err == nil {
		t.Error("delete of another namespace's snapshot succeeded")
	}
	if _, err := os.Stat(string(theirs)); err != nil {
		t.Errorf("the other snapshot was removed: %v", err)
	}
	owner := &types.Snapshot{Name: "theirs", Namespace: "other"}
	if err := d.DeleteSnapshot(ctx, driver.OpContext{Snapshot: owner}, theirs); err != nil {
		t.Errorf("delete by its own snapshot: %v", err)
	}
}

// A restore or delete that does not say which snapshot it is for is
// refused: there is nothing to pin the handle to.
func TestManaged_SnapshotOpsRequireTheSnapshot(t *testing.T) {
	d, root := newManagedDriver(t)
	ctx := context.Background()
	src := mustMkdir(t, filepath.Join(root, "prod", "data"))
	snap := &types.Snapshot{Name: "s1", Namespace: "prod"}
	h, err := d.Snapshot(ctx, driver.OpContext{Volume: &types.Volume{Name: "data", Namespace: "prod"}},
		driver.SnapshotRequest{Handle: driver.VolumeHandle(src), Snapshot: snap})
	if err != nil {
		t.Fatal(err)
	}
	target := driver.OpContext{Volume: &types.Volume{Name: "restored", Namespace: "prod"}}
	if _, err := d.RestoreFromSnapshot(ctx, target, driver.RestoreRequest{SourceHandle: h}); err == nil {
		t.Error("restore without its Source succeeded")
	}
	if err := d.DeleteSnapshot(ctx, driver.OpContext{}, h); err == nil {
		t.Error("delete without OpContext.Snapshot succeeded")
	}
	if _, err := os.Stat(string(h)); err != nil {
		t.Errorf("the snapshot was removed: %v", err)
	}
}
