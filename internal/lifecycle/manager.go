package lifecycle

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/finops"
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
	StateArchived     State = "archived"
)

var (
	// ErrWorkspaceNotFound is returned when a workspace does not exist in memory or on disk.
	ErrWorkspaceNotFound = errors.New("workspace not found")
	// ErrWorkspaceNotRunning is returned when an operation requires a running workspace.
	ErrWorkspaceNotRunning = errors.New("workspace is not running")
)

type WorkspaceRuntime struct {
	ID                 string
	State              State
	GuestCID           uint32
	Archived           bool
	Config             config.WorkspaceConfig
	Usage              finops.UsageStats
	Recommendation     *finops.Recommendation
	Disks              *storage.WorkspaceDisks
	VMM                *vmm.FirecrackerClient
	LastTelemetry      *vsock.GuestTelemetry
	IdleCountdownUntil *time.Time
	UpdatedAt          time.Time
}

type watchdogEntry struct {
	cancel context.CancelFunc
	gen    uint64
}

type Manager struct {
	mu                sync.RWMutex
	firecrackerBin    string
	kernelPath        string
	store             *storage.Manager
	vms               map[string]*WorkspaceRuntime
	watchdogs         map[string]watchdogEntry
	secrets           map[string]map[string]string // in-memory only; never written to disk or snapshots
	nextWatchdogGen   uint64
	nextCID           uint32
	nowFn             func() time.Time
	netCfg            *vmm.NetConfig
	jailerCfg         *vmm.JailerConfig
	shutdownMode      string // "hibernate" (default) or "stop"
	pricing           finops.Pricing
	coldStore         storage.ColdStore
	goldenSnapshotDir string
	maxCheckpoints    int
	useDiffSnapshots  bool
}

func NewManager(firecrackerBin, kernelPath string, store *storage.Manager) *Manager {
	return &Manager{
		firecrackerBin: firecrackerBin,
		kernelPath:     kernelPath,
		store:          store,
		vms:            make(map[string]*WorkspaceRuntime),
		watchdogs:      make(map[string]watchdogEntry),
		secrets:        make(map[string]map[string]string),
		nextCID:        3,
		nowFn:          time.Now,
		shutdownMode:   "hibernate",
		pricing:        finops.DefaultPricing(),
		maxCheckpoints: 5,
	}
}

// SetNetworkConfig configures a host TAP interface and guest IP/gateway/DNS settings for new cold boots.
func (m *Manager) SetNetworkConfig(cfg *vmm.NetConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg == nil || cfg.HostDevName == "" {
		m.netCfg = nil
		return
	}
	cp := *cfg
	m.netCfg = &cp
}

// SetJailerConfig enables running Firecracker microVMs inside the Jailer sandbox.
func (m *Manager) SetJailerConfig(cfg *vmm.JailerConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg == nil || cfg.BinaryPath == "" {
		m.jailerCfg = nil
		return
	}
	cp := *cfg
	m.jailerCfg = &cp
}

// SetShutdownMode sets how ShutdownAll handles running VMs ("hibernate" or "stop").
func (m *Manager) SetShutdownMode(mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mode == "stop" {
		m.shutdownMode = "stop"
	} else {
		m.shutdownMode = "hibernate"
	}
}

func (m *Manager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// LoadPersistedState recovers workspace records, configs, and CIDs from disk after a hostd restart.
// Any workspace previously marked running/booting/snapshotting is normalized to hibernated (if a snapshot
// exists) or stopped because the previous hypervisor handle is gone.
func (m *Manager) LoadPersistedState() error {
	ids, err := m.store.ListWorkspaces()
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	maxCID := uint32(2)
	for _, id := range ids {
		disks, err := m.store.WorkspaceDisks(id)
		if err != nil {
			continue
		}
		meta, err := m.store.LoadMetadata(id)
		var (
			cfg       config.WorkspaceConfig
			cid       uint32
			state     State
			archived  bool
			usage     finops.UsageStats
			updatedAt time.Time
			dirty     bool
		)
		if err != nil {
			if !errors.Is(err, storage.ErrWorkspaceNotFound) {
				return fmt.Errorf("load metadata for %s: %w", id, err)
			}
			cfg = config.DefaultWorkspaceConfig()
			state = StateStopped
			if m.store.HasSnapshot(disks) {
				state = StateHibernated
			}
			updatedAt = m.now()
			dirty = true
		} else {
			cfg = meta.Config
			before := cfg
			cfg.ApplyDefaults()
			if cfg.VCPUCount != before.VCPUCount || cfg.MemSizeMiB != before.MemSizeMiB || cfg.HomeSizeMB != before.HomeSizeMB || cfg.Version != before.Version || cfg.Profile != before.Profile {
				dirty = true
			}
			cid = meta.GuestCID
			state = State(meta.State)
			archived = meta.Archived
			usage = meta.Usage
			updatedAt = meta.UpdatedAt
		}

		// No live hypervisor process exists after restart; normalize active states.
		switch state {
		case StateRunning, StateBooting, StateSnapshotting, "":
			if archived {
				state = StateArchived
			} else if m.store.HasSnapshot(disks) {
				state = StateHibernated
			} else {
				state = StateStopped
			}
			updatedAt = m.now()
			dirty = true
		case StateHibernated:
			if !m.store.HasSnapshot(disks) {
				if archived {
					state = StateArchived
				} else {
					state = StateStopped
				}
				updatedAt = m.now()
				dirty = true
			}
		}

		if cid >= 3 && cid > maxCID {
			maxCID = cid
		}

		m.vms[id] = &WorkspaceRuntime{
			ID:        id,
			State:     state,
			GuestCID:  cid,
			Archived:  archived,
			Config:    cfg,
			Usage:     usage,
			Disks:     disks,
			UpdatedAt: updatedAt,
		}
		if dirty && cid >= 3 {
			_ = m.store.SaveMetadata(storage.WorkspaceMetadata{
				ID:        id,
				State:     string(state),
				GuestCID:  cid,
				Archived:  archived,
				Config:    cfg,
				Usage:     usage,
				UpdatedAt: updatedAt,
			})
		}
	}

	if maxCID+1 > m.nextCID {
		m.nextCID = maxCID + 1
	}
	for _, rt := range m.vms {
		if rt.GuestCID < 3 {
			rt.GuestCID = m.nextCID
			m.nextCID++
			_ = m.store.SaveMetadata(storage.WorkspaceMetadata{
				ID:        rt.ID,
				State:     string(rt.State),
				GuestCID:  rt.GuestCID,
				Config:    rt.Config,
				UpdatedAt: rt.UpdatedAt,
			})
		}
	}
	return nil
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

func (m *Manager) buildBootArgs(cfg config.WorkspaceConfig, netCfg *vmm.NetConfig) string {
	bootArgs := "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw init=/sbin/openmachine-agent"
	if cfg.Profile != "" {
		bootArgs += " openmachine.profile=" + cfg.Profile
	}
	if pubB64 := resolveHostSSHPubKeyB64(); pubB64 != "" {
		bootArgs += " openmachine.pubkey=" + pubB64
	}
	if len(cfg.Packages) > 0 {
		encoded := base64.StdEncoding.EncodeToString([]byte(strings.Join(cfg.Packages, ",")))
		bootArgs += " openmachine.packages=" + encoded
	}
	if netCfg != nil && netCfg.GuestIP != "" {
		bootArgs += " openmachine.net=" + netCfg.GuestIP + "," + netCfg.GatewayIP + "," + netCfg.DNS
	}
	return bootArgs
}

func (m *Manager) effectiveNetConfig(cid uint32) *vmm.NetConfig {
	m.mu.RLock()
	base := m.netCfg
	m.mu.RUnlock()
	if base == nil || base.HostDevName == "" {
		return nil
	}
	cp := *base
	if cp.IfaceID == "" {
		cp.IfaceID = "eth0"
	}
	if cp.GuestMAC == "" {
		cp.GuestMAC = fmt.Sprintf("06:00:ac:10:%02x:%02x", (cid>>8)&0xff, cid&0xff)
	}
	return &cp
}

// StartOrWake boots a workspace from snapshot if available, otherwise performs a cold boot.
func (m *Manager) StartOrWake(ctx context.Context, workspaceID string, cfg config.WorkspaceConfig) (*WorkspaceRuntime, error) {
	if err := storage.ValidateWorkspaceID(workspaceID); err != nil {
		return nil, err
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if rt, exists := m.vms[workspaceID]; exists && rt.State == StateRunning && rt.VMM != nil {
		cp := cloneRuntime(rt)
		m.mu.Unlock()
		return cp, nil
	}
	var cid uint32
	if existing, exists := m.vms[workspaceID]; exists && existing.GuestCID >= 3 {
		cid = existing.GuestCID
	} else {
		cid = m.nextCID
		m.nextCID++
	}
	var jailerCfg *vmm.JailerConfig
	if m.jailerCfg != nil {
		cp := *m.jailerCfg
		jailerCfg = &cp
	}
	m.mu.Unlock()

	disks, err := m.store.Provision(workspaceID, cfg.HomeSizeMB)
	if err != nil {
		return nil, err
	}

	netCfg := m.effectiveNetConfig(cid)
	bootArgs := m.buildBootArgs(cfg, netCfg)

	fc := vmm.NewFirecrackerClient(vmm.VMConfig{
		WorkspaceID: workspaceID,
		SocketPath:  filepath.Join(disks.WorkDir, "firecracker.sock"),
		VsockUDS:    filepath.Join(disks.WorkDir, "vsock.sock"),
		GuestCID:    cid,
		KernelPath:  m.kernelPath,
		BootArgs:    bootArgs,
		RootFSPath:  disks.RootFSPath,
		HomeVolPath: disks.HomeVolPath,
		VCPUCount:   cfg.VCPUCount,
		MemSizeMiB:  cfg.MemSizeMiB,
		Network:     netCfg,
		Jailer:      jailerCfg,
	})

	now := m.now()
	var prevUsage finops.UsageStats
	var wasArchived bool
	m.mu.RLock()
	if existing, exists := m.vms[workspaceID]; exists {
		prevUsage = existing.Usage
		wasArchived = existing.Archived || existing.State == StateArchived
		if wasArchived {
			prevUsage.Accumulate(string(existing.State), now, cfg.VCPUCount, cfg.MemSizeMiB, m.pricing)
		}
	}
	goldenDir := m.goldenSnapshotDir
	m.mu.RUnlock()

	if wasArchived {
		if _, err := m.Unarchive(workspaceID); err != nil {
			return nil, fmt.Errorf("auto-unarchive failed: %w", err)
		}
	}
	if !m.store.HasSnapshot(disks) && goldenDir != "" {
		m.store.CloneGoldenSnapshot(goldenDir, disks)
	}

	rt := &WorkspaceRuntime{
		ID:        workspaceID,
		State:     StateBooting,
		GuestCID:  cid,
		Config:    cfg,
		Usage:     prevUsage,
		Disks:     disks,
		VMM:       fc,
		UpdatedAt: now,
	}

	m.mu.Lock()
	m.vms[workspaceID] = rt
	m.mu.Unlock()
	m.persistLockedOut(rt)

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
	m.injectSecrets(workspaceID)
	out, _ := m.GetRuntime(workspaceID)
	return out, nil
}

// Hibernate clears ephemeral RAM secrets, snapshots the microVM state + CoW disks, and terminates Firecracker.
// Ephemeral workspaces are automatically deleted instead of persisted.
func (m *Manager) Hibernate(ctx context.Context, workspaceID string) error {
	m.mu.RLock()
	rt, ok := m.vms[workspaceID]
	running := ok && rt.State == StateRunning && rt.VMM != nil
	var vmmClient *vmm.FirecrackerClient
	var disks *storage.WorkspaceDisks
	var ephemeral, useDiff bool
	if ok {
		vmmClient = rt.VMM
		disks = rt.Disks
		ephemeral = rt.Config.Ephemeral
		useDiff = m.useDiffSnapshots
	}
	m.mu.RUnlock()
	if !ok {
		return ErrWorkspaceNotFound
	}
	if !running {
		return ErrWorkspaceNotRunning
	}

	m.stopWatchdog(workspaceID)
	m.setCountdown(workspaceID, nil)

	if ephemeral {
		return m.Delete(ctx, workspaceID)
	}

	// Wipe RAM-only secrets and flush ext4 buffers before pausing the VM for snapshotting.
	m.clearSecrets(workspaceID)
	m.syncGuest(workspaceID)
	m.setState(workspaceID, StateSnapshotting)

	snapType := "Full"
	if useDiff && m.store.HasSnapshot(disks) {
		snapType = "Diff"
	}
	if err := vmmClient.CreateSnapshotWithType(ctx, disks.SnapshotDir, snapType); err != nil {
		m.setState(workspaceID, StateRunning)
		return err
	}
	if err := m.store.SaveDiskSnapshot(disks); err != nil {
		m.setState(workspaceID, StateRunning)
		return err
	}
	vmmClient.Stop()

	m.mu.Lock()
	if cur, exists := m.vms[workspaceID]; exists {
		cur.VMM = nil
		cur.IdleCountdownUntil = nil
		cur.Usage.Accumulate(string(StateRunning), m.now(), cur.Config.VCPUCount, cur.Config.MemSizeMiB, m.pricing)
		cur.State = StateHibernated
		cur.UpdatedAt = m.now()
		m.persistMeta(cur)
	}
	m.mu.Unlock()
	return nil
}

// SetConfig validates and persists a workspace's declarative policy (creating a stopped record if new).
func (m *Manager) SetConfig(workspaceID string, cfg config.WorkspaceConfig) (*WorkspaceRuntime, error) {
	if err := storage.ValidateWorkspaceID(workspaceID); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	disks, err := m.store.WorkspaceDisks(workspaceID)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	rt, exists := m.vms[workspaceID]
	if !exists {
		cid := m.nextCID
		m.nextCID++
		state := StateStopped
		if m.store.HasSnapshot(disks) {
			state = StateHibernated
		}
		rt = &WorkspaceRuntime{
			ID:        workspaceID,
			State:     state,
			GuestCID:  cid,
			Config:    cfg,
			Disks:     disks,
			UpdatedAt: m.now(),
		}
		m.vms[workspaceID] = rt
	} else {
		rt.Config = cfg
		rt.UpdatedAt = m.now()
		if cfg.IdlePolicy.TimeoutMinutes <= 0 {
			rt.IdleCountdownUntil = nil
		}
	}
	meta := storage.WorkspaceMetadata{
		ID:        rt.ID,
		State:     string(rt.State),
		GuestCID:  rt.GuestCID,
		Config:    rt.Config,
		UpdatedAt: rt.UpdatedAt,
	}
	cp := cloneRuntime(rt)
	m.mu.Unlock()

	if err := m.store.SaveMetadata(meta); err != nil {
		return nil, err
	}
	return cp, nil
}

// Delete stops any live hypervisor, cancels its watchdog, and removes all persisted workspace artifacts.
func (m *Manager) Delete(ctx context.Context, workspaceID string) error {
	if err := storage.ValidateWorkspaceID(workspaceID); err != nil {
		return err
	}
	_ = ctx
	m.stopWatchdog(workspaceID)

	m.mu.Lock()
	rt, exists := m.vms[workspaceID]
	var vmmClient *vmm.FirecrackerClient
	if exists {
		vmmClient = rt.VMM
		delete(m.vms, workspaceID)
	}
	m.mu.Unlock()

	if vmmClient != nil {
		vmmClient.Stop()
	}

	err := m.store.Delete(workspaceID)
	if errors.Is(err, storage.ErrWorkspaceNotFound) {
		if !exists {
			return ErrWorkspaceNotFound
		}
		return nil
	}
	return err
}

// Upgrade swaps a workspace's OS rootfs.ext4 with the latest golden image and clears old memory snapshots
// while keeping the persistent /home/dev volume intact. Running workspaces are stopped cleanly first.
func (m *Manager) Upgrade(ctx context.Context, workspaceID string) (*WorkspaceRuntime, error) {
	if err := storage.ValidateWorkspaceID(workspaceID); err != nil {
		return nil, err
	}
	_ = ctx
	m.stopWatchdog(workspaceID)

	m.mu.Lock()
	rt, exists := m.vms[workspaceID]
	if !exists {
		m.mu.Unlock()
		return nil, ErrWorkspaceNotFound
	}
	if rt.State == StateSnapshotting {
		m.mu.Unlock()
		return nil, fmt.Errorf("workspace %s is currently snapshotting", workspaceID)
	}
	running := rt.State == StateRunning && rt.VMM != nil
	m.mu.Unlock()

	if running {
		m.syncGuest(workspaceID)
	}

	m.mu.Lock()
	rt, exists = m.vms[workspaceID]
	if !exists {
		m.mu.Unlock()
		return nil, ErrWorkspaceNotFound
	}
	vmmClient := rt.VMM
	rt.VMM = nil
	rt.IdleCountdownUntil = nil
	m.mu.Unlock()

	if vmmClient != nil {
		vmmClient.Stop()
	}

	if err := m.store.UpgradeRootFS(workspaceID); err != nil {
		return nil, err
	}

	m.setState(workspaceID, StateStopped)
	out, _ := m.GetRuntime(workspaceID)
	return out, nil
}

// ShutdownAll cancels all watchdogs and cleanly hibernates or stops every live Firecracker microVM.
func (m *Manager) ShutdownAll(ctx context.Context) {
	m.mu.RLock()
	mode := m.shutdownMode
	ids := make([]string, 0, len(m.vms))
	for id, rt := range m.vms {
		if rt.VMM != nil {
			ids = append(ids, id)
		}
	}
	watchdogs := make([]string, 0, len(m.watchdogs))
	for id := range m.watchdogs {
		watchdogs = append(watchdogs, id)
	}
	m.mu.RUnlock()

	for _, id := range watchdogs {
		m.stopWatchdog(id)
	}
	for _, id := range ids {
		if mode == "hibernate" {
			if err := m.Hibernate(ctx, id); err == nil {
				continue
			} else {
				log.Printf("[shutdown] hibernate failed for %s (%v); stopping process", id, err)
			}
		}
		m.syncGuest(id)
		m.mu.Lock()
		rt, ok := m.vms[id]
		var vmmClient *vmm.FirecrackerClient
		if ok {
			vmmClient = rt.VMM
			rt.VMM = nil
			rt.IdleCountdownUntil = nil
		}
		m.mu.Unlock()
		if vmmClient != nil {
			vmmClient.Stop()
		}
		m.setState(id, StateStopped)
	}
}

// ListRuntimes returns sorted copies of all known workspace runtimes.
func (m *Manager) ListRuntimes() []*WorkspaceRuntime {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*WorkspaceRuntime, 0, len(m.vms))
	for _, rt := range m.vms {
		out = append(out, cloneRuntime(rt))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// KeepAlive cancels any active idle countdown and notifies the guest agent to reset its idle timer.
func (m *Manager) KeepAlive(workspaceID string) (bool, error) {
	m.mu.Lock()
	rt, ok := m.vms[workspaceID]
	if !ok {
		m.mu.Unlock()
		return false, ErrWorkspaceNotFound
	}
	if rt.State != StateRunning {
		m.mu.Unlock()
		return false, ErrWorkspaceNotRunning
	}
	rt.IdleCountdownUntil = nil
	rt.UpdatedAt = m.now()
	m.mu.Unlock()

	_, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgKeepAliveAck,
		Timestamp: m.now().UTC(),
		Payload:   map[string]string{"reason": "manual"},
	})
	if err != nil {
		log.Printf("[watchdog] keep-alive guest notify warning for %s: %v", workspaceID, err)
		return false, nil
	}
	return true, nil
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
	line, err := readLineExact(conn, 256)
	if err != nil || !strings.HasPrefix(line, "OK ") {
		_ = conn.Close()
		return nil, fmt.Errorf("firecracker vsock handshake failed: %q (%v)", strings.TrimSpace(line), err)
	}
	return conn, nil
}

// readLineExact reads up to maxBytes until '\n' without buffering ahead into subsequent protocol bytes.
func readLineExact(conn net.Conn, maxBytes int) (string, error) {
	buf := make([]byte, 0, 64)
	b := make([]byte, 1)
	for len(buf) < maxBytes {
		n, err := conn.Read(b)
		if n > 0 {
			buf = append(buf, b[0])
			if b[0] == '\n' {
				return string(buf), nil
			}
		}
		if err != nil {
			return string(buf), err
		}
	}
	return string(buf), fmt.Errorf("handshake line exceeded %d bytes", maxBytes)
}

func (m *Manager) sendControlMessage(workspaceID string, msg vsock.ControlMessage) (*vsock.ControlMessage, error) {
	return m.sendControlMessageTimeout(workspaceID, msg, 3*time.Second)
}

func (m *Manager) sendControlMessageTimeout(workspaceID string, msg vsock.ControlMessage, timeout time.Duration) (*vsock.ControlMessage, error) {
	conn, err := m.DialGuestVsock(workspaceID, vsock.ControlPort)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(timeout))
	reader := bufio.NewReader(conn)

	// Consume initial greeting heartbeat
	if _, err := reader.ReadString('\n'); err != nil {
		return nil, err
	}

	req, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return nil, err
	}

	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	var resp vsock.ControlMessage
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (m *Manager) notifyGuestWake(udsPath string) error {
	conn, err := dialFirecrackerVsock(udsPath, vsock.ControlPort)
	if err != nil {
		return err
	}
	defer conn.Close()

	msg := vsock.ControlMessage{
		Type:      vsock.MsgSnapshotWake,
		Timestamp: m.now().UTC(),
	}
	data, _ := json.Marshal(msg)
	_, err = conn.Write(append(data, '\n'))
	return err
}

func (m *Manager) setState(id string, s State) {
	m.mu.Lock()
	rt, ok := m.vms[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	now := m.now()
	rt.Usage.Accumulate(string(rt.State), now, rt.Config.VCPUCount, rt.Config.MemSizeMiB, m.pricing)
	rt.State = s
	rt.UpdatedAt = now
	rt.Recommendation = finops.Advise(rt.ID, rt.Config.VCPUCount, rt.Config.MemSizeMiB, rt.Usage, m.pricing)
	meta := storage.WorkspaceMetadata{
		ID:        rt.ID,
		State:     string(rt.State),
		GuestCID:  rt.GuestCID,
		Archived:  rt.Archived,
		Config:    rt.Config,
		Usage:     rt.Usage,
		UpdatedAt: rt.UpdatedAt,
	}
	m.mu.Unlock()
	_ = m.store.SaveMetadata(meta)
}

func (m *Manager) setCountdown(id string, deadline *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt, ok := m.vms[id]; ok {
		if deadline == nil {
			rt.IdleCountdownUntil = nil
		} else {
			t := *deadline
			rt.IdleCountdownUntil = &t
		}
		rt.UpdatedAt = m.now()
	}
}

func (m *Manager) persistLockedOut(rt *WorkspaceRuntime) {
	_ = m.store.SaveMetadata(storage.WorkspaceMetadata{
		ID:        rt.ID,
		State:     string(rt.State),
		GuestCID:  rt.GuestCID,
		Archived:  rt.Archived,
		Config:    rt.Config,
		Usage:     rt.Usage,
		UpdatedAt: rt.UpdatedAt,
	})
}

func cloneRuntime(rt *WorkspaceRuntime) *WorkspaceRuntime {
	if rt == nil {
		return nil
	}
	cp := *rt
	if rt.Config.Packages != nil {
		cp.Config.Packages = append([]string(nil), rt.Config.Packages...)
	}
	if rt.Config.Schedule != nil {
		s := *rt.Config.Schedule
		cp.Config.Schedule = &s
	}
	if rt.Config.IdlePolicy.KeepAlivePorts != nil {
		cp.Config.IdlePolicy.KeepAlivePorts = append([]int(nil), rt.Config.IdlePolicy.KeepAlivePorts...)
	}
	if rt.Config.IdlePolicy.KeepAliveProcesses != nil {
		cp.Config.IdlePolicy.KeepAliveProcesses = append([]string(nil), rt.Config.IdlePolicy.KeepAliveProcesses...)
	}
	if rt.Recommendation != nil {
		r := *rt.Recommendation
		cp.Recommendation = &r
	}
	if rt.Disks != nil {
		d := *rt.Disks
		cp.Disks = &d
	}
	if rt.IdleCountdownUntil != nil {
		t := *rt.IdleCountdownUntil
		cp.IdleCountdownUntil = &t
	}
	if rt.LastTelemetry != nil {
		tel := *rt.LastTelemetry
		if rt.LastTelemetry.ListeningPorts != nil {
			tel.ListeningPorts = append([]int(nil), rt.LastTelemetry.ListeningPorts...)
		}
		if rt.LastTelemetry.MatchingProcesses != nil {
			tel.MatchingProcesses = append([]string(nil), rt.LastTelemetry.MatchingProcesses...)
		}
		cp.LastTelemetry = &tel
	}
	return &cp
}
