package storage

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
)

func BenchmarkValidateWorkspaceID(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if err := ValidateWorkspaceID("dev-workspace_01"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSaveAndLoadMetadata(b *testing.B) {
	dir := b.TempDir()
	mgr, err := NewManager(dir, filepath.Join(dir, "golden.ext4"))
	if err != nil {
		b.Fatal(err)
	}
	meta := WorkspaceMetadata{
		ID:        "bench-ws",
		State:     "hibernated",
		GuestCID:  3,
		Config:    config.DefaultWorkspaceConfig(),
		UpdatedAt: time.Now().UTC(),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := mgr.SaveMetadata(meta); err != nil {
			b.Fatal(err)
		}
		if _, err := mgr.LoadMetadata("bench-ws"); err != nil {
			b.Fatal(err)
		}
	}
}
