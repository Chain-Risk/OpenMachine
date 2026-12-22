package lifecycle

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/storage"
	"github.com/openmachine-dev/openmachine/internal/vsock"
)

func TestLifecycleColdBootHibernateRestoreAndVsockBridge(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "om-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	goldenRoot := filepath.Join(tmpDir, "golden.ext4")
	if err := os.WriteFile(goldenRoot, []byte("mock-wolfi-ext4"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a standalone mock Firecracker binary that binds --api-sock and --vsock uds_path
	mockSrc := filepath.Join(tmpDir, "mock_fc.go")
	mockBin := filepath.Join(tmpDir, "mock-firecracker")
	wakeMarker := filepath.Join(tmpDir, "wake-received")

	code := fmt.Sprintf(`package main

import (
"bufio"
"fmt"
"encoding/json"
"io"
"net/http"
"strings"
"net"
"os"
)

func main() {
var apiSock string
for i := 1; i < len(os.Args)-1; i++ {
if os.Args[i] == "--api-sock" {
apiSock = os.Args[i+1]
}
}
ln, err := net.Listen("unix", apiSock)
if err != nil {
os.Exit(1)
}
defer ln.Close()

startVsock := func(uds string) {
_ = os.Remove(uds)
vln, err := net.Listen("unix", uds)
if err != nil {
return
}
go func() {
for {
c, err := vln.Accept()
if err != nil {
return
}
go func(conn net.Conn) {
defer conn.Close()
r := bufio.NewReader(conn)
line, err := r.ReadString('\n')
if err != nil {
return
}
_, _ = fmt.Fprintf(conn, "OK 1073741824\n")
if strings.TrimSpace(line) == "CONNECT 5000" {
msg, _ := r.ReadString('\n')
if strings.Contains(msg, "snapshot_wake") {
_ = os.WriteFile(%q, []byte("1"), 0o644)
}
return
}
_, _ = io.Copy(conn, r)
}(c)
}
}()
}

mux := http.NewServeMux()
mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
switch r.URL.Path {
case "/vsock":
var req struct {
UDSPath string `+"`json:\"uds_path\"`"+`
}
_ = json.NewDecoder(r.Body).Decode(&req)
startVsock(req.UDSPath)
case "/snapshot/create":
var req map[string]string
_ = json.NewDecoder(r.Body).Decode(&req)
_ = os.WriteFile(req["snapshot_path"], []byte("vmstate"), 0o644)
_ = os.WriteFile(req["mem_file_path"], []byte("mem"), 0o644)
case "/snapshot/load":
var req struct {
SnapshotPath string `+"`json:\"snapshot_path\"`"+`
}
_ = json.NewDecoder(r.Body).Decode(&req)
wsDir := filepathDir(filepathDir(filepathDir(req.SnapshotPath)))
startVsock(wsDir + "/vsock.sock")
}
w.WriteHeader(http.StatusNoContent)
})
_ = http.Serve(ln, mux)
}

func filepathDir(p string) string {
idx := strings.LastIndex(p, "/")
if idx <= 0 {
return "/"
}
return p[:idx]
}
`, wakeMarker)

	if err := os.WriteFile(mockSrc, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", mockBin, mockSrc).CombinedOutput(); err != nil {
		t.Fatalf("build mock firecracker: %v\n%s", err, string(out))
	}

	store, err := storage.NewManager(filepath.Join(tmpDir, "data"), goldenRoot)
	if err != nil {
		t.Fatal(err)
	}

	wsID := "ws-alpha"
	mgr := NewManager(mockBin, filepath.Join(tmpDir, "vmlinux.bin"), store)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Cold boot
	rt, err := mgr.StartOrWake(ctx, wsID, config.DefaultWorkspaceConfig())
	if err != nil {
		t.Fatalf("cold boot failed: %v", err)
	}
	if rt.State != StateRunning {
		t.Fatalf("expected state running, got %s", rt.State)
	}

	// 2. Host TCP -> vsock SSH tunnel
	tcpLn, err := mgr.ForwardTCPToVsock(ctx, wsID, "127.0.0.1:0", vsock.SSHPort)
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}
	conn, err := net.DialTimeout("tcp", tcpLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial forwarded tcp: %v", err)
	}
	_, _ = conn.Write([]byte("SSH-2.0-OpenMachineTest\n"))
	reply, err := bufio.NewReader(conn).ReadString('\n')
	_ = conn.Close()
	if err != nil || reply != "SSH-2.0-OpenMachineTest\n" {
		t.Fatalf("unexpected tunnel echo: %q (%v)", reply, err)
	}

	// 3. Hibernate (creates snapshot files + CoW disk backup)
	if err := mgr.Hibernate(ctx, wsID); err != nil {
		t.Fatalf("hibernate failed: %v", err)
	}
	if !store.HasSnapshot(rt.Disks) {
		t.Fatal("expected snapshot files after hibernate")
	}

	// 4. Snapshot wake
	rt2, err := mgr.StartOrWake(ctx, wsID, config.DefaultWorkspaceConfig())
	if err != nil {
		t.Fatalf("snapshot wake failed: %v", err)
	}
	if rt2.State != StateRunning {
		t.Fatalf("expected state running after wake, got %s", rt2.State)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(wakeMarker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(wakeMarker); err != nil {
		t.Fatalf("expected guest control port to receive snapshot_wake notification: %v", err)
	}
}
