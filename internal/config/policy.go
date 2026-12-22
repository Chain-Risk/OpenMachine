package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	ProfileDev     = "wolfi-dev-base"
	ProfileDesktop = "wolfi-desktop-base"
	DefaultVersion = "1"
)

type WorkspaceConfig struct {
	Version    string     `yaml:"version" json:"version"`
	Profile    string     `yaml:"profile" json:"profile"` // "wolfi-dev-base" or "wolfi-desktop-base"
	Packages   []string   `yaml:"packages" json:"packages"`
	IdlePolicy IdlePolicy `yaml:"idle_policy" json:"idle_policy"`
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
		Version: DefaultVersion,
		Profile: ProfileDev,
		IdlePolicy: IdlePolicy{
			TimeoutMinutes:   15,
			CountdownSeconds: 60,
			KeepAlivePorts:   []int{3000, 8080},
			AutoWakeOnHTTP:   true,
		},
	}
}

// Validate checks that a WorkspaceConfig contains supported versions, profiles, and bounds.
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
	for _, pkg := range c.Packages {
		if strings.TrimSpace(pkg) == "" {
			return fmt.Errorf("package name must not be empty")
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
