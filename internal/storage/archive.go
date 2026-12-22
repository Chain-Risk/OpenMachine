package storage

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrCheckpointNotFound indicates that a named checkpoint does not exist.
var ErrCheckpointNotFound = errors.New("checkpoint not found")

// CheckpointInfo describes a named CoW workspace checkpoint.
type CheckpointInfo struct {
	Name        string    `json:"name"`
	CreatedAt   time.Time `json:"created_at"`
	HasMemState bool      `json:"has_mem_state"`
	SizeBytes   int64     `json:"size_bytes"`
}

// ColdStore configures optional warm-to-cold snapshot offloading to a local directory
// or an S3/R2-compatible HTTP PUT/GET endpoint.
type ColdStore struct {
	Dir string
	URL string // Base HTTP URL (e.g. https://bucket.r2.cloudflarestorage.com/openmachine)
}

func (m *Manager) checkpointsRoot(workspaceID string) (string, error) {
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return "", err
	}
	return filepath.Join(disks.WorkDir, "snapshots", "checkpoints"), nil
}

// Fork creates a CoW clone of srcID's rootfs, /home/dev volume, and optional memory snapshot into dstID.
func (m *Manager) Fork(srcID, dstID string) (*WorkspaceDisks, error) {
	srcDisks, err := m.WorkspaceDisks(srcID)
	if err != nil {
		return nil, err
	}
	dstDisks, err := m.WorkspaceDisks(dstID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(srcDisks.WorkDir); os.IsNotExist(err) {
		return nil, ErrWorkspaceNotFound
	}
	if _, err := os.Stat(dstDisks.WorkDir); err == nil {
		return nil, fmt.Errorf("destination workspace %q already exists", dstID)
	}
	if err := os.MkdirAll(dstDisks.SnapshotDir, 0o755); err != nil {
		return nil, err
	}
	if _, err := os.Stat(srcDisks.RootFSPath); err == nil {
		if err := cloneCoW(srcDisks.RootFSPath, dstDisks.RootFSPath); err != nil {
			_ = os.RemoveAll(dstDisks.WorkDir)
			return nil, fmt.Errorf("fork rootfs: %w", err)
		}
	}
	if _, err := os.Stat(srcDisks.HomeVolPath); err == nil {
		if err := cloneCoW(srcDisks.HomeVolPath, dstDisks.HomeVolPath); err != nil {
			_ = os.RemoveAll(dstDisks.WorkDir)
			return nil, fmt.Errorf("fork home volume: %w", err)
		}
	}
	for _, snapFile := range []string{"vmstate.bin", "mem.bin"} {
		srcSnap := filepath.Join(srcDisks.SnapshotDir, snapFile)
		if _, err := os.Stat(srcSnap); err == nil {
			if err := cloneCoW(srcSnap, filepath.Join(dstDisks.SnapshotDir, snapFile)); err != nil {
				_ = os.RemoveAll(dstDisks.WorkDir)
				return nil, fmt.Errorf("fork %s: %w", snapFile, err)
			}
		}
	}
	return dstDisks, nil
}

// CreateCheckpoint stores a named CoW copy of rootfs, home.ext4, and optional latest memory snapshot.
func (m *Manager) CreateCheckpoint(workspaceID, name string, maxKeep int) (*CheckpointInfo, error) {
	if err := ValidateWorkspaceID(name); err != nil {
		return nil, fmt.Errorf("invalid checkpoint name: %w", err)
	}
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(disks.WorkDir); os.IsNotExist(err) {
		return nil, ErrWorkspaceNotFound
	}
	cpRoot, err := m.checkpointsRoot(workspaceID)
	if err != nil {
		return nil, err
	}
	cpDir := filepath.Join(cpRoot, name)
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		return nil, err
	}

	var totalSize int64
	for _, pair := range []struct{ src, dst string }{
		{disks.RootFSPath, filepath.Join(cpDir, "rootfs.ext4")},
		{disks.HomeVolPath, filepath.Join(cpDir, "home.ext4")},
	} {
		if info, err := os.Stat(pair.src); err == nil {
			if err := cloneCoW(pair.src, pair.dst); err != nil {
				_ = os.RemoveAll(cpDir)
				return nil, err
			}
			totalSize += info.Size()
		}
	}

	hasMem := false
	vmSrc := filepath.Join(disks.SnapshotDir, "vmstate.bin")
	memSrc := filepath.Join(disks.SnapshotDir, "mem.bin")
	if _, err1 := os.Stat(vmSrc); err1 == nil {
		if info2, err2 := os.Stat(memSrc); err2 == nil {
			if err := cloneCoW(vmSrc, filepath.Join(cpDir, "vmstate.bin")); err == nil {
				if err := cloneCoW(memSrc, filepath.Join(cpDir, "mem.bin")); err == nil {
					hasMem = true
					totalSize += info2.Size()
				}
			}
		}
	}

	if maxKeep > 0 {
		_ = m.PruneCheckpoints(workspaceID, maxKeep)
	}

	return &CheckpointInfo{
		Name:        name,
		CreatedAt:   time.Now().UTC(),
		HasMemState: hasMem,
		SizeBytes:   totalSize,
	}, nil
}

// ListCheckpoints returns workspace checkpoints sorted newest-first.
func (m *Manager) ListCheckpoints(workspaceID string) ([]CheckpointInfo, error) {
	cpRoot, err := m.checkpointsRoot(workspaceID)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(cpRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return []CheckpointInfo{}, nil
		}
		return nil, err
	}
	out := make([]CheckpointInfo, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		cpDir := filepath.Join(cpRoot, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		var size int64
		files, _ := os.ReadDir(cpDir)
		for _, f := range files {
			if fi, err := f.Info(); err == nil {
				size += fi.Size()
			}
		}
		_, vmErr := os.Stat(filepath.Join(cpDir, "vmstate.bin"))
		_, memErr := os.Stat(filepath.Join(cpDir, "mem.bin"))
		out = append(out, CheckpointInfo{
			Name:        entry.Name(),
			CreatedAt:   info.ModTime().UTC(),
			HasMemState: vmErr == nil && memErr == nil,
			SizeBytes:   size,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Name > out[j].Name
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// RestoreCheckpoint replaces workspace disks and snapshot state from a named checkpoint.
func (m *Manager) RestoreCheckpoint(workspaceID, name string) (bool, error) {
	if err := ValidateWorkspaceID(name); err != nil {
		return false, fmt.Errorf("invalid checkpoint name: %w", err)
	}
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return false, err
	}
	cpRoot, err := m.checkpointsRoot(workspaceID)
	if err != nil {
		return false, err
	}
	cpDir := filepath.Join(cpRoot, name)
	if _, err := os.Stat(cpDir); os.IsNotExist(err) {
		return false, ErrCheckpointNotFound
	}
	for _, pair := range []struct{ src, dst string }{
		{filepath.Join(cpDir, "rootfs.ext4"), disks.RootFSPath},
		{filepath.Join(cpDir, "home.ext4"), disks.HomeVolPath},
	} {
		if _, err := os.Stat(pair.src); err == nil {
			if err := cloneCoW(pair.src, pair.dst); err != nil {
				return false, err
			}
		}
	}
	_ = m.ClearSnapshot(disks)
	hasMem := false
	vmSrc := filepath.Join(cpDir, "vmstate.bin")
	memSrc := filepath.Join(cpDir, "mem.bin")
	if _, err1 := os.Stat(vmSrc); err1 == nil {
		if _, err2 := os.Stat(memSrc); err2 == nil {
			if err := os.MkdirAll(disks.SnapshotDir, 0o755); err != nil {
				return false, err
			}
			if err := cloneCoW(vmSrc, filepath.Join(disks.SnapshotDir, "vmstate.bin")); err != nil {
				return false, err
			}
			if err := cloneCoW(memSrc, filepath.Join(disks.SnapshotDir, "mem.bin")); err != nil {
				return false, err
			}
			hasMem = true
		}
	}
	return hasMem, nil
}

// DeleteCheckpoint deletes a named checkpoint.
func (m *Manager) DeleteCheckpoint(workspaceID, name string) error {
	if err := ValidateWorkspaceID(name); err != nil {
		return fmt.Errorf("invalid checkpoint name: %w", err)
	}
	cpRoot, err := m.checkpointsRoot(workspaceID)
	if err != nil {
		return err
	}
	cpDir := filepath.Join(cpRoot, name)
	if _, err := os.Stat(cpDir); os.IsNotExist(err) {
		return ErrCheckpointNotFound
	}
	return os.RemoveAll(cpDir)
}

// PruneCheckpoints keeps only the newest maxKeep checkpoints for a workspace.
func (m *Manager) PruneCheckpoints(workspaceID string, maxKeep int) error {
	if maxKeep <= 0 {
		return nil
	}
	list, err := m.ListCheckpoints(workspaceID)
	if err != nil || len(list) <= maxKeep {
		return err
	}
	for _, old := range list[maxKeep:] {
		_ = m.DeleteCheckpoint(workspaceID, old.Name)
	}
	return nil
}

// ArchiveWorkspace compresses snapshot files (vmstate.bin, mem.bin) into a cold archive
// (local directory or HTTP PUT URL) and removes the local mem.bin/vmstate.bin to reclaim NVMe space.
func (m *Manager) ArchiveWorkspace(workspaceID string, store ColdStore) (string, error) {
	if store.Dir == "" && store.URL == "" {
		return "", fmt.Errorf("cold store is not configured")
	}
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return "", err
	}
	if !m.HasSnapshot(disks) {
		return "", fmt.Errorf("workspace %s has no snapshot to archive", workspaceID)
	}
	archiveName := workspaceID + ".snapshot.tar.gz"
	var tmpPath string
	if store.Dir != "" {
		if err := os.MkdirAll(store.Dir, 0o755); err != nil {
			return "", err
		}
		tmpPath = filepath.Join(store.Dir, archiveName+".tmp")
	} else {
		f, err := os.CreateTemp("", "om-archive-*.tar.gz")
		if err != nil {
			return "", err
		}
		tmpPath = f.Name()
		_ = f.Close()
	}

	if err := writeSnapshotTarGz(disks.SnapshotDir, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}

	var location string
	if store.Dir != "" {
		dest := filepath.Join(store.Dir, archiveName)
		if err := os.Rename(tmpPath, dest); err != nil {
			_ = os.Remove(tmpPath)
			return "", err
		}
		location = dest
	} else {
		destURL := strings.TrimRight(store.URL, "/") + "/" + archiveName
		f, err := os.Open(tmpPath)
		if err != nil {
			_ = os.Remove(tmpPath)
			return "", err
		}
		req, err := http.NewRequest(http.MethodPut, destURL, f)
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return "", err
		}
		req.Header.Set("Content-Type", "application/gzip")
		resp, err := http.DefaultClient.Do(req)
		_ = f.Close()
		_ = os.Remove(tmpPath)
		if err != nil {
			return "", err
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return "", fmt.Errorf("cold store PUT failed (%d)", resp.StatusCode)
		}
		location = destURL
	}

	_ = m.ClearSnapshot(disks)
	return location, nil
}

// RestoreArchive restores a workspace's snapshot files from a local cold store or HTTP GET URL.
func (m *Manager) RestoreArchive(workspaceID string, store ColdStore) error {
	if store.Dir == "" && store.URL == "" {
		return fmt.Errorf("cold store is not configured")
	}
	disks, err := m.WorkspaceDisks(workspaceID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(disks.SnapshotDir, 0o755); err != nil {
		return err
	}
	archiveName := workspaceID + ".snapshot.tar.gz"

	var rc io.ReadCloser
	if store.Dir != "" {
		f, err := os.Open(filepath.Join(store.Dir, archiveName))
		if err != nil {
			return err
		}
		rc = f
	} else {
		srcURL := strings.TrimRight(store.URL, "/") + "/" + archiveName
		resp, err := http.Get(srcURL)
		if err != nil {
			return err
		}
		if resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return fmt.Errorf("cold store GET failed (%d)", resp.StatusCode)
		}
		rc = resp.Body
	}
	defer rc.Close()

	return extractSnapshotTarGz(rc, disks.SnapshotDir)
}

// CloneGoldenSnapshot copies a pre-warmed base snapshot (vmstate.bin + mem.bin) into a workspace's snapshot dir.
func (m *Manager) CloneGoldenSnapshot(goldenDir string, disks *WorkspaceDisks) bool {
	if goldenDir == "" {
		return false
	}
	vmSrc := filepath.Join(goldenDir, "vmstate.bin")
	memSrc := filepath.Join(goldenDir, "mem.bin")
	if _, err := os.Stat(vmSrc); err != nil {
		return false
	}
	if _, err := os.Stat(memSrc); err != nil {
		return false
	}
	if err := os.MkdirAll(disks.SnapshotDir, 0o755); err != nil {
		return false
	}
	if err := cloneCoW(vmSrc, filepath.Join(disks.SnapshotDir, "vmstate.bin")); err != nil {
		return false
	}
	if err := cloneCoW(memSrc, filepath.Join(disks.SnapshotDir, "mem.bin")); err != nil {
		_ = os.Remove(filepath.Join(disks.SnapshotDir, "vmstate.bin"))
		return false
	}
	return true
}

func writeSnapshotTarGz(snapDir, outPath string) error {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()

	for _, name := range []string{"vmstate.bin", "mem.bin"} {
		full := filepath.Join(snapDir, name)
		info, err := os.Stat(full)
		if err != nil {
			return err
		}
		hdr := &tar.Header{
			Name: name,
			Mode: 0o600,
			Size: info.Size(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		src, err := os.Open(full)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, src)
		_ = src.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}

func extractSnapshotTarGz(r io.Reader, snapDir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		base := filepath.Base(hdr.Name)
		if base != "vmstate.bin" && base != "mem.bin" {
			continue
		}
		out, err := os.OpenFile(filepath.Join(snapDir, base), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, tr)
		_ = out.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}
