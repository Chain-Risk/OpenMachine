package vsock

import "time"

const (
	ControlPort = 5000 // Host <-> Guest control & telemetry
	SSHPort     = 2222 // Tunneled SSH traffic over vsock
	DesktopPort = 5900 // WayVNC / display stream over vsock
)

type MessageType string

const (
	MsgHeartbeat       MessageType = "heartbeat"
	MsgTelemetry       MessageType = "telemetry"
	MsgSnapshotWake    MessageType = "snapshot_wake"
	MsgIdleCountdown   MessageType = "idle_countdown"
	MsgKeepAliveAck    MessageType = "keep_alive_ack"
	MsgSync            MessageType = "sync"
	MsgInjectSecrets   MessageType = "inject_secrets"
	MsgClearSecrets    MessageType = "clear_secrets"
	MsgUploadFile      MessageType = "upload_file"
	MsgListFiles       MessageType = "list_files"
	MsgDownloadFile    MessageType = "download_file"
	MsgDeleteFile      MessageType = "delete_file"
	MsgInstallPackages MessageType = "install_packages"
	MsgRemovePackages  MessageType = "remove_packages"
)

type ControlMessage struct {
	Type      MessageType       `json:"type"`
	Timestamp time.Time         `json:"timestamp"`
	Telemetry *GuestTelemetry   `json:"telemetry,omitempty"`
	Payload   map[string]string `json:"payload,omitempty"`
}

type GuestTelemetry struct {
	ActivePTYCount    int      `json:"active_pty_count"`
	ActiveVNCClients  int      `json:"active_vnc_clients"`
	CPULoad1Min       float64  `json:"cpu_load_1m"`
	ListeningPorts    []int    `json:"listening_ports"`
	MatchingProcesses []string `json:"matching_processes"`
	IdleSeconds       int      `json:"idle_seconds"`
}
