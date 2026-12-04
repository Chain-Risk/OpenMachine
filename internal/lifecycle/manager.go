package lifecycle

import (
"bufio"
"context"
"encoding/base64"
"encoding/json"
"fmt"
"net"
"os"
"path/filepath"
"strings"
"sync"
"time"

"github.com/openmachine-dev/openmachine/internal/config"
"github.com/openmachine-dev/openmachine/internal/storage"
"github.com/openmachine-dev/openmachine/internal/vmm"
"github.com/openmachine-dev/openmachine/internal/vsock"
)

type State string

const (
StateStopped      State = "stopped"
StateBooting      State = "booting"
StateRunning      State = "running"
StateSnapshotting State = "snapshotting"
StateHibernated   State = "hibernated"
)

type WorkspaceRuntime struct {
ID            string
State         State
Config        config.WorkspaceConfig
Disks         *storage.WorkspaceDisks
VMM           *vmm.FirecrackerClient
LastTelemetry *vsock.GuestTelemetry
UpdatedAt     time.Time
}

type Manager struct {
mu             sync.RWMutex
firecrackerBin string
kernelPath     string
store          *storage.Manager
vms            map[string]*WorkspaceRuntime
nextCID        uint32
}

func NewManager(firecrackerBin, kernelPath string, store *storage.Manager) *Manager {
return &Manager{
firecrackerBin: firecrackerBin,
kernelPath:     kernelPath,
store:          store,
vms:            make(map[string]*WorkspaceRuntime),
nextCID:        3,
}
}

func resolveHostSSHPubKeyB64() string {
if raw := strings.TrimSpace(os.Getenv("OPENMACHINE_SSH_PUBKEY")); raw != "" {
return base64.StdEncoding.EncodeToString([]byte(raw))
}
home, err := os.UserHomeDir()
if err != nil {
return ""
}
for _, name := range []string{"id_ed25519.pub", "id_rsa.pub"} {
data, err := os.ReadFile(filepath.Join(home, ".ssh", name))
if err == nil {
if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
return base64.StdEncoding.EncodeToString([]byte(trimmed))
}
}
}
return ""
}

// StartOrWake boots a workspace from snapshot if available, otherwise performs a cold boot.
func (m *Manager) StartOrWake(ctx context.Context, workspaceID string, cfg config.WorkspaceConfig) (*WorkspaceRuntime, error) {
m.mu.Lock()
if rt, exists := m.vms[workspaceID]; exists && rt.State == StateRunning {
m.mu.Unlock()
return rt, nil
}
cid := m.nextCID
m.nextCID++
m.mu.Unlock()

disks, err := m.store.Provision(workspaceID, 4096)
if err != nil {
return nil, err
}

bootArgs := "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw init=/sbin/openmachine-agent"
if pubB64 := resolveHostSSHPubKeyB64(); pubB64 != "" {
bootArgs += " openmachine.pubkey=" + pubB64
}

fc := vmm.NewFirecrackerClient(vmm.VMConfig{
WorkspaceID: workspaceID,
SocketPath:  filepath.Join(disks.WorkDir, "firecracker.sock"),
VsockUDS:    filepath.Join(disks.WorkDir, "vsock.sock"),
GuestCID:    cid,
KernelPath:  m.kernelPath,
BootArgs:    bootArgs,
RootFSPath:  disks.RootFSPath,
HomeVolPath: disks.HomeVolPath,
VCPUCount:   2,
MemSizeMiB:  2048,
})

rt := &WorkspaceRuntime{
ID:        workspaceID,
State:     StateBooting,
Config:    cfg,
Disks:     disks,
VMM:       fc,
UpdatedAt: time.Now(),
}

m.mu.Lock()
m.vms[workspaceID] = rt
m.mu.Unlock()

if err := fc.SpawnProcess(ctx, m.firecrackerBin); err != nil {
m.setState(workspaceID, StateStopped)
return nil, err
}

if m.store.HasSnapshot(disks) {
if err := fc.RestoreSnapshot(ctx, disks.SnapshotDir); err != nil {
fc.Stop()
m.setState(workspaceID, StateStopped)
return nil, fmt.Errorf("snapshot wake failed: %w", err)
}
_ = m.notifyGuestWake(filepath.Join(disks.WorkDir, "vsock.sock"))
} else {
if err := fc.ColdBoot(ctx); err != nil {
fc.Stop()
m.setState(workspaceID, StateStopped)
return nil, fmt.Errorf("cold boot failed: %w", err)
}
}

m.setState(workspaceID, StateRunning)
return rt, nil
}

// Hibernate snapshots the microVM memory + CPU state + CoW disks and terminates the hypervisor process.
func (m *Manager) Hibernate(ctx context.Context, workspaceID string) error {
m.mu.RLock()
rt, ok := m.vms[workspaceID]
m.mu.RUnlock()
if !ok || rt.State != StateRunning {
return fmt.Errorf("workspace %s is not running", workspaceID)
}

m.setState(workspaceID, StateSnapshotting)
if err := rt.VMM.CreateSnapshot(ctx, rt.Disks.SnapshotDir); err != nil {
m.setState(workspaceID, StateRunning)
return err
}
if err := m.store.SaveDiskSnapshot(rt.Disks); err != nil {
m.setState(workspaceID, StateRunning)
return err
}
rt.VMM.Stop()
m.setState(workspaceID, StateHibernated)
return nil
}

// DialGuestVsock connects through Firecracker's host-side vsock UDS multiplexer to a guest port.
func (m *Manager) DialGuestVsock(workspaceID string, port uint32) (net.Conn, error) {
m.mu.RLock()
rt, ok := m.vms[workspaceID]
m.mu.RUnlock()
if !ok || rt.State != StateRunning {
return nil, fmt.Errorf("workspace %s not running", workspaceID)
}
return dialFirecrackerVsock(filepath.Join(rt.Disks.WorkDir, "vsock.sock"), port)
}

func dialFirecrackerVsock(udsPath string, port uint32) (net.Conn, error) {
conn, err := net.DialTimeout("unix", udsPath, 2*time.Second)
if err != nil {
return nil, err
}
if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
_ = conn.Close()
return nil, err
}
line, err := bufio.NewReader(conn).ReadString('\n')
if err != nil || !strings.HasPrefix(line, "OK ") {
_ = conn.Close()
return nil, fmt.Errorf("firecracker vsock handshake failed: %q (%v)", strings.TrimSpace(line), err)
}
return conn, nil
}

func (m *Manager) notifyGuestWake(udsPath string) error {
conn, err := dialFirecrackerVsock(udsPath, vsock.ControlPort)
if err != nil {
return err
}
defer conn.Close()

msg := vsock.ControlMessage{
Type:      vsock.MsgSnapshotWake,
Timestamp: time.Now().UTC(),
}
data, _ := json.Marshal(msg)
_, err = conn.Write(append(data, '\n'))
return err
}

func (m *Manager) setState(id string, s State) {
m.mu.Lock()
defer m.mu.Unlock()
if rt, ok := m.vms[id]; ok {
rt.State = s
rt.UpdatedAt = time.Now()
}
}
