package vmm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// NetConfig configures a Firecracker virtio-net TAP interface and optional guest network metadata.
type NetConfig struct {
	IfaceID     string
	HostDevName string
	GuestMAC    string
	GuestIP     string
	GatewayIP   string
	DNS         string
}

// JailerConfig enables running Firecracker inside its chroot/seccomp/cgroup Jailer wrapper.
type JailerConfig struct {
	BinaryPath string
	UID        int
	GID        int
	ChrootBase string
	NetNS      string
}

type VMConfig struct {
	WorkspaceID string
	SocketPath  string
	VsockUDS    string
	GuestCID    uint32
	KernelPath  string
	BootArgs    string
	RootFSPath  string
	HomeVolPath string
	VCPUCount   int
	MemSizeMiB  int
	Network     *NetConfig
	Jailer      *JailerConfig
}

type FirecrackerClient struct {
	cfg    VMConfig
	http   *http.Client
	proc   *exec.Cmd
	logOut *os.File
}

func NewFirecrackerClient(cfg VMConfig) *FirecrackerClient {
	if cfg.VCPUCount <= 0 {
		cfg.VCPUCount = 2
	}
	if cfg.MemSizeMiB <= 0 {
		cfg.MemSizeMiB = 2048
	}
	if cfg.GuestCID < 3 {
		cfg.GuestCID = 3
	}
	if cfg.BootArgs == "" {
		cfg.BootArgs = "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw init=/sbin/openmachine-agent"
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", cfg.SocketPath)
		},
	}

	return &FirecrackerClient{
		cfg: cfg,
		http: &http.Client{
			Transport: transport,
			Timeout:   15 * time.Second,
		},
	}
}

// BuildSpawnArgs returns the executable and argument list used to spawn Firecracker
// directly or wrapped in the Firecracker Jailer when configured.
func (fc *FirecrackerClient) BuildSpawnArgs(firecrackerBin string) (string, []string) {
	if fc.cfg.Jailer != nil && fc.cfg.Jailer.BinaryPath != "" {
		j := fc.cfg.Jailer
		chrootBase := j.ChrootBase
		if chrootBase == "" {
			chrootBase = "/srv/jailer"
		}
		args := []string{
			"--id", fc.cfg.WorkspaceID,
			"--exec-file", firecrackerBin,
			"--uid", strconv.Itoa(j.UID),
			"--gid", strconv.Itoa(j.GID),
			"--chroot-base-dir", chrootBase,
		}
		if j.NetNS != "" {
			args = append(args, "--netns", j.NetNS)
		}
		args = append(args, "--", "--api-sock", fc.cfg.SocketPath)
		return j.BinaryPath, args
	}
	return firecrackerBin, []string{"--api-sock", fc.cfg.SocketPath}
}

func (fc *FirecrackerClient) SpawnProcess(ctx context.Context, firecrackerBin string) error {
	_ = ctx
	_ = os.Remove(fc.cfg.SocketPath)
	_ = os.Remove(fc.cfg.VsockUDS)

	logPath := filepath.Join(filepath.Dir(fc.cfg.SocketPath), "firecracker.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open firecracker log: %w", err)
	}
	fc.logOut = logFile

	bin, args := fc.BuildSpawnArgs(firecrackerBin)
	fc.proc = exec.Command(bin, args...)
	fc.proc.Stdout = logFile
	fc.proc.Stderr = logFile
	if err := fc.proc.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("start firecracker process: %w", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(fc.cfg.SocketPath); err == nil {
			return nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for firecracker API socket %s", fc.cfg.SocketPath)
}

func (fc *FirecrackerClient) ColdBoot(ctx context.Context) error {
	if err := fc.put(ctx, "/machine-config", map[string]any{
		"vcpu_count":   fc.cfg.VCPUCount,
		"mem_size_mib": fc.cfg.MemSizeMiB,
		"smt":          false,
	}); err != nil {
		return err
	}

	if err := fc.put(ctx, "/boot-source", map[string]any{
		"kernel_image_path": fc.cfg.KernelPath,
		"boot_args":         fc.cfg.BootArgs,
	}); err != nil {
		return err
	}

	if err := fc.put(ctx, "/drives/rootfs", map[string]any{
		"drive_id":       "rootfs",
		"path_on_host":   fc.cfg.RootFSPath,
		"is_root_device": true,
		"is_read_only":   false,
	}); err != nil {
		return err
	}

	if fc.cfg.HomeVolPath != "" {
		if err := fc.put(ctx, "/drives/home", map[string]any{
			"drive_id":       "home",
			"path_on_host":   fc.cfg.HomeVolPath,
			"is_root_device": false,
			"is_read_only":   false,
		}); err != nil {
			return err
		}
	}

	if fc.cfg.Network != nil && fc.cfg.Network.HostDevName != "" {
		ifaceID := fc.cfg.Network.IfaceID
		if ifaceID == "" {
			ifaceID = "eth0"
		}
		payload := map[string]any{
			"iface_id":      ifaceID,
			"host_dev_name": fc.cfg.Network.HostDevName,
		}
		if fc.cfg.Network.GuestMAC != "" {
			payload["guest_mac"] = fc.cfg.Network.GuestMAC
		}
		if err := fc.put(ctx, "/network-interfaces/"+ifaceID, payload); err != nil {
			return err
		}
	}

	if err := fc.put(ctx, "/vsock", map[string]any{
		"guest_cid": fc.cfg.GuestCID,
		"uds_path":  fc.cfg.VsockUDS,
	}); err != nil {
		return err
	}

	return fc.put(ctx, "/actions", map[string]any{
		"action_type": "InstanceStart",
	})
}

func (fc *FirecrackerClient) CreateSnapshot(ctx context.Context, snapshotDir string) error {
	return fc.CreateSnapshotWithType(ctx, snapshotDir, "Full")
}

// CreateSnapshotWithType pauses the VM and writes a "Full" or "Diff" Firecracker snapshot.
func (fc *FirecrackerClient) CreateSnapshotWithType(ctx context.Context, snapshotDir, snapshotType string) error {
	if snapshotType != "Diff" {
		snapshotType = "Full"
	}
	if err := fc.patch(ctx, "/vm", map[string]any{"state": "Paused"}); err != nil {
		return fmt.Errorf("pause vm: %w", err)
	}
	if err := fc.put(ctx, "/snapshot/create", map[string]any{
		"snapshot_type": snapshotType,
		"snapshot_path": filepath.Join(snapshotDir, "vmstate.bin"),
		"mem_file_path": filepath.Join(snapshotDir, "mem.bin"),
	}); err != nil {
		return fmt.Errorf("create snapshot: %w", err)
	}
	return nil
}

func (fc *FirecrackerClient) RestoreSnapshot(ctx context.Context, snapshotDir string) error {
	return fc.put(ctx, "/snapshot/load", map[string]any{
		"snapshot_path": filepath.Join(snapshotDir, "vmstate.bin"),
		"mem_backend": map[string]any{
			"backend_type": "File",
			"backend_path": filepath.Join(snapshotDir, "mem.bin"),
		},
		"enable_diff_snapshots": false,
		"resume_vm":             true,
	})
}

// SendCtrlAltDel asks the guest kernel to perform a clean shutdown.
func (fc *FirecrackerClient) SendCtrlAltDel(ctx context.Context) error {
	return fc.put(ctx, "/actions", map[string]any{
		"action_type": "SendCtrlAltDel",
	})
}

func (fc *FirecrackerClient) Stop() {
	if fc.proc != nil && fc.proc.Process != nil {
		_ = fc.proc.Process.Kill()
		_, _ = fc.proc.Process.Wait()
	}
	if fc.logOut != nil {
		_ = fc.logOut.Close()
	}
	_ = os.Remove(fc.cfg.SocketPath)
}

func (fc *FirecrackerClient) put(ctx context.Context, path string, payload any) error {
	return fc.doJSON(ctx, http.MethodPut, path, payload)
}

func (fc *FirecrackerClient) patch(ctx context.Context, path string, payload any) error {
	return fc.doJSON(ctx, http.MethodPatch, path, payload)
}

func (fc *FirecrackerClient) doJSON(ctx context.Context, method, path string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := fc.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s %s failed (%d): %s", method, path, resp.StatusCode, string(errBody))
	}
	return nil
}
