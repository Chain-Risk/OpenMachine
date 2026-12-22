package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openmachine-dev/openmachine/internal/storage"
	"github.com/openmachine-dev/openmachine/internal/ui"
	"github.com/openmachine-dev/openmachine/internal/wsutil"
)

type edgeConfig struct {
	AdminSock        string
	AuthToken        string
	Domain           string
	AllowedUpstreams []string
}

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

func (e *edgeConfig) authorized(r *http.Request) bool {
	if e.AuthToken == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if strings.HasPrefix(auth, prefix) {
		provided := strings.TrimSpace(strings.TrimPrefix(auth, prefix))
		if subtle.ConstantTimeCompare([]byte(provided), []byte(e.AuthToken)) == 1 {
			return true
		}
	}
	if ck, err := r.Cookie("om_session"); err == nil && ck.Value != "" {
		if subtle.ConstantTimeCompare([]byte(ck.Value), []byte(e.AuthToken)) == 1 {
			return true
		}
	}
	return false
}

// extractWorkspaceAndPort resolves workspace ID (and optional preview port from <port>-<id>.<domain>).
func (e *edgeConfig) extractWorkspaceAndPort(r *http.Request) (wsID string, previewPort int) {
	if id := strings.TrimSpace(r.Header.Get("X-Workspace-ID")); id != "" {
		return id, 0
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	domain := strings.ToLower(strings.TrimPrefix(strings.TrimSuffix(e.Domain, "."), "."))
	if domain != "" && strings.HasSuffix(host, "."+domain) {
		sub := strings.TrimSuffix(host, "."+domain)
		if sub != "" && !strings.Contains(sub, ".") {
			// Support <port>-<workspace-id>.<domain> live port previews (e.g. 3000-demo.openmachine.dev).
			if portStr, rest, ok := strings.Cut(sub, "-"); ok {
				if p, err := strconv.Atoi(portStr); err == nil && p >= 1 && p <= 65535 && storage.ValidateWorkspaceID(rest) == nil {
					return rest, p
				}
			}
			return sub, 0
		}
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	if trimmed == "" || strings.HasPrefix(trimmed, "v1/") || strings.HasPrefix(trimmed, "api/") || strings.HasPrefix(trimmed, "ui/") || trimmed == "ui" {
		return "", 0
	}
	parts := strings.SplitN(trimmed, "/", 2)
	return parts[0], 0
}

func (e *edgeConfig) isUpstreamAllowed(target *url.URL) bool {
	if target.Scheme != "http" && target.Scheme != "https" {
		return false
	}
	if target.Host == "" {
		return false
	}
	if len(e.AllowedUpstreams) == 0 {
		host := target.Hostname()
		if host == "localhost" {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
	for _, entry := range e.AllowedUpstreams {
		allowed := strings.TrimSpace(entry)
		if allowed == "" {
			continue
		}
		if strings.Contains(allowed, "://") {
			if strings.HasPrefix(target.String(), allowed) {
				return true
			}
		} else if strings.EqualFold(target.Host, allowed) || strings.EqualFold(target.Hostname(), allowed) {
			return true
		}
	}
	return false
}

func wakeWorkspace(hc *http.Client, wsID string) (int, map[string]any, error) {
	resp, err := hc.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/start", wsID), "application/json", nil)
	if err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("wake workspace %s: %w", wsID, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return resp.StatusCode, nil, fmt.Errorf("wake workspace %s failed (%d): %s", wsID, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("invalid hostd response: %w", err)
	}
	return resp.StatusCode, parsed, nil
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func dialHostdTunnel(sock, wsID, service string) (io.ReadWriteCloser, error) {
	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return nil, err
	}
	req := fmt.Sprintf("GET /v1/workspaces/%s/tunnel?service=%s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n", wsID, url.QueryEscape(service))
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("hostd tunnel failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return &bufConn{Conn: conn, r: br}, nil
}

func newEdgeHandler(cfg *edgeConfig) http.Handler {
	hc := hostdClient(cfg.AdminSock)
	uiHandler := ui.Handler()
	apiProxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = "localhost"
			req.URL.Path = "/v1" + strings.TrimPrefix(req.URL.Path, "/api")
			req.Host = "localhost"
		},
		Transport: hc.Transport,
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// Embedded macOS-style Web Desktop & Cost Dashboard UI.
	mux.Handle("/ui/", http.StripPrefix("/ui/", uiHandler))
	mux.HandleFunc("/ui", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui/", http.StatusTemporaryRedirect)
	})

	// Exchange a valid bearer token for an HttpOnly session cookie (used by browser WebSocket desktop streams).
	mux.HandleFunc("POST /api/auth", func(w http.ResponseWriter, r *http.Request) {
		if cfg.AuthToken != "" {
			var req struct {
				Token string `json:"token"`
			}
			_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
			if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.Token)), []byte(cfg.AuthToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{
				Name:     "om_session",
				Value:    cfg.AuthToken,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	// Authenticated API proxy from Web UI to hostd /v1/* endpoints.
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if !cfg.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		apiProxy.ServeHTTP(w, r)
	})

	handleWS := func(w http.ResponseWriter, r *http.Request, wsID string) {
		if !cfg.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if wsID == "" {
			wsID, _ = cfg.extractWorkspaceAndPort(r)
		}
		if err := storage.ValidateWorkspaceID(wsID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		service := r.URL.Query().Get("service")
		if service == "" {
			service = "ssh"
		}
		if status, _, err := wakeWorkspace(hc, wsID); err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		tunnel, err := dialHostdTunnel(cfg.AdminSock, wsID, service)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		ws, err := wsutil.Upgrade(w, r)
		if err != nil {
			_ = tunnel.Close()
			http.Error(w, fmt.Sprintf("websocket upgrade failed: %v", err), http.StatusBadRequest)
			return
		}
		_ = wsutil.Bridge(ws, tunnel)
	}

	mux.HandleFunc("GET /v1/workspaces/{id}/ws", func(w http.ResponseWriter, r *http.Request) {
		handleWS(w, r, r.PathValue("id"))
	})

	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		handleWS(w, r, "")
	})

	// Wake-on-HTTP & live port-preview handler; serves the macOS-style UI on bare "/" requests.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		wsID, previewPort := cfg.extractWorkspaceAndPort(r)
		if wsID == "" && (r.URL.Path == "/" || r.URL.Path == "/index.html") {
			uiHandler.ServeHTTP(w, r)
			return
		}
		if !cfg.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if wsID == "" {
			http.Error(w, "missing X-Workspace-ID header, workspace subdomain, or /{workspace-id} path prefix", http.StatusBadRequest)
			return
		}
		if err := storage.ValidateWorkspaceID(wsID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		status, stateResp, err := wakeWorkspace(hc, wsID)
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}

		upstreamHeader := r.Header.Get("X-Upstream-URL")
		if upstreamHeader == "" {
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{
				"workspace_id": stateResp["id"],
				"state":        stateResp["state"],
				"status":       "awake",
			}
			if previewPort > 0 {
				resp["preview_port"] = previewPort
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}

		target, err := url.Parse(upstreamHeader)
		if err != nil {
			http.Error(w, "invalid X-Upstream-URL", http.StatusBadRequest)
			return
		}
		if !cfg.isUpstreamAllowed(target) {
			http.Error(w, "upstream URL is not allowed by edge policy", http.StatusForbidden)
			return
		}
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	})

	return mux
}

func main() {
	var (
		addr             = flag.String("listen", ":8090", "Edge reverse-proxy & Web UI listen address")
		adminSock        = flag.String("admin-sock", filepath.Join(os.TempDir(), "openmachine-hostd.sock"), "Host daemon UDS path")
		authToken        = flag.String("auth-token", os.Getenv("OPENMACHINE_EDGE_TOKEN"), "Bearer token required on non-healthz/UI-asset requests (or OPENMACHINE_EDGE_TOKEN)")
		domain           = flag.String("domain", "openmachine.dev", "Base domain for <workspace-id>.<domain> and <port>-<id>.<domain> routing")
		allowedUpstreams = flag.String("allowed-upstreams", "", "Comma-separated allowlist of upstream hosts or URL prefixes (empty = loopback only)")
	)
	flag.Parse()

	var allowList []string
	if strings.TrimSpace(*allowedUpstreams) != "" {
		for _, item := range strings.Split(*allowedUpstreams, ",") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				allowList = append(allowList, trimmed)
			}
		}
	}

	cfg := &edgeConfig{
		AdminSock:        *adminSock,
		AuthToken:        strings.TrimSpace(*authToken),
		Domain:           *domain,
		AllowedUpstreams: allowList,
	}

	srv := &http.Server{Addr: *addr, Handler: newEdgeHandler(cfg), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("openmachine-edge listening on %s (admin-sock=%s, domain=%s, auth=%v)", *addr, *adminSock, *domain, cfg.AuthToken != "")
	log.Fatal(srv.ListenAndServe())
}
