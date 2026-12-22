package main

import (
	"context"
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
	"strings"
	"syscall"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/lifecycle"
	"github.com/openmachine-dev/openmachine/internal/storage"
	"github.com/openmachine-dev/openmachine/internal/vsock"
)

const maxConfigBodyBytes = 1 << 20 // 1 MiB

type workspaceResponse struct {
	ID                     string                 `json:"id"`
	State                  lifecycle.State        `json:"state"`
	GuestCID               uint32                 `json:"guest_cid"`
	Config                 config.WorkspaceConfig `json:"config"`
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
		Config:             rt.Config,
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
	if err := cfg.Validate(); err != nil {
		return base, true, err
	}
	return cfg, true, nil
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
		port := uint32(vsock.SSHPort)
		if req.Service == "desktop" {
			port = vsock.DesktopPort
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

	return mux
}

func main() {
	var (
		dataDir        = flag.String("data-dir", filepath.Join(os.TempDir(), "openmachine-data"), "Base directory for CoW disks and snapshots")
		goldenRootFS   = flag.String("rootfs", "image/out/dev-x86_64/rootfs.ext4", "Path to golden Wolfi ext4 rootfs")
		kernelPath     = flag.String("kernel", "image/out/vmlinux.bin", "Path to uncompressed Linux kernel for Firecracker")
		firecrackerBin = flag.String("firecracker", "bin/firecracker", "Path to firecracker binary")
		adminSock      = flag.String("admin-sock", filepath.Join(os.TempDir(), "openmachine-hostd.sock"), "Host daemon control UDS path")
	)
	flag.Parse()

	store, err := storage.NewManager(*dataDir, *goldenRootFS)
	if err != nil {
		log.Fatalf("init storage: %v", err)
	}
	mgr := lifecycle.NewManager(*firecrackerBin, *kernelPath, store)
	if err := mgr.LoadPersistedState(); err != nil {
		log.Fatalf("load persisted workspaces: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	_ = os.Remove(*adminSock)
	ln, err := net.Listen("unix", *adminSock)
	if err != nil {
		log.Fatalf("listen admin sock: %v", err)
	}
	defer os.Remove(*adminSock)

	srv := &http.Server{Handler: newHandler(ctx, mgr, 15*time.Second), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("openmachine-hostd listening on %s", *adminSock)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
