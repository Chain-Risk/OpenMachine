package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseYAMLFullPolicy(t *testing.T) {
	input := `
# Sample OpenMachine workspace policy
version: "1"
profile: wolfi-desktop-base # optional comment
packages:
  - go
  - nodejs
  - "ripgrep"
idle_policy:
  timeout_minutes: 30
  countdown_seconds: 90
  keep_alive_ports: [3000, 5173, 8080]
  keep_alive_processes:
    - python3
    - 'vite'
  auto_wake_on_http: false
`
	cfg, err := ParseYAML([]byte(input))
	if err != nil {
		t.Fatalf("ParseYAML failed: %v", err)
	}
	if cfg.Version != "1" {
		t.Fatalf("unexpected version: %q", cfg.Version)
	}
	if cfg.Profile != ProfileDesktop {
		t.Fatalf("unexpected profile: %q", cfg.Profile)
	}
	wantPkgs := []string{"go", "nodejs", "ripgrep"}
	if !reflect.DeepEqual(cfg.Packages, wantPkgs) {
		t.Fatalf("packages = %v, want %v", cfg.Packages, wantPkgs)
	}
	if cfg.IdlePolicy.TimeoutMinutes != 30 {
		t.Fatalf("timeout_minutes = %d, want 30", cfg.IdlePolicy.TimeoutMinutes)
	}
	if cfg.IdlePolicy.CountdownSeconds != 90 {
		t.Fatalf("countdown_seconds = %d, want 90", cfg.IdlePolicy.CountdownSeconds)
	}
	wantPorts := []int{3000, 5173, 8080}
	if !reflect.DeepEqual(cfg.IdlePolicy.KeepAlivePorts, wantPorts) {
		t.Fatalf("keep_alive_ports = %v, want %v", cfg.IdlePolicy.KeepAlivePorts, wantPorts)
	}
	wantProcs := []string{"python3", "vite"}
	if !reflect.DeepEqual(cfg.IdlePolicy.KeepAliveProcesses, wantProcs) {
		t.Fatalf("keep_alive_processes = %v, want %v", cfg.IdlePolicy.KeepAliveProcesses, wantProcs)
	}
	if cfg.IdlePolicy.AutoWakeOnHTTP {
		t.Fatal("expected auto_wake_on_http to be false")
	}
}

func TestParseYAMLDefaultsAndExplicitEmptyOverrides(t *testing.T) {
	cfg, err := ParseYAML([]byte(`
idle_policy:
  timeout_minutes: 0
  countdown_seconds: 0
  keep_alive_ports: []
`))
	if err != nil {
		t.Fatalf("ParseYAML failed: %v", err)
	}
	if cfg.Profile != ProfileDev {
		t.Fatalf("expected default profile %q, got %q", ProfileDev, cfg.Profile)
	}
	if cfg.IdlePolicy.TimeoutMinutes != 0 {
		t.Fatalf("expected timeout_minutes override 0, got %d", cfg.IdlePolicy.TimeoutMinutes)
	}
	if cfg.IdlePolicy.CountdownSeconds != 0 {
		t.Fatalf("expected countdown_seconds override 0, got %d", cfg.IdlePolicy.CountdownSeconds)
	}
	if len(cfg.IdlePolicy.KeepAlivePorts) != 0 {
		t.Fatalf("expected empty keep_alive_ports override, got %v", cfg.IdlePolicy.KeepAlivePorts)
	}
	if !cfg.IdlePolicy.AutoWakeOnHTTP {
		t.Fatal("expected default auto_wake_on_http=true")
	}
}

func TestParseYAMLBlockPortsAndFlowPackages(t *testing.T) {
	cfg, err := ParseYAML([]byte(`
packages: ["git", "curl", 'jq']
idle_policy:
  keep_alive_ports:
    - 4000
    - 9000
`))
	if err != nil {
		t.Fatalf("ParseYAML failed: %v", err)
	}
	if !reflect.DeepEqual(cfg.Packages, []string{"git", "curl", "jq"}) {
		t.Fatalf("unexpected packages: %v", cfg.Packages)
	}
	if !reflect.DeepEqual(cfg.IdlePolicy.KeepAlivePorts, []int{4000, 9000}) {
		t.Fatalf("unexpected ports: %v", cfg.IdlePolicy.KeepAlivePorts)
	}
}

func TestParseYAMLErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"unknown field", "foo: bar\n", "unknown field"},
		{"invalid profile", "profile: ubuntu\n", "unsupported profile"},
		{"invalid version", "version: 2\n", "unsupported config version"},
		{"negative timeout", "idle_policy:\n  timeout_minutes: -5\n", "timeout_minutes"},
		{"negative countdown", "idle_policy:\n  countdown_seconds: -1\n", "countdown_seconds"},
		{"port out of range", "idle_policy:\n  keep_alive_ports: [70000]\n", "invalid port"},
		{"invalid vcpu", "vcpu_count: 64\n", "vcpu_count"},
		{"invalid mem", "mem_size_mib: 64\n", "mem_size_mib"},
		{"invalid home size", "home_size_mb: 10\n", "home_size_mb"},
		{"unsafe package name", "packages: [\"curl;rm\"]\n", "invalid package name"},
		{"tabs disallowed", "idle_policy:\n\ttimeout_minutes: 5\n", "tabs"},
		{"orphan list item", "- orphaned\n", "unexpected list item"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseYAML([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestFindConfigFileAndLoadFile(t *testing.T) {
	dir := t.TempDir()
	if _, ok := FindConfigFile(dir); ok {
		t.Fatal("expected no config file in empty dir")
	}
	path := filepath.Join(dir, ".openmachine.yaml")
	if err := os.WriteFile(path, []byte("idle_policy:\n  timeout_minutes: 7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	found, ok := FindConfigFile(dir)
	if !ok || found != path {
		t.Fatalf("FindConfigFile = (%q, %v), want (%q, true)", found, ok, path)
	}
	cfg, err := LoadFile(found)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if cfg.IdlePolicy.TimeoutMinutes != 7 {
		t.Fatalf("timeout_minutes = %d, want 7", cfg.IdlePolicy.TimeoutMinutes)
	}
}

func TestParseYAMLScheduleAndEphemeral(t *testing.T) {
	cfg, err := ParseYAML([]byte(`
ephemeral: true
schedule:
  sleep_at: "19:00"
  wake_at: "09:00"
  timezone: "Asia/Kolkata"
  weekends_off: true
`))
	if err != nil {
		t.Fatalf("ParseYAML failed: %v", err)
	}
	if !cfg.Ephemeral || cfg.Schedule == nil || cfg.Schedule.SleepAt != "19:00" || cfg.Schedule.WakeAt != "09:00" || cfg.Schedule.Timezone != "Asia/Kolkata" || !cfg.Schedule.WeekendsOff {
		t.Fatalf("unexpected schedule/ephemeral config: %+v", cfg)
	}
	if _, err := ParseYAML([]byte("schedule:\n  sleep_at: \"25:99\"\n")); err == nil {
		t.Fatal("expected invalid sleep_at to fail")
	}
}
