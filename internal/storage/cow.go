package storage

import (
"fmt"
"os"
"os/exec"
"path/filepath"
)

type WorkspaceDisks struct {
WorkspaceID string
WorkDir     string
RootFSPath  string
HomeVolPath string
SnapshotDir string
}

type Manager struct {
BaseDir      string
GoldenRootFS string
}

func NewManager(baseDir, goldenRootFS string) (*Manager, error) {
if err := os.MkdirAll(baseDir, 0o755); err != nil {
return nil, fmt.Errorf("create storage base dir: %w", err)
}
return &Manager{
BaseDir:      baseDir,
GoldenRootFS: goldenRootFS,
}, nil
}

// Provision creates a CoW clone of the golden Wolfi rootfs and ensures a persistent /home/dev ext4 volume exists.
func (m *Manager) Provision(workspaceID string, homeSizeMB int64) (*WorkspaceDisks, error) {
wsDir := filepath.Join(m.BaseDir, "workspaces", workspaceID)
snapDir := filepath.Join(wsDir, "snapshots", "latest")
if err := os.MkdirAll(snapDir, 0o755); err != nil {
return nil, fmt.Errorf("mkdir workspace dirs: %w", err)
}

disks := &WorkspaceDisks{
WorkspaceID: workspaceID,
WorkDir:     wsDir,
RootFSPath:  filepath.Join(wsDir, "rootfs.ext4"),
HomeVolPath: filepath.Join(wsDir, "home.ext4"),
SnapshotDir: snapDir,
}

if _, err := os.Stat(disks.RootFSPath); os.IsNotExist(err) {
if err := cloneCoW(m.GoldenRootFS, disks.RootFSPath); err != nil {
return nil, fmt.Errorf("clone golden rootfs: %w", err)
}
}

if _, err := os.Stat(disks.HomeVolPath); os.IsNotExist(err) {
if homeSizeMB <= 0 {
homeSizeMB = 4096
}
if err := createSparseExt4(disks.HomeVolPath, "openmachine-home", homeSizeMB); err != nil {
return nil, fmt.Errorf("create home volume: %w", err)
}
}

return disks, nil
}

// SaveDiskSnapshot creates a CoW backup of the active disks alongside Firecracker's vmstate/mem files.
func (m *Manager) SaveDiskSnapshot(disks *WorkspaceDisks) error {
if err := os.MkdirAll(disks.SnapshotDir, 0o755); err != nil {
return err
}
if err := cloneCoW(disks.RootFSPath, filepath.Join(disks.SnapshotDir, "rootfs.ext4")); err != nil {
return fmt.Errorf("snapshot rootfs: %w", err)
}
if err := cloneCoW(disks.HomeVolPath, filepath.Join(disks.SnapshotDir, "home.ext4")); err != nil {
return fmt.Errorf("snapshot home vol: %w", err)
}
return nil
}

// HasSnapshot reports whether a valid Firecracker memory + state snapshot exists for fast wake.
func (m *Manager) HasSnapshot(disks *WorkspaceDisks) bool {
for _, name := range []string{"vmstate.bin", "mem.bin"} {
if _, err := os.Stat(filepath.Join(disks.SnapshotDir, name)); err != nil {
return false
}
}
return true
}

func cloneCoW(src, dst string) error {
tmp := dst + ".tmp"
_ = os.Remove(tmp)
cmd := exec.Command("cp", "--reflink=auto", "--sparse=always", src, tmp)
if out, err := cmd.CombinedOutput(); err != nil {
return fmt.Errorf("cp reflink failed (%v): %s", err, string(out))
}
return os.Rename(tmp, dst)
}

func createSparseExt4(path, label string, sizeMB int64) error {
f, err := os.Create(path)
if err != nil {
return err
}
if err := f.Truncate(sizeMB * 1024 * 1024); err != nil {
_ = f.Close()
return err
}
if err := f.Close(); err != nil {
return err
}
cmd := exec.Command("mkfs.ext4", "-q", "-F", "-L", label, path)
if out, err := cmd.CombinedOutput(); err != nil {
return fmt.Errorf("mkfs.ext4 failed (%v): %s", err, string(out))
}
return nil
}
