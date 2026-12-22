package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/finops"
)

const metadataFilename = "workspace.json"

var validWorkspaceID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

// ErrWorkspaceNotFound indicates that no persisted workspace directory exists for the given ID.
var ErrWorkspaceNotFound = errors.New("workspace not found")

type WorkspaceDisks struct {
	WorkspaceID string
	WorkDir     string
	RootFSPath  string
	HomeVolPath string
	SnapshotDir string
}

// WorkspaceMetadata is persisted at <baseDir>/workspaces/<id>/workspace.json
// so openmachine-hostd recovers workspace configs, CIDs, usage metrics, and states across restarts.
type WorkspaceMetadata struct {
	ID        string                 `json:"id"`
	State     string                 `json:"state"`
	GuestCID  uint32                 `json:"guest_cid"`
	Archived  bool                   `json:"archived,omitempty"`
	Config    config.WorkspaceConfig `json:"config"`
	Usage     finops.UsageStats      `json:"usage"`
	UpdatedAt time.Time              `json:"updated_at"`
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

// ValidateWorkspaceID enforces safe, single-segment workspace identifiers (preventing path traversal).
func ValidateWorkspaceID(workspaceID string) error {
	if !validWorkspaceID.MatchString(workspaceID) {
		return fmt.Errorf("invalid workspace id %q: must start with alphanumeric and contain only [a-zA-Z0-9_-] (max 63 chars)", workspaceID)
	}
	return nil
}

// WorkspaceDisks computes the expected host paths for a workspace without creating directories or files.
func (m *Manager) WorkspaceDisks(workspaceID string) (*WorkspaceDisks, error) {
	if err := ValidateWorkspaceID(workspaceID); err != nil {
		return nil, err
	}
	wsDir := filepath.Join(m.BaseDir, "workspaces", workspaceID)
	return &WorkspaceDisks{
		WorkspaceID: workspaceID,
		WorkDir:     wsDir,
		RootFSPath:  filepath.Join(wsDir, "rootfs.ext4"),
		HomeVolPath: filepath.Join(wsDir, "home.ext4"),
		SnapshotDir: filepath.Join(wsDir, "snapshots", "latest"),
	}, nil
}

// Provision creates a CoW clone of the golden Wolfi rootfs and ensures a persistent /home/dev ext4 volume exists.
func (m *Manager) Provision(workspaceID string, homeSizeMB int64) (*WorkspaceDisks, error) {
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(disks.SnapshotDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir workspace dirs: %w", err)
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

// SaveMetadata atomically persists workspace metadata to disk.
func (m *Manager) SaveMetadata(meta WorkspaceMetadata) error {
	disks, err := m.WorkspaceDisks(meta.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(disks.WorkDir, 0o755); err != nil {
		return fmt.Errorf("mkdir workspace dir: %w", err)
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal workspace metadata: %w", err)
	}
	data = append(data, '\n')

	target := filepath.Join(disks.WorkDir, metadataFilename)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write temp metadata: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit metadata: %w", err)
	}
	return nil
}

// LoadMetadata reads persisted workspace metadata if present.
func (m *Manager) LoadMetadata(workspaceID string) (*WorkspaceMetadata, error) {
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(disks.WorkDir, metadataFilename)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrWorkspaceNotFound
		}
		return nil, fmt.Errorf("read metadata: %w", err)
	}
	var meta WorkspaceMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("parse metadata for %s: %w", workspaceID, err)
	}
	if meta.ID == "" {
		meta.ID = workspaceID
	}
	return &meta, nil
}

// ListWorkspaces returns sorted workspace IDs present under <baseDir>/workspaces.
func (m *Manager) ListWorkspaces() ([]string, error) {
	root := filepath.Join(m.BaseDir, "workspaces")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("read workspaces dir: %w", err)
	}
	var ids []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if ValidateWorkspaceID(entry.Name()) == nil {
			ids = append(ids, entry.Name())
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// Delete removes all persisted disks, snapshots, and metadata for a workspace.
func (m *Manager) Delete(workspaceID string) error {
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(disks.WorkDir); os.IsNotExist(err) {
		return ErrWorkspaceNotFound
	}
	if err := os.RemoveAll(disks.WorkDir); err != nil {
		return fmt.Errorf("delete workspace %s: %w", workspaceID, err)
	}
	return nil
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

// ClearSnapshot deletes saved Firecracker memory/CPU state so the next start performs a cold boot.
func (m *Manager) ClearSnapshot(disks *WorkspaceDisks) error {
	for _, name := range []string{"vmstate.bin", "mem.bin"} {
		if err := os.Remove(filepath.Join(disks.SnapshotDir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// UpgradeRootFS replaces the workspace's OS rootfs.ext4 with a fresh CoW clone of the golden image
// and invalidates any old memory snapshot while preserving the persistent /home/dev volume.
func (m *Manager) UpgradeRootFS(workspaceID string) error {
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(disks.WorkDir); os.IsNotExist(err) {
		return ErrWorkspaceNotFound
	}
	if err := cloneCoW(m.GoldenRootFS, disks.RootFSPath); err != nil {
		return fmt.Errorf("upgrade rootfs from golden image: %w", err)
	}
	return m.ClearSnapshot(disks)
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
