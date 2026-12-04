package config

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
Version: "1",
Profile: "wolfi-dev-base",
IdlePolicy: IdlePolicy{
TimeoutMinutes:   15,
CountdownSeconds: 60,
KeepAlivePorts:   []int{3000, 8080},
AutoWakeOnHTTP:   true,
},
}
}
