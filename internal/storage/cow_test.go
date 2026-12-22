package storage

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
)

func TestValidateWorkspaceID(t *testing.T) {
	for _, valid := range []string{"a", "demo", "ws-alpha_1", "Project123"} {
		if err := ValidateWorkspaceID(valid); err != nil {
			t.Fatalf("expected %q to be valid: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "../etc", "a/b", "-bad", "bad name", "foo.bar"} {
		if err := ValidateWorkspaceID(invalid); err == nil {
			t.Fatalf("expected %q to be rejected", invalid)
		}
	}
}

func TestMetadataListAndDelete(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir, filepath.Join(dir, "golden.ext4"))
	if err != nil {
		t.Fatal(err)
	}

	if ids, err := mgr.ListWorkspaces(); err != nil || len(ids) != 0 {
		t.Fatalf("expected empty list, got (%v, %v)", ids, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	metaB := WorkspaceMetadata{
		ID:        "ws-beta",
		State:     "hibernated",
		GuestCID:  4,
		Config:    config.DefaultWorkspaceConfig(),
		UpdatedAt: now,
	}
	metaA := WorkspaceMetadata{
		ID:        "ws-alpha",
		State:     "stopped",
		GuestCID:  3,
		Config:    config.DefaultWorkspaceConfig(),
		UpdatedAt: now,
	}
	metaA.Config.IdlePolicy.TimeoutMinutes = 25

	if err := mgr.SaveMetadata(metaB); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveMetadata(metaA); err != nil {
		t.Fatal(err)
	}

	ids, err := mgr.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ws-alpha", "ws-beta"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ListWorkspaces = %v, want %v", ids, want)
	}

	loaded, err := mgr.LoadMetadata("ws-alpha")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.GuestCID != 3 || loaded.Config.IdlePolicy.TimeoutMinutes != 25 || !loaded.UpdatedAt.Equal(now) {
		t.Fatalf("unexpected loaded metadata: %+v", loaded)
	}

	if err := mgr.Delete("ws-alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "workspaces", "ws-alpha")); !os.IsNotExist(err) {
		t.Fatal("expected workspace directory to be removed")
	}
	if err := mgr.Delete("ws-alpha"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Fatalf("expected ErrWorkspaceNotFound on second delete, got %v", err)
	}
}

func TestUpgradeRootFSPreservesHomeAndClearsSnapshot(t *testing.T) {
	dir := t.TempDir()
	golden := filepath.Join(dir, "golden.ext4")
	if err := os.WriteFile(golden, []byte("golden-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(dir, golden)
	if err != nil {
		t.Fatal(err)
	}

	disks, err := mgr.WorkspaceDisks("ws-upg")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(disks.SnapshotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disks.RootFSPath, []byte("old-rootfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disks.HomeVolPath, []byte("user-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disks.SnapshotDir, "vmstate.bin"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disks.SnapshotDir, "mem.bin"), []byte("m"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Update golden image to v2 and run UpgradeRootFS.
	if err := os.WriteFile(golden, []byte("golden-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.UpgradeRootFS("ws-upg"); err != nil {
		t.Fatalf("UpgradeRootFS failed: %v", err)
	}
	gotRoot, _ := os.ReadFile(disks.RootFSPath)
	gotHome, _ := os.ReadFile(disks.HomeVolPath)
	if string(gotRoot) != "golden-v2" {
		t.Fatalf("rootfs = %q, want golden-v2", gotRoot)
	}
	if string(gotHome) != "user-data" {
		t.Fatalf("home volume modified: %q", gotHome)
	}
	if mgr.HasSnapshot(disks) {
		t.Fatal("expected old snapshot to be cleared after rootfs upgrade")
	}
}

func TestForkCheckpointsAndColdArchive(t *testing.T) {
	dir := t.TempDir()
	golden := filepath.Join(dir, "golden.ext4")
	if err := os.WriteFile(golden, []byte("golden"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(dir, golden)
	if err != nil {
		t.Fatal(err)
	}

	srcDisks, _ := mgr.WorkspaceDisks("src")
	if err := os.MkdirAll(srcDisks.SnapshotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(srcDisks.RootFSPath, []byte("root-v1"), 0o644)
	_ = os.WriteFile(srcDisks.HomeVolPath, []byte("home-v1"), 0o644)
	_ = os.WriteFile(filepath.Join(srcDisks.SnapshotDir, "vmstate.bin"), []byte("vmstate-1"), 0o644)
	_ = os.WriteFile(filepath.Join(srcDisks.SnapshotDir, "mem.bin"), []byte("mem-1"), 0o644)

	// Fork into dst.
	dstDisks, err := mgr.Fork("src", "dst")
	if err != nil {
		t.Fatalf("Fork failed: %v", err)
	}
	if got, _ := os.ReadFile(dstDisks.HomeVolPath); string(got) != "home-v1" {
		t.Fatalf("forked home = %q, want home-v1", got)
	}
	if !mgr.HasSnapshot(dstDisks) {
		t.Fatal("expected forked workspace to include memory snapshot")
	}

	// Create checkpoints with ring-buffer limit 2.
	if _, err := mgr.CreateCheckpoint("src", "cp-1", 2); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := mgr.CreateCheckpoint("src", "cp-2", 2); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := mgr.CreateCheckpoint("src", "cp-3", 2); err != nil {
		t.Fatal(err)
	}
	cps, err := mgr.ListCheckpoints("src")
	if err != nil || len(cps) != 2 {
		t.Fatalf("expected 2 pruned checkpoints, got %d (%v)", len(cps), err)
	}

	// Mutate src home and restore cp-3.
	_ = os.WriteFile(srcDisks.HomeVolPath, []byte("home-mutated"), 0o644)
	hasMem, err := mgr.RestoreCheckpoint("src", "cp-3")
	if err != nil || !hasMem {
		t.Fatalf("RestoreCheckpoint = (%v, %v), want (true, nil)", hasMem, err)
	}
	if got, _ := os.ReadFile(srcDisks.HomeVolPath); string(got) != "home-v1" {
		t.Fatalf("restored home = %q, want home-v1", got)
	}

	// Archive and restore from local cold store.
	cold := ColdStore{Dir: filepath.Join(dir, "cold")}
	if _, err := mgr.ArchiveWorkspace("src", cold); err != nil {
		t.Fatalf("ArchiveWorkspace failed: %v", err)
	}
	if mgr.HasSnapshot(srcDisks) {
		t.Fatal("expected local snapshot removed after archive")
	}
	if err := mgr.RestoreArchive("src", cold); err != nil {
		t.Fatalf("RestoreArchive failed: %v", err)
	}
	if !mgr.HasSnapshot(srcDisks) {
		t.Fatal("expected local snapshot restored from archive")
	}
}
