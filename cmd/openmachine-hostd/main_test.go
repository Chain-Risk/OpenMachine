package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/lifecycle"
	"github.com/openmachine-dev/openmachine/internal/storage"
)

func TestHostdWorkspaceConfigListKeepAliveAndDeleteAPI(t *testing.T) {
	dir := t.TempDir()
	store, err := storage.NewManager(dir, filepath.Join(dir, "golden.ext4"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := lifecycle.NewManager("mock-fc", "mock-vmlinux", store)
	h := newHandler(context.Background(), mgr, time.Hour)

	// Invalid workspace ID returns 400.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces/-invalid", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid workspace ID, got %d", rec.Code)
	}

	// PUT YAML config creates workspace record and persists policy.
	yamlBody := "profile: wolfi-desktop-base\nidle_policy:\n  timeout_minutes: 20\n  countdown_seconds: 45\n"
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/v1/workspaces/demo/config", bytes.NewBufferString(yamlBody))
	req.Header.Set("Content-Type", "application/x-yaml")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT config status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// GET config returns updated values.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/workspaces/demo/config", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config status = %d", rec.Code)
	}
	var cfg config.WorkspaceConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Profile != config.ProfileDesktop || cfg.IdlePolicy.TimeoutMinutes != 20 || cfg.IdlePolicy.CountdownSeconds != 45 {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	// GET /v1/workspaces lists demo.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/workspaces", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("LIST status = %d", rec.Code)
	}
	var listResp struct {
		Workspaces []workspaceResponse `json:"workspaces"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Workspaces) != 1 || listResp.Workspaces[0].ID != "demo" {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// Keep-alive on non-running workspace returns 409 Conflict.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/keep-alive", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for keep-alive on stopped workspace, got %d", rec.Code)
	}

	// POST /packages persists package list even when workspace is stopped.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/packages", bytes.NewBufferString(`{"action":"install","packages":["ripgrep"]}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST packages status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// GET /files on non-running workspace returns 409 Conflict.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/workspaces/demo/files", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for files on stopped workspace, got %d", rec.Code)
	}

	// DELETE removes workspace; second DELETE returns 404.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/workspaces/demo", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/workspaces/demo", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on second DELETE, got %d", rec.Code)
	}
}
