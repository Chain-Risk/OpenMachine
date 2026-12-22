package lifecycle

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/storage"
	"github.com/openmachine-dev/openmachine/internal/vsock"
)

func TestShouldHibernate(t *testing.T) {
	policy := config.DefaultWorkspaceConfig().IdlePolicy

	if ShouldHibernate(&vsock.GuestTelemetry{IdleSeconds: 1000, ActivePTYCount: 1}, policy) {
		t.Fatal("expected active PTY to prevent hibernation")
	}
	if ShouldHibernate(&vsock.GuestTelemetry{IdleSeconds: 1000, ListeningPorts: []int{3000}}, policy) {
		t.Fatal("expected keep-alive port 3000 to prevent hibernation")
	}
	if ShouldHibernate(&vsock.GuestTelemetry{IdleSeconds: 600}, policy) {
		t.Fatal("expected idle time below 900s threshold not to hibernate")
	}
	if !ShouldHibernate(&vsock.GuestTelemetry{IdleSeconds: 900}, policy) {
		t.Fatal("expected idle workspace at 900s threshold to hibernate")
	}
}

func startMockVsockControlServer(t *testing.T, udsPath string, busyOnCountdown bool) (*[]vsock.ControlMessage, *sync.Mutex) {
	t.Helper()
	_ = os.Remove(udsPath)
	ln, err := net.Listen("unix", udsPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var received []vsock.ControlMessage

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				line, err := r.ReadString('\n')
				if err != nil || !strings.HasPrefix(line, "CONNECT 5000") {
					return
				}
				_, _ = fmt.Fprintf(conn, "OK 1073741824\n")
				hello, _ := json.Marshal(vsock.ControlMessage{Type: vsock.MsgHeartbeat, Timestamp: time.Now().UTC()})
				_, _ = conn.Write(append(hello, '\n'))

				reqLine, err := r.ReadString('\n')
				if err != nil {
					return
				}
				var msg vsock.ControlMessage
				if err := json.Unmarshal([]byte(reqLine), &msg); err != nil {
					return
				}
				mu.Lock()
				received = append(received, msg)
				mu.Unlock()

				reply := vsock.ControlMessage{
					Type:      msg.Type,
					Timestamp: time.Now().UTC(),
					Telemetry: &vsock.GuestTelemetry{IdleSeconds: 950},
				}
				if busyOnCountdown && msg.Type == vsock.MsgIdleCountdown {
					reply.Telemetry = &vsock.GuestTelemetry{ActivePTYCount: 1, IdleSeconds: 0}
				}
				out, _ := json.Marshal(reply)
				_, _ = conn.Write(append(out, '\n'))
			}(c)
		}
	}()
	return &received, &mu
}

func TestIdleCountdownStartAbortAndKeepAlive(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "om-wd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	store, err := storage.NewManager(filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "golden.ext4"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager("mock-fc", "mock-vmlinux", store)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mgr.nowFn = func() time.Time { return now }

	disks, err := store.WorkspaceDisks("ws-cd")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(disks.WorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	received, mu := startMockVsockControlServer(t, filepath.Join(disks.WorkDir, "vsock.sock"), false)

	cfg := config.DefaultWorkspaceConfig()
	cfg.IdlePolicy.TimeoutMinutes = 15
	cfg.IdlePolicy.CountdownSeconds = 60

	mgr.vms["ws-cd"] = &WorkspaceRuntime{
		ID:        "ws-cd",
		State:     StateRunning,
		GuestCID:  3,
		Config:    cfg,
		Disks:     disks,
		UpdatedAt: now,
	}

	ctx := context.Background()
	// 1. First idle sample starts a 60s countdown and notifies guest.
	if hib := mgr.evaluateTelemetry(ctx, "ws-cd", &vsock.GuestTelemetry{IdleSeconds: 900}); hib {
		t.Fatal("expected countdown to start before hibernating")
	}
	rt, _ := mgr.GetRuntime("ws-cd")
	if rt.IdleCountdownUntil == nil || !rt.IdleCountdownUntil.Equal(now.Add(60*time.Second)) {
		t.Fatalf("unexpected countdown deadline: %v", rt.IdleCountdownUntil)
	}

	// 2. Activity cancels countdown and sends keep_alive_ack.
	now = now.Add(20 * time.Second)
	if hib := mgr.evaluateTelemetry(ctx, "ws-cd", &vsock.GuestTelemetry{ActivePTYCount: 1, IdleSeconds: 0}); hib {
		t.Fatal("expected activity to prevent hibernation")
	}
	rt, _ = mgr.GetRuntime("ws-cd")
	if rt.IdleCountdownUntil != nil {
		t.Fatalf("expected countdown cleared on activity, got %v", rt.IdleCountdownUntil)
	}

	// 3. Restart countdown and verify manual KeepAlive clears it and notifies guest.
	if hib := mgr.evaluateTelemetry(ctx, "ws-cd", &vsock.GuestTelemetry{IdleSeconds: 960}); hib {
		t.Fatal("expected countdown to restart")
	}
	notified, err := mgr.KeepAlive("ws-cd")
	if err != nil || !notified {
		t.Fatalf("KeepAlive = (%v, %v), want (true, nil)", notified, err)
	}
	rt, _ = mgr.GetRuntime("ws-cd")
	if rt.IdleCountdownUntil != nil {
		t.Fatal("expected KeepAlive to clear countdown")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*received) != 4 {
		t.Fatalf("expected 4 control messages (countdown, keep_alive, countdown, keep_alive), got %d: %+v", len(*received), *received)
	}
	if (*received)[0].Type != vsock.MsgIdleCountdown ||
		(*received)[1].Type != vsock.MsgKeepAliveAck ||
		(*received)[2].Type != vsock.MsgIdleCountdown ||
		(*received)[3].Type != vsock.MsgKeepAliveAck {
		t.Fatalf("unexpected message sequence: %+v", *received)
	}
	if (*received)[0].Payload["seconds_remaining"] != "60" {
		t.Fatalf("expected seconds_remaining=60, got %+v", (*received)[0].Payload)
	}
}

func TestIdleCountdownGuestBusyAbortsCountdown(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "om-abort-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	store, err := storage.NewManager(filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "golden.ext4"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager("mock-fc", "mock-vmlinux", store)
	disks, _ := store.WorkspaceDisks("ws-busy")
	if err := os.MkdirAll(disks.WorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	startMockVsockControlServer(t, filepath.Join(disks.WorkDir, "vsock.sock"), true)

	mgr.vms["ws-busy"] = &WorkspaceRuntime{
		ID:       "ws-busy",
		State:    StateRunning,
		GuestCID: 3,
		Config:   config.DefaultWorkspaceConfig(),
		Disks:    disks,
	}

	mgr.evaluateTelemetry(context.Background(), "ws-busy", &vsock.GuestTelemetry{IdleSeconds: 1000})
	rt, _ := mgr.GetRuntime("ws-busy")
	if rt.IdleCountdownUntil != nil {
		t.Fatalf("expected countdown aborted when guest ack reported active PTY, got %v", rt.IdleCountdownUntil)
	}
}

func TestWatchdogDeduplication(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := storage.NewManager(tmpDir, filepath.Join(tmpDir, "golden.ext4"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager("mock-fc", "mock-vmlinux", store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if !mgr.EnsureIdleWatchdog(ctx, "ws-dedup", time.Hour) {
		t.Fatal("expected first EnsureIdleWatchdog call to start a watchdog")
	}
	if mgr.EnsureIdleWatchdog(ctx, "ws-dedup", time.Hour) {
		t.Fatal("expected second EnsureIdleWatchdog call to be deduplicated")
	}
	mgr.stopWatchdog("ws-dedup")
}

func TestLoadPersistedStateSetConfigListAndDelete(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := storage.NewManager(tmpDir, filepath.Join(tmpDir, "golden.ext4"))
	if err != nil {
		t.Fatal(err)
	}

	customCfg := config.DefaultWorkspaceConfig()
	customCfg.Profile = config.ProfileDesktop
	customCfg.IdlePolicy.TimeoutMinutes = 45

	// Workspace marked "running" with a snapshot should recover as "hibernated".
	d1, _ := store.WorkspaceDisks("ws-one")
	if err := os.MkdirAll(d1.SnapshotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d1.SnapshotDir, "vmstate.bin"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d1.SnapshotDir, "mem.bin"), []byte("m"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMetadata(storage.WorkspaceMetadata{
		ID:       "ws-one",
		State:    string(StateRunning),
		GuestCID: 7,
		Config:   customCfg,
	}); err != nil {
		t.Fatal(err)
	}

	// Workspace marked "running" without snapshot should recover as "stopped".
	if err := store.SaveMetadata(storage.WorkspaceMetadata{
		ID:       "ws-two",
		State:    string(StateRunning),
		GuestCID: 0,
		Config:   config.DefaultWorkspaceConfig(),
	}); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager("mock-fc", "mock-vmlinux", store)
	if err := mgr.LoadPersistedState(); err != nil {
		t.Fatalf("LoadPersistedState failed: %v", err)
	}

	rts := mgr.ListRuntimes()
	if len(rts) != 2 {
		t.Fatalf("expected 2 runtimes, got %d", len(rts))
	}
	if rts[0].ID != "ws-one" || rts[0].State != StateHibernated || rts[0].GuestCID != 7 || rts[0].Config.Profile != config.ProfileDesktop {
		t.Fatalf("unexpected ws-one runtime: %+v", rts[0])
	}
	if rts[1].ID != "ws-two" || rts[1].State != StateStopped || rts[1].GuestCID <= 7 {
		t.Fatalf("unexpected ws-two runtime: %+v", rts[1])
	}

	// SetConfig creates a new stopped workspace with a non-colliding CID.
	newCfg := config.DefaultWorkspaceConfig()
	newCfg.IdlePolicy.CountdownSeconds = 30
	rt3, err := mgr.SetConfig("ws-three", newCfg)
	if err != nil {
		t.Fatal(err)
	}
	if rt3.GuestCID <= rts[1].GuestCID || rt3.Config.IdlePolicy.CountdownSeconds != 30 {
		t.Fatalf("unexpected ws-three runtime: %+v", rt3)
	}

	if err := mgr.Delete(context.Background(), "ws-one"); err != nil {
		t.Fatal(err)
	}
	if _, ok := mgr.GetRuntime("ws-one"); ok {
		t.Fatal("expected ws-one removed from memory")
	}
	if err := mgr.Delete(context.Background(), "ws-one"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Fatalf("expected ErrWorkspaceNotFound, got %v", err)
	}
}

func TestScheduleSecretsAndFinOpsSummary(t *testing.T) {
	sched := &config.ScheduleConfig{
		SleepAt:     "19:00",
		WakeAt:      "09:00",
		Timezone:    "Asia/Kolkata",
		WeekendsOff: true,
	}
	loc, _ := time.LoadLocation("Asia/Kolkata")
	if !shouldScheduleSleep(sched, time.Date(2026, 12, 22, 21, 0, 0, 0, loc)) {
		t.Fatal("expected 21:00 IST weekday to trigger sleep")
	}
	if shouldScheduleSleep(sched, time.Date(2026, 12, 22, 11, 0, 0, 0, loc)) {
		t.Fatal("expected 11:00 IST weekday to stay awake")
	}
	if !shouldScheduleSleep(sched, time.Date(2026, 12, 26, 11, 0, 0, 0, loc)) {
		t.Fatal("expected Saturday to trigger weekends_off sleep")
	}

	dir := t.TempDir()
	store, err := storage.NewManager(dir, filepath.Join(dir, "golden.ext4"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager("mock-fc", "mock-vmlinux", store)
	base := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	mgr.nowFn = func() time.Time { return base }

	if _, err := mgr.SetConfig("ws-sec", config.DefaultWorkspaceConfig()); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetSecrets("ws-sec", map[string]string{"DB_PASSWORD": "super-secret-value"}); err != nil {
		t.Fatal(err)
	}
	rawMeta, _ := os.ReadFile(filepath.Join(dir, "workspaces", "ws-sec", "workspace.json"))
	if strings.Contains(string(rawMeta), "super-secret-value") {
		t.Fatal("secret leaked into persisted workspace.json!")
	}

	mgr.nowFn = func() time.Time { return base.Add(2 * time.Hour) }
	sum := mgr.FinOpsSummary()
	if sum.WorkspaceCount != 1 {
		t.Fatalf("expected 1 workspace in FinOps summary, got %+v", sum)
	}
}
