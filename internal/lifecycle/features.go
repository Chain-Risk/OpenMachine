package lifecycle

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/finops"
	"github.com/openmachine-dev/openmachine/internal/storage"
	"github.com/openmachine-dev/openmachine/internal/vsock"
)

// SetPricing configures hourly vCPU and GiB rates used by the FinOps savings meter.
func (m *Manager) SetPricing(p finops.Pricing) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.VCPUPerHour > 0 || p.GiBPerHour > 0 {
		m.pricing = p
	}
}

// SetColdStore configures optional warm-to-cold snapshot offloading.
func (m *Manager) SetColdStore(cs storage.ColdStore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.coldStore = cs
}

// SetGoldenSnapshotDir sets a pre-warmed base snapshot directory cloned on fresh workspace creation.
func (m *Manager) SetGoldenSnapshotDir(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.goldenSnapshotDir = dir
}

// SetMaxCheckpoints sets the ring-buffer retention limit for named checkpoints.
func (m *Manager) SetMaxCheckpoints(maxKeep int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if maxKeep > 0 {
		m.maxCheckpoints = maxKeep
	}
}

// SetDiffSnapshots enables Firecracker differential snapshot creation when supported.
func (m *Manager) SetDiffSnapshots(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.useDiffSnapshots = enabled
}

// syncGuest requests an ext4 page-cache sync inside the running guest before destructive stop/fork/checkpoint.
func (m *Manager) syncGuest(workspaceID string) {
	_, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgSync,
		Timestamp: m.now().UTC(),
	})
	if err != nil {
		log.Printf("[sync] warning syncing guest %s: %v", workspaceID, err)
	}
}

// SetSecrets stores ephemeral key/value secrets in host memory only (never written to workspace.json or snapshots)
// and immediately injects them into /run/openmachine/env if the workspace is running.
func (m *Manager) SetSecrets(workspaceID string, env map[string]string) (bool, error) {
	if err := storage.ValidateWorkspaceID(workspaceID); err != nil {
		return false, err
	}
	cp := make(map[string]string, len(env))
	for k, v := range env {
		cp[k] = v
	}
	m.mu.Lock()
	rt, exists := m.vms[workspaceID]
	if !exists {
		m.mu.Unlock()
		return false, ErrWorkspaceNotFound
	}
	m.secrets[workspaceID] = cp
	running := rt.State == StateRunning
	m.mu.Unlock()

	if !running {
		return false, nil
	}
	return m.injectSecrets(workspaceID), nil
}

func (m *Manager) injectSecrets(workspaceID string) bool {
	m.mu.RLock()
	env := m.secrets[workspaceID]
	if len(env) == 0 {
		m.mu.RUnlock()
		return false
	}
	cp := make(map[string]string, len(env))
	for k, v := range env {
		cp[k] = v
	}
	m.mu.RUnlock()

	_, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgInjectSecrets,
		Timestamp: m.now().UTC(),
		Payload:   cp,
	})
	if err != nil {
		log.Printf("[secrets] inject warning for %s: %v", workspaceID, err)
		return false
	}
	return true
}

func (m *Manager) clearSecrets(workspaceID string) {
	_, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgClearSecrets,
		Timestamp: m.now().UTC(),
	})
	if err != nil {
		log.Printf("[secrets] clear warning for %s: %v", workspaceID, err)
	}
}

// UploadFile transfers a file into /home/dev/Downloads inside a running workspace over AF_VSOCK:5000.
func (m *Manager) UploadFile(workspaceID, filename string, data []byte) (string, error) {
	base := filepath.Base(strings.TrimSpace(filename))
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("invalid filename %q", filename)
	}
	m.mu.RLock()
	rt, ok := m.vms[workspaceID]
	m.mu.RUnlock()
	if !ok {
		return "", ErrWorkspaceNotFound
	}
	if rt.State != StateRunning {
		return "", ErrWorkspaceNotRunning
	}
	resp, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgUploadFile,
		Timestamp: m.now().UTC(),
		Payload: map[string]string{
			"filename":    base,
			"content_b64": base64.StdEncoding.EncodeToString(data),
		},
	})
	if err != nil {
		return "", err
	}
	if resp.Payload != nil && resp.Payload["error"] != "" {
		return "", errors.New(resp.Payload["error"])
	}
	if resp.Payload != nil && resp.Payload["saved"] != "" {
		return resp.Payload["saved"], nil
	}
	return "/home/dev/Downloads/" + base, nil
}

// FileEntry describes a file or directory inside a workspace's /home/dev volume.
type FileEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// ListFiles lists entries inside /home/dev/<relPath> on a running workspace.
func (m *Manager) ListFiles(workspaceID, relPath string) ([]FileEntry, error) {
	m.mu.RLock()
	rt, ok := m.vms[workspaceID]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrWorkspaceNotFound
	}
	if rt.State != StateRunning {
		return nil, ErrWorkspaceNotRunning
	}
	resp, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgListFiles,
		Timestamp: m.now().UTC(),
		Payload:   map[string]string{"path": relPath},
	})
	if err != nil {
		return nil, err
	}
	if resp.Payload != nil && resp.Payload["error"] != "" {
		return nil, errors.New(resp.Payload["error"])
	}
	var entries []FileEntry
	raw := "[]"
	if resp.Payload != nil && resp.Payload["files_json"] != "" {
		raw = resp.Payload["files_json"]
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// DownloadFile fetches a file from /home/dev/<relPath> on a running workspace.
func (m *Manager) DownloadFile(workspaceID, relPath string) (string, []byte, error) {
	m.mu.RLock()
	rt, ok := m.vms[workspaceID]
	m.mu.RUnlock()
	if !ok {
		return "", nil, ErrWorkspaceNotFound
	}
	if rt.State != StateRunning {
		return "", nil, ErrWorkspaceNotRunning
	}
	resp, err := m.sendControlMessageTimeout(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgDownloadFile,
		Timestamp: m.now().UTC(),
		Payload:   map[string]string{"path": relPath},
	}, 15*time.Second)
	if err != nil {
		return "", nil, err
	}
	if resp.Payload != nil && resp.Payload["error"] != "" {
		return "", nil, errors.New(resp.Payload["error"])
	}
	data, err := base64.StdEncoding.DecodeString(resp.Payload["content_b64"])
	if err != nil {
		return "", nil, err
	}
	return resp.Payload["filename"], data, nil
}

// DeleteFile removes a file inside /home/dev/<relPath> on a running workspace.
func (m *Manager) DeleteFile(workspaceID, relPath string) error {
	m.mu.RLock()
	rt, ok := m.vms[workspaceID]
	m.mu.RUnlock()
	if !ok {
		return ErrWorkspaceNotFound
	}
	if rt.State != StateRunning {
		return ErrWorkspaceNotRunning
	}
	resp, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgDeleteFile,
		Timestamp: m.now().UTC(),
		Payload:   map[string]string{"path": relPath},
	})
	if err != nil {
		return err
	}
	if resp.Payload != nil && resp.Payload["error"] != "" {
		return errors.New(resp.Payload["error"])
	}
	return nil
}

// PackageResult reports the outcome of a live App Store install/remove operation.
type PackageResult struct {
	Action   string   `json:"action"`
	Packages []string `json:"packages"`
	Applied  bool     `json:"applied"`
	Output   string   `json:"output,omitempty"`
}

// ManagePackages updates a workspace's persisted packages list and, if running, immediately
// invokes apk add/del inside the guest via AF_VSOCK:5000.
func (m *Manager) ManagePackages(workspaceID, action string, pkgs []string) (*PackageResult, error) {
	if action != "install" && action != "remove" {
		return nil, fmt.Errorf("unsupported package action %q (expected install or remove)", action)
	}
	m.mu.RLock()
	rt, ok := m.vms[workspaceID]
	if !ok {
		m.mu.RUnlock()
		return nil, ErrWorkspaceNotFound
	}
	cfg := rt.Config
	running := rt.State == StateRunning
	m.mu.RUnlock()

	pkgSet := make(map[string]bool, len(cfg.Packages))
	for _, p := range cfg.Packages {
		pkgSet[p] = true
	}
	clean := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		clean = append(clean, trimmed)
		if action == "install" {
			pkgSet[trimmed] = true
		} else {
			delete(pkgSet, trimmed)
		}
	}
	if len(clean) == 0 {
		return nil, fmt.Errorf("at least one package name is required")
	}

	updatedPkgs := make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		updatedPkgs = append(updatedPkgs, p)
	}
	sort.Strings(updatedPkgs)
	cfg.Packages = updatedPkgs
	if _, err := m.SetConfig(workspaceID, cfg); err != nil {
		return nil, err
	}

	res := &PackageResult{Action: action, Packages: clean, Applied: false}
	if !running {
		res.Output = "Saved to workspace config; will install on next start."
		return res, nil
	}

	msgType := vsock.MsgInstallPackages
	if action == "remove" {
		msgType = vsock.MsgRemovePackages
	}
	resp, err := m.sendControlMessageTimeout(workspaceID, vsock.ControlMessage{
		Type:      msgType,
		Timestamp: m.now().UTC(),
		Payload:   map[string]string{"packages": strings.Join(clean, ",")},
	}, 60*time.Second)
	if err != nil {
		res.Output = fmt.Sprintf("Saved to config (live apply unavailable: %v)", err)
		return res, nil
	}
	if resp.Payload != nil {
		res.Output = resp.Payload["output"]
		if errMsg := resp.Payload["error"]; errMsg != "" {
			return res, errors.New(errMsg)
		}
		res.Applied = resp.Payload["ok"] == "true"
	}
	return res, nil
}

// Fork creates a CoW clone of srcID into a new workspace dstID with a fresh GuestCID and preserved policy.
func (m *Manager) Fork(ctx context.Context, srcID, dstID string) (*WorkspaceRuntime, error) {
	_ = ctx
	if err := storage.ValidateWorkspaceID(srcID); err != nil {
		return nil, err
	}
	if err := storage.ValidateWorkspaceID(dstID); err != nil {
		return nil, err
	}
	if srcID == dstID {
		return nil, fmt.Errorf("destination workspace must differ from source")
	}

	m.mu.RLock()
	src, exists := m.vms[srcID]
	if !exists {
		m.mu.RUnlock()
		return nil, ErrWorkspaceNotFound
	}
	if _, dup := m.vms[dstID]; dup {
		m.mu.RUnlock()
		return nil, fmt.Errorf("workspace %q already exists", dstID)
	}
	running := src.State == StateRunning
	cfg := src.Config
	m.mu.RUnlock()

	if running {
		m.syncGuest(srcID)
	}

	dstDisks, err := m.store.Fork(srcID, dstID)
	if err != nil {
		return nil, err
	}

	state := StateStopped
	if m.store.HasSnapshot(dstDisks) {
		state = StateHibernated
	}
	now := m.now()

	m.mu.Lock()
	cid := m.nextCID
	m.nextCID++
	rt := &WorkspaceRuntime{
		ID:        dstID,
		State:     state,
		GuestCID:  cid,
		Config:    cfg,
		Usage:     finops.UsageStats{LastTransitionAt: now},
		Disks:     dstDisks,
		UpdatedAt: now,
	}
	m.vms[dstID] = rt
	cp := cloneRuntime(rt)
	m.mu.Unlock()

	m.persistLockedOut(cp)
	return cp, nil
}

// CreateCheckpoint saves a named Time-Machine CoW checkpoint of a workspace.
func (m *Manager) CreateCheckpoint(workspaceID, name string) (*storage.CheckpointInfo, error) {
	m.mu.RLock()
	rt, exists := m.vms[workspaceID]
	running := exists && rt.State == StateRunning
	maxKeep := m.maxCheckpoints
	m.mu.RUnlock()
	if !exists {
		return nil, ErrWorkspaceNotFound
	}
	if running {
		m.syncGuest(workspaceID)
	}
	return m.store.CreateCheckpoint(workspaceID, name, maxKeep)
}

// ListCheckpoints lists named checkpoints for a workspace.
func (m *Manager) ListCheckpoints(workspaceID string) ([]storage.CheckpointInfo, error) {
	m.mu.RLock()
	_, exists := m.vms[workspaceID]
	m.mu.RUnlock()
	if !exists {
		return nil, ErrWorkspaceNotFound
	}
	return m.store.ListCheckpoints(workspaceID)
}

// RestoreCheckpoint stops a workspace if running and rolls disks/snapshot back to a named checkpoint.
func (m *Manager) RestoreCheckpoint(workspaceID, name string) (*WorkspaceRuntime, error) {
	m.stopWatchdog(workspaceID)
	m.mu.Lock()
	rt, exists := m.vms[workspaceID]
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

	hasMem, err := m.store.RestoreCheckpoint(workspaceID, name)
	if err != nil {
		return nil, err
	}
	nextState := StateStopped
	if hasMem {
		nextState = StateHibernated
	}
	m.setState(workspaceID, nextState)
	out, _ := m.GetRuntime(workspaceID)
	return out, nil
}

// DeleteCheckpoint removes a named checkpoint.
func (m *Manager) DeleteCheckpoint(workspaceID, name string) error {
	m.mu.RLock()
	_, exists := m.vms[workspaceID]
	m.mu.RUnlock()
	if !exists {
		return ErrWorkspaceNotFound
	}
	return m.store.DeleteCheckpoint(workspaceID, name)
}

// Archive offloads a hibernated workspace's snapshot files to cold storage to reclaim NVMe space.
func (m *Manager) Archive(workspaceID string) (string, error) {
	m.mu.RLock()
	rt, exists := m.vms[workspaceID]
	cs := m.coldStore
	m.mu.RUnlock()
	if !exists {
		return "", ErrWorkspaceNotFound
	}
	if rt.State == StateRunning {
		return "", fmt.Errorf("workspace %s must be hibernated before archiving", workspaceID)
	}
	loc, err := m.store.ArchiveWorkspace(workspaceID, cs)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	if cur, ok := m.vms[workspaceID]; ok {
		cur.Archived = true
		cur.Usage.Accumulate(string(cur.State), m.now(), cur.Config.VCPUCount, cur.Config.MemSizeMiB, m.pricing)
		cur.State = StateArchived
		cur.UpdatedAt = m.now()
		m.persistMeta(cur)
	}
	m.mu.Unlock()
	return loc, nil
}

// Unarchive pulls a workspace's snapshot files back from cold storage onto local NVMe.
func (m *Manager) Unarchive(workspaceID string) (*WorkspaceRuntime, error) {
	m.mu.RLock()
	rt, exists := m.vms[workspaceID]
	cs := m.coldStore
	m.mu.RUnlock()
	if !exists {
		return nil, ErrWorkspaceNotFound
	}
	if !rt.Archived && rt.State != StateArchived {
		return cloneRuntime(rt), nil
	}
	if err := m.store.RestoreArchive(workspaceID, cs); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if cur, ok := m.vms[workspaceID]; ok {
		cur.Archived = false
		cur.Usage.Accumulate(string(cur.State), m.now(), cur.Config.VCPUCount, cur.Config.MemSizeMiB, m.pricing)
		cur.State = StateHibernated
		cur.UpdatedAt = m.now()
		m.persistMeta(cur)
	}
	m.mu.Unlock()
	out, _ := m.GetRuntime(workspaceID)
	return out, nil
}

// FinOpsSummary computes live cost, savings, and right-sizing recommendations across all workspaces.
func (m *Manager) FinOpsSummary() finops.Summary {
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()

	sum := finops.Summary{
		Pricing:        m.pricing,
		WorkspaceCount: len(m.vms),
	}
	var totalRunSecs, totalSavedSecs float64

	for _, rt := range m.vms {
		u := rt.Usage
		u.Accumulate(string(rt.State), now, rt.Config.VCPUCount, rt.Config.MemSizeMiB, m.pricing)
		switch rt.State {
		case StateRunning:
			sum.RunningCount++
		case StateHibernated:
			sum.HibernatedCount++
		case StateArchived:
			sum.ArchivedCount++
		}
		totalRunSecs += u.RunningSeconds
		totalSavedSecs += u.HibernatedSeconds + u.ArchivedSeconds
		sum.TotalBilledUSD += u.EstimatedBilledUSD
		sum.TotalSavedUSD += u.EstimatedSavedUSD
		if rec := finops.Advise(rt.ID, rt.Config.VCPUCount, rt.Config.MemSizeMiB, u, m.pricing); rec != nil {
			sum.Recommendations = append(sum.Recommendations, *rec)
		}
	}
	sum.TotalRunningHours = totalRunSecs / 3600.0
	sum.TotalSavedHours = totalSavedSecs / 3600.0
	if totalRunSecs+totalSavedSecs > 0 {
		sum.OverallHibernatePct = (totalSavedSecs / (totalRunSecs + totalSavedSecs)) * 100.0
	}
	return sum
}

func shouldScheduleSleep(sched *config.ScheduleConfig, now time.Time) bool {
	if sched == nil {
		return false
	}
	loc := time.UTC
	if sched.Timezone != "" {
		if loaded, err := time.LoadLocation(sched.Timezone); err == nil {
			loc = loaded
		}
	}
	local := now.In(loc)
	if sched.WeekendsOff && (local.Weekday() == time.Saturday || local.Weekday() == time.Sunday) {
		return true
	}
	if sched.SleepAt == "" || sched.WakeAt == "" {
		return false
	}
	cur := local.Format("15:04")
	if sched.SleepAt > sched.WakeAt {
		// Overnight sleep window (e.g., sleep 19:00, wake 09:00).
		return cur >= sched.SleepAt || cur < sched.WakeAt
	}
	return cur >= sched.SleepAt && cur < sched.WakeAt
}

// EvaluateSchedules enforces office-hours sleep/wake schedules and optional warm-to-cold archival.
func (m *Manager) EvaluateSchedules(ctx context.Context, coldAfter time.Duration) {
	now := m.now()
	type action struct {
		id   string
		kind string // "sleep", "wake", "archive"
		cfg  config.WorkspaceConfig
	}
	var actions []action

	m.mu.RLock()
	hasCold := m.coldStore.Dir != "" || m.coldStore.URL != ""
	for id, rt := range m.vms {
		if rt.Config.Schedule != nil {
			sleepNow := shouldScheduleSleep(rt.Config.Schedule, now)
			if sleepNow && rt.State == StateRunning {
				actions = append(actions, action{id: id, kind: "sleep", cfg: rt.Config})
			} else if !sleepNow && (rt.State == StateHibernated || rt.State == StateStopped) && rt.Config.Schedule.WakeAt != "" {
				// Wake once during the start minute of office hours.
				loc := time.UTC
				if rt.Config.Schedule.Timezone != "" {
					if loaded, err := time.LoadLocation(rt.Config.Schedule.Timezone); err == nil {
						loc = loaded
					}
				}
				if now.In(loc).Format("15:04") == rt.Config.Schedule.WakeAt {
					actions = append(actions, action{id: id, kind: "wake", cfg: rt.Config})
				}
			}
		}
		if hasCold && coldAfter > 0 && rt.State == StateHibernated && !rt.Archived && now.Sub(rt.UpdatedAt) >= coldAfter {
			actions = append(actions, action{id: id, kind: "archive", cfg: rt.Config})
		}
	}
	m.mu.RUnlock()

	for _, a := range actions {
		switch a.kind {
		case "sleep":
			log.Printf("[scheduler] office-hours sleep triggered for %s", a.id)
			_ = m.Hibernate(ctx, a.id)
		case "wake":
			log.Printf("[scheduler] office-hours pre-warm triggered for %s", a.id)
			_, _ = m.StartOrWake(ctx, a.id, a.cfg)
		case "archive":
			log.Printf("[scheduler] cold-archiving idle workspace %s", a.id)
			_, _ = m.Archive(a.id)
		}
	}
}

// RunScheduler runs EvaluateSchedules periodically until ctx is canceled.
func (m *Manager) RunScheduler(ctx context.Context, interval, coldAfter time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.EvaluateSchedules(ctx, coldAfter)
		}
	}
}

// RunSpotWatcher polls a cloud spot-termination metadata endpoint and hibernates all live VMs on HTTP 200.
func (m *Manager) RunSpotWatcher(ctx context.Context, metadataURL string, interval time.Duration) {
	if strings.TrimSpace(metadataURL) == "" {
		return
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	client := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
			if err != nil {
				continue
			}
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				log.Printf("[spot] termination notice received from %s; hibernating all running VMs", metadataURL)
				m.SetShutdownMode("hibernate")
				m.ShutdownAll(ctx)
				return
			}
		}
	}
}

func (m *Manager) persistMeta(rt *WorkspaceRuntime) {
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
