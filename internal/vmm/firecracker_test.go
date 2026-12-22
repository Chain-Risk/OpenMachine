package vmm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestBuildSpawnArgsDirectAndJailer(t *testing.T) {
	direct := NewFirecrackerClient(VMConfig{
		WorkspaceID: "ws-1",
		SocketPath:  "/tmp/fc.sock",
	})
	bin, args := direct.BuildSpawnArgs("/usr/local/bin/firecracker")
	if bin != "/usr/local/bin/firecracker" || !reflect.DeepEqual(args, []string{"--api-sock", "/tmp/fc.sock"}) {
		t.Fatalf("unexpected direct args: bin=%q args=%v", bin, args)
	}

	jailed := NewFirecrackerClient(VMConfig{
		WorkspaceID: "ws-1",
		SocketPath:  "/tmp/fc.sock",
		Jailer: &JailerConfig{
			BinaryPath: "/usr/local/bin/jailer",
			UID:        10001,
			GID:        10001,
			ChrootBase: "/srv/jailer",
			NetNS:      "/var/run/netns/om-1",
		},
	})
	bin, args = jailed.BuildSpawnArgs("/usr/local/bin/firecracker")
	want := []string{
		"--id", "ws-1",
		"--exec-file", "/usr/local/bin/firecracker",
		"--uid", "10001",
		"--gid", "10001",
		"--chroot-base-dir", "/srv/jailer",
		"--netns", "/var/run/netns/om-1",
		"--", "--api-sock", "/tmp/fc.sock",
	}
	if bin != "/usr/local/bin/jailer" || !reflect.DeepEqual(args, want) {
		t.Fatalf("unexpected jailer args: bin=%q args=%v want=%v", bin, args, want)
	}
}

func TestColdBootWithNetworkSnapshotAndRestore(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "om-vmm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	sockPath := filepath.Join(tmpDir, "fc.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var calls []string
	var netPayload map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/network-interfaces/eth0" {
			_ = json.NewDecoder(r.Body).Decode(&netPayload)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	fc := NewFirecrackerClient(VMConfig{
		WorkspaceID: "ws-net",
		SocketPath:  sockPath,
		VsockUDS:    filepath.Join(tmpDir, "vsock.sock"),
		KernelPath:  "/tmp/vmlinux",
		RootFSPath:  "/tmp/rootfs.ext4",
		HomeVolPath: "/tmp/home.ext4",
		VCPUCount:   4,
		MemSizeMiB:  4096,
		Network: &NetConfig{
			IfaceID:     "eth0",
			HostDevName: "om-tap3",
			GuestMAC:    "06:00:ac:10:00:03",
		},
	})

	ctx := context.Background()
	if err := fc.ColdBoot(ctx); err != nil {
		t.Fatalf("ColdBoot failed: %v", err)
	}
	if err := fc.CreateSnapshot(ctx, tmpDir); err != nil {
		t.Fatalf("CreateSnapshot failed: %v", err)
	}
	if err := fc.RestoreSnapshot(ctx, tmpDir); err != nil {
		t.Fatalf("RestoreSnapshot failed: %v", err)
	}
	if err := fc.SendCtrlAltDel(ctx); err != nil {
		t.Fatalf("SendCtrlAltDel failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(calls, ",")
	for _, want := range []string{
		"PUT /machine-config",
		"PUT /boot-source",
		"PUT /drives/rootfs",
		"PUT /drives/home",
		"PUT /network-interfaces/eth0",
		"PUT /vsock",
		"PUT /actions",
		"PATCH /vm",
		"PUT /snapshot/create",
		"PUT /snapshot/load",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing call %q in %v", want, calls)
		}
	}
	if netPayload["host_dev_name"] != "om-tap3" || netPayload["guest_mac"] != "06:00:ac:10:00:03" {
		t.Fatalf("unexpected network payload: %+v", netPayload)
	}
}

func TestDoJSONReturnsErrorOnHTTPFailure(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "om-vmm-err-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	sockPath := filepath.Join(tmpDir, "fc.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad machine config", http.StatusBadRequest)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	fc := NewFirecrackerClient(VMConfig{SocketPath: sockPath})
	err = fc.ColdBoot(context.Background())
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected HTTP 400 error, got %v", err)
	}
}
