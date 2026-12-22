package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHConfigGenerationAndIdempotentUpdate(t *testing.T) {
	block := buildSSHConfigBlock("openmachine.dev", "https://edge.example.com", "openmachine")
	if !strings.Contains(block, "Host *.openmachine.dev") || !strings.Contains(block, "ProxyCommand openmachine proxy %h --edge-url https://edge.example.com") {
		t.Fatalf("unexpected ssh config block:\n%s", block)
	}

	existing := "Host github.com\n    User git\n"
	updated := updateSSHConfigContent(existing, block)
	if !strings.Contains(updated, "Host github.com") || strings.Count(updated, sshConfigBegin) != 1 {
		t.Fatalf("unexpected updated config:\n%s", updated)
	}

	block2 := buildSSHConfigBlock("vm.internal", "", "/usr/local/bin/openmachine")
	replaced := updateSSHConfigContent(updated, block2)
	if strings.Contains(replaced, "openmachine.dev") || !strings.Contains(replaced, "Host *.vm.internal") || strings.Count(replaced, sshConfigBegin) != 1 {
		t.Fatalf("expected idempotent replacement:\n%s", replaced)
	}
}

func TestNormalizeWorkspaceHostAndFlagParsing(t *testing.T) {
	if got := normalizeWorkspaceHost("demo.openmachine.dev.", "openmachine.dev"); got != "demo" {
		t.Fatalf("normalizeWorkspaceHost = %q, want demo", got)
	}
	if got := normalizeWorkspaceHost("ws-1", "openmachine.dev"); got != "ws-1" {
		t.Fatalf("normalizeWorkspaceHost = %q, want ws-1", got)
	}
	val, rest, err := parseFlagValue([]string{"--config=foo.yaml", "--", "uname", "-a"}, "--config")
	if err != nil || val != "foo.yaml" || len(rest) != 2 || rest[0] != "uname" {
		t.Fatalf("parseFlagValue = (%q, %v, %v)", val, rest, err)
	}
}

func TestRunProxyLocalEcho(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "om-cli-")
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
		buf := make([]byte, 64)
		n, _ := brw.Read(buf)
		_, _ = conn.Write(buf[:n])
		_ = conn.Close()
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	var out bytes.Buffer
	err = runProxyLocal(sock, newUnixClient(sock), "demo", "ssh", strings.NewReader("hello-vsock\n"), &out)
	if err != nil && err != io.EOF {
		t.Fatalf("runProxyLocal failed: %v", err)
	}
	if out.String() != "hello-vsock\n" {
		t.Fatalf("proxy output = %q, want %q", out.String(), "hello-vsock\n")
	}
}
