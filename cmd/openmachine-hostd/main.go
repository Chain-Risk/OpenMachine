package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/finops"
	"github.com/openmachine-dev/openmachine/internal/lifecycle"
	"github.com/openmachine-dev/openmachine/internal/storage"
	"github.com/openmachine-dev/openmachine/internal/vmm"
	"github.com/openmachine-dev/openmachine/internal/vsock"
)

const maxConfigBodyBytes = 1 << 20 // 1 MiB
const maxUploadBodyBytes = 8 << 20 // 8 MiB

type workspaceResponse struct {
	ID                     string                 `json:"id"`
	State                  lifecycle.State        `json:"state"`
	GuestCID               uint32                 `json:"guest_cid"`
	Archived               bool                   `json:"archived,omitempty"`
	Config                 config.WorkspaceConfig `json:"config"`
	Usage                  finops.UsageStats      `json:"usage"`
	Recommendation         *finops.Recommendation `json:"recommendation,omitempty"`
	Telemetry              *vsock.GuestTelemetry  `json:"telemetry,omitempty"`
	IdleCountdownUntil     *time.Time             `json:"idle_countdown_until,omitempty"`
	IdleCountdownRemaining int                    `json:"idle_countdown_seconds,omitempty"`
	Updated                time.Time              `json:"updated"`
}

func toWorkspaceResponse(rt *lifecycle.WorkspaceRuntime) workspaceResponse {
	resp := workspaceResponse{
		ID:                 rt.ID,
		State:              rt.State,
		GuestCID:           rt.GuestCID,
		Archived:           rt.Archived,
		Config:             rt.Config,
		Usage:              rt.Usage,
		Recommendation:     rt.Recommendation,
		Telemetry:          rt.LastTelemetry,
		IdleCountdownUntil: rt.IdleCountdownUntil,
		Updated:            rt.UpdatedAt,
	}
	if rt.IdleCountdownUntil != nil {
		rem := int(math.Ceil(time.Until(*rt.IdleCountdownUntil).Seconds()))
		if rem > 0 {
			resp.IdleCountdownRemaining = rem
		}
	}
	return resp
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func decodeConfigBody(r *http.Request, base config.WorkspaceConfig) (config.WorkspaceConfig, bool, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxConfigBodyBytes))
	if err != nil {
		return base, false, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return base, false, nil
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "yaml") {
		cfg, err := config.ParseYAML([]byte(trimmed))
		return cfg, true, err
	}
	cfg := base
	if err := json.Unmarshal([]byte(trimmed), &cfg); err != nil {
		return base, true, err
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return base, true, err
	}
	return cfg, true, nil
}

func resolveServicePort(service string) (uint32, error) {
	switch strings.ToLower(strings.TrimSpace(service)) {
	case "", "ssh":
		return vsock.SSHPort, nil
	case "desktop", "vnc":
		return vsock.DesktopPort, nil
	default:
		return 0, fmt.Errorf("unsupported service %q (supported: ssh, desktop)", service)
	}
}

func newHandler(ctx context.Context, mgr *lifecycle.Manager, watchdogInterval time.Duration) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, _ *http.Request) {
		rts := mgr.ListRuntimes()
		items := make([]workspaceResponse, 0, len(rts))
		for _, rt := range rts {
			items = append(items, toWorkspaceResponse(rt))
		}
		writeJSON(w, http.StatusOK, map[string]any{"workspaces": items})
	})

	mux.HandleFunc("GET /v1/finops", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, mgr.FinOpsSummary())
	})

	mux.HandleFunc("POST /v1/host/drain", func(w http.ResponseWriter, r *http.Request) {
		mgr.SetShutdownMode("hibernate")
		mgr.ShutdownAll(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{"status": "drained"})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		baseCfg := config.DefaultWorkspaceConfig()
		if existing, ok := mgr.GetRuntime(id); ok {
			baseCfg = existing.Config
		}
		cfg, _, err := decodeConfigBody(r, baseCfg)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid config: %v", err), http.StatusBadRequest)
			return
		}
		rt, err := mgr.StartOrWake(r.Context(), id, cfg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mgr.EnsureIdleWatchdog(ctx, id, watchdogInterval)
		writeJSON(w, http.StatusOK, toWorkspaceResponse(rt))
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/hibernate", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := mgr.Hibernate(r.Context(), id); err != nil {
			switch {
			case errors.Is(err, lifecycle.ErrWorkspaceNotFound):
				http.Error(w, err.Error(), http.StatusNotFound)
			case errors.Is(err, lifecycle.ErrWorkspaceNotRunning):
				http.Error(w, err.Error(), http.StatusConflict)
			default:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "state": lifecycle.StateHibernated})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/keep-alive", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		notified, err := mgr.KeepAlive(id)
		if err != nil {
			switch {
			case errors.Is(err, lifecycle.ErrWorkspaceNotFound):
				http.Error(w, err.Error(), http.StatusNotFound)
			case errors.Is(err, lifecycle.ErrWorkspaceNotRunning):
				http.Error(w, err.Error(), http.StatusConflict)
			default:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":             id,
			"state":          lifecycle.StateRunning,
			"guest_notified": notified,
		})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/fork", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			NewID string `json:"new_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rt, err := mgr.Fork(r.Context(), id, req.NewID)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, toWorkspaceResponse(rt))
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/checkpoints", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Name == "" {
			req.Name = "cp-" + time.Now().UTC().Format("20060102-150405")
		}
		info, err := mgr.CreateCheckpoint(id, req.Name)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, info)
	})

	mux.HandleFunc("GET /v1/workspaces/{id}/checkpoints", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		list, err := mgr.ListCheckpoints(id)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"checkpoints": list})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/checkpoints/{name}/restore", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), r.PathValue("name")
		rt, err := mgr.RestoreCheckpoint(id, name)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) || errors.Is(err, storage.ErrCheckpointNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, toWorkspaceResponse(rt))
	})

	mux.HandleFunc("DELETE /v1/workspaces/{id}/checkpoints/{name}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), r.PathValue("name")
		if err := mgr.DeleteCheckpoint(id, name); err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) || errors.Is(err, storage.ErrCheckpointNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": name})
	})

	mux.HandleFunc("PUT /v1/workspaces/{id}/secrets", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var env map[string]string
		if err := json.NewDecoder(io.LimitReader(r.Body, maxConfigBodyBytes)).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		injected, err := mgr.SetSecrets(id, env)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "count": len(env), "injected": injected})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Filename   string `json:"filename"`
			ContentB64 string `json:"content_b64"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxUploadBodyBytes)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		raw, err := base64.StdEncoding.DecodeString(req.ContentB64)
		if err != nil {
			http.Error(w, "invalid content_b64", http.StatusBadRequest)
			return
		}
		saved, err := mgr.UploadFile(id, req.Filename, raw)
		if err != nil {
			switch {
			case errors.Is(err, lifecycle.ErrWorkspaceNotFound):
				http.Error(w, err.Error(), http.StatusNotFound)
			case errors.Is(err, lifecycle.ErrWorkspaceNotRunning):
				http.Error(w, err.Error(), http.StatusConflict)
			default:
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "saved": saved, "bytes": len(raw)})
	})

	mux.HandleFunc("GET /v1/workspaces/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		path := r.URL.Query().Get("path")
		entries, err := mgr.ListFiles(id, path)
		if err != nil {
			switch {
			case errors.Is(err, lifecycle.ErrWorkspaceNotFound):
				http.Error(w, err.Error(), http.StatusNotFound)
			case errors.Is(err, lifecycle.ErrWorkspaceNotRunning):
				http.Error(w, err.Error(), http.StatusConflict)
			default:
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "path": path, "files": entries})
	})

	mux.HandleFunc("GET /v1/workspaces/{id}/files/download", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		name, data, err := mgr.DownloadFile(id, r.URL.Query().Get("path"))
		if err != nil {
			switch {
			case errors.Is(err, lifecycle.ErrWorkspaceNotFound):
				http.Error(w, err.Error(), http.StatusNotFound)
			case errors.Is(err, lifecycle.ErrWorkspaceNotRunning):
				http.Error(w, err.Error(), http.StatusConflict)
			default:
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(name)))
		_, _ = w.Write(data)
	})

	mux.HandleFunc("DELETE /v1/workspaces/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := mgr.DeleteFile(id, r.URL.Query().Get("path")); err != nil {
			switch {
			case errors.Is(err, lifecycle.ErrWorkspaceNotFound):
				http.Error(w, err.Error(), http.StatusNotFound)
			case errors.Is(err, lifecycle.ErrWorkspaceNotRunning):
				http.Error(w, err.Error(), http.StatusConflict)
			default:
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/packages", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Action   string   `json:"action"` // "install" or "remove"
			Packages []string `json:"packages"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxConfigBodyBytes)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, err := mgr.ManagePackages(id, req.Action, req.Packages)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		loc, err := mgr.Archive(id)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "state": lifecycle.StateArchived, "location": loc})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/unarchive", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		rt, err := mgr.Unarchive(id)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, toWorkspaceResponse(rt))
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/upgrade", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rt, err := mgr.Upgrade(r.Context(), id)
		if err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, toWorkspaceResponse(rt))
	})

	mux.HandleFunc("GET /v1/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rt, ok := mgr.GetRuntime(id)
		if !ok {
			http.Error(w, "workspace not found", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, toWorkspaceResponse(rt))
	})

	mux.HandleFunc("GET /v1/workspaces/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rt, ok := mgr.GetRuntime(id)
		if !ok {
			http.Error(w, "workspace not found", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, rt.Config)
	})

	mux.HandleFunc("PUT /v1/workspaces/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		baseCfg := config.DefaultWorkspaceConfig()
		if existing, ok := mgr.GetRuntime(id); ok {
			baseCfg = existing.Config
		}
		cfg, provided, err := decodeConfigBody(r, baseCfg)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid config: %v", err), http.StatusBadRequest)
			return
		}
		if !provided {
			http.Error(w, "config body is required", http.StatusBadRequest)
			return
		}
		rt, err := mgr.SetConfig(id, cfg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, toWorkspaceResponse(rt))
	})

	mux.HandleFunc("DELETE /v1/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := mgr.Delete(r.Context(), id); err != nil {
			if errors.Is(err, lifecycle.ErrWorkspaceNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
	})

	mux.HandleFunc("POST /v1/workspaces/{id}/forward", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			LocalAddr string `json:"local_addr"`
			Service   string `json:"service"` // "ssh" or "desktop"
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.LocalAddr == "" {
			req.LocalAddr = "127.0.0.1:0"
		}
		port, err := resolveServicePort(req.Service)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ln, err := mgr.ForwardTCPToVsock(ctx, id, req.LocalAddr, port)
		if err != nil {
			http.Error(w, fmt.Sprintf("forward failed: %v", err), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":          id,
			"service":     req.Service,
			"listen_addr": ln.Addr().String(),
		})
	})

	mux.HandleFunc("GET /v1/workspaces/{id}/tunnel", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := storage.ValidateWorkspaceID(id); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		port, err := resolveServicePort(r.URL.Query().Get("service"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		vsockConn, err := mgr.DialGuestVsock(id, port)
		if err != nil {
			http.Error(w, fmt.Sprintf("tunnel dial failed: %v", err), http.StatusConflict)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = vsockConn.Close()
			http.Error(w, "server does not support connection hijacking", http.StatusInternalServerError)
			return
		}
		clientConn, brw, err := hj.Hijack()
		if err != nil {
			_ = vsockConn.Close()
			return
		}
		if _, err := clientConn.Write([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n")); err != nil {
			_ = clientConn.Close()
			_ = vsockConn.Close()
			return
		}

		done := make(chan struct{}, 2)
		go func() {
			_, _ = io.Copy(vsockConn, brw.Reader)
			done <- struct{}{}
		}()
		go func() {
			_, _ = io.Copy(clientConn, vsockConn)
			done <- struct{}{}
		}()
		<-done
		_ = clientConn.Close()
		_ = vsockConn.Close()
	})

	return mux
}

func main() {
	var (
		dataDir          = flag.String("data-dir", filepath.Join(os.TempDir(), "openmachine-data"), "Base directory for CoW disks and snapshots")
		goldenRootFS     = flag.String("rootfs", "image/out/dev-x86_64/rootfs.ext4", "Path to golden Wolfi ext4 rootfs")
		kernelPath       = flag.String("kernel", "image/out/vmlinux.bin", "Path to uncompressed Linux kernel for Firecracker")
		firecrackerBin   = flag.String("firecracker", "bin/firecracker", "Path to firecracker binary")
		adminSock        = flag.String("admin-sock", filepath.Join(os.TempDir(), "openmachine-hostd.sock"), "Host daemon control UDS path")
		adminSockMode    = flag.String("admin-sock-mode", "0600", "Octal file permissions for the admin Unix domain socket")
		jailerBin        = flag.String("jailer", "", "Optional path to Firecracker jailer binary for chroot/seccomp sandboxing")
		jailerUID        = flag.Int("jailer-uid", 0, "UID passed to Firecracker jailer")
		jailerGID        = flag.Int("jailer-gid", 0, "GID passed to Firecracker jailer")
		jailerChrootBase = flag.String("jailer-chroot-base", "/srv/jailer", "Chroot base directory for Firecracker jailer")
		netTap           = flag.String("net-tap", "", "Optional host TAP device name to attach as eth0")
		netGuestIP       = flag.String("net-guest-ip", "", "Optional guest IPv4 CIDR (e.g. 172.16.0.2/30)")
		netGateway       = flag.String("net-gateway", "", "Optional guest default gateway IPv4")
		netDNS           = flag.String("net-dns", "1.1.1.1", "Guest DNS server IP written to /etc/resolv.conf when networking is enabled")
		shutdownMode     = flag.String("shutdown-mode", "hibernate", "Action for running VMs on SIGINT/SIGTERM: hibernate or stop")
		diffSnapshots    = flag.Bool("diff-snapshots", false, "Use Firecracker Diff snapshot mode when a base snapshot exists")
		coldStoreDir     = flag.String("cold-store-dir", "", "Optional local directory for warm-to-cold snapshot archives")
		coldStoreURL     = flag.String("cold-store-url", "", "Optional HTTP PUT/GET base URL (e.g. S3/R2) for cold snapshot archives")
		coldAfter        = flag.Duration("cold-after", 24*time.Hour, "Archive hibernated workspaces after this duration when cold store is set")
		goldenSnapDir    = flag.String("golden-snapshot-dir", "", "Optional pre-warmed base snapshot directory cloned for fresh workspaces")
		maxCheckpoints   = flag.Int("max-checkpoints", 5, "Maximum named checkpoints retained per workspace")
		hourlyVCPURate   = flag.Float64("hourly-vcpu-rate", 0.035, "Hourly USD rate per vCPU for FinOps savings estimates")
		hourlyGiBRate    = flag.Float64("hourly-gib-rate", 0.004, "Hourly USD rate per GiB RAM for FinOps savings estimates")
		spotMetadataURL  = flag.String("spot-metadata-url", "", "Optional cloud spot-termination URL that triggers hibernate drain on HTTP 200")
	)
	flag.Parse()

	sockMode, err := strconv.ParseUint(*adminSockMode, 8, 32)
	if err != nil {
		log.Fatalf("invalid -admin-sock-mode %q: %v", *adminSockMode, err)
	}

	store, err := storage.NewManager(*dataDir, *goldenRootFS)
	if err != nil {
		log.Fatalf("init storage: %v", err)
	}
	mgr := lifecycle.NewManager(*firecrackerBin, *kernelPath, store)
	mgr.SetShutdownMode(*shutdownMode)
	mgr.SetDiffSnapshots(*diffSnapshots)
	mgr.SetMaxCheckpoints(*maxCheckpoints)
	mgr.SetGoldenSnapshotDir(*goldenSnapDir)
	mgr.SetColdStore(storage.ColdStore{Dir: *coldStoreDir, URL: *coldStoreURL})
	mgr.SetPricing(finops.Pricing{VCPUPerHour: *hourlyVCPURate, GiBPerHour: *hourlyGiBRate})
	if *jailerBin != "" {
		mgr.SetJailerConfig(&vmm.JailerConfig{
			BinaryPath: *jailerBin,
			UID:        *jailerUID,
			GID:        *jailerGID,
			ChrootBase: *jailerChrootBase,
		})
	}
	if *netTap != "" {
		mgr.SetNetworkConfig(&vmm.NetConfig{
			IfaceID:     "eth0",
			HostDevName: *netTap,
			GuestIP:     *netGuestIP,
			GatewayIP:   *netGateway,
			DNS:         *netDNS,
		})
	}
	if err := mgr.LoadPersistedState(); err != nil {
		log.Fatalf("load persisted workspaces: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go mgr.RunScheduler(ctx, time.Minute, *coldAfter)
	if *spotMetadataURL != "" {
		go mgr.RunSpotWatcher(ctx, *spotMetadataURL, 5*time.Second)
	}

	_ = os.Remove(*adminSock)
	ln, err := net.Listen("unix", *adminSock)
	if err != nil {
		log.Fatalf("listen admin sock: %v", err)
	}
	if err := os.Chmod(*adminSock, os.FileMode(sockMode)); err != nil {
		log.Fatalf("chmod admin sock: %v", err)
	}
	defer os.Remove(*adminSock)

	srv := &http.Server{Handler: newHandler(ctx, mgr, 15*time.Second), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("openmachine-hostd listening on %s (mode=%04o, shutdown-mode=%s)", *adminSock, sockMode, *shutdownMode)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("openmachine-hostd shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	mgr.ShutdownAll(shutdownCtx)
}
