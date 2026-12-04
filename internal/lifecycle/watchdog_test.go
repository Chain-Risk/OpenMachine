package lifecycle

import (
"testing"

"github.com/openmachine-dev/openmachine/internal/config"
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
