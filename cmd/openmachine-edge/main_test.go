package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openmachine-dev/openmachine/internal/wsutil"
)

func startMockHostd(t *testing.T, wakeStatus int) string {
	t.Helper()
	tmpDir, err := os.MkdirTemp("/tmp", "om-edge-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	sock := filepath.Join(tmpDir, "hostd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		if wakeStatus >= 400 {
			http.Error(w, "boot failure", wakeStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": r.PathValue("id"), "state": "running"})
	})
	mux.HandleFunc("GET /v1/workspaces/{id}/tunnel", func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, brw, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"))
		_, _ = io.Copy(conn, brw.Reader)
		_ = conn.Close()
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func TestEdgeAuthSubdomainSSRFAndWakeErrors(t *testing.T) {
	sock := startMockHostd(t, http.StatusOK)
	h := newEdgeHandler(&edgeConfig{
		AdminSock: sock,
		AuthToken: "secret-token",
		Domain:    "openmachine.dev",
	})

	// /healthz bypasses auth.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", rec.Code)
	}

	// Missing auth token returns 401.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "demo.openmachine.dev"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", rec.Code)
	}

	// Subdomain routing succeeds with valid token.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "demo.openmachine.dev"
	req.Header.Set("Authorization", "Bearer secret-token")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"workspace_id":"demo"`) {
		t.Fatalf("subdomain status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Non-loopback X-Upstream-URL blocked by default SSRF policy.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("X-Workspace-ID", "demo")
	req.Header.Set("X-Upstream-URL", "http://169.254.169.254/latest/meta-data/")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback upstream, got %d", rec.Code)
	}

	// Loopback upstream is allowed.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	t.Cleanup(upstream.Close)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("X-Workspace-ID", "demo")
	req.Header.Set("X-Upstream-URL", upstream.URL)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "proxied-ok" {
		t.Fatalf("allowed upstream status = %d, body = %q", rec.Code, rec.Body.String())
	}

	// hostd wake failure propagates instead of returning 200.
	failSock := startMockHostd(t, http.StatusInternalServerError)
	failHandler := newEdgeHandler(&edgeConfig{AdminSock: failSock})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/demo", nil)
	failHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when hostd fails, got %d", rec.Code)
	}
}

func TestEdgeWebSocketToVsockTunnel(t *testing.T) {
	sock := startMockHostd(t, http.StatusOK)
	srv := httptest.NewServer(newEdgeHandler(&edgeConfig{
		AdminSock: sock,
		AuthToken: "ws-secret",
		Domain:    "openmachine.dev",
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/workspaces/demo/ws?service=ssh"
	headers := http.Header{"Authorization": []string{"Bearer ws-secret"}}
	ws, err := wsutil.Dial(wsURL, headers)
	if err != nil {
		t.Fatalf("wsutil.Dial failed: %v", err)
	}
	defer ws.Close()

	payload := []byte("SSH-2.0-OpenMachine-WebSocket-Tunnel\n")
	if err := ws.WriteBinary(payload); err != nil {
		t.Fatalf("WriteBinary failed: %v", err)
	}
	got, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("echo mismatch: got %q, want %q", got, payload)
	}
}

func TestEdgeUIServingPortPreviewAndAPIProxy(t *testing.T) {
	sock := startMockHostd(t, http.StatusOK)
	h := newEdgeHandler(&edgeConfig{
		AdminSock: sock,
		AuthToken: "ui-tok",
		Domain:    "openmachine.dev",
	})

	// Bare "/" serves the embedded macOS-style UI without requiring a bearer header.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "OpenMachine") || !strings.Contains(rec.Body.String(), "Spotlight") {
		t.Fatalf("UI root status = %d, len = %d", rec.Code, rec.Body.Len())
	}

	// <port>-<id>.<domain> resolves both workspace ID and preview port.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "3000-demo.openmachine.dev"
	req.Header.Set("Authorization", "Bearer ui-tok")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"preview_port":3000`) || !strings.Contains(rec.Body.String(), `"workspace_id":"demo"`) {
		t.Fatalf("port preview status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// /api/* enforces bearer auth.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/workspaces", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth /api/workspaces, got %d", rec.Code)
	}
}

func TestEdgeCookieAuthAndConsumerUI(t *testing.T) {
	sock := startMockHostd(t, http.StatusOK)
	h := newEdgeHandler(&edgeConfig{
		AdminSock: sock,
		AuthToken: "cookie-secret",
		Domain:    "openmachine.dev",
	})

	// UI contains RFB canvas, Simple/Pro mode toggle, and modal container.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	for _, needle := range []string{"vnc-canvas", "Simple Mode", "modal-bg", "App Store", "Files"} {
		if !strings.Contains(body, needle) {
			t.Fatalf("UI missing expected feature marker %q", needle)
		}
	}

	// Wrong token returns 401.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth", bytes.NewBufferString(`{"token":"wrong"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad auth token, got %d", rec.Code)
	}

	// Valid token returns HttpOnly om_session cookie that authenticates /api/ and WS requests.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth", bytes.NewBufferString(`{"token":"cookie-secret"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from /api/auth, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != "om_session" || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly om_session cookie, got %+v", cookies)
	}
}
