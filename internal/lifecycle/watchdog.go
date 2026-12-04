package lifecycle

import (
"bufio"
"context"
"encoding/json"
"log"
"slices"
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

// RunIdleWatchdog polls GuestTelemetry over vsock.ControlPort and triggers Hibernate() when idle.
func (m *Manager) RunIdleWatchdog(ctx context.Context, workspaceID string, interval time.Duration) {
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
m.mu.Lock()
if cur, exists := m.vms[workspaceID]; exists {
cur.LastTelemetry = tel
}
m.mu.Unlock()

if ShouldHibernate(tel, rt.Config.IdlePolicy) {
log.Printf("[watchdog] workspace %s idle for %ds; hibernating...", workspaceID, tel.IdleSeconds)
if err := m.Hibernate(ctx, workspaceID); err != nil {
log.Printf("[watchdog] hibernate failed for %s: %v", workspaceID, err)
}
return
}
}
}
}

// PollTelemetry requests a single GuestTelemetry reading over AF_VSOCK port 5000.
func (m *Manager) PollTelemetry(workspaceID string) (*vsock.GuestTelemetry, error) {
conn, err := m.DialGuestVsock(workspaceID, vsock.ControlPort)
if err != nil {
return nil, err
}
defer conn.Close()

_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
reader := bufio.NewReader(conn)

// Consume initial greeting heartbeat
if _, err := reader.ReadString('\n'); err != nil {
return nil, err
}

req, _ := json.Marshal(vsock.ControlMessage{
Type:      vsock.MsgTelemetry,
Timestamp: time.Now().UTC(),
})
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
return resp.Telemetry, nil
}
