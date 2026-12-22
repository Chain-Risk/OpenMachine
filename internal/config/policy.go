package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	ProfileDev     = "wolfi-dev-base"
	ProfileDesktop = "wolfi-desktop-base"
	DefaultVersion = "1"

	DefaultVCPUCount  = 2
	DefaultMemSizeMiB = 2048
	DefaultHomeSizeMB = int64(4096)
)

var validPackageName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]*$`)

type WorkspaceConfig struct {
	Version    string          `yaml:"version" json:"version"`
	Profile    string          `yaml:"profile" json:"profile"` // "wolfi-dev-base" or "wolfi-desktop-base"
	VCPUCount  int             `yaml:"vcpu_count" json:"vcpu_count"`
	MemSizeMiB int             `yaml:"mem_size_mib" json:"mem_size_mib"`
	HomeSizeMB int64           `yaml:"home_size_mb" json:"home_size_mb"`
	Ephemeral  bool            `yaml:"ephemeral" json:"ephemeral,omitempty"`
	Packages   []string        `yaml:"packages" json:"packages"`
	IdlePolicy IdlePolicy      `yaml:"idle_policy" json:"idle_policy"`
	Schedule   *ScheduleConfig `yaml:"schedule" json:"schedule,omitempty"`
}

// ScheduleConfig defines office-hours automatic hibernation and pre-warming windows.
type ScheduleConfig struct {
	SleepAt     string `yaml:"sleep_at" json:"sleep_at,omitempty"`   // "HH:MM" 24-hour clock
	WakeAt      string `yaml:"wake_at" json:"wake_at,omitempty"`     // "HH:MM" 24-hour clock
	Timezone    string `yaml:"timezone" json:"timezone,omitempty"`   // IANA timezone, e.g. "Asia/Kolkata"
	WeekendsOff bool   `yaml:"weekends_off" json:"weekends_off"`     // Hibernate all day Saturday/Sunday
}

type IdlePolicy struct {
	TimeoutMinutes     int      `yaml:"timeout_minutes" json:"timeout_minutes"`
	CountdownSeconds   int      `yaml:"countdown_seconds" json:"countdown_seconds"`
	KeepAlivePorts     []int    `yaml:"keep_alive_ports" json:"keep_alive_ports"`
	KeepAliveProcesses []string `yaml:"keep_alive_processes" json:"keep_alive_processes"`
	AutoWakeOnHTTP     bool     `yaml:"auto_wake_on_http" json:"auto_wake_on_http"`
}

func DefaultWorkspaceConfig() WorkspaceConfig {
	return WorkspaceConfig{
		Version:    DefaultVersion,
		Profile:    ProfileDev,
		VCPUCount:  DefaultVCPUCount,
		MemSizeMiB: DefaultMemSizeMiB,
		HomeSizeMB: DefaultHomeSizeMB,
		IdlePolicy: IdlePolicy{
			TimeoutMinutes:   15,
			CountdownSeconds: 60,
			KeepAlivePorts:   []int{3000, 8080},
			AutoWakeOnHTTP:   true,
		},
	}
}

// ApplyDefaults populates zero-valued sizing/version fields left unset in older metadata files.
func (c *WorkspaceConfig) ApplyDefaults() {
	if c.Version == "" {
		c.Version = DefaultVersion
	}
	if c.Profile == "" {
		c.Profile = ProfileDev
	}
	if c.VCPUCount == 0 {
		c.VCPUCount = DefaultVCPUCount
	}
	if c.MemSizeMiB == 0 {
		c.MemSizeMiB = DefaultMemSizeMiB
	}
	if c.HomeSizeMB == 0 {
		c.HomeSizeMB = DefaultHomeSizeMB
	}
}

func validateHHMM(field, val string) error {
	if val == "" {
		return nil
	}
	if _, err := time.Parse("15:04", val); err != nil {
		return fmt.Errorf("%s must be in HH:MM 24-hour format (got %q)", field, val)
	}
	return nil
}

// Validate checks that a WorkspaceConfig contains supported versions, profiles, sizing, schedule, and package names.
func (c WorkspaceConfig) Validate() error {
	if c.Version == "" {
		return fmt.Errorf("config version must not be empty")
	}
	if c.Version != DefaultVersion {
		return fmt.Errorf("unsupported config version %q (supported: %q)", c.Version, DefaultVersion)
	}
	switch c.Profile {
	case ProfileDev, ProfileDesktop:
	default:
		return fmt.Errorf("unsupported profile %q (supported: %q, %q)", c.Profile, ProfileDev, ProfileDesktop)
	}
	if c.VCPUCount < 1 || c.VCPUCount > 32 {
		return fmt.Errorf("vcpu_count must be between 1 and 32 (got %d)", c.VCPUCount)
	}
	if c.MemSizeMiB < 256 || c.MemSizeMiB > 65536 {
		return fmt.Errorf("mem_size_mib must be between 256 and 65536 (got %d)", c.MemSizeMiB)
	}
	if c.HomeSizeMB < 256 || c.HomeSizeMB > 1048576 {
		return fmt.Errorf("home_size_mb must be between 256 and 1048576 (got %d)", c.HomeSizeMB)
	}
	for _, pkg := range c.Packages {
		trimmed := strings.TrimSpace(pkg)
		if trimmed == "" {
			return fmt.Errorf("package name must not be empty")
		}
		if !validPackageName.MatchString(trimmed) {
			return fmt.Errorf("invalid package name %q", pkg)
		}
	}
	if c.IdlePolicy.TimeoutMinutes < 0 {
		return fmt.Errorf("idle_policy.timeout_minutes must be >= 0 (got %d)", c.IdlePolicy.TimeoutMinutes)
	}
	if c.IdlePolicy.CountdownSeconds < 0 {
		return fmt.Errorf("idle_policy.countdown_seconds must be >= 0 (got %d)", c.IdlePolicy.CountdownSeconds)
	}
	for _, port := range c.IdlePolicy.KeepAlivePorts {
		if port < 1 || port > 65535 {
			return fmt.Errorf("idle_policy.keep_alive_ports contains invalid port %d (must be 1..65535)", port)
		}
	}
	for _, proc := range c.IdlePolicy.KeepAliveProcesses {
		if strings.TrimSpace(proc) == "" {
			return fmt.Errorf("idle_policy.keep_alive_processes must not contain empty names")
		}
	}
	if c.Schedule != nil {
		if err := validateHHMM("schedule.sleep_at", c.Schedule.SleepAt); err != nil {
			return err
		}
		if err := validateHHMM("schedule.wake_at", c.Schedule.WakeAt); err != nil {
			return err
		}
		if c.Schedule.Timezone != "" {
			if _, err := time.LoadLocation(c.Schedule.Timezone); err != nil {
				return fmt.Errorf("schedule.timezone %q is invalid: %w", c.Schedule.Timezone, err)
			}
		}
	}
	return nil
}

// FindConfigFile returns the path to .openmachine.yaml (or .openmachine.yml) in dir if present.
func FindConfigFile(dir string) (string, bool) {
	for _, name := range []string{".openmachine.yaml", ".openmachine.yml"} {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// LoadFile reads, parses, and validates a .openmachine.yaml file overlaid onto defaults.
func LoadFile(path string) (WorkspaceConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return WorkspaceConfig{}, fmt.Errorf("read config %s: %w", path, err)
	}
	return ParseYAML(data)
}
