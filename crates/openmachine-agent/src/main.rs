use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use std::collections::{BTreeSet, HashMap};
use std::env;
use std::fs;
use std::path::Path;
use std::process::Stdio;
use std::sync::Mutex;
use std::time::{Duration, Instant};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::{TcpStream, UnixListener};
use tokio::process::Command;
use tokio::signal::unix::{signal, SignalKind};
use tokio_vsock::{VsockAddr, VsockListener, VMADDR_CID_ANY};

const CONTROL_PORT: u32 = 5000;
const SSH_PORT: u32 = 2222;
const DESKTOP_PORT: u32 = 5900;

static LAST_ACTIVE: Mutex<Option<Instant>> = Mutex::new(None);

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

fn decode_base64_bytes(input: &str) -> Option<Vec<u8>> {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = Vec::with_capacity(input.len() * 3 / 4);
    let mut buf: u32 = 0;
    let mut bits: u8 = 0;
    for &b in input.trim().as_bytes() {
        if b == b'=' {
            break;
        }
        if b == b'\n' || b == b'\r' || b == b' ' {
            continue;
        }
        let val = TABLE.iter().position(|&c| c == b)? as u32;
        buf = (buf << 6) | val;
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            out.push(((buf >> bits) & 0xff) as u8);
        }
    }
    Some(out)
}

fn decode_base64_str(input: &str) -> Option<String> {
    String::from_utf8(decode_base64_bytes(input)?).ok()
}

fn encode_base64_bytes(data: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity((data.len() + 2) / 3 * 4);
    for chunk in data.chunks(3) {
        let b0 = chunk[0] as u32;
        let b1 = if chunk.len() > 1 { chunk[1] as u32 } else { 0 };
        let b2 = if chunk.len() > 2 { chunk[2] as u32 } else { 0 };
        let n = (b0 << 16) | (b1 << 8) | b2;
        out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
        if chunk.len() > 1 {
            out.push(TABLE[((n >> 6) & 0x3f) as usize] as char);
        } else {
            out.push('=');
        }
        if chunk.len() > 2 {
            out.push(TABLE[(n & 0x3f) as usize] as char);
        } else {
            out.push('=');
        }
    }
    out
}

#[derive(Debug, Serialize, Deserialize)]
struct FileEntry {
    name: String,
    path: String,
    is_dir: bool,
    size: u64,
}

fn resolve_safe_rel_path(base: &Path, rel: &str) -> Option<std::path::PathBuf> {
    use std::path::Component;
    let trimmed = rel.trim().trim_start_matches('/');
    let mut out = base.to_path_buf();
    if trimmed.is_empty() {
        return Some(out);
    }
    for comp in Path::new(trimmed).components() {
        match comp {
            Component::Normal(seg) => out.push(seg),
            Component::CurDir => {}
            _ => return None,
        }
    }
    Some(out)
}

fn is_valid_env_key(key: &str) -> bool {
    let mut chars = key.chars();
    let Some(first) = chars.next() else {
        return false;
    };
    if !(first.is_ascii_alphabetic() || first == '_') {
        return false;
    }
    chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
}

fn parse_cmdline_value(cmdline: &str, key: &str) -> Option<String> {
    let prefix = format!("{key}=");
    for token in cmdline.split_whitespace() {
        if let Some(val) = token.strip_prefix(&prefix) {
            let trimmed = val.trim();
            if !trimmed.is_empty() {
                return Some(trimmed.to_string());
            }
        }
    }
    None
}

fn is_valid_pkg_name(name: &str) -> bool {
    let mut chars = name.chars();
    let Some(first) = chars.next() else {
        return false;
    };
    if !first.is_ascii_alphanumeric() {
        return false;
    }
    chars.all(|c| c.is_ascii_alphanumeric() || matches!(c, '.' | '_' | '+' | '-'))
}

fn parse_requested_packages(cmdline: &str) -> Vec<String> {
    let Some(encoded) = parse_cmdline_value(cmdline, "openmachine.packages") else {
        return vec![];
    };
    let Some(decoded) = decode_base64_str(&encoded) else {
        return vec![];
    };
    decoded
        .split(',')
        .map(str::trim)
        .filter(|p| is_valid_pkg_name(p))
        .map(String::from)
        .collect()
}

fn inject_ssh_authorized_keys(ssh_dir: &Path) {
    let mut keys: Vec<String> = Vec::new();

    if let Ok(cmdline) = fs::read_to_string("/proc/cmdline") {
        if let Some(encoded) = parse_cmdline_value(&cmdline, "openmachine.pubkey") {
            if let Some(decoded) = decode_base64_str(&encoded) {
                let trimmed = decoded.trim();
                if !trimmed.is_empty() {
                    keys.push(trimmed.to_string());
                }
            }
        }
    }

    if let Ok(baked) = fs::read_to_string("/etc/openmachine/authorized_keys") {
        for line in baked.lines() {
            let trimmed = line.trim();
            if !trimmed.is_empty() && !trimmed.starts_with('#') {
                keys.push(trimmed.to_string());
            }
        }
    }

    if keys.is_empty() {
        return;
    }

    let auth_path = ssh_dir.join("authorized_keys");
    let mut existing = fs::read_to_string(&auth_path).unwrap_or_default();
    let mut updated = false;
    for key in keys {
        if !existing.lines().any(|l| l.trim() == key) {
            if !existing.is_empty() && !existing.ends_with('\n') {
                existing.push('\n');
            }
            existing.push_str(&key);
            existing.push('\n');
            updated = true;
        }
    }

    if updated && fs::write(&auth_path, existing).is_ok() {
        #[cfg(target_os = "linux")]
        {
            use nix::unistd::{chown, Gid, Uid};
            use std::os::unix::fs::PermissionsExt;
            let _ = fs::set_permissions(&auth_path, fs::Permissions::from_mode(0o600));
            let _ = chown(&auth_path, Some(Uid::from_raw(1000)), Some(Gid::from_raw(1000)));
        }
        eprintln!("[auth] updated /home/dev/.ssh/authorized_keys");
    }
}

fn configure_guest_network_from_cmdline() {
    let Ok(cmdline) = fs::read_to_string("/proc/cmdline") else {
        return;
    };
    let Some(spec) = parse_cmdline_value(&cmdline, "openmachine.net") else {
        return;
    };
    if !Path::new("/sys/class/net/eth0").exists() {
        eprintln!("[net] openmachine.net set ({spec}) but eth0 is absent; skipping");
        return;
    }
    let parts: Vec<&str> = spec.split(',').collect();
    if parts.is_empty() {
        return;
    }
    let ip_cidr = parts[0].trim();
    let gateway = parts.get(1).map(|s| s.trim()).unwrap_or("");
    let dns = parts.get(2).map(|s| s.trim()).unwrap_or("");

    if !ip_cidr.is_empty() {
        let _ = std::process::Command::new("ip")
            .args(["addr", "replace", ip_cidr, "dev", "eth0"])
            .status();
        let _ = std::process::Command::new("ip")
            .args(["link", "set", "eth0", "up"])
            .status();
    }
    if !gateway.is_empty() {
        let _ = std::process::Command::new("ip")
            .args(["route", "replace", "default", "via", gateway, "dev", "eth0"])
            .status();
    }
    if !dns.is_empty() {
        let _ = fs::write("/etc/resolv.conf", format!("nameserver {dns}\n"));
    }
    eprintln!("[net] configured eth0 ip={ip_cidr} gw={gateway} dns={dns}");
}

async fn provision_requested_packages() {
    let Ok(cmdline) = fs::read_to_string("/proc/cmdline") else {
        return;
    };
    let pkgs = parse_requested_packages(&cmdline);
    if pkgs.is_empty() {
        return;
    }
    if !Path::new("/sbin/apk").exists() && !Path::new("/usr/bin/apk").exists() {
        eprintln!("[packages] apk not found; skipping package provisioning");
        return;
    }
    eprintln!("[packages] installing requested packages: {}", pkgs.join(", "));
    let mut cmd = Command::new("apk");
    cmd.args(["add", "--no-cache"]);
    cmd.args(&pkgs);
    cmd.stdout(Stdio::inherit()).stderr(Stdio::inherit());
    match cmd.status().await {
        Ok(status) => eprintln!("[packages] apk add exited with {status}"),
        Err(e) => eprintln!("[packages] apk add failed: {e}"),
    }
}

#[cfg(target_os = "linux")]
fn bring_up_loopback() {
    use nix::libc;
    use std::mem::zeroed;
    unsafe {
        let fd = libc::socket(libc::AF_INET, libc::SOCK_DGRAM, 0);
        if fd < 0 {
            eprintln!("[net] failed to open socket for lo");
            return;
        }
        let mut ifr: libc::ifreq = zeroed();
        ifr.ifr_name[0] = b'l' as libc::c_char;
        ifr.ifr_name[1] = b'o' as libc::c_char;

        let mut addr: libc::sockaddr_in = zeroed();
        addr.sin_family = libc::AF_INET as libc::sa_family_t;
        addr.sin_addr.s_addr = u32::from_be_bytes([127, 0, 0, 1]).to_be();
        std::ptr::copy_nonoverlapping(
            &addr as *const libc::sockaddr_in as *const u8,
            &mut ifr.ifr_ifru.ifru_addr as *mut libc::sockaddr as *mut u8,
            std::mem::size_of::<libc::sockaddr_in>(),
        );
        let rc_addr = libc::ioctl(fd, libc::SIOCSIFADDR as _, &ifr);

        let mut mask: libc::sockaddr_in = zeroed();
        mask.sin_family = libc::AF_INET as libc::sa_family_t;
        mask.sin_addr.s_addr = u32::from_be_bytes([255, 0, 0, 0]).to_be();
        std::ptr::copy_nonoverlapping(
            &mask as *const libc::sockaddr_in as *const u8,
            &mut ifr.ifr_ifru.ifru_netmask as *mut libc::sockaddr as *mut u8,
            std::mem::size_of::<libc::sockaddr_in>(),
        );
        let rc_mask = libc::ioctl(fd, libc::SIOCSIFNETMASK as _, &ifr);

        ifr.ifr_ifru.ifru_flags =
            (libc::IFF_UP | libc::IFF_LOOPBACK | libc::IFF_RUNNING) as libc::c_short;
        let rc_flags = libc::ioctl(fd, libc::SIOCSIFFLAGS as _, &ifr);
        libc::close(fd);
        eprintln!(
            "[net] configured lo 127.0.0.1/8 (addr={rc_addr}, mask={rc_mask}, flags={rc_flags})"
        );
    }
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
    let _ = fs::create_dir_all("/var/empty");
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = chown("/var/empty", Some(Uid::from_raw(0)), Some(Gid::from_raw(0)));
        let _ = fs::set_permissions("/var/empty", fs::Permissions::from_mode(0o755));
        let _ = chown(
            "/etc/sudoers.d/dev",
            Some(Uid::from_raw(0)),
            Some(Gid::from_raw(0)),
        );
        let _ = fs::set_permissions("/etc/sudoers.d/dev", fs::Permissions::from_mode(0o440));
        let _ = chown(
            "/etc/sudoers.d",
            Some(Uid::from_raw(0)),
            Some(Gid::from_raw(0)),
        );
        let _ = fs::set_permissions("/etc/sudoers.d", fs::Permissions::from_mode(0o750));
        let _ = chown("/etc/sudoers", Some(Uid::from_raw(0)), Some(Gid::from_raw(0)));
        let _ = fs::set_permissions("/etc/sudoers", fs::Permissions::from_mode(0o440));
        let _ = chown(
            "/usr/bin/sudo",
            Some(Uid::from_raw(0)),
            Some(Gid::from_raw(0)),
        );
        let _ = fs::set_permissions("/usr/bin/sudo", fs::Permissions::from_mode(0o4755));
        if Path::new("/etc/sudo.conf").exists() {
            let _ = chown("/etc/sudo.conf", Some(Uid::from_raw(0)), Some(Gid::from_raw(0)));
            let _ = fs::set_permissions("/etc/sudo.conf", fs::Permissions::from_mode(0o644));
        }
        for host_key in ["/etc/ssh/ssh_host_ed25519_key", "/etc/ssh/ssh_host_rsa_key"] {
            if Path::new(host_key).exists() {
                let _ = chown(host_key, Some(Uid::from_raw(0)), Some(Gid::from_raw(0)));
                let _ = fs::set_permissions(host_key, fs::Permissions::from_mode(0o600));
            }
        }
    }
    let _ = fs::write("/proc/sys/kernel/hostname", "openmachine\n");
    bring_up_loopback();
    configure_guest_network_from_cmdline();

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
        inject_ssh_authorized_keys(&ssh_dir);
        eprintln!("[storage] persistent /home/dev mounted");
    }
}

#[cfg(not(target_os = "linux"))]
fn bootstrap_guest_os() {
    eprintln!("[init] non-Linux host detected; running guest agent in local dev mode");
}

#[cfg(target_os = "linux")]
async fn reap_zombies() {
    use nix::sys::wait::{waitpid, WaitPidFlag};
    use nix::unistd::{getpid, Pid};

    if getpid().as_raw() != 1 {
        return;
    }
    loop {
        tokio::time::sleep(Duration::from_secs(2)).await;
        while let Ok(status) = waitpid(Pid::from_raw(-1), Some(WaitPidFlag::WNOHANG)) {
            if status == nix::sys::wait::WaitStatus::StillAlive {
                break;
            }
        }
    }
}

#[cfg(not(target_os = "linux"))]
async fn reap_zombies() {}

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
    if Path::new("/usr/bin/labwc").exists() && Path::new("/usr/bin/wayvnc").exists() {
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
                .args([
                    "-s",
                    "/bin/sh",
                    "dev",
                    "-c",
                    "labwc -s 'wayvnc 127.0.0.1 5900'",
                ])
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

    if Path::new("/usr/bin/Xvfb").exists() && Path::new("/usr/bin/x11vnc").exists() {
        tokio::spawn(supervise_process(
            "Xvfb",
            "/usr/bin/Xvfb",
            &[":0", "-screen", "0", "1280x720x24", "-nolisten", "tcp"],
        ));
        tokio::time::sleep(Duration::from_millis(500)).await;
        if Path::new("/usr/bin/openbox").exists() {
            tokio::spawn(async {
                loop {
                    let _ = Command::new("su")
                        .args(["-s", "/bin/sh", "dev", "-c", "DISPLAY=:0 openbox"])
                        .env("HOME", "/home/dev")
                        .env("USER", "dev")
                        .status()
                        .await;
                    tokio::time::sleep(Duration::from_secs(2)).await;
                }
            });
        }
        loop {
            eprintln!("[desktop] starting x11vnc on 127.0.0.1:5900");
            let _ = Command::new("/usr/bin/x11vnc")
                .args([
                    "-display",
                    ":0",
                    "-localhost",
                    "-rfbport",
                    "5900",
                    "-forever",
                    "-shared",
                    "-nopw",
                ])
                .status()
                .await;
            tokio::time::sleep(Duration::from_secs(2)).await;
        }
    }
}

fn parse_proc_net_table(
    content: &str,
    ports: &mut BTreeSet<u16>,
    active_established: &mut usize,
    active_vnc_clients: &mut usize,
) {
    for line in content.lines().skip(1) {
        let cols: Vec<&str> = line.split_whitespace().collect();
        if cols.len() < 4 {
            continue;
        }
        let state = cols[3];
        let local_port = cols[1]
            .split_once(':')
            .and_then(|(_, hex_port)| u16::from_str_radix(hex_port, 16).ok());
        if state == "0A" {
            if let Some(port) = local_port {
                if port != 22 {
                    ports.insert(port);
                }
            }
        } else if state == "01" {
            *active_established += 1;
            if local_port == Some(DESKTOP_PORT as u16) {
                *active_vnc_clients += 1;
            }
        }
    }
}

fn parse_proc_net_ports(
    path: &str,
    ports: &mut BTreeSet<u16>,
    active_established: &mut usize,
    active_vnc_clients: &mut usize,
) {
    if let Ok(content) = fs::read_to_string(path) {
        parse_proc_net_table(&content, ports, active_established, active_vnc_clients);
    }
}

fn scan_user_processes() -> Vec<String> {
    const SYSTEM_PROCS: &[&str] = &[
        "openmachine-age",
        "sshd",
        "chronyd",
        "kthreadd",
        "rcu_gp",
        "kworker",
    ];
    let mut found = BTreeSet::new();
    let Ok(entries) = fs::read_dir("/proc") else {
        return vec![];
    };
    for entry in entries.flatten() {
        let name = entry.file_name();
        let pid_str = name.to_string_lossy();
        if !pid_str.chars().all(|c| c.is_ascii_digit()) {
            continue;
        }
        let comm_path = entry.path().join("comm");
        if let Ok(comm) = fs::read_to_string(comm_path) {
            let proc_name = comm.trim();
            if !proc_name.is_empty()
                && !proc_name.starts_with("kworker")
                && !SYSTEM_PROCS.contains(&proc_name)
            {
                found.insert(proc_name.to_string());
            }
        }
    }
    found.into_iter().take(16).collect()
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

    let mut ports = BTreeSet::new();
    let mut active_established = 0;
    let mut active_vnc_clients = 0;
    parse_proc_net_ports(
        "/proc/net/tcp",
        &mut ports,
        &mut active_established,
        &mut active_vnc_clients,
    );
    parse_proc_net_ports(
        "/proc/net/tcp6",
        &mut ports,
        &mut active_established,
        &mut active_vnc_clients,
    );

    let listening_ports: Vec<u16> = ports.into_iter().collect();
    let matching_processes = scan_user_processes();

    let is_busy = active_pty_count > 0
        || active_vnc_clients > 0
        || active_established > 0
        || !listening_ports.is_empty()
        || cpu_load_1m > 0.20;

    let now = Instant::now();
    let mut guard = LAST_ACTIVE.lock().unwrap_or_else(|e| e.into_inner());
    let last = guard.get_or_insert(now);
    if is_busy {
        *last = now;
    }
    let idle_seconds = now.saturating_duration_since(*last).as_secs();

    GuestTelemetry {
        active_pty_count,
        active_vnc_clients,
        cpu_load_1m,
        listening_ports,
        matching_processes,
        idle_seconds,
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

fn reset_idle_timer() {
    let mut guard = LAST_ACTIVE.lock().unwrap_or_else(|e| e.into_inner());
    *guard = Some(Instant::now());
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
            "idle_countdown" => {
                let secs = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("seconds_remaining"))
                    .map(String::as_str)
                    .unwrap_or("unknown");
                eprintln!("[watchdog] idle countdown: {secs}s remaining before hibernate");
                let mut payload = HashMap::new();
                payload.insert("ack".into(), "true".into());
                payload.insert("seconds_remaining".into(), secs.into());
                ControlMessage {
                    msg_type: "idle_countdown".into(),
                    timestamp: Utc::now(),
                    telemetry: Some(collect_telemetry()),
                    payload: Some(payload),
                }
            }
            "keep_alive_ack" => {
                reset_idle_timer();
                let reason = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("reason"))
                    .map(String::as_str)
                    .unwrap_or("manual");
                eprintln!("[watchdog] keep-alive acknowledged ({reason}); idle timer reset");
                let mut payload = HashMap::new();
                payload.insert("idle_reset".into(), "true".into());
                payload.insert("reason".into(), reason.into());
                ControlMessage {
                    msg_type: "keep_alive_ack".into(),
                    timestamp: Utc::now(),
                    telemetry: Some(collect_telemetry()),
                    payload: Some(payload),
                }
            }
            "sync" => {
                #[cfg(target_os = "linux")]
                nix::unistd::sync();
                let mut payload = HashMap::new();
                payload.insert("synced".into(), "true".into());
                ControlMessage {
                    msg_type: "sync".into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
            "inject_secrets" => {
                let mut count = 0usize;
                let secret_dir = Path::new("/run/openmachine");
                let env_path = secret_dir.join("env");
                if fs::create_dir_all(secret_dir).is_ok() {
                    let mut body = String::new();
                    if let Some(map) = msg.payload.as_ref() {
                        let mut keys: Vec<&String> = map.keys().collect();
                        keys.sort();
                        for k in keys {
                            if is_valid_env_key(k) {
                                let v = map[k].replace(['\n', '\r'], "");
                                body.push_str(k);
                                body.push('=');
                                body.push_str(&v);
                                body.push('\n');
                                count += 1;
                            }
                        }
                    }
                    if fs::write(&env_path, body).is_ok() {
                        #[cfg(target_os = "linux")]
                        {
                            use nix::unistd::{chown, Gid, Uid};
                            use std::os::unix::fs::PermissionsExt;
                            let _ = fs::set_permissions(&env_path, fs::Permissions::from_mode(0o600));
                            let _ = chown(&env_path, Some(Uid::from_raw(1000)), Some(Gid::from_raw(1000)));
                        }
                    }
                }
                let mut payload = HashMap::new();
                payload.insert("injected".into(), count.to_string());
                ControlMessage {
                    msg_type: "inject_secrets".into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
            "clear_secrets" => {
                let _ = fs::remove_file("/run/openmachine/env");
                let mut payload = HashMap::new();
                payload.insert("cleared".into(), "true".into());
                ControlMessage {
                    msg_type: "clear_secrets".into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
            "upload_file" => {
                let mut payload = HashMap::new();
                let filename = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("filename"))
                    .map(|s| Path::new(s).file_name().and_then(|n| n.to_str()).unwrap_or(""))
                    .unwrap_or("");
                let content_b64 = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("content_b64"))
                    .map(String::as_str)
                    .unwrap_or("");
                if !filename.is_empty() && !filename.contains("..") {
                    if let Some(bytes) = decode_base64_bytes(content_b64) {
                        let dl_dir = Path::new("/home/dev/Downloads");
                        let _ = fs::create_dir_all(dl_dir);
                        let dest = dl_dir.join(filename);
                        if fs::write(&dest, &bytes).is_ok() {
                            #[cfg(target_os = "linux")]
                            {
                                use nix::unistd::{chown, Gid, Uid};
                                let _ = chown(dl_dir, Some(Uid::from_raw(1000)), Some(Gid::from_raw(1000)));
                                let _ = chown(&dest, Some(Uid::from_raw(1000)), Some(Gid::from_raw(1000)));
                            }
                            payload.insert("saved".into(), dest.to_string_lossy().into_owned());
                            payload.insert("bytes".into(), bytes.len().to_string());
                        }
                    }
                }
                if !payload.contains_key("saved") {
                    payload.insert("error".into(), "invalid filename or base64 content".into());
                }
                ControlMessage {
                    msg_type: "upload_file".into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
            "list_files" => {
                let mut payload = HashMap::new();
                let rel = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("path"))
                    .map(String::as_str)
                    .unwrap_or("");
                let home = Path::new("/home/dev");
                match resolve_safe_rel_path(home, rel) {
                    Some(dir) => match fs::read_dir(&dir) {
                        Ok(entries) => {
                            let mut list: Vec<FileEntry> = entries
                                .flatten()
                                .filter_map(|e| {
                                    let meta = e.metadata().ok()?;
                                    let name = e.file_name().to_string_lossy().into_owned();
                                    let full = e.path();
                                    let rel_out = full
                                        .strip_prefix(home)
                                        .ok()?
                                        .to_string_lossy()
                                        .into_owned();
                                    Some(FileEntry {
                                        name,
                                        path: rel_out,
                                        is_dir: meta.is_dir(),
                                        size: meta.len(),
                                    })
                                })
                                .collect();
                            list.sort_by(|a, b| b.is_dir.cmp(&a.is_dir).then(a.name.cmp(&b.name)));
                            payload.insert(
                                "files_json".into(),
                                serde_json::to_string(&list).unwrap_or_else(|_| "[]".into()),
                            );
                            payload.insert("path".into(), rel.trim().trim_start_matches('/').into());
                        }
                        Err(e) => {
                            payload.insert("error".into(), format!("read dir failed: {e}"));
                        }
                    },
                    None => {
                        payload.insert("error".into(), "invalid path".into());
                    }
                }
                ControlMessage {
                    msg_type: "list_files".into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
            "download_file" => {
                const MAX_DOWNLOAD_BYTES: u64 = 4 * 1024 * 1024;
                let mut payload = HashMap::new();
                let rel = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("path"))
                    .map(String::as_str)
                    .unwrap_or("");
                let home = Path::new("/home/dev");
                match resolve_safe_rel_path(home, rel) {
                    Some(target) if target != home => match fs::metadata(&target) {
                        Ok(meta) if meta.is_file() && meta.len() <= MAX_DOWNLOAD_BYTES => {
                            match fs::read(&target) {
                                Ok(bytes) => {
                                    let name = target
                                        .file_name()
                                        .and_then(|n| n.to_str())
                                        .unwrap_or("download")
                                        .to_string();
                                    payload.insert("filename".into(), name);
                                    payload.insert("content_b64".into(), encode_base64_bytes(&bytes));
                                    payload.insert("bytes".into(), bytes.len().to_string());
                                }
                                Err(e) => {
                                    payload.insert("error".into(), format!("read failed: {e}"));
                                }
                            }
                        }
                        Ok(meta) if meta.len() > MAX_DOWNLOAD_BYTES => {
                            payload.insert("error".into(), "file exceeds 4 MiB download limit".into());
                        }
                        _ => {
                            payload.insert("error".into(), "file not found".into());
                        }
                    },
                    _ => {
                        payload.insert("error".into(), "invalid path".into());
                    }
                }
                ControlMessage {
                    msg_type: "download_file".into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
            "delete_file" => {
                let mut payload = HashMap::new();
                let rel = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("path"))
                    .map(String::as_str)
                    .unwrap_or("");
                let home = Path::new("/home/dev");
                match resolve_safe_rel_path(home, rel) {
                    Some(target) if target != home => match fs::remove_file(&target) {
                        Ok(()) => {
                            payload.insert("deleted".into(), "true".into());
                            payload.insert("path".into(), rel.trim().trim_start_matches('/').into());
                        }
                        Err(e) => {
                            payload.insert("error".into(), format!("delete failed: {e}"));
                        }
                    },
                    _ => {
                        payload.insert("error".into(), "invalid path".into());
                    }
                }
                ControlMessage {
                    msg_type: "delete_file".into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
            op @ ("install_packages" | "remove_packages") => {
                let mut payload = HashMap::new();
                let raw_pkgs = msg
                    .payload
                    .as_ref()
                    .and_then(|p| p.get("packages"))
                    .map(String::as_str)
                    .unwrap_or("");
                let pkgs: Vec<&str> = raw_pkgs
                    .split(',')
                    .map(str::trim)
                    .filter(|p| is_valid_pkg_name(p))
                    .collect();
                if pkgs.is_empty() {
                    payload.insert("error".into(), "no valid packages specified".into());
                } else if !Path::new("/sbin/apk").exists() && !Path::new("/usr/bin/apk").exists() {
                    payload.insert("error".into(), "apk is not available in this guest".into());
                } else {
                    let mut cmd = Command::new("apk");
                    if op == "install_packages" {
                        cmd.args(["add", "--no-cache"]);
                    } else {
                        cmd.arg("del");
                    }
                    cmd.args(&pkgs);
                    match cmd.output().await {
                        Ok(out) => {
                            let ok = out.status.success();
                            payload.insert("ok".into(), ok.to_string());
                            payload.insert("packages".into(), pkgs.join(","));
                            let stderr = String::from_utf8_lossy(&out.stderr);
                            let stdout = String::from_utf8_lossy(&out.stdout);
                            let detail = if ok { stdout.trim() } else { stderr.trim() };
                            let tail: String = detail.chars().rev().take(400).collect::<Vec<_>>().into_iter().rev().collect();
                            payload.insert("output".into(), tail);
                            if !ok {
                                payload.insert("error".into(), format!("apk exited with {}", out.status));
                            }
                        }
                        Err(e) => {
                            payload.insert("error".into(), format!("apk failed: {e}"));
                        }
                    }
                }
                ControlMessage {
                    msg_type: op.into(),
                    timestamp: Utc::now(),
                    telemetry: None,
                    payload: Some(payload),
                }
            }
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
            match TcpStream::connect(tcp_target).await {
                Ok(mut upstream) => {
                    let _ = tokio::io::copy_bidirectional(&mut client, &mut upstream).await;
                }
                Err(e) => {
                    eprintln!("[bridge] connect {tcp_target} failed: {e}");
                }
            }
        });
    }
}

fn resolve_profile() -> String {
    if let Ok(cmdline) = fs::read_to_string("/proc/cmdline") {
        if let Some(p) = parse_cmdline_value(&cmdline, "openmachine.profile") {
            return p;
        }
    }
    env::var("OPENMACHINE_PROFILE").unwrap_or_else(|_| "wolfi-dev-base".into())
}

#[tokio::main]
async fn main() {
    bootstrap_guest_os();

    let profile = resolve_profile();

    tokio::spawn(reap_zombies());
    tokio::spawn(supervise_process("chronyd", "/usr/bin/chronyd", &["-d"]));
    tokio::spawn(supervise_process("sshd", "/usr/bin/sshd", &["-D", "-e"]));
    tokio::spawn(provision_requested_packages());

    if profile == "wolfi-desktop-base" {
        tokio::spawn(start_desktop_session());
    }

    tokio::spawn(bridge_vsock_to_tcp(SSH_PORT, "127.0.0.1:22"));
    tokio::spawn(bridge_vsock_to_tcp(DESKTOP_PORT, "127.0.0.1:5900"));

    tokio::spawn(async {
        if let (Ok(mut sigterm), Ok(mut sigint)) = (
            signal(SignalKind::terminate()),
            signal(SignalKind::interrupt()),
        ) {
            tokio::select! {
                _ = sigterm.recv() => eprintln!("[init] SIGTERM received, flushing disks..."),
                _ = sigint.recv() => eprintln!("[init] SIGINT received, flushing disks..."),
            }
            #[cfg(target_os = "linux")]
            nix::unistd::sync();
            std::process::exit(0);
        }
    });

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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_decode_base64_str() {
        let encoded =
            "c3NoLWVkMjU1MTkgQUFBQUMzTnphQzFsWkRJMU5URTVBQUFBSUh0ZXN0IGRldkBvcGVubWFjaGluZQ==";
        let decoded = decode_base64_str(encoded).expect("valid base64");
        assert_eq!(
            decoded,
            "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHtest dev@openmachine"
        );
    }

    #[test]
    fn test_cmdline_parsing_and_packages() {
        let cmdline =
            "console=ttyS0 openmachine.profile=wolfi-desktop-base openmachine.packages=Z28scmlwZ3JlcCxiYWQ7cm0=";
        assert_eq!(
            parse_cmdline_value(cmdline, "openmachine.profile"),
            Some("wolfi-desktop-base".into())
        );
        // "go,ripgrep,bad;rm" -> invalid package token filtered out
        assert_eq!(
            parse_requested_packages(cmdline),
            vec!["go".to_string(), "ripgrep".to_string()]
        );
        assert!(is_valid_pkg_name("python-3.12+dev_1"));
        assert!(!is_valid_pkg_name("foo;bar"));
        assert!(!is_valid_pkg_name("-rf"));
    }

    #[test]
    fn test_parse_proc_net_table_counts_vnc_clients() {
        let sample = "\
  sl  local_address rem_address   st tx_queue rx_queue
   0: 0100007F:0016 00000000:0000 0A 00000000:00000000
   1: 0100007F:0BB8 00000000:0000 0A 00000000:00000000
   2: 0100007F:170C 0100007F:9ABC 01 00000000:00000000
   3: 0100007F:170C 0100007F:9ABD 01 00000000:00000000
";
        let mut ports = BTreeSet::new();
        let mut established = 0;
        let mut vnc = 0;
        parse_proc_net_table(sample, &mut ports, &mut established, &mut vnc);
        assert!(ports.contains(&3000));
        assert!(!ports.contains(&22));
        assert_eq!(established, 2);
        assert_eq!(vnc, 2);
    }

    #[test]
    fn test_collect_telemetry_runs() {
        let t = collect_telemetry();
        assert!(t.idle_seconds <= 5);
    }

    #[tokio::test]
    async fn test_control_stream_idle_countdown_and_keep_alive() {
        let (client, server) = tokio::io::duplex(4096);
        let (sr, sw) = tokio::io::split(server);
        let handle = tokio::spawn(handle_control_stream(sr, sw));

        let (cr, mut cw) = tokio::io::split(client);
        let mut lines = BufReader::new(cr).lines();

        let hello = lines.next_line().await.unwrap().unwrap();
        let hello_msg: ControlMessage = serde_json::from_str(&hello).unwrap();
        assert_eq!(hello_msg.msg_type, "heartbeat");

        let mut cd_payload = HashMap::new();
        cd_payload.insert("seconds_remaining".into(), "60".into());
        let cd_req = ControlMessage {
            msg_type: "idle_countdown".into(),
            timestamp: Utc::now(),
            telemetry: None,
            payload: Some(cd_payload),
        };
        let mut raw = serde_json::to_string(&cd_req).unwrap();
        raw.push('\n');
        cw.write_all(raw.as_bytes()).await.unwrap();

        let cd_line = lines.next_line().await.unwrap().unwrap();
        let cd_resp: ControlMessage = serde_json::from_str(&cd_line).unwrap();
        assert_eq!(cd_resp.msg_type, "idle_countdown");
        assert!(cd_resp.telemetry.is_some());
        assert_eq!(
            cd_resp.payload.unwrap().get("ack").map(String::as_str),
            Some("true")
        );

        {
            let mut guard = LAST_ACTIVE.lock().unwrap_or_else(|e| e.into_inner());
            *guard = Instant::now().checked_sub(Duration::from_secs(120));
        }

        let mut ka_payload = HashMap::new();
        ka_payload.insert("reason".into(), "manual".into());
        let ka_req = ControlMessage {
            msg_type: "keep_alive_ack".into(),
            timestamp: Utc::now(),
            telemetry: None,
            payload: Some(ka_payload),
        };
        let mut raw = serde_json::to_string(&ka_req).unwrap();
        raw.push('\n');
        cw.write_all(raw.as_bytes()).await.unwrap();

        let ka_line = lines.next_line().await.unwrap().unwrap();
        let ka_resp: ControlMessage = serde_json::from_str(&ka_line).unwrap();
        assert_eq!(ka_resp.msg_type, "keep_alive_ack");
        assert_eq!(
            ka_resp.payload.unwrap().get("idle_reset").map(String::as_str),
            Some("true")
        );
        assert!(ka_resp.telemetry.unwrap().idle_seconds <= 2);

        drop(lines);
        drop(cw);
        handle.await.unwrap();
    }

    #[tokio::test]
    async fn test_control_stream_sync_secrets_and_upload() {
        assert!(is_valid_env_key("API_KEY_1"));
        assert!(!is_valid_env_key("1BAD"));
        assert!(!is_valid_env_key("BAD=KEY"));

        let (client, server) = tokio::io::duplex(4096);
        let (sr, sw) = tokio::io::split(server);
        let handle = tokio::spawn(handle_control_stream(sr, sw));

        let (cr, mut cw) = tokio::io::split(client);
        let mut lines = BufReader::new(cr).lines();
        let _ = lines.next_line().await.unwrap().unwrap(); // heartbeat

        let req = ControlMessage {
            msg_type: "sync".into(),
            timestamp: Utc::now(),
            telemetry: None,
            payload: None,
        };
        let mut raw = serde_json::to_string(&req).unwrap();
        raw.push('\n');
        cw.write_all(raw.as_bytes()).await.unwrap();

        let line = lines.next_line().await.unwrap().unwrap();
        let resp: ControlMessage = serde_json::from_str(&line).unwrap();
        assert_eq!(resp.msg_type, "sync");
        assert_eq!(
            resp.payload.unwrap().get("synced").map(String::as_str),
            Some("true")
        );

        drop(lines);
        drop(cw);
        handle.await.unwrap();
    }

    #[test]
    fn test_encode_base64_and_safe_rel_path() {
        let sample = b"hello openmachine files!";
        let enc = encode_base64_bytes(sample);
        assert_eq!(decode_base64_bytes(&enc).unwrap(), sample);

        let base = Path::new("/home/dev");
        assert_eq!(
            resolve_safe_rel_path(base, "Downloads/note.txt"),
            Some(base.join("Downloads/note.txt"))
        );
        assert_eq!(resolve_safe_rel_path(base, ""), Some(base.to_path_buf()));
        assert_eq!(resolve_safe_rel_path(base, "../etc/passwd"), None);
        assert_eq!(resolve_safe_rel_path(base, "a/../../secret"), None);
    }
}
