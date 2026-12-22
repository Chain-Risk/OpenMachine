package config

import "testing"

var samplePolicyYAML = []byte(`
version: "1"
profile: wolfi-desktop-base
vcpu_count: 4
mem_size_mib: 4096
home_size_mb: 8192
ephemeral: false
packages:
  - go
  - nodejs
  - ripgrep
  - jq
idle_policy:
  timeout_minutes: 15
  countdown_seconds: 60
  keep_alive_ports: [3000, 5173, 8080]
  keep_alive_processes:
    - python3
    - vite
  auto_wake_on_http: true
schedule:
  sleep_at: "19:00"
  wake_at: "09:00"
  timezone: "Asia/Kolkata"
  weekends_off: true
`)

func BenchmarkParseYAML(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseYAML(samplePolicyYAML); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateConfig(b *testing.B) {
	cfg, err := ParseYAML(samplePolicyYAML)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := cfg.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}
