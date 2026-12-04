package main

import (
"context"
"encoding/json"
"flag"
"fmt"
"log"
"net"
"net/http"
"net/http/httputil"
"net/url"
"os"
"path/filepath"
"strings"
"time"
)

func hostdClient(sock string) *http.Client {
return &http.Client{
Timeout: 30 * time.Second,
Transport: &http.Transport{
DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
var d net.Dialer
return d.DialContext(ctx, "unix", sock)
},
},
}
}

func main() {
addr := flag.String("listen", ":8090", "Edge reverse-proxy listen address")
adminSock := flag.String("admin-sock", filepath.Join(os.TempDir(), "openmachine-hostd.sock"), "Host daemon UDS path")
flag.Parse()

hc := hostdClient(*adminSock)
mux := http.NewServeMux()

mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
w.WriteHeader(http.StatusOK)
_, _ = w.Write([]byte("ok\n"))
})

// Wake-on-HTTP handler: resolves X-Workspace-ID, wakes workspace if hibernated, and proxies request
mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
wsID := r.Header.Get("X-Workspace-ID")
if wsID == "" {
parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
wsID = parts[0]
}
if wsID == "" {
http.Error(w, "missing X-Workspace-ID header or /{workspace-id} path prefix", http.StatusBadRequest)
return
}

resp, err := hc.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/start", wsID), "application/json", nil)
if err != nil {
http.Error(w, fmt.Sprintf("wake workspace %s: %v", wsID, err), http.StatusBadGateway)
return
}
var stateResp struct {
ID    string `json:"id"`
State string `json:"state"`
}
_ = json.NewDecoder(resp.Body).Decode(&stateResp)
_ = resp.Body.Close()

upstreamHeader := r.Header.Get("X-Upstream-URL")
if upstreamHeader == "" {
w.Header().Set("Content-Type", "application/json")
_ = json.NewEncoder(w).Encode(map[string]any{
"workspace_id": stateResp.ID,
"state":        stateResp.State,
"status":       "awake",
})
return
}

target, err := url.Parse(upstreamHeader)
if err != nil {
http.Error(w, "invalid X-Upstream-URL", http.StatusBadRequest)
return
}
httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
})

srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
log.Printf("openmachine-edge listening on %s (admin-sock=%s)", *addr, *adminSock)
log.Fatal(srv.ListenAndServe())
}
