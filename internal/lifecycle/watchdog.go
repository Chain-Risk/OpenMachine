package lifecycle

import (
	"context"
	"log"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/vsock"
)

// ShouldHibernate evaluates whether a workspace has exceeded its IdlePolicy thresholds
// with no active SSH PTYs, VNC viewers, keep-alive ports, or keep-alive processes.
func ShouldHibernate(tel *vsock.GuestTelemetry, policy config.IdlePolicy) bool {
	if tel == nil || policy.TimeoutMinutes <= 0 {
		return false
	}
	if tel.ActivePTYCount > 0 || tel.ActiveVNCClients > 0 {
		return false
	}
	for _, p := range policy.KeepAlivePorts {
		if slices.Contains(tel.ListeningPorts, p) {
			return false
		}
	}
	for _, proc := range policy.KeepAliveProcesses {
		if slices.Contains(tel.MatchingProcesses, proc) {
			return false
		}
	}
	return tel.IdleSeconds >= policy.TimeoutMinutes*60
}

// EnsureIdleWatchdog starts an idle watchdog for workspaceID if one is not already active.
// It returns true if a new watchdog goroutine was started, or false if one was already running.
func (m *Manager) EnsureIdleWatchdog(ctx context.Context, workspaceID string, interval time.Duration) bool {
	m.mu.Lock()
	if _, exists := m.watchdogs[workspaceID]; exists {
		m.mu.Unlock()
		return false
	}
	wCtx, cancel := context.WithCancel(ctx)
	m.nextWatchdogGen++
	gen := m.nextWatchdogGen
	m.watchdogs[workspaceID] = watchdogEntry{cancel: cancel, gen: gen}
	m.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			m.mu.Lock()
			if entry, ok := m.watchdogs[workspaceID]; ok && entry.gen == gen {
				delete(m.watchdogs, workspaceID)
			}
			m.mu.Unlock()
		}()
		m.runWatchdogLoop(wCtx, workspaceID, interval)
	}()
	return true
}

func (m *Manager) stopWatchdog(workspaceID string) {
	m.mu.Lock()
	entry, ok := m.watchdogs[workspaceID]
	if ok {
		delete(m.watchdogs, workspaceID)
	}
	m.mu.Unlock()
	if ok {
		entry.cancel()
	}
}

// RunIdleWatchdog polls GuestTelemetry over vsock.ControlPort, enforces the graceful idle countdown,
// and triggers Hibernate() once the countdown elapses. Duplicate invocations for the same workspace exit early.
func (m *Manager) RunIdleWatchdog(ctx context.Context, workspaceID string, interval time.Duration) {
	m.mu.Lock()
	if _, exists := m.watchdogs[workspaceID]; exists {
		m.mu.Unlock()
		return
	}
	wCtx, cancel := context.WithCancel(ctx)
	m.nextWatchdogGen++
	gen := m.nextWatchdogGen
	m.watchdogs[workspaceID] = watchdogEntry{cancel: cancel, gen: gen}
	m.mu.Unlock()

	defer func() {
		cancel()
		m.mu.Lock()
		if entry, ok := m.watchdogs[workspaceID]; ok && entry.gen == gen {
			delete(m.watchdogs, workspaceID)
		}
		m.mu.Unlock()
	}()

	m.runWatchdogLoop(wCtx, workspaceID, interval)
}

func (m *Manager) runWatchdogLoop(ctx context.Context, workspaceID string, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rt, ok := m.GetRuntime(workspaceID)
			if !ok || rt.State != StateRunning {
				return
			}
			tel, err := m.PollTelemetry(workspaceID)
			if err != nil {
				continue
			}
			if m.evaluateTelemetry(ctx, workspaceID, tel) {
				return
			}
		}
	}
}

// evaluateTelemetry processes one telemetry sample, managing the graceful idle countdown
// and guest control notifications. Returns true if the workspace was hibernated.
func (m *Manager) evaluateTelemetry(ctx context.Context, workspaceID string, tel *vsock.GuestTelemetry) bool {
	now := m.now()

	m.mu.Lock()
	rt, ok := m.vms[workspaceID]
	if !ok || rt.State != StateRunning {
		m.mu.Unlock()
		return false
	}
	rt.LastTelemetry = tel
	rt.Usage.RecordCPU(tel.CPULoad1Min)
	policy := rt.Config.IdlePolicy
	hadCountdown := rt.IdleCountdownUntil != nil
	var deadline time.Time
	if hadCountdown {
		deadline = *rt.IdleCountdownUntil
	}
	m.mu.Unlock()

	if !ShouldHibernate(tel, policy) {
		if hadCountdown {
			log.Printf("[watchdog] activity detected on %s; canceling idle countdown", workspaceID)
			m.setCountdown(workspaceID, nil)
			_, _ = m.sendControlMessage(workspaceID, vsock.ControlMessage{
				Type:      vsock.MsgKeepAliveAck,
				Timestamp: now.UTC(),
				Payload:   map[string]string{"reason": "activity"},
			})
		}
		return false
	}

	if policy.CountdownSeconds <= 0 {
		log.Printf("[watchdog] workspace %s idle for %ds; hibernating immediately...", workspaceID, tel.IdleSeconds)
		if err := m.Hibernate(ctx, workspaceID); err != nil {
			log.Printf("[watchdog] hibernate failed for %s: %v", workspaceID, err)
			return false
		}
		return true
	}

	if !hadCountdown {
		deadline = now.Add(time.Duration(policy.CountdownSeconds) * time.Second)
		m.setCountdown(workspaceID, &deadline)
		log.Printf("[watchdog] workspace %s idle for %ds; starting %ds countdown before hibernate", workspaceID, tel.IdleSeconds, policy.CountdownSeconds)
		m.notifyCountdownAndCheckAbort(workspaceID, policy.CountdownSeconds, deadline, policy)
		return false
	}

	remaining := int(math.Ceil(deadline.Sub(now).Seconds()))
	if remaining <= 0 {
		log.Printf("[watchdog] idle countdown elapsed for %s; hibernating...", workspaceID)
		if err := m.Hibernate(ctx, workspaceID); err != nil {
			log.Printf("[watchdog] hibernate failed for %s: %v", workspaceID, err)
			return false
		}
		return true
	}

	m.notifyCountdownAndCheckAbort(workspaceID, remaining, deadline, policy)
	return false
}

func (m *Manager) notifyCountdownAndCheckAbort(workspaceID string, remaining int, deadline time.Time, policy config.IdlePolicy) {
	resp, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgIdleCountdown,
		Timestamp: m.now().UTC(),
		Payload: map[string]string{
			"seconds_remaining": strconv.Itoa(remaining),
			"deadline":          deadline.UTC().Format(time.RFC3339),
		},
	})
	if err != nil || resp == nil || resp.Telemetry == nil {
		return
	}
	if !ShouldHibernate(resp.Telemetry, policy) {
		log.Printf("[watchdog] guest %s reported activity during countdown ack; aborting hibernate", workspaceID)
		m.setCountdown(workspaceID, nil)
		_, _ = m.sendControlMessage(workspaceID, vsock.ControlMessage{
			Type:      vsock.MsgKeepAliveAck,
			Timestamp: m.now().UTC(),
			Payload:   map[string]string{"reason": "activity"},
		})
	}
}

// PollTelemetry requests a single GuestTelemetry reading over AF_VSOCK port 5000.
func (m *Manager) PollTelemetry(workspaceID string) (*vsock.GuestTelemetry, error) {
	resp, err := m.sendControlMessage(workspaceID, vsock.ControlMessage{
		Type:      vsock.MsgTelemetry,
		Timestamp: m.now().UTC(),
	})
	if err != nil {
		return nil, err
	}
	return resp.Telemetry, nil
}
