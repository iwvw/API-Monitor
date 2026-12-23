//! Agent 进程自检看门狗。
//!
//! 连接级重连只能处理「网络/长连接卡死」，但整个 tokio 运行时如果真的
//! 卡死（例如某个阻塞操作占满了所有工作线程），连接循环本身也不会再跑。
//! 这里用一个独立的 OS 线程监视 tokio 心跳任务：心跳超过阈值没更新就
//! 主动退出进程，让外部服务管理器（Linux systemd / macOS launchd /
//! Windows 启动脚本）把 Agent 重新拉起来。
//!
//! Linux 下同时向 systemd 发送 `WATCHDOG=1`；unit 里的 `WatchdogSec=90`
//! 会在进程连看门狗线程都卡住时兜底拉起。未运行在 systemd 下时
//! `NOTIFY_SOCKET` 不存在，发送是安全的空操作。

use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

const HEARTBEAT_INTERVAL: Duration = Duration::from_secs(2);
const CHECK_INTERVAL: Duration = Duration::from_secs(5);
/// 60 秒无心跳才判定卡死：高于服务端 180 秒离线阈值的一半左右，
/// 也给 Docker/文件等偶发慢操作留足余量，避免误杀健康进程。
const STALE_AFTER: Duration = Duration::from_secs(60);
const WATCHDOG_NOTIFY_INTERVAL: Duration = Duration::from_secs(10);

/// 启动进程级自检看门狗。必须在 tokio 运行时内调用（会 spawn 心跳任务）。
pub fn start() {
    let started = Instant::now();
    let last_heartbeat_ms = Arc::new(AtomicU64::new(0));

    let ticker_state = last_heartbeat_ms.clone();
    tokio::spawn(async move {
        let mut ticker = tokio::time::interval(HEARTBEAT_INTERVAL);
        ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        loop {
            ticker.tick().await;
            ticker_state.store(started.elapsed().as_millis() as u64, Ordering::Relaxed);
        }
    });

    let thread_state = last_heartbeat_ms;
    let _ = std::thread::Builder::new()
        .name("agent-self-watchdog".to_string())
        .spawn(move || run_watchdog_thread(started, thread_state));
}

fn run_watchdog_thread(started: Instant, last_heartbeat_ms: Arc<AtomicU64>) {
    let mut last_notify: Option<Instant> = None;
    loop {
        let sleep_started = Instant::now();
        std::thread::sleep(CHECK_INTERVAL);
        // 主机休眠/挂起后唤醒时，单调时钟可能一次性跳过很久；
        // 先给 tokio 心跳任务一个周期恢复，避免把系统挂起误判成进程卡死。
        if sleep_started.elapsed() > CHECK_INTERVAL + Duration::from_secs(30) {
            std::thread::sleep(HEARTBEAT_INTERVAL);
            last_notify = Some(Instant::now());
            continue;
        }
        let last_ms = last_heartbeat_ms.load(Ordering::Relaxed);
        let age = started
            .elapsed()
            .saturating_sub(Duration::from_millis(last_ms));
        if age >= STALE_AFTER {
            eprintln!(
                "[Agent] 自检看门狗：主循环已 {:.0} 秒无心跳，主动退出以触发服务重启",
                age.as_secs_f64()
            );
            std::process::exit(1);
        }
        if last_notify.map_or(true, |at| at.elapsed() >= WATCHDOG_NOTIFY_INTERVAL) {
            notify_systemd_watchdog();
            last_notify = Some(Instant::now());
        }
    }
}

#[cfg(target_os = "linux")]
fn notify_systemd_watchdog() {
    if let Ok(socket_path) = std::env::var("NOTIFY_SOCKET") {
        if !socket_path.is_empty() {
            let _ = send_systemd_notify(&socket_path, "WATCHDOG=1");
        }
    }
}

#[cfg(not(target_os = "linux"))]
fn notify_systemd_watchdog() {}

/// 向 systemd 的 `NOTIFY_SOCKET` 发送一条通知（支持文件路径与 `@` 抽象 socket）。
#[cfg(target_os = "linux")]
fn send_systemd_notify(socket_path: &str, message: &str) -> std::io::Result<()> {
    use std::io;
    use std::mem;
    use std::os::raw::c_char;

    if socket_path.is_empty() {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "empty NOTIFY_SOCKET",
        ));
    }
    let bytes = socket_path.as_bytes();
    let (path_bytes, abstract_ns) = match bytes.strip_prefix(b"@") {
        Some(rest) => (rest, true),
        None => (bytes, false),
    };
    // SAFETY: sockaddr_un 只用于读取 sun_path 长度，零初始化保证无未初始化字节。
    let probe: libc::sockaddr_un = unsafe { mem::zeroed() };
    let sun_path_len = probe.sun_path.len();
    // 抽象命名空间需要首字节 NUL；文件系统路径需要结尾 NUL。
    let needed = path_bytes.len() + 1;
    if needed > sun_path_len {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "NOTIFY_SOCKET path too long",
        ));
    }

    // SAFETY: 创建独立 AF_UNIX 数据报 socket，失败时直接返回系统错误。
    let fd = unsafe { libc::socket(libc::AF_UNIX, libc::SOCK_DGRAM | libc::SOCK_CLOEXEC, 0) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    let result = (|| -> std::io::Result<()> {
        // SAFETY: sockaddr_un 零初始化后只填写 family 与已校验长度的 sun_path。
        let mut addr: libc::sockaddr_un = unsafe { mem::zeroed() };
        addr.sun_family = libc::AF_UNIX as libc::sa_family_t;
        let offset = if abstract_ns {
            // 抽象命名空间：sun_path[0] 为 NUL，后面直接跟名字。
            addr.sun_path[0] = 0;
            1
        } else {
            0
        };
        for (idx, byte) in path_bytes.iter().enumerate() {
            addr.sun_path[offset + idx] = *byte as c_char;
        }
        let header_len = mem::size_of::<libc::sa_family_t>();
        let addr_len = if abstract_ns {
            header_len + 1 + path_bytes.len()
        } else {
            // 文件系统路径需要包含结尾 NUL。
            header_len + path_bytes.len() + 1
        } as libc::socklen_t;
        let payload = message.as_bytes();
        // SAFETY: fd 为有效 socket，payload 与 addr 在调用期间保持有效，长度已校验。
        let sent = unsafe {
            libc::sendto(
                fd,
                payload.as_ptr() as *const libc::c_void,
                payload.len(),
                libc::MSG_NOSIGNAL,
                &addr as *const libc::sockaddr_un as *const libc::sockaddr,
                addr_len,
            )
        };
        if sent < 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(())
    })();
    // SAFETY: fd 由上面 socket 创建且仅在此处关闭一次。
    unsafe {
        libc::close(fd);
    }
    result
}

#[cfg(all(test, target_os = "linux"))]
mod tests {
    use super::*;
    use std::os::unix::net::UnixDatagram;
    use std::time::{SystemTime, UNIX_EPOCH};

    #[test]
    fn sends_watchdog_notify_to_unix_datagram_socket() {
        let unique = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let path = std::env::temp_dir().join(format!(
            "api-monitor-agent-notify-{}-{}.sock",
            std::process::id(),
            unique
        ));
        let _ = std::fs::remove_file(&path);
        let listener = UnixDatagram::bind(&path).expect("bind notify socket");
        listener
            .set_read_timeout(Some(Duration::from_secs(2)))
            .expect("set timeout");

        send_systemd_notify(&path.to_string_lossy(), "WATCHDOG=1").expect("send notify");

        let mut buf = [0u8; 64];
        let len = listener.recv(&mut buf).expect("recv notify");
        assert_eq!(&buf[..len], b"WATCHDOG=1");
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn rejects_empty_notify_socket() {
        assert!(send_systemd_notify("", "WATCHDOG=1").is_err());
    }
}
