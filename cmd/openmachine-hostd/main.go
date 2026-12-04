package main

import (
"context"
"encoding/json"
"flag"
"fmt"
"log"
"net"
"net/http"
"os"
"os/signal"
"path/filepath"
"syscall"
"time"

"github.com/openmachine-dev/openmachine/internal/config"
"github.com/openmachine-dev/openmachine/internal/lifecycle"
"github.com/openmachine-dev/openmachine/internal/storage"
"github.com/openmachine-dev/openmachine/internal/vsock"
)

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

ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer stop()

mux := http.NewServeMux()
mux.HandleFunc("POST /v1/workspaces/{id}/start", func(w http.ResponseWriter, r *http.Request) {
id := r.PathValue("id")
rt, err := mgr.StartOrWake(r.Context(), id, config.DefaultWorkspaceConfig())
if err != nil {
http.Error(w, err.Error(), http.StatusInternalServerError)
return
}
go mgr.RunIdleWatchdog(ctx, id, 15*time.Second)
_ = json.NewEncoder(w).Encode(map[string]any{"id": rt.ID, "state": rt.State})
})

mux.HandleFunc("POST /v1/workspaces/{id}/hibernate", func(w http.ResponseWriter, r *http.Request) {
id := r.PathValue("id")
if err := mgr.Hibernate(r.Context(), id); err != nil {
http.Error(w, err.Error(), http.StatusInternalServerError)
return
}
_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "state": lifecycle.StateHibernated})
})

mux.HandleFunc("GET /v1/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
id := r.PathValue("id")
rt, ok := mgr.GetRuntime(id)
if !ok {
http.Error(w, "workspace not found", http.StatusNotFound)
return
}
_ = json.NewEncoder(w).Encode(map[string]any{
"id":        rt.ID,
"state":     rt.State,
"telemetry": rt.LastTelemetry,
"updated":   rt.UpdatedAt,
})
})

mux.HandleFunc("POST /v1/workspaces/{id}/forward", func(w http.ResponseWriter, r *http.Request) {
id := r.PathValue("id")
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
_ = json.NewEncoder(w).Encode(map[string]any{
"id":          id,
"service":     req.Service,
"listen_addr": ln.Addr().String(),
})
})

_ = os.Remove(*adminSock)
ln, err := net.Listen("unix", *adminSock)
if err != nil {
log.Fatalf("listen admin sock: %v", err)
}
defer os.Remove(*adminSock)

srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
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
