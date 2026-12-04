use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::env;
use std::fs;
use std::path::Path;
use std::process::Stdio;
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::{TcpStream, UnixListener};
use tokio::process::Command;
use tokio_vsock::{VsockAddr, VsockListener, VMADDR_CID_ANY};

const CONTROL_PORT: u32 = 5000;
const SSH_PORT: u32 = 2222;
const DESKTOP_PORT: u32 = 5900;

#[derive(Debug, Serialize, Deserialize)]
struct ControlMessage {
    #[serde(rename = "type")]
    msg_type: String,
    timestamp: DateTime<Utc>,
    #[serde(skip_serializing_if = "Option::is_none")]
    telemetry: Option<GuestTelemetry>,
    #[serde(skip_serializing_if = "Option::is_none")]
    payload: Option<HashMap<String, String>>,
}

#[derive(Debug, Serialize, Deserialize)]
struct GuestTelemetry {
    active_pty_count: usize,
    active_vnc_clients: usize,
    cpu_load_1m: f64,
    listening_ports: Vec<u16>,
    matching_processes: Vec<String>,
    idle_seconds: u64,
}

#[cfg(target_os = "linux")]
fn bootstrap_guest_os() {
    use nix::mount::{mount, MsFlags};
    use nix::unistd::{chown, getpid, Gid, Uid};

    if getpid().as_raw() != 1 {
        eprintln!("[init] not running as PID 1; skipping kernel filesystem mounts");
        return;
    }

    let mounts: [(&str, &str, &str, Option<&str>); 5] = [
        ("proc", "/proc", "proc", None),
        ("sysfs", "/sys", "sysfs", None),
        ("devtmpfs", "/dev", "devtmpfs", None),
        ("tmpfs", "/tmp", "tmpfs", None),
        ("tmpfs", "/run", "tmpfs", None),
    ];

    for (src, target, fstype, data) in mounts {
        let _ = fs::create_dir_all(target);
        if let Err(e) = mount(Some(src), target, Some(fstype), MsFlags::empty(), data) {
            eprintln!("[init] mount {target} warning: {e}");
        }
    }

    let _ = fs::create_dir_all("/dev/pts");
    let _ = mount(
        Some("devpts"),
        "/dev/pts",
        Some("devpts"),
        MsFlags::empty(),
        Some("gid=5,mode=620"),
    );
    let _ = fs::create_dir_all("/run/sshd");

    // Mount persistent /home/dev block volume if attached (/dev/vdb)
    let dev = Path::new("/dev/vdb");
    let target = Path::new("/home/dev");
    if dev.exists() {
        let _ = fs::create_dir_all(target);
        if mount(Some(dev), target, Some("ext4"), MsFlags::empty(), None::<&str>).is_err() {
            eprintln!("[storage] formatting new persistent volume on /dev/vdb...");
            let _ = std::process::Command::new("mkfs.ext4")
                .args(["-F", "-L", "openmachine-home", "/dev/vdb"])
                .status();
            let _ = mount(Some(dev), target, Some("ext4"), MsFlags::empty(), None::<&str>);
        }
        let ssh_dir = target.join(".ssh");
        let _ = fs::create_dir_all(&ssh_dir);
        let _ = chown(target, Some(Uid::from_raw(1000)), Some(Gid::from_raw(1000)));
        let _ = chown(&ssh_dir, Some(Uid::from_raw(1000)), Some(Gid::from_raw(1000)));
        eprintln!("[storage] persistent /home/dev mounted");
    }
}

#[cfg(not(target_os = "linux"))]
fn bootstrap_guest_os() {
    eprintln!("[init] non-Linux host detected; running guest agent in local dev mode");
}

async fn supervise_process(name: &'static str, bin: &'static str, args: &'static [&'static str]) {
    if !Path::new(bin).exists() {
        return;
    }
    loop {
        eprintln!("[supervisor] starting {name}");
        let status = Command::new(bin)
            .args(args)
            .stdout(Stdio::inherit())
            .stderr(Stdio::inherit())
            .status()
            .await;
        eprintln!("[supervisor] {name} exited ({status:?}), restarting in 2s");
        tokio::time::sleep(Duration::from_secs(2)).await;
    }
}

async fn start_desktop_session() {
    if !Path::new("/usr/bin/labwc").exists() {
        return;
    }
    let _ = fs::create_dir_all("/tmp/xdg-runtime");
    #[cfg(target_os = "linux")]
    {
        use nix::unistd::{chown, Gid, Uid};
        let _ = chown(
            "/tmp/xdg-runtime",
            Some(Uid::from_raw(1000)),
            Some(Gid::from_raw(1000)),
        );
    }

    loop {
        eprintln!("[desktop] starting headless labwc + wayvnc on :5900");
        let _ = Command::new("su")
            .args(["-s", "/bin/sh", "dev", "-c", "labwc -s 'wayvnc 127.0.0.1 5900'"])
            .env("XDG_RUNTIME_DIR", "/tmp/xdg-runtime")
            .env("WLR_BACKENDS", "headless")
            .env("WLR_LIBINPUT_NO_DEVICES", "1")
            .env("HOME", "/home/dev")
            .env("USER", "dev")
            .status()
            .await;
        tokio::time::sleep(Duration::from_secs(2)).await;
    }
}

fn collect_telemetry() -> GuestTelemetry {
    let active_pty_count = fs::read_dir("/dev/pts")
        .map(|entries| {
            entries
                .filter_map(Result::ok)
                .filter(|e| e.file_name().to_string_lossy().chars().all(|c| c.is_ascii_digit()))
                .count()
        })
        .unwrap_or(0);

    let cpu_load_1m = fs::read_to_string("/proc/loadavg")
        .ok()
        .and_then(|s| s.split_whitespace().next()?.parse::<f64>().ok())
        .unwrap_or(0.0);

    GuestTelemetry {
        active_pty_count,
        active_vnc_clients: 0,
        cpu_load_1m,
        listening_ports: vec![],
        matching_processes: vec![],
        idle_seconds: 0,
    }
}

async fn step_system_clock() {
    if let Ok(out) = Command::new("chronyc").arg("makestep").output().await {
        eprintln!(
            "[clock] chronyc makestep: {}",
            String::from_utf8_lossy(&out.stdout).trim()
        );
    }
}

async fn handle_control_stream<R, W>(reader: R, mut writer: W)
where
    R: tokio::io::AsyncRead + Unpin,
    W: tokio::io::AsyncWrite + Unpin,
{
    let mut lines = BufReader::new(reader).lines();

    let hello = ControlMessage {
        msg_type: "heartbeat".into(),
        timestamp: Utc::now(),
        telemetry: Some(collect_telemetry()),
        payload: None,
    };
    if let Ok(mut raw) = serde_json::to_string(&hello) {
        raw.push('\n');
        let _ = writer.write_all(raw.as_bytes()).await;
    }

    while let Ok(Some(line)) = lines.next_line().await {
        let Ok(msg) = serde_json::from_str::<ControlMessage>(&line) else {
            continue;
        };

        let reply = match msg.msg_type.as_str() {
            "snapshot_wake" => {
                step_system_clock().await;
                let mut payload = HashMap::new();
                payload.insert("clock_synced".into(), "true".into());
                ControlMessage {
                    msg_type: "heartbeat".into(),
                    timestamp: Utc::now(),
                    telemetry: Some(collect_telemetry()),
                    payload: Some(payload),
                }
            }
            "telemetry" => ControlMessage {
                msg_type: "telemetry".into(),
                timestamp: Utc::now(),
                telemetry: Some(collect_telemetry()),
                payload: None,
            },
            _ => continue,
        };

        if let Ok(mut raw) = serde_json::to_string(&reply) {
            raw.push('\n');
            let _ = writer.write_all(raw.as_bytes()).await;
        }
    }
}

async fn bridge_vsock_to_tcp(vsock_port: u32, tcp_target: &'static str) {
    let Ok(listener) = VsockListener::bind(VsockAddr::new(VMADDR_CID_ANY, vsock_port)) else {
        eprintln!("[bridge] AF_VSOCK:{vsock_port} unavailable (not running in microVM)");
        return;
    };
    eprintln!("[bridge] forwarding AF_VSOCK:{vsock_port} -> {tcp_target}");

    while let Ok((mut client, _)) = listener.accept().await {
        tokio::spawn(async move {
            if let Ok(mut upstream) = TcpStream::connect(tcp_target).await {
                let _ = tokio::io::copy_bidirectional(&mut client, &mut upstream).await;
            }
        });
    }
}

#[tokio::main]
async fn main() {
    bootstrap_guest_os();

    let profile = env::var("OPENMACHINE_PROFILE").unwrap_or_else(|_| "wolfi-dev-base".into());

    tokio::spawn(supervise_process("chronyd", "/usr/bin/chronyd", &["-d"]));
    tokio::spawn(supervise_process("sshd", "/usr/bin/sshd", &["-D", "-e"]));

    if profile == "wolfi-desktop-base" {
        tokio::spawn(start_desktop_session());
    }

    tokio::spawn(bridge_vsock_to_tcp(SSH_PORT, "127.0.0.1:22"));
    tokio::spawn(bridge_vsock_to_tcp(DESKTOP_PORT, "127.0.0.1:5900"));

    if let Ok(vsock_ln) = VsockListener::bind(VsockAddr::new(VMADDR_CID_ANY, CONTROL_PORT)) {
        eprintln!("[control] listening on AF_VSOCK:{CONTROL_PORT}");
        while let Ok((stream, _)) = vsock_ln.accept().await {
            let (r, w) = tokio::io::split(stream);
            tokio::spawn(handle_control_stream(r, w));
        }
    } else {
        let sock_path = "/tmp/openmachine-agent.sock";
        let _ = fs::remove_file(sock_path);
        let unix_ln = UnixListener::bind(sock_path).expect("failed to bind fallback unix socket");
        eprintln!("[control] AF_VSOCK unavailable; listening on {sock_path}");
        while let Ok((stream, _)) = unix_ln.accept().await {
            let (r, w) = tokio::io::split(stream);
            tokio::spawn(handle_control_stream(r, w));
        }
    }
}
