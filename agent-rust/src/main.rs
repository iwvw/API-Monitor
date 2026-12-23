mod config;
use std::fs;
use std::path::PathBuf;
use std::process::Command;
mod aiagent;
mod aiagent_lifecycle;
mod aiagent_projection;
mod cloudflared;
mod collector;
mod docker;
mod file_manager;
mod nat;
mod p2p;
mod protocol;
mod proxy_runtime;
// 订阅用户流量采集依赖 Linux 的 sing-box 托管代理与 /proc,仅在 Linux 编译和使用。
#[cfg(target_os = "linux")]
mod proxy_traffic;
mod pty;
mod relay_http;
mod relay_server;
#[cfg(test)]
mod relay_server_test;
mod offline_buffer;
mod selfmetrics;
mod self_watchdog;
mod tcp_forwarder;
mod remote_desktop;
mod storage_server;

use futures_util::{SinkExt, StreamExt};
use serde::Deserialize;
use std::collections::HashMap;
use std::net::SocketAddr;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};
use tokio::net::TcpStream;
use tokio::sync::mpsc;
use tokio::time::sleep;
use tokio_tungstenite::{
    client_async_with_config, connect_async, tungstenite::protocol::Message, MaybeTlsStream,
};

use crate::collector::{AgentSelfMetrics, Collector, DockerInfo, State};
use crate::config::{CliArgs, Config};
use crate::docker::DockerBridge;
use crate::file_manager::FileManager;
use crate::offline_buffer::OfflineBuffer;
use crate::protocol::*;
use crate::selfmetrics::SelfMetricsSource;
use crate::pty::PtySession;
use crate::remote_desktop::{
    RemoteDesktopManager, SignalPayload as RemoteDesktopSignalPayload,
    StartPayload as RemoteDesktopStartPayload, StopPayload as RemoteDesktopStopPayload,
};
use clap::Parser;

const VERSION: &str = env!("CARGO_PKG_VERSION");

/// 主动发送 WebSocket Ping 的间隔。服务端 Engine.IO ping 间隔是 25 秒，
/// 客户端额外每 15 秒发一次 Ping/Pong，既给代理保活，也让写入路径尽早暴露失败。
const WS_PING_INTERVAL: Duration = Duration::from_secs(15);
/// 连续这么久没有收到任何入站帧就认为连接已死（半开 TCP / 代理丢包）。
/// 正常情况下服务端每 25 秒发一次 Engine.IO ping，客户端 Ping 还会收到 Pong，
/// 75 秒等于连续错过 3 轮服务端心跳，足够区分短暂抖动和真断联。
const WS_INBOUND_TIMEOUT: Duration = Duration::from_secs(75);
/// 建连后等服务器完成认证的最长时间，避免卡在「连上了但永远不认证」的状态。
const WS_AUTH_TIMEOUT: Duration = Duration::from_secs(30);
/// 连续这么久没有任何成功写出就认为写入侧已卡死（半开 TCP 发送缓冲满后
/// `send().await` 可能永远不返回）。正常情况下客户端每 15 秒发一次 Ping，
/// 上报队列也持续有数据，75 秒没有任何写出即可判定异常。
const WS_OUTBOUND_TIMEOUT: Duration = Duration::from_secs(75);

// 1Panel 安装探测脚本（task_type 61）。
// 只读检查：1pctl 命令、/opt/1panel 目录、8888 端口监听、systemd 服务状态。
// 输出固定格式 key=value，由后端解析；任何一项命中即认为已安装。
#[cfg(not(target_os = "windows"))]
const ONEPANEL_PROBE_SCRIPT: &str = concat!(
    "if command -v 1pctl >/dev/null 2>&1; then echo cmd=1; else echo cmd=0; fi; ",
    "if [ -d /opt/1panel ]; then echo dir=1; else echo dir=0; fi; ",
    "if command -v 1panel-core >/dev/null 2>&1 || pgrep -f '1panel-core' >/dev/null 2>&1; then echo proc=1; else echo proc=0; fi; ",
    "if (ss -tln 2>/dev/null || netstat -tln 2>/dev/null) | grep -q ':8888 '; then echo port=1; else echo port=0; fi"
);

// Windows 主机上 1Panel 不是标准安装形态，直接返回未安装。
#[cfg(target_os = "windows")]
const ONEPANEL_PROBE_SCRIPT: &str = "echo cmd=0 & echo dir=0 & echo proc=0 & echo port=0";

fn agent_capabilities() -> Vec<String> {
    #[allow(unused_mut)]
    let mut capabilities = vec![
        "terminal_stream_v2".to_string(),
        "self_update_v1".to_string(),
        "p2p_v1".to_string(),
        "storage_node_v1".to_string(),
        "file_upload_url_v1".to_string(),
        "aiagent_probe_v1".to_string(),
        "aiagent_stream_v1".to_string(),
        "aiagent_lifecycle_v1".to_string(),
    ];
    // 隧道(cloudflared)与端口转发(relay)的服务托管目前只实现了 Linux systemd 与
    // Windows 两套后端;macOS 未移植,故不声明这两项能力,避免面板下发后必然失败。
    #[cfg(not(target_os = "macos"))]
    {
        capabilities.push("cloudflared_runtime_v1".to_string());
        capabilities.push("tcp_forwarder_v1".to_string());
    }
    #[cfg(target_os = "linux")]
    capabilities.push("proxy_runtime_v1".to_string());
    #[cfg(target_os = "linux")]
    capabilities.push("proxy_runtime_lifecycle_v2".to_string());
    #[cfg(target_os = "linux")]
    capabilities.push("proxy_user_traffic_v1".to_string());
    #[cfg(any(target_os = "linux", target_os = "macos"))]
    capabilities.push("self_uninstall_v1".to_string());
    #[cfg(target_os = "windows")]
    let capabilities = {
        let mut capabilities = capabilities;
        capabilities.push("remote_desktop_v1".to_string());
        capabilities.push("remote_desktop_video_v2".to_string());
        capabilities
    };
    capabilities
}

#[derive(Deserialize, Debug, Clone, Default)]
struct UpgradePayload {
    download_url: Option<String>,
    download_base_url: Option<String>,
    /// 目标二进制的 SHA-256（小写 hex）。
    ///
    /// 自更新链路的安全根：没有这个校验，拿到面板控制权的一方只要把
    /// download_url 指向自己的地址，就能让所有主机执行任意二进制。
    /// 面板侧从 release 资产的 `.sha256` sidecar 取；缺失时 Agent 拒绝升级，
    /// 而不是「跳过校验继续装」。
    sha256: Option<String>,
}

/// 校验并规整 SHA-256 摘要：必须是 64 位 hex。
fn normalize_sha256(raw: Option<&str>) -> Result<String, String> {
    let value = raw.unwrap_or("").trim().to_ascii_lowercase();
    if value.is_empty() {
        return Err(
            "升级任务缺少 sha256 校验和，已拒绝执行。请把面板升级到支持校验的版本，\
             或在下载目录提供 <文件名>.sha256。"
                .to_string(),
        );
    }
    if value.len() != 64 || !value.bytes().all(|b| b.is_ascii_hexdigit()) {
        return Err(format!("sha256 校验和格式无效: {value}"));
    }
    Ok(value)
}

/// 从 `<download_url>.sha256` 读取校验和。
///
/// 只在手动 `api-monitor-agent upgrade`（没有面板下发 payload）时用到。
/// 兼容「<hex>  <filename>」与纯 hex 两种写法 —— 与面板侧
/// `fetchReleaseAssetSHA256` 的解析规则一致。
///
/// 注意：这里是 async，调用方（`handle_action`）是同步函数，必须用
/// `block_in_place` 包一层。不能用 `reqwest::blocking` —— 它在已有
/// tokio 运行时里会直接 panic。
async fn fetch_remote_sha256(download_url: &str) -> Result<String, String> {
    let checksum_url = format!("{download_url}.sha256");
    let client = reqwest::Client::builder()
        .timeout(Duration::from_secs(30))
        .build()
        .map_err(|e| format!("创建下载客户端失败: {e}"))?;
    let response = client
        .get(&checksum_url)
        .header("User-Agent", "api-monitor-agent")
        .send()
        .await
        .map_err(|e| format!("获取校验和失败（{checksum_url}）: {e}"))?;
    if !response.status().is_success() {
        return Err(format!(
            "获取校验和失败（{checksum_url}）: HTTP {}。可改用 --sha256 手动指定。",
            response.status()
        ));
    }
    let body = response
        .text()
        .await
        .map_err(|e| format!("读取校验和失败: {e}"))?;
    let digest = body
        .split_whitespace()
        .find(|token| token.len() == 64 && token.bytes().all(|b| b.is_ascii_hexdigit()))
        .ok_or_else(|| format!("校验和文件内容无效: {}", body.trim()))?;
    normalize_sha256(Some(digest))
}

fn stamp_state(state: &mut State, sequence: u64, sample_interval_ms: u64) {
    state.sequence = sequence;
    state.sample_interval_ms = sample_interval_ms;
}

/// 断线期间的离线采样器。
///
/// 为什么存在：采集循环原先跑在「已认证连接」内部（见 run_client），连接一断
/// 整条链路就停 —— 断网 5 分钟，面板上就是 5 分钟空洞，而 CPU/内存/磁盘本来
/// 都不依赖网络。这个任务与连接解耦，**只在断开期间**采样并写入缓冲：
///  - 连着时什么都不做（一次 collect 都不跑），不增加任何常态开销；
///  - 断开时按 report_interval 采样，重连后由 `replay_offline_buffer` 补发。
///
/// 不重构主采样路径是刻意的：那条路径承担实时上报 + 自监控 + docker 摘要，
/// 改动面大、回归风险高；离线场景单独一条轻量旁路更安全。
async fn run_offline_sampler(
    store: Arc<OfflineStateStore>,
    collector: Arc<tokio::sync::Mutex<Collector>>,
    report_interval_ms: u64,
) {
    let mut timer = tokio::time::interval(Duration::from_millis(report_interval_ms.max(500)));
    timer.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut sequence = 0u64;
    loop {
        timer.tick().await;
        if store.is_connected() {
            continue;
        }
        let state = {
            let mut guard = collector.lock().await;
            guard.collect_state()
        };
        sequence = sequence.wrapping_add(1);
        store.buffer_sample(sequence, state);
    }
}

/// 连接状态 + 离线缓冲的共享句柄。
struct OfflineStateStore {
    buffer: OfflineBuffer,
    connected: AtomicBool,
}

impl OfflineStateStore {
    fn new(buffer: OfflineBuffer) -> Self {
        Self {
            buffer,
            connected: AtomicBool::new(false),
        }
    }

    fn set_connected(&self, connected: bool) {
        self.connected.store(connected, Ordering::Relaxed);
    }

    fn is_connected(&self) -> bool {
        self.connected.load(Ordering::Relaxed)
    }

    /// 把一次采样写进缓冲。只保留回放需要的字段，不存整个 State 的旁支数据。
    fn buffer_sample(&self, sequence: u64, mut state: State) {
        // 与实时路径保持一致：docker 摘要在离线采样里不查（代价高、价值低）。
        state.docker = DockerInfo::default();
        state.network_quality = None;

        let timestamp_ms = state.timestamp_ms;
        // 回放时后端需要原始采集时刻，否则整段离线数据会被压到重连那一刻。
        let recorded_at = chrono::DateTime::<chrono::Utc>::from_timestamp_millis(
            timestamp_ms as i64,
        )
        .map(|dt| dt.to_rfc3339())
        .unwrap_or_default();

        self.buffer.push(sequence, recorded_at, state);
    }
}

/// 重连后补发离线缓冲。
///
/// 走 `normal` 通道：补发量大但不是「必须立刻到」的数据，挤占高优先级
/// （ping/任务结果）会导致实时控制面变慢。补发条数在自监控里可观测。
async fn replay_offline_buffer(store: &OfflineStateStore, outbound: &OutboundQueues) {
    let entries = store.buffer.drain();
    if entries.is_empty() {
        return;
    }
    println!("[Agent] 补发 {} 条离线采样", entries.len());
    for entry in entries {
        // 与服务端约定的事件：agent:offline_state，payload 形如
        // { sequence, recorded_at, state }，服务端按 recorded_at 落库。
        let msg = format_event(EVENT_AGENT_OFFLINE_STATE, &entry);
        if outbound.send_normal(msg).await.is_err() {
            // 通道已关（连接又断了）：剩下的丢掉，不让缓冲无限增长。
            break;
        }
    }
}

fn docker_summary(info: &DockerInfo) -> DockerInfo {
    DockerInfo {
        installed: info.installed,
        running: info.running,
        stopped: info.stopped,
        containers: Vec::new(),
    }
}

/// 采一次 state，并填充 Agent 自监控字段。
///
/// 抽成函数是为了让两条上报路径（首次 + 定时）用同一套逻辑：
/// 采集耗时、队列积压、丢弃数、自身 RSS/CPU 都要一致，否则面板上
/// 「首次那条」永远是 0，看着像没数据。
async fn sample_state_with_self_metrics(
    collector: &tokio::sync::Mutex<Collector>,
    outbound: &OutboundQueues,
    offline: &OfflineStateStore,
) -> State {
    let started = Instant::now();
    let mut state = collector.lock().await.collect_state();
    let elapsed = started.elapsed();

    let source = outbound.self_metrics();
    source.record_collect_state(elapsed);
    let snapshot = source.snapshot();

    state.self_metrics = Some(AgentSelfMetrics {
        dropped_low: source.dropped_low(),
        reconnect_count: source.reconnect_count(),
        collect_state_us: source.collect_state_us(),
        outbound_backlog: outbound.backlog(),
        rss_bytes: snapshot.rss_bytes,
        cpu_percent: snapshot.cpu_percent,
        offline_buffered: offline.buffer.len() as u64,
        offline_dropped: offline.buffer.dropped(),
    });
    state
}

#[derive(Clone)]
struct OutboundQueues {
    high: mpsc::Sender<String>,
    normal: mpsc::Sender<String>,
    low: mpsc::Sender<String>,
    latest_normal: Arc<Mutex<Option<String>>>,
    /// 丢弃计数与其它自监控指标共用一份 source，避免两处各记一份对不上。
    self_metrics: SelfMetricsSource,
}

impl OutboundQueues {
    /// `self_metrics` 由 main 创建并跨连接复用 —— 重连计数、丢弃计数必须累计，
    /// 若每次连接都新建，面板上"重连次数"永远显示 0。
    fn new(self_metrics: SelfMetricsSource) -> (
        Self,
        mpsc::Receiver<String>,
        mpsc::Receiver<String>,
        mpsc::Receiver<String>,
    ) {
        let (high_tx, high_rx) = mpsc::channel::<String>(128);
        let (normal_tx, normal_rx) = mpsc::channel::<String>(128);
        let (low_tx, low_rx) = mpsc::channel::<String>(256);
        (
            Self {
                high: high_tx,
                normal: normal_tx,
                low: low_tx,
                latest_normal: Arc::new(Mutex::new(None)),
                self_metrics,
            },
            high_rx,
            normal_rx,
            low_rx,
        )
    }

    /// 自监控数据源（与丢弃计数共享同一实例）。
    fn self_metrics(&self) -> &SelfMetricsSource {
        &self.self_metrics
    }

    /// 出站队列积压总量（三条通道已排队但未写出的消息数）。
    ///
    /// `capacity()` 返回的是**剩余可用**槽位，所以要 `max_capacity - capacity`。
    fn backlog(&self) -> u64 {
        let pending = |sender: &mpsc::Sender<String>| {
            sender.max_capacity().saturating_sub(sender.capacity()) as u64
        };
        pending(&self.high) + pending(&self.normal) + pending(&self.low)
    }

    async fn send_high(&self, msg: String) -> Result<(), mpsc::error::SendError<String>> {
        self.high.send(msg).await
    }

    async fn send_normal(&self, msg: String) -> Result<(), mpsc::error::SendError<String>> {
        self.normal.send(msg).await
    }

    fn send_normal_latest(&self, msg: String) {
        match self.normal.try_send(msg) {
            Ok(()) => {}
            Err(mpsc::error::TrySendError::Full(msg)) => {
                *self.latest_normal.lock().unwrap() = Some(msg);
            }
            Err(mpsc::error::TrySendError::Closed(_)) => {}
        }
    }

    fn send_low_lossy(&self, msg: String) {
        match self.low.try_send(msg) {
            Ok(()) => {}
            Err(mpsc::error::TrySendError::Full(_)) => {
                // 丢弃必须计入自监控：否则"加了低优先级补发却悄悄丢"这类问题
                // 只能靠外部抓包发现。
                self.self_metrics.record_dropped_low();
            }
            Err(mpsc::error::TrySendError::Closed(_)) => {}
        }
    }

    fn is_closed(&self) -> bool {
        self.high.is_closed() || self.normal.is_closed() || self.low.is_closed()
    }

    fn take_latest_normal(&self) -> Option<String> {
        self.latest_normal.lock().unwrap().take()
    }
}

#[tokio::main]
async fn main() {
    // DPI 感知必须在进程早期、任何窗口/度量 API 之前确定，否则进程以
    // DPI-unaware 身份运行，GetSystemMetrics / EnumDisplayMonitors /
    // GetCursorPos 全部返回被系统按 96 DPI 虚拟化后的「逻辑像素」，
    // 而 WGC 采集与 SendInput 使用的是物理像素——两者不匹配正是远程桌面
    // 鼠标坐标缩放错位（越往右下偏得越多）的根因。远程桌面只在 Windows
    // 上提供，这里按 Per-Monitor V2 设置，失败时回退到 System Aware。
    #[cfg(target_os = "windows")]
    ensure_dpi_awareness();

    // 兼容旧 relay unit 的单横线写法：原 Go relay 用 flag 包，接受
    // `-listen` / `-config`；已部署的 systemd unit 与运维脚本里大量存在
    // 这种形式。clap 只认 `--listen`，会把 `-listen` 当成短选项拼写并报
    // "unexpected argument '-l'"，导致升级后 relay 起来就崩
    // （Restart=always → 无限重启）。解析前统一规整，比要求用户改 unit 稳妥。
    let cli = CliArgs::parse_from(normalize_legacy_relay_args(
        std::env::args_os().collect(),
    ));

    if let Some(ref action) = cli.action {
        if let Err(e) = handle_action(action, &cli) {
            eprintln!("执行操作失败: {}", e);
            std::process::exit(1);
        }
        std::process::exit(0);
    }

    if cli.daemon {
        hide_console_window();
    }

    println!("=================================================");
    println!("  API Monitor Agent v{} (Rust)", VERSION);
    println!("=================================================");

    let config = match Config::load(&cli) {
        Ok(c) => c,
        Err(e) => {
            eprintln!("{}", e);
            std::process::exit(1);
        }
    };
    persist_runtime_config(&config);
    ensure_windows_launch_supervisor(&config);
    cleanup_legacy_backups();

    println!("  Server:   {}", config.server_url);
    println!("  ServerID: {}", config.server_id);
    println!("  Interval: {}ms", config.report_interval);
    println!("=================================================");

    // 进程级自检看门狗：tokio 运行时整体卡死时主动退出，交给 systemd/launchd/VBS 拉起。
    self_watchdog::start();

    // 恢复托管的 AI Agent 进程表：仍存活的保留，已死的等 supervisor 拉起。
    aiagent_lifecycle::reconcile_on_boot();

    // 进程守护：按退避策略自动重启崩溃的托管进程（ADR-0006 第 4.1 条）。
    tokio::spawn(aiagent_lifecycle::run_supervisor());

    // Agent 主动退出时终止托管进程，避免留下孤儿进程占用端口（ADR-0006 第 4.3 条）。
    tokio::spawn(async {
        if tokio::signal::ctrl_c().await.is_ok() {
            println!("[Agent] 收到退出信号，正在停止托管的 AI Agent 进程...");
            aiagent_lifecycle::shutdown_all().await;
            std::process::exit(0);
        }
    });

    let collector = Arc::new(tokio::sync::Mutex::new(Collector::new()));
    let docker_bridge = Arc::new(tokio::sync::Mutex::new(DockerBridge::new()));
    let pty_sessions = Arc::new(Mutex::new(HashMap::<String, Arc<PtySession>>::new()));
    let task_progress = Arc::new(Mutex::new(HashMap::<String, TaskProgress>::new()));
    let remote_desktop = Arc::new(RemoteDesktopManager::new());
    // 自监控计数器跨连接存活：重连次数/丢弃计数若每次连接都清零，
    // 面板上永远看不到"这台主机在反复掉线"。
    let self_metrics = SelfMetricsSource::new();
    // 离线缓冲 + 采样器：与连接解耦，断网期间继续采样，重连后补发。
    let offline_store = Arc::new(OfflineStateStore::new(OfflineBuffer::default()));
    {
        let store = offline_store.clone();
        let collector_clone = collector.clone();
        let interval = config.report_interval;
        tokio::spawn(run_offline_sampler(store, collector_clone, interval));
    }

    // 订阅用户流量采样依赖 Linux 的 sing-box 托管代理与 /proc,仅 Linux 启动。
    #[cfg(target_os = "linux")]
    tokio::spawn(proxy_traffic::run(config.clone()));

    tokio::spawn(storage_server::run(
        config.storage_port,
        config.agent_key.clone(),
    ));

    // Keep dialing loop. A healthy long-lived connection resets the delay; only
    // repeated short failures back off to avoid hammering the control plane.
    let base_reconnect_delay = Duration::from_millis(config.reconnect_delay.max(250));
    let max_reconnect_delay = Duration::from_secs(30);
    let mut next_reconnect_delay = base_reconnect_delay;
    loop {
        let connected_since = Instant::now();
        println!("[Agent] 正在连接服务器...");
        match run_client(
            config.clone(),
            collector.clone(),
            docker_bridge.clone(),
            pty_sessions.clone(),
            task_progress.clone(),
            remote_desktop.clone(),
            self_metrics.clone(),
            offline_store.clone(),
        )
        .await
        {
            Ok(_) => {
                println!("[Agent] 连接断开，准备重连...");
            }
            Err(e) => {
                eprintln!("[Agent] 运行错误: {}", e);
            }
        }
        // 断开后立刻标记，让离线采样器开始补采。放在这里而不是 run_client
        // 内部，是因为任何返回路径（正常关闭/错误/panic 前的 unwind）都要覆盖。
        offline_store.set_connected(false);
        if connected_since.elapsed() >= Duration::from_secs(60) {
            next_reconnect_delay = base_reconnect_delay;
        }
        self_metrics.record_reconnect();
        println!(
            "[Agent] 将在 {}ms 后重连...",
            next_reconnect_delay.as_millis()
        );
        sleep(next_reconnect_delay).await;
        if connected_since.elapsed() < Duration::from_secs(60) {
            next_reconnect_delay =
                std::cmp::min(next_reconnect_delay.saturating_mul(2), max_reconnect_delay);
        } else {
            next_reconnect_delay = base_reconnect_delay;
        }
    }
}

async fn connect_to_host(host: &str, port: u16) -> Result<TcpStream, String> {
    use tokio::net::lookup_host;
    let addrs = tokio::time::timeout(
        Duration::from_secs(10),
        lookup_host(format!("{}:{}", host, port)),
    )
    .await
    .map_err(|_| "DNS 解析超时".to_string())?
    .map_err(|e| format!("DNS 解析失败: {}", e))?;

    let mut addrs: Vec<_> = addrs.collect();
    prefer_ipv4_addresses(&mut addrs);

    let mut last_err = None;
    for addr in addrs {
        match tokio::time::timeout(Duration::from_millis(2500), TcpStream::connect(addr)).await {
            Ok(Ok(stream)) => {
                let _ = stream.set_nodelay(true);
                return Ok(stream);
            }
            Ok(Err(e)) => {
                last_err = Some(format!("连接 {} 失败: {}", addr, e));
            }
            Err(_) => {
                last_err = Some(format!("连接 {} 超时", addr));
            }
        }
    }

    Err(last_err.unwrap_or_else(|| "未找到可用的解析地址".to_string()))
}

fn prefer_ipv4_addresses(addrs: &mut [SocketAddr]) {
    // IPv6 may be advertised even when the local route is a black hole.
    addrs.sort_by_key(|addr| addr.is_ipv6());
}

async fn run_client(
    config: Config,
    collector: Arc<tokio::sync::Mutex<Collector>>,
    docker_bridge: Arc<tokio::sync::Mutex<DockerBridge>>,
    pty_sessions: Arc<Mutex<HashMap<String, Arc<PtySession>>>>,
    task_progress: Arc<Mutex<HashMap<String, TaskProgress>>>,
    remote_desktop: Arc<RemoteDesktopManager>,
    self_metrics: SelfMetricsSource,
    offline_store: Arc<OfflineStateStore>,
) -> Result<(), String> {
    // 直接 WebSocket 连接（无需 polling handshake）
    let mut ws_url = if config.server_url.starts_with("https://") {
        config.server_url.replace("https://", "wss://")
    } else {
        config.server_url.replace("http://", "ws://")
    };
    ws_url = format!("{}/socket.io/?EIO=4&transport=websocket", ws_url);

    if config.debug {
        println!("[Agent] 正在建立 WebSocket 连接: {}", ws_url);
    }

    println!("[Agent] 连接目标: {}", config.server_url);

    let parsed_url = url::Url::parse(&ws_url).map_err(|e| format!("URL 解析失败: {}", e))?;
    let host = parsed_url
        .host_str()
        .ok_or_else(|| "URL 中缺少主机名".to_string())?;
    let port = parsed_url
        .port()
        .unwrap_or(if ws_url.starts_with("wss://") {
            443
        } else {
            80
        });

    let tcp_stream = connect_to_host(host, port).await?;

    // Build a custom TLS config that forces HTTP/1.1 ALPN.
    // Without this, rustls may negotiate HTTP/2, which does not support
    // the traditional WebSocket upgrade mechanism and causes timeouts
    // behind CDN proxies like Cloudflare.
    let maybe_tls_stream = if ws_url.starts_with("wss://") {
        let root_store =
            rustls::RootCertStore::from_iter(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
        let mut tls_config = rustls::ClientConfig::builder()
            .with_root_certificates(root_store)
            .with_no_client_auth();
        tls_config.alpn_protocols = vec![b"http/1.1".to_vec()];
        let server_name = rustls::pki_types::ServerName::try_from(host.to_owned())
            .map_err(|e| format!("TLS 主机名无效: {}", e))?;
        let tls_stream = tokio::time::timeout(
            Duration::from_secs(15),
            tokio_rustls::TlsConnector::from(Arc::new(tls_config))
                .connect(server_name, tcp_stream),
        )
        .await
        .map_err(|_| "TLS 握手超时".to_string())?
        .map_err(|e| format!("TLS 握手失败: {}", e))?;
        MaybeTlsStream::Rustls(tls_stream)
    } else {
        MaybeTlsStream::Plain(tcp_stream)
    };

    let (ws_stream, _) = tokio::time::timeout(
        Duration::from_secs(30),
        client_async_with_config(&ws_url, maybe_tls_stream, None),
    )
    .await
    .map_err(|_| "WebSocket 连接超时".to_string())?
    .map_err(|e| format!("WebSocket 连接失败: {}", e))?;

    println!("[Agent] WebSocket 连接已建立");

    let (mut ws_writer, mut ws_reader) = ws_stream.split();

    // Priority queues for multiplexing outbound messages.
    let (outbound, mut high_rx, mut normal_rx, mut low_rx) = OutboundQueues::new(self_metrics.clone());
    let outbound_writer = outbound.clone();

    // 写出活跃时间：每成功发送一帧就刷新，连接看门狗据此发现写入侧卡死。
    let outbound_epoch = Instant::now();
    let last_outbound_ms = Arc::new(AtomicU64::new(0));
    let last_outbound_writer = last_outbound_ms.clone();

    // Task to write outgoing messages to websocket
    let mut write_task = tokio::spawn(async move {
        let mut next_ping = tokio::time::Instant::now() + WS_PING_INTERVAL;
        loop {
            let msg = if let Ok(msg) = high_rx.try_recv() {
                msg
            } else if let Ok(msg) = normal_rx.try_recv() {
                msg
            } else if let Some(msg) = outbound_writer.take_latest_normal() {
                msg
            } else {
                tokio::select! {
                    biased;
                    msg = high_rx.recv() => match msg {
                        Some(msg) => msg,
                        None => return Err("高优先级发送通道已关闭".to_string()),
                    },
                    msg = normal_rx.recv() => match msg {
                        Some(msg) => msg,
                        None => return Err("普通发送通道已关闭".to_string()),
                    },
                    msg = low_rx.recv() => match msg {
                        Some(msg) => msg,
                        None => return Err("低优先级发送通道已关闭".to_string()),
                    },
                    _ = tokio::time::sleep_until(next_ping) => {
                        if let Err(err) = ws_writer.send(Message::Ping(Vec::new().into())).await {
                            return Err(format!("WebSocket Ping 写入失败: {}", err));
                        }
                        last_outbound_writer.store(
                            outbound_epoch.elapsed().as_millis() as u64,
                            Ordering::Relaxed,
                        );
                        next_ping = tokio::time::Instant::now() + WS_PING_INTERVAL;
                        continue;
                    }
                }
            };
            if let Err(err) = ws_writer.send(Message::Text(msg.into())).await {
                return Err(format!("WebSocket 写入失败: {}", err));
            }
            last_outbound_writer.store(
                outbound_epoch.elapsed().as_millis() as u64,
                Ordering::Relaxed,
            );
            // 上报队列持续有数据时 `try_recv` 会一直命中，这里补发到期 Ping。
            if tokio::time::Instant::now() >= next_ping {
                if let Err(err) = ws_writer.send(Message::Ping(Vec::new().into())).await {
                    return Err(format!("WebSocket Ping 写入失败: {}", err));
                }
                last_outbound_writer.store(
                    outbound_epoch.elapsed().as_millis() as u64,
                    Ordering::Relaxed,
                );
                next_ping = tokio::time::Instant::now() + WS_PING_INTERVAL;
            }
        }
    });

    // 等待服务器握手和认证
    let authenticated = Arc::new(tokio::sync::Mutex::new(false));
    let network_targets = Arc::new(tokio::sync::Mutex::new(Vec::<NetworkQualityTarget>::new()));
    let latest_network_quality =
        Arc::new(tokio::sync::Mutex::new(None::<NetworkQualityProbeResponse>));

    // Handle WebSocket receiver loop
    let tx_clone = outbound.clone();
    let auth_ok_tx = outbound.clone();
    let collector_clone = collector.clone();
    let docker_bridge_clone = docker_bridge.clone();
    let pty_sessions_clone = pty_sessions.clone();
    let authenticated_clone = authenticated.clone();
    let config_clone = config.clone();
    let network_targets_clone = network_targets.clone();
    let latest_network_quality_clone = latest_network_quality.clone();
    let remote_desktop_clone = remote_desktop.clone();
    let offline_store_clone = offline_store.clone();
    // 入站活跃时间（毫秒，基于同一单调时钟）：任何入站帧都刷新它，
    // 由下面的连接看门狗判断是否已经长时间收不到服务端数据。
    let inbound_epoch = Instant::now();
    let last_inbound_ms = Arc::new(AtomicU64::new(0));
    let last_inbound_task = last_inbound_ms.clone();

    let mut read_task = tokio::spawn(async move {
        while let Some(res) = ws_reader.next().await {
            last_inbound_task.store(
                inbound_epoch.elapsed().as_millis() as u64,
                Ordering::Relaxed,
            );
            let text = match res {
                Ok(Message::Text(t)) => t,
                Ok(Message::Ping(_)) => {
                    if config_clone.debug {
                        println!("[Agent] 收到 WebSocket Ping");
                    }
                    continue;
                }
                Ok(Message::Pong(_)) => {
                    if config_clone.debug {
                        println!("[Agent] 收到 WebSocket Pong");
                    }
                    continue;
                }
                Ok(Message::Close(frame)) => {
                    println!("[Agent] 收到 Close 帧");
                    return Err(format!("收到 WebSocket Close 帧: {:?}", frame));
                }
                Err(e) => {
                    eprintln!("[Agent] WebSocket 读取错误: {}", e);
                    return Err(format!("WebSocket 读取错误: {}", e));
                }
                _ => continue,
            };
            if config_clone.debug && text.as_str() != "2" && text.as_str() != "3" {
                println!("[Agent] 收到原始消息: {}", text);
            }

            let msg = parse_socketio_message(&text);
            match msg {
                SocketIOMessage::Ping => {
                    let _ = tx_clone.send_high("3".to_string()).await;
                }
                SocketIOMessage::Event(event, data) => {
                    if event == EVENT_DASHBOARD_AUTH_OK {
                        println!("[Agent] ✅ 认证成功");
                        *authenticated_clone.lock().await = true;

                        // 认证成功后：先标记「已连接」（离线采样器随即停采），
                        // 再把断线期间攒的样本补发出去。顺序不能反 —— 反了会
                        // 一边回放一边继续往缓冲里塞新样本。
                        offline_store_clone.set_connected(true);
                        replay_offline_buffer(&offline_store_clone, &tx_clone).await;

                        // Parse network_targets from auth payload if present
                        if let Some(targets_val) = data.get("network_targets") {
                            if let Ok(targets) = serde_json::from_value::<Vec<NetworkQualityTarget>>(
                                targets_val.clone(),
                            ) {
                                *network_targets_clone.lock().await = targets;
                            }
                        }

                        // 运行时下发的文件访问根(`*` 表示全开),改面板配置重启即可,免重装 Agent。
                        if let Some(roots_val) = data.get("fileRoots").and_then(|v| v.as_str()) {
                            crate::file_manager::set_file_roots(roots_val);
                        }

                        // Start loops for reports
                        let auth_tx = auth_ok_tx.clone();
                        let collector_loop = collector_clone.clone();
                        let docker_loop = docker_bridge_clone.clone();
                        let cfg = config_clone.clone();
                        let network_targets_probe = network_targets_clone.clone();
                        let latest_network_quality_probe = latest_network_quality_clone.clone();
                        let offline_store_task = offline_store_clone.clone();

                        tokio::spawn(async move {
                            let docker_cache =
                                Arc::new(tokio::sync::Mutex::new(DockerInfo::default()));
                            {
                                let docker_refresh = docker_loop.clone();
                                let docker_cache_refresh = docker_cache.clone();
                                let docker_tx = auth_tx.clone();
                                tokio::spawn(async move {
                                    let mut docker_timer =
                                        tokio::time::interval(Duration::from_secs(60));
                                    docker_timer.set_missed_tick_behavior(
                                        tokio::time::MissedTickBehavior::Delay,
                                    );
                                    docker_timer.tick().await;

                                    loop {
                                        if docker_tx.is_closed() {
                                            break;
                                        }

                                        let info =
                                            docker_refresh.lock().await.collect_docker_info().await;
                                        *docker_cache_refresh.lock().await = info;
                                        docker_timer.tick().await;
                                    }
                                });
                            }

                            // Spawn network quality probing loop
                            {
                                let probe_targets = network_targets_probe.clone();
                                let probe_quality = latest_network_quality_probe.clone();
                                let probe_tx = auth_tx.clone();
                                tokio::spawn(async move {
                                    let mut interval =
                                        tokio::time::interval(Duration::from_secs(60));
                                    interval.set_missed_tick_behavior(
                                        tokio::time::MissedTickBehavior::Delay,
                                    );
                                    interval.tick().await; // initial tick
                                    loop {
                                        if probe_tx.is_closed() {
                                            break;
                                        }
                                        let targets = {
                                            let t = probe_targets.lock().await;
                                            t.clone()
                                        };
                                        if !targets.is_empty() {
                                            let mut handles = Vec::new();
                                            for target in targets {
                                                handles.push(tokio::spawn(async move {
                                                    probe_network_quality_target(target, 4000).await
                                                }));
                                            }
                                            let mut results = Vec::new();
                                            for h in handles {
                                                if let Ok(res) = h.await {
                                                    results.push(res);
                                                }
                                            }
                                            let resp = NetworkQualityProbeResponse {
                                                checked_at: chrono::Utc::now().to_rfc3339(),
                                                results,
                                            };
                                            *probe_quality.lock().await = Some(resp);
                                        }
                                        interval.tick().await;
                                    }
                                });
                            }

                            let mut state_sequence = 0_u64;

                            // First run
                            let host_info =
                                collector_loop.lock().await.collect_host_info(VERSION).await;
                            let _ = auth_tx
                                .send_normal(format_event(EVENT_AGENT_HOST_INFO, &host_info))
                                .await;

                            let mut state = sample_state_with_self_metrics(
                                &collector_loop,
                                &auth_tx,
                                &offline_store_task,
                            )
                            .await;
                            stamp_state(&mut state, state_sequence, cfg.report_interval);
                            state_sequence = state_sequence.wrapping_add(1);
                            state.docker = {
                                let docker = docker_cache.lock().await;
                                docker_summary(&*docker)
                            };
                            state.network_quality =
                                latest_network_quality_probe.lock().await.take();
                            auth_tx.send_normal_latest(format_event(EVENT_AGENT_STATE, &state));

                            let mut state_timer =
                                tokio::time::interval(Duration::from_millis(cfg.report_interval));
                            let mut host_timer = tokio::time::interval(Duration::from_millis(
                                cfg.host_info_interval,
                            ));
                            let mut upgrade_timer = tokio::time::interval(Duration::from_secs(2));

                            // Prevent tick stacking
                            state_timer
                                .set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
                            host_timer
                                .set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
                            upgrade_timer
                                .set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
                            state_timer.tick().await;
                            host_timer.tick().await;

                            loop {
                                tokio::select! {
                                    _ = state_timer.tick() => {
                                        if auth_tx.is_closed() {
                                            break;
                                        }
                                        let mut state = sample_state_with_self_metrics(
                                            &collector_loop,
                                            &auth_tx,
                                            &offline_store_task,
                                        )
                                        .await;
                                        stamp_state(&mut state, state_sequence, cfg.report_interval);
                                        state_sequence = state_sequence.wrapping_add(1);
                                        state.docker = {
                                            let docker = docker_cache.lock().await;
                                            docker_summary(&*docker)
                                        };
                                        state.network_quality = latest_network_quality_probe.lock().await.take();
                                        auth_tx.send_normal_latest(format_event(EVENT_AGENT_STATE, &state));
                                    }
                                    _ = host_timer.tick() => {
                                        let host_info = collector_loop.lock().await.collect_host_info(VERSION).await;
                                        if auth_tx.send_normal(format_event(EVENT_AGENT_HOST_INFO, &host_info)).await.is_err() {
                                            break;
                                        }
                                    }
                                    _ = upgrade_timer.tick() => {
                                        // 后台自更新脚本完成后会写结果文件，读取并上报给面板
                                        if let Some(status) = take_upgrade_status_file() {
                                            if auth_tx.send_normal(format_event(EVENT_AGENT_UPGRADE_STATUS, &status)).await.is_err() {
                                                break;
                                            }
                                        }
                                    }
                                }
                            }
                        });
                    } else if event == "dashboard:network_targets_update" {
                        if let Ok(targets) =
                            serde_json::from_value::<Vec<NetworkQualityTarget>>(data)
                        {
                            let len = targets.len();
                            *network_targets_clone.lock().await = targets;
                            println!("[Agent] 📶 收到服务端更新的拨测目标，共 {} 个", len);
                        }
                    } else if event == EVENT_DASHBOARD_AUTH_FAIL
                        || event == EVENT_DASHBOARD_AUTH_ERROR
                    {
                        let reason = data
                            .get("reason")
                            .or_else(|| data.get("message"))
                            .and_then(|v| v.as_str())
                            .unwrap_or("未知")
                            .to_string();
                        eprintln!("[Agent] ❌ 认证失败: {}", reason);
                        std::process::exit(1);
                    } else if !*authenticated_clone.lock().await {
                        // 未认证连接:除认证相关事件外,一律忽略任务/PTY/远程桌面/
                        // 服务器动作等控制指令。否则在明文 ws:// 或中间人链路上,
                        // 任何人都能直接下发 dashboard:task 执行任意命令(RCE)。
                        eprintln!("[Agent] 忽略未认证连接下发的事件: {}", event);
                    } else if event == EVENT_DASHBOARD_REMOTE_DESKTOP_START {
                        if let Ok(payload) =
                            serde_json::from_value::<RemoteDesktopStartPayload>(data)
                        {
                            let manager = remote_desktop_clone.clone();
                            let outbound = tx_clone.clone();
                            let session_id = payload.session_id.clone();
                            if let Err(error) = manager.start(payload, outbound.clone()).await {
                                let event = serde_json::json!({
                                    "session_id": session_id,
                                    "state": "error",
                                    "signal": {"kind": "error", "message": error},
                                });
                                let _ = outbound
                                    .send_normal(format_event(
                                        EVENT_AGENT_REMOTE_DESKTOP_SIGNAL,
                                        &event,
                                    ))
                                    .await;
                            }
                        }
                    } else if event == EVENT_DASHBOARD_REMOTE_DESKTOP_SIGNAL {
                        if let Ok(payload) =
                            serde_json::from_value::<RemoteDesktopSignalPayload>(data)
                        {
                            let manager = remote_desktop_clone.clone();
                            let _ = manager.signal(payload).await;
                        }
                    } else if event == EVENT_DASHBOARD_REMOTE_DESKTOP_STOP {
                        if let Ok(payload) =
                            serde_json::from_value::<RemoteDesktopStopPayload>(data)
                        {
                            let manager = remote_desktop_clone.clone();
                            manager.stop(&payload.session_id).await;
                        }
                    } else if event == EVENT_DASHBOARD_SERVER_ACTION {
                        // 服务器动作（重启/关机等），由面板 /api/server/action 下发
                        if let Some(action) = data.get("action").and_then(|v| v.as_str()) {
                            let action = action.to_string();
                            tokio::spawn(async move {
                                match handle_server_action(&action).await {
                                    Ok(msg) => println!("[Action] {}: {}", action, msg),
                                    Err(err) => eprintln!("[Action] {} 执行失败: {}", action, err),
                                }
                            });
                        }
                    } else if event == EVENT_DASHBOARD_TASK {
                        if let Ok(task) = serde_json::from_value::<TaskPayload>(data) {
                            let tx_task = tx_clone.clone();
                            let docker_bridge_task = docker_bridge_clone.clone();
                            let pty_sessions_task = pty_sessions_clone.clone();
                            let config_task = config_clone.clone();
                            let task_progress_task = task_progress.clone();

                            tokio::spawn(async move {
                                let start_time = Instant::now();
                                let mut successful = false;
                                let mut exit_code: Option<i32> = None;
                                let res_data;

                                match task.task_type {
                                    1 => {
                                        // COMMAND
                                        match execute_command_in(
                                            &task.data,
                                            task.timeout as u64,
                                            task.cwd.as_deref(),
                                        )
                                        .await
                                        {
                                            Ok((out, code)) => {
                                                successful = true;
                                                exit_code = code;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    10 => {
                                        // DOCKER_ACTION
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_action(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    11 => {
                                        // DOCKER_CHECK_UPDATE
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_check_update(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    13 => {
                                        // DOCKER_IMAGES
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_images_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    14 => {
                                        // DOCKER_IMAGE_ACTION
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_image_action_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    15 => {
                                        // DOCKER_NETWORKS
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_networks_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    16 => {
                                        // DOCKER_NETWORK_ACTION
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_network_action_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    17 => {
                                        // DOCKER_VOLUMES
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_volumes_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    18 => {
                                        // DOCKER_VOLUME_ACTION
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_volume_action_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    19 => {
                                        // DOCKER_LOGS
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_logs_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    20 => {
                                        // DOCKER_STATS
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_stats_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    21 => {
                                        // DOCKER_COMPOSE_LIST
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_compose_list(&task.data)
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    22 => {
                                        // DOCKER_COMPOSE_ACTION
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_compose_action(&task.data)
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    23 => {
                                        // DOCKER_CREATE_CONTAINER
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_create_container_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    24 => {
                                        // DOCKER_UPDATE_CONTAINER
                                        let tx_clone_inner = tx_task.clone();
                                        let docker_bridge_inner = docker_bridge_task.clone();
                                        let task_id = task.id.clone();
                                        let task_data = task.data.clone();
                                        let task_progress_inner = task_progress_task.clone();
                                        tokio::spawn(async move {
                                            handle_docker_container_update(
                                                task_id,
                                                task_data,
                                                task_progress_inner,
                                                tx_clone_inner,
                                                docker_bridge_inner,
                                            )
                                            .await;
                                        });
                                        // 后台更新由 handle_docker_container_update 发送真实进度与最终结果；
                                        // 不在本处回执成功，否则后端会提前把任务判为完成，前端即刻显示“成功”。
                                        return;
                                    }
                                    25 => {
                                        // DOCKER_RENAME_CONTAINER
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_rename_container_api(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    26 => {
                                        // DOCKER_TASK_PROGRESS
                                        match get_task_progress(&task.data, task_progress_task)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    27 => {
                                        // DOCKER_CONTAINERS
                                        match docker_bridge_task
                                            .lock()
                                            .await
                                            .handle_docker_containers(&task.data)
                                            .await
                                        {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    30 => {
                                        // FILE_LIST
                                        match FileManager::handle_file_list(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    31 => {
                                        // FILE_READ
                                        match FileManager::handle_file_read(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    32 => {
                                        // FILE_WRITE
                                        match FileManager::handle_file_write(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    33 => {
                                        // FILE_MKDIR
                                        match FileManager::handle_file_mkdir(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    34 => {
                                        // FILE_DELETE
                                        match FileManager::handle_file_delete(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    35 => {
                                        // FILE_RENAME
                                        match FileManager::handle_file_rename(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    36 => {
                                        // FILE_STAT
                                        match FileManager::handle_file_stat(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    37 => {
                                        // FILE_CHMOD
                                        match FileManager::handle_file_chmod(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    38 => {
                                        // FILE_DOWNLOAD_CHUNK
                                        match FileManager::handle_file_download_chunk(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    39 => {
                                        // FILE_UPLOAD_TO_URL（存储节点直传）
                                        match FileManager::handle_file_upload_to_url(&task.data).await {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    41 => {
                                        // FILE_FETCH_URL（从 URL 拉取写入本地）
                                        match FileManager::handle_file_fetch_url(&task.data).await {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    42 => {
                                        // FILE_WRITE_BASE64（分块二进制写入）
                                        match FileManager::handle_file_write_base64(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    43 => {
                                        // FILE_ROOTS：返回沙箱真实根目录与白名单根
                                        match FileManager::handle_file_roots() {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    44 => {
                                        // FILE_WALK(递归列目录)
                                        match FileManager::handle_file_walk(&task.data) {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    40 => {
                                        // NETWORK_QUALITY_PROBE
                                        match handle_network_quality_probe(&task.data).await {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    50 => match proxy_runtime::reconcile(&task.data) {
                                        Ok(out) => {
                                            successful = true;
                                            res_data = out;
                                        }
                                        Err(err) => {
                                            res_data = err;
                                        }
                                    },
                                    51 => match cloudflared::reconcile(&task.data) {
                                        Ok(out) => {
                                            successful = true;
                                            res_data = out;
                                        }
                                        Err(err) => {
                                            res_data = err;
                                        }
                                    },
                                    52 => match schedule_self_uninstall() {
                                        Ok(()) => {
                                            successful = true;
                                            res_data = "Agent 卸载任务已在后台安排".to_string();
                                        }
                                        Err(err) => {
                                            res_data = err;
                                        }
                                    },
                                    53 => match tcp_forwarder::reconcile(&task.data).await {
                                        Ok(out) => {
                                            successful = true;
                                            res_data = out;
                                        }
                                        Err(err) => {
                                            res_data = err;
                                        }
                                    },
                                    54 => match p2p::reconcile(&task.data).await {
                                        Ok(out) => {
                                            successful = true;
                                            res_data = out;
                                        }
                                        Err(err) => {
                                            res_data = err;
                                        }
                                    },
                                    5 => {
                                        // UPGRADE
                                        match handle_upgrade(&task.id, &task.data, &config_task)
                                            .await
                                        {
                                            Ok(message) => {
                                                successful = true;
                                                res_data = message;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    55 => {
                                        // AIAGENT_STREAM：反连数据通道，桥接本机 AI Agent 端口。
                                        // 无论成功或失败都回传 TaskResult，避免云端任务记录悬挂。
                                        let stream_token =
                                            aiagent::extract_token(&task.data);
                                        let (successful, data) =
                                            match aiagent::bridge(&config_task, &task.data).await {
                                                Ok(()) => (true, String::new()),
                                                Err(err) => {
                                                    // 错误信息可能内含带一次性令牌的 URL，日志前先脱敏。
                                                    let safe_err = aiagent::redact_secrets(
                                                        &err,
                                                        &[stream_token.as_str()],
                                                    );
                                                    eprintln!(
                                                        "[aiagent] stream bridge {} failed: {}",
                                                        task.id, safe_err
                                                    );
                                                    (false, safe_err)
                                                }
                                            };
                                        let payload = TaskResultPayload {
                                            id: task.id.clone(),
                                            task_type: 55,
                                            successful,
                                            data,
                                            delay: start_time.elapsed().as_millis() as i64,
                                            exit_code: None,
                                        };
                                        let _ = tx_task
                                            .send_normal(format_event(
                                                EVENT_AGENT_TASK_RESULT,
                                                &payload,
                                            ))
                                            .await;
                                        return;
                                    }
                                    56 => {
                                        // AIAGENT_PROBE：探测 AI Agent 进程与端口状态。
                                        match aiagent::probe(&task.data).await {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    57 => {
                                        // AIAGENT_START：按 Provider 模板启动本地 Agent 服务。
                                        match aiagent_lifecycle::start(&task.data).await {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    58 => {
                                        // AIAGENT_STOP：停止该实例的托管进程。
                                        match aiagent_lifecycle::stop(&task.data).await {
                                            Ok(out) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    59 => {
                                        // AIAGENT_STATUS：查询该实例的托管进程状态。
                                        // status 内部做阻塞式系统调用（Linux 遍历 /proc 查监听 PID、
                                        // sysinfo 全表刷新做关联验证），与 probe（56）一样放到
                                        // blocking 线程池，避免占用 Tokio worker。
                                        let data = task.data.clone();
                                        match tokio::task::spawn_blocking(move || {
                                            aiagent_lifecycle::status(&data)
                                        })
                                        .await
                                        {
                                            Ok(Ok(out)) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Ok(Err(err)) => {
                                                res_data = err;
                                            }
                                            Err(err) => {
                                                res_data = format!("状态查询任务失败: {}", err);
                                            }
                                        }
                                    }
                                    60 => {
                                        // AIAGENT_DIAGNOSE：诊断 Provider 在主机侧的可用性
                                        // （exe 是否就绪 + 端口区间占用 + 建议空闲端口）。
                                        // 内部做阻塞式系统调用（listening_pid），放到
                                        // blocking 线程池，避免占用 Tokio worker。
                                        let data = task.data.clone();
                                        match tokio::task::spawn_blocking(move || {
                                            aiagent_lifecycle::diagnose(&data)
                                        })
                                        .await
                                        {
                                            Ok(Ok(out)) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Ok(Err(err)) => {
                                                res_data = err;
                                            }
                                            Err(err) => {
                                                res_data = format!("诊断任务失败: {}", err);
                                            }
                                        }
                                    }
                                    12 => {
                                        // PTY_START
                                        let _ = handle_pty_start(
                                            &task.id,
                                            &task.data,
                                            pty_sessions_task,
                                            tx_task.clone(),
                                            config_task.clone(),
                                        )
                                        .await;
                                        return; // PTY runs in background long connection, does not yield instant TaskResult
                                    }
                                    61 => {
                                        // ONEPANEL_PROBE：探测本机是否安装 1Panel。
                                        // 只做只读检查（命令 / 目录 / 端口 / systemd），
                                        // 不读写 1Panel 的任何配置或数据。
                                        match execute_command_in(
                                            ONEPANEL_PROBE_SCRIPT,
                                            10,
                                            None,
                                        )
                                        .await
                                        {
                                            Ok((out, _)) => {
                                                successful = true;
                                                res_data = out;
                                            }
                                            Err(err) => {
                                                res_data = err;
                                            }
                                        }
                                    }
                                    _ => {
                                        res_data = format!("不支持的任务类型: {}", task.task_type);
                                    }
                                }

                                let delay = start_time.elapsed().as_millis() as i64;
                                let res_payload = TaskResultPayload {
                                    id: task.id.clone(),
                                    task_type: task.task_type,
                                    successful,
                                    data: res_data,
                                    delay,
                                    exit_code,
                                };
                                let _ = tx_task
                                    .send_normal(format_event(
                                        EVENT_AGENT_TASK_RESULT,
                                        &res_payload,
                                    ))
                                    .await;
                            });
                        }
                    } else if event == EVENT_DASHBOARD_PTY_INPUT {
                        if let Ok(input) = serde_json::from_value::<PtyInputPayload>(data) {
                            if let Some(session) = pty_sessions_clone.lock().unwrap().get(&input.id)
                            {
                                let _ = session.write(input.data.as_bytes());
                            }
                        }
                    } else if event == EVENT_DASHBOARD_PTY_RESIZE {
                        if let Ok(resize) = serde_json::from_value::<PtyResizePayload>(data) {
                            if let Some(session) =
                                pty_sessions_clone.lock().unwrap().get(&resize.id)
                            {
                                let _ = session.resize(resize.cols, resize.rows);
                            }
                        }
                    } else if event == EVENT_DASHBOARD_PTY_STOP {
                        if let Ok(stop) = serde_json::from_value::<PtyStopPayload>(data) {
                            pty_sessions_clone.lock().unwrap().remove(&stop.id);
                        }
                    }
                }
                SocketIOMessage::Raw(r) => {
                    // 处理服务器握手包
                    if r.starts_with('0') {
                        if config_clone.debug {
                            println!("[Agent] 收到握手包: {}", r);
                        }
                        // 发送 Socket.IO CONNECT
                        let _ = tx_clone.send_high("40".to_string()).await;
                        if config_clone.debug {
                            println!("[Agent] 发送 CONNECT: 40");
                        }
                    } else if r == "40{}" || r.starts_with("40{") {
                        // CONNECT ACK 收到，发送认证
                        if config_clone.debug {
                            println!("[Agent] 收到 CONNECT ACK: {}", r);
                        }

                        let hostname = hostname::get()
                            .map(|h| h.to_string_lossy().to_string())
                            .unwrap_or_else(|_| "unknown".to_string());

                        let auth = AuthPayload {
                            server_id: config_clone.server_id.clone(),
                            key: config_clone.agent_key.clone(),
                            hostname,
                            version: VERSION.to_string(),
                            platform: std::env::consts::OS.to_string(),
                            arch: normalized_agent_arch(),
                            capabilities: agent_capabilities(),
                        };

                        let msg = format_event(EVENT_AGENT_CONNECT, &auth);
                        let _ = tx_clone.send_high(msg).await;

                        if config_clone.debug {
                            println!("[Agent] 已发送认证信息");
                        }
                    }
                }
                _ => {}
            }
        }
        Err("WebSocket 读取循环结束".to_string())
    });

    // 连接看门狗：半开 TCP / 代理静默丢包时，读写任务可能永远等不到错误。
    // 认证阶段检查握手超时，认证后检查入站数据是否长期停更多久。
    let mut liveness_watchdog = tokio::time::interval(Duration::from_secs(5));
    liveness_watchdog.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    liveness_watchdog.tick().await;
    let connected_at = Instant::now();

    let conn_err = loop {
        tokio::select! {
            result = &mut write_task => {
                read_task.abort();
                break match result {
                    Ok(Err(err)) => Err(err),
                    Ok(Ok(())) => Err("写入任务已结束".to_string()),
                    Err(err) => Err(format!("写入任务异常退出: {}", err)),
                };
            }
            result = &mut read_task => {
                write_task.abort();
                break match result {
                    Ok(Err(err)) => Err(err),
                    Ok(Ok(())) => Err("读取任务已结束".to_string()),
                    Err(err) => Err(format!("读取任务异常退出: {}", err)),
                };
            }
            _ = liveness_watchdog.tick() => {
                let is_authenticated = *authenticated.lock().await;
                if !is_authenticated {
                    if connected_at.elapsed() >= WS_AUTH_TIMEOUT {
                        eprintln!(
                            "[Agent] WebSocket 连接 {} 秒内未完成认证，主动断开重连",
                            WS_AUTH_TIMEOUT.as_secs()
                        );
                        read_task.abort();
                        write_task.abort();
                        break Err(format!(
                            "WebSocket 认证超时（{} 秒）",
                            WS_AUTH_TIMEOUT.as_secs()
                        ));
                    }
                } else {
                    let last_ms = last_inbound_ms.load(Ordering::Relaxed);
                    let silent = inbound_epoch
                        .elapsed()
                        .saturating_sub(Duration::from_millis(last_ms));
                    let out_last_ms = last_outbound_ms.load(Ordering::Relaxed);
                    let out_silent = outbound_epoch
                        .elapsed()
                        .saturating_sub(Duration::from_millis(out_last_ms));
                    if silent >= WS_INBOUND_TIMEOUT {
                        eprintln!(
                            "[Agent] WebSocket 已 {} 秒未收到服务端数据，判定连接失效，主动重连",
                            silent.as_secs()
                        );
                        read_task.abort();
                        write_task.abort();
                        break Err(format!(
                            "WebSocket 心跳超时（{} 秒无入站数据）",
                            silent.as_secs()
                        ));
                    }
                    if out_silent >= WS_OUTBOUND_TIMEOUT {
                        eprintln!(
                            "[Agent] WebSocket 已 {} 秒无法写出数据，判定写入卡死，主动重连",
                            out_silent.as_secs()
                        );
                        read_task.abort();
                        write_task.abort();
                        break Err(format!(
                            "WebSocket 写入超时（{} 秒无写出）",
                            out_silent.as_secs()
                        ));
                    }
                }
            }
        }
    };

    // 主连接断开：残留的 PTY shell 已无任何管理方（浏览器通道随连接失效），
    // 全部终止，防止孤儿进程与泄漏（Drop 会 kill 子进程）。
    let stale: Vec<String> = pty_sessions
        .lock()
        .unwrap()
        .keys()
        .cloned()
        .collect();
    for key in stale {
        pty_sessions.lock().unwrap().remove(&key);
    }
    conn_err
}

// Helpers

// handle_server_action 处理面板下发的服务器动作（reboot/restart/shutdown）。
async fn handle_server_action(action: &str) -> Result<String, String> {
    let command: &str = match action {
        "reboot" | "restart" => {
            if cfg!(target_os = "windows") {
                "shutdown /r /t 0"
            } else {
                "shutdown -r now"
            }
        }
        "shutdown" => {
            if cfg!(target_os = "windows") {
                "shutdown /s /t 0"
            } else {
                "shutdown -h now"
            }
        }
        other => return Err(format!("不支持的动作: {}", other)),
    };
    // Linux 下 Agent 可能非 root：先直接执行，失败再尝试 sudo
    let result = match execute_command(command, 15).await {
        Ok((out, _)) => Ok(out),
        Err(e) => Err(e),
    };
    if result.is_err() && !cfg!(target_os = "windows") {
        match execute_command(&format!("sudo {}", command), 15).await {
            Ok((out, _)) => Ok(out),
            Err(e) => Err(e),
        }
    } else {
        result
    }
}

/// 解码子进程输出字节：优先 UTF-8；Windows 上 cmd/PowerShell 默认使用 OEM 代码页
/// （简体中文为 GBK），非 UTF-8 字节直接 read_to_string 会失败并导致输出整体丢失，
/// 因此回退到 GBK 解码；其他平台用 lossy 兜底，保证不丢内容。
#[cfg(target_os = "windows")]
fn decode_output(bytes: &[u8]) -> String {
    if let Ok(s) = std::str::from_utf8(bytes) {
        return s.to_string();
    }
    let (decoded, _, _) = encoding_rs::GBK.decode(bytes);
    decoded.into_owned()
}

#[cfg(not(target_os = "windows"))]
fn decode_output(bytes: &[u8]) -> String {
    String::from_utf8_lossy(bytes).into_owned()
}

/// 反转义 CLIXML 文本节点里的 XML 实体。
fn unescape_xml(s: &str) -> String {
    s.replace("&lt;", "<")
        .replace("&gt;", ">")
        .replace("&quot;", "\"")
        .replace("&apos;", "'")
        .replace("&amp;", "&")
}

/// PowerShell 在 stdout 被重定向且未指定 `-OutputFormat Text` 时，会把 Error/Progress
/// 流序列化为 CLIXML（以 `#< CLIXML` 开头的 XML 文档），污染命令输出。这里做防御性清洗：
/// 若整体是 CLIXML 文档，抽取其中 `<S S="...">` 文本节点并反转义；无法解析时原样返回。
fn scrub_clixml(text: String) -> String {
    if !text.trim_start().starts_with("#< CLIXML") {
        return text;
    }
    let mut out = String::new();
    let mut pos = 0usize;
    while let Some(rel) = text[pos..].find("<S S=\"") {
        let tag_start = pos + rel;
        let Some(gt_rel) = text[tag_start..].find('>') else {
            break;
        };
        let content_start = tag_start + gt_rel + 1;
        let Some(end_rel) = text[content_start..].find("</S>") else {
            break;
        };
        out.push_str(&unescape_xml(&text[content_start..content_start + end_rel]));
        pos = content_start + end_rel + 4;
    }
    if out.trim().is_empty() {
        return text;
    }
    out
}

/// 单条命令保留的输出上限（stdout+stderr 合计）。超出部分丢弃但会显式标注，
/// 避免 `docker logs` / `journalctl` 这类命令把几百 MB 塞进一帧 WebSocket
/// 并连带写满 SQLite 任务表与 MCP 响应。
const COMMAND_OUTPUT_LIMIT: usize = 256 * 1024;

/// 超限时保留的头部配额。诊断命令时最有价值的信息通常在**尾部**（报错、
/// 退出摘要），因此头尾都留：头部 1/4，尾部 3/4，中间用标注省略。
const COMMAND_OUTPUT_HEAD: usize = COMMAND_OUTPUT_LIMIT / 4;

/// 子进程单次 read 的缓冲大小。
const COMMAND_READ_CHUNK: usize = 16 * 1024;

/// 采集到的命令输出：按字节到达顺序拼接，超出上限后保留头尾、丢弃中段。
#[derive(Default)]
struct CommandOutput {
    head: Vec<u8>,
    tail: std::collections::VecDeque<u8>,
    dropped: usize,
}

impl CommandOutput {
    fn push(&mut self, bytes: &[u8]) {
        if bytes.is_empty() {
            return;
        }
        let mut rest = bytes;
        if self.head.len() < COMMAND_OUTPUT_HEAD {
            let take = (COMMAND_OUTPUT_HEAD - self.head.len()).min(rest.len());
            self.head.extend_from_slice(&rest[..take]);
            rest = &rest[take..];
        }
        if rest.is_empty() {
            return;
        }
        let tail_limit = COMMAND_OUTPUT_LIMIT - COMMAND_OUTPUT_HEAD;
        self.tail.extend(rest);
        while self.tail.len() > tail_limit {
            // 一次丢一小段，避免逐字节 pop_front 的重复开销。
            let excess = self.tail.len() - tail_limit;
            let chunk = excess.min(COMMAND_READ_CHUNK);
            for _ in 0..chunk {
                self.tail.pop_front();
            }
            self.dropped += chunk;
        }
    }

    fn finish(self) -> String {
        // 只有头部真的被截断时才需要处理尾部的半个字符；否则完整保留。
        let head_truncated = self.dropped > 0 || !self.tail.is_empty();
        let head = if head_truncated {
            trim_utf8_tail(&self.head)
        } else {
            &self.head[..]
        };
        let mut tail_bytes: Vec<u8> = self.tail.into_iter().collect();
        if self.dropped > 0 {
            tail_bytes = trim_utf8_head(&tail_bytes).to_vec();
        }
        let head_text = decode_output(head);
        let tail_text = decode_output(&tail_bytes);
        let text = if self.dropped > 0 {
            format!(
                "{}\n...[输出已截断：中间省略 {} 字节（上限 {} 字节，保留首尾）。如需完整内容请用 grep/head/tail 或重定向到文件]...\n{}",
                head_text, self.dropped, COMMAND_OUTPUT_LIMIT, tail_text
            )
        } else {
            format!("{}{}", head_text, tail_text)
        };
        scrub_clixml(text)
    }
}

/// 去掉末尾**不完整**的 UTF-8 序列（截断点可能落在多字节字符中间）。
///
/// 只在不完整时裁剪：若末尾本身就是完整字符（例如命令输出恰好以「中」结尾），
/// 必须原样保留。早期实现无条件后退到前导字节之前，会把完整的多字节字符整段丢掉。
fn trim_utf8_tail(bytes: &[u8]) -> &[u8] {
    // 向前找到最后一个可能的字符起始字节（非续字节 10xxxxxx）。
    let mut lead = bytes.len();
    while lead > 0 && (bytes[lead - 1] & 0xC0) == 0x80 {
        lead -= 1;
    }
    if lead == 0 {
        // 全是续字节：没有可用的字符起始，整体丢弃（畸形输入）。
        return &bytes[bytes.len()..];
    }
    let start = lead - 1;
    let expected = match bytes[start] {
        0x00..=0x7F => 1,
        0xC0..=0xDF => 2,
        0xE0..=0xEF => 3,
        0xF0..=0xF7 => 4,
        _ => {
            // 非法前导字节：保守保留到它之前。
            return &bytes[..start];
        }
    };
    if bytes.len() - start >= expected {
        // 该字符完整（或尾部还有别的完整内容），不裁剪。
        bytes
    } else {
        &bytes[..start]
    }
}

/// 去掉开头不完整的 UTF-8 续字节（丢弃中段后可能从字符中间开始）。
fn trim_utf8_head(bytes: &[u8]) -> &[u8] {
    let mut start = 0;
    while start < bytes.len() && (bytes[start] & 0xC0) == 0x80 {
        start += 1;
    }
    &bytes[start..]
}

/// 结束子进程（含其派生的整棵进程树）。
///
/// Agent 以 `process_group(0)` 启动子进程，因此子进程自身即为进程组组长（pgid == pid）。
/// 只 `kill` 直接子进程会让 `sh -c` 里的后台孙进程被 reparent 到 init 后继续运行，
/// 留下持端口/写文件的孤儿进程。
async fn terminate_command_tree(child: &mut tokio::process::Child) {
    let pid = child.id();
    #[cfg(unix)]
    if let Some(pid) = pid {
        if pid <= i32::MAX as u32 && pid != 0 {
            // 负值即「发给整个进程组」；ESRCH 表示已退出，忽略返回值。
            unsafe {
                libc::kill(-(pid as i32), libc::SIGKILL);
            }
        }
    }
    #[cfg(target_os = "windows")]
    if let Some(pid) = pid {
        // TerminateProcess 只结束直接子进程；cmd /C 派生出的子进程需要 /T 才一并结束。
        let _ = tokio::process::Command::new("taskkill")
            .args(["/F", "/T", "/PID", &pid.to_string()])
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status()
            .await;
    }
    let _ = child.start_kill();
    let _ = child.wait().await;
}

/// 执行一条 shell 命令并返回（合并后的输出, 退出码）。
///
/// 关键设计（此前版本在这三点上有致命缺陷）：
/// 1. stdout/stderr **并发读取**。先 `wait()` 再读管道会在子进程输出超过管道缓冲
///    （Linux 默认 64KB）时互等死锁，命令只能等满超时才返回；
/// 2. 超时后杀掉**整个进程组**，避免 `sh -c` 的后台孙进程泄漏；
/// 3. 输出按上限截断并显式标注，超时也会带回已产生的部分输出。
async fn execute_command_in(
    command: &str,
    timeout_secs: u64,
    cwd: Option<&str>,
) -> Result<(String, Option<i32>), String> {
    if command.trim().is_empty() {
        return Err("命令不能为空".to_string());
    }

    let mut cmd = if cfg!(target_os = "windows") {
        let mut c = tokio::process::Command::new("cmd");
        c.args(["/C", command]);
        c
    } else {
        let mut c = tokio::process::Command::new("sh");
        c.args(["-c", command]);
        c
    };

    if let Some(dir) = cwd.map(str::trim).filter(|d| !d.is_empty()) {
        cmd.current_dir(dir);
    }

    // 独立进程组：超时/取消时能一次性回收整棵树。
    #[cfg(unix)]
    {
        cmd.process_group(0);
    }

    cmd.stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped())
        .stdin(std::process::Stdio::null());

    let mut child = cmd.spawn().map_err(|e| format!("Spawn failed: {}", e))?;

    // 两条管道各起一个读取任务，统一投递到 collector，保持字节到达顺序
    // （stdout 与 stderr 交错时顺序不乱，报错位置与终端里一致）。
    let (chunk_tx, mut chunk_rx) = mpsc::channel::<Vec<u8>>(64);
    let mut readers = Vec::new();
    if let Some(mut stdout) = child.stdout.take() {
        let tx = chunk_tx.clone();
        readers.push(tokio::spawn(async move {
            let mut buf = vec![0u8; COMMAND_READ_CHUNK];
            loop {
                match tokio::io::AsyncReadExt::read(&mut stdout, &mut buf).await {
                    Ok(0) => break,
                    Ok(n) => {
                        if tx.send(buf[..n].to_vec()).await.is_err() {
                            break;
                        }
                    }
                    Err(_) => break,
                }
            }
        }));
    }
    if let Some(mut stderr) = child.stderr.take() {
        let tx = chunk_tx.clone();
        readers.push(tokio::spawn(async move {
            let mut buf = vec![0u8; COMMAND_READ_CHUNK];
            loop {
                match tokio::io::AsyncReadExt::read(&mut stderr, &mut buf).await {
                    Ok(0) => break,
                    Ok(n) => {
                        if tx.send(buf[..n].to_vec()).await.is_err() {
                            break;
                        }
                    }
                    Err(_) => break,
                }
            }
        }));
    }
    drop(chunk_tx);

    let collector = tokio::spawn(async move {
        let mut output = CommandOutput::default();
        while let Some(chunk) = chunk_rx.recv().await {
            output.push(&chunk);
        }
        output.finish()
    });

    let timeout_duration = if timeout_secs == 0 { 60 } else { timeout_secs };
    let wait_result = tokio::time::timeout(
        Duration::from_secs(timeout_duration),
        child.wait(),
    )
    .await;

    let status = match wait_result {
        Ok(Ok(status)) => status,
        Ok(Err(e)) => {
            terminate_command_tree(&mut child).await;
            return Err(format!("Wait failed: {}", e));
        }
        Err(_) => {
            terminate_command_tree(&mut child).await;
            // 进程已死，管道随即 EOF，读取任务会立刻结束，这里带上已产生的输出。
            let partial = tokio::time::timeout(Duration::from_secs(5), collector)
                .await
                .ok()
                .and_then(|r| r.ok())
                .unwrap_or_default();
            for handle in readers {
                let _ = handle.await;
            }
            let suffix = if partial.trim().is_empty() {
                String::new()
            } else {
                format!("\n--- 超时前已产生的输出 ---\n{}", partial)
            };
            return Err(format!(
                "Command timed out after {}s（已终止进程组）{}",
                timeout_duration, suffix
            ));
        }
    };

    // 正常退出后仍需等读取任务把管道读干净，否则会丢掉末尾输出。
    for handle in readers {
        let _ = handle.await;
    }
    let output = collector.await.unwrap_or_default();

    // 非零退出码不再视为执行错误：命令确实跑完并可能产出了有效输出，
    // 由上层（面板/AI）依据 exit_code 自行判断。仅 spawn/wait 失败或
    // 超时才算硬错误。
    Ok((output, status.code()))
}

async fn execute_command(command: &str, timeout_secs: u64) -> Result<(String, Option<i32>), String> {
    execute_command_in(command, timeout_secs, None).await
}

#[derive(Deserialize, Debug)]
struct NetworkQualityProbeRequest {
    targets: Vec<NetworkQualityTarget>,
    timeout_ms: Option<u64>,
}

async fn handle_network_quality_probe(data: &str) -> Result<String, String> {
    let request: NetworkQualityProbeRequest =
        serde_json::from_str(data).map_err(|e| format!("解析网络质量探测请求失败: {}", e))?;
    if request.targets.is_empty() {
        return Err("网络质量探测目标为空".to_string());
    }

    let timeout_ms = request.timeout_ms.unwrap_or(2500).clamp(200, 10000);
    let targets: Vec<NetworkQualityTarget> = request.targets.into_iter().take(12).collect();
    let mut handles = Vec::new();

    for target in targets {
        handles.push(tokio::spawn(async move {
            probe_network_quality_target(target, timeout_ms).await
        }));
    }

    let mut results = Vec::new();
    for handle in handles {
        match handle.await {
            Ok(result) => results.push(result),
            Err(err) => results.push(NetworkQualityProbeResult {
                id: None,
                name: "unknown".to_string(),
                host: "".to_string(),
                port: 0,
                success: false,
                latency_ms: None,
                error: Some(format!("探测任务失败: {}", err)),
            }),
        }
    }

    let response = NetworkQualityProbeResponse {
        checked_at: chrono::Utc::now().to_rfc3339(),
        results,
    };
    serde_json::to_string(&response).map_err(|e| format!("序列化网络质量探测结果失败: {}", e))
}

async fn probe_network_quality_target(
    target: NetworkQualityTarget,
    timeout_ms: u64,
) -> NetworkQualityProbeResult {
    let port = target.port.unwrap_or(80);
    let started = Instant::now();
    let connect = TcpStream::connect((target.host.as_str(), port));

    match tokio::time::timeout(Duration::from_millis(timeout_ms), connect).await {
        Ok(Ok(stream)) => {
            drop(stream);
            NetworkQualityProbeResult {
                id: target.id,
                name: target.name,
                host: target.host,
                port,
                success: true,
                latency_ms: Some(started.elapsed().as_secs_f64() * 1000.0),
                error: None,
            }
        }
        Ok(Err(err)) => NetworkQualityProbeResult {
            id: target.id,
            name: target.name,
            host: target.host,
            port,
            success: false,
            latency_ms: None,
            error: Some(err.to_string()),
        },
        Err(_) => NetworkQualityProbeResult {
            id: target.id,
            name: target.name,
            host: target.host,
            port,
            success: false,
            latency_ms: None,
            error: Some("TCP connect timeout".to_string()),
        },
    }
}

async fn handle_upgrade(_task_id: &str, data: &str, config: &Config) -> Result<String, String> {
    sleep(Duration::from_secs(1)).await;
    println!("[Upgrade] 开始安排自更新流程...");

    let payload = serde_json::from_str::<UpgradePayload>(data).unwrap_or_default();
    let download_url = resolve_upgrade_download_url(config, &payload)?;
    let expected_sha256 = normalize_sha256(payload.sha256.as_deref())?;
    schedule_self_update(&download_url, &expected_sha256)?;

    Ok(format!(
        "自更新已在后台安排，下载地址: {}（sha256 {}…）",
        download_url,
        &expected_sha256[..12]
    ))
}

fn resolve_upgrade_download_url(
    config: &Config,
    payload: &UpgradePayload,
) -> Result<String, String> {
    if let Some(raw) = payload.download_url.as_deref() {
        return validate_download_url(raw);
    }

    let base = payload
        .download_base_url
        .as_deref()
        .map(str::trim)
        .filter(|v| !v.is_empty())
        .map(|v| v.trim_end_matches('/').to_string())
        .unwrap_or_else(|| format!("{}/agent", config.server_url.trim_end_matches('/')));

    validate_download_url(&format!("{}/{}", base, agent_binary_filename()?))
}

fn validate_download_url(raw: &str) -> Result<String, String> {
    let value = raw.trim();
    let parsed = url::Url::parse(value).map_err(|e| format!("升级下载地址无效: {}", e))?;
    match parsed.scheme() {
        "http" | "https" => Ok(value.to_string()),
        other => Err(format!("不支持的升级下载协议: {}", other)),
    }
}

fn agent_binary_filename() -> Result<&'static str, String> {
    if cfg!(target_os = "windows") {
        return Ok("agent-windows-amd64.exe");
    }
    if cfg!(target_os = "macos") {
        return match normalized_agent_arch().as_str() {
            "amd64" => Ok("agent-darwin-amd64"),
            "arm64" => Ok("agent-darwin-arm64"),
            other => Err(format!("不支持的 Agent 架构: {}", other)),
        };
    }
    match normalized_agent_arch().as_str() {
        "amd64" => Ok("agent-linux-amd64"),
        "arm64" => Ok("agent-linux-arm64"),
        other => Err(format!("不支持的 Agent 架构: {}", other)),
    }
}

fn normalized_agent_arch() -> String {
    match std::env::consts::ARCH {
        "x86_64" | "amd64" => "amd64".to_string(),
        "aarch64" | "arm64" => "arm64".to_string(),
        other => other.to_string(),
    }
}

// upgrade_result_file_path 后台自更新脚本写入结果文件的固定路径。
fn upgrade_result_file_path() -> PathBuf {
    if cfg!(target_os = "windows") {
        std::env::temp_dir().join("api-monitor-agent-upgrade-result.json")
    } else {
        PathBuf::from("/tmp/api-monitor-agent-upgrade-result.json")
    }
}

// take_upgrade_status_file 读取自更新结果文件（脚本下载/替换成功或失败后写入），
// 读后删除，返回 {state, version|error} 供主循环上报面板。
fn take_upgrade_status_file() -> Option<serde_json::Value> {
    let path = upgrade_result_file_path();
    let raw = fs::read_to_string(&path).ok()?;
    let value: serde_json::Value = serde_json::from_str(&raw).ok()?;
    let _ = fs::remove_file(&path);
    Some(value)
}

/// 服务托管后端标识:macOS 用 launchd,其余 unix 用 systemd。自更新 / 自卸载
/// 脚本据此选择停服、装二进制、重启的方式(脚本会读到 SERVICE_KIND 变量)。
#[cfg(target_os = "macos")]
const SERVICE_KIND: &str = "launchd";
#[cfg(all(not(target_os = "windows"), not(target_os = "macos")))]
const SERVICE_KIND: &str = "systemd";

/// macOS LaunchDaemon 约定:label 与 plist 路径。安装脚本、Agent 自更新 / 自卸载
/// 脚本以及 CLI `install` / `uninstall` 必须共用同一份,否则会各写各的 plist。
/// 这几个常量只在 non-Windows 的脚本渲染路径里使用,Windows 构建下必须一并排除,
/// 否则 `-D warnings` 会把 dead_code 变成编译错误。
#[cfg(not(target_os = "windows"))]
const MACOS_LAUNCHD_LABEL: &str = "com.apimonitor.agent";
#[cfg(not(target_os = "windows"))]
const MACOS_LAUNCHD_PLIST: &str = "/Library/LaunchDaemons/com.apimonitor.agent.plist";

fn schedule_self_update(download_url: &str, expected_sha256: &str) -> Result<(), String> {
    let exe_path =
        std::env::current_exe().map_err(|e| format!("获取当前 Agent 路径失败: {}", e))?;
    let timestamp_ms = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis();

    if cfg!(target_os = "windows") {
        schedule_self_update_windows(
            &exe_path,
            download_url,
            expected_sha256,
            timestamp_ms,
        )
    } else {
        schedule_self_update_unix(&exe_path, download_url, expected_sha256, timestamp_ms)
    }
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn schedule_self_uninstall() -> Result<(), String> {
    let exe_path =
        std::env::current_exe().map_err(|e| format!("获取当前 Agent 路径失败: {}", e))?;
    let install_dir = exe_path
        .parent()
        .ok_or_else(|| "无法获取 Agent 安装目录".to_string())?;
    validate_self_uninstall_dir(install_dir)?;

    let timestamp_ms = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis();
    let script_path =
        std::env::temp_dir().join(format!("api-monitor-agent-uninstall-{}.sh", timestamp_ms));
    let agent_pid = std::process::id();
    let script = render_self_uninstall_script(install_dir, &script_path, agent_pid, SERVICE_KIND);
    fs::write(&script_path, script).map_err(|e| format!("写入卸载脚本失败: {}", e))?;

    // systemd-run 只在 Linux 存在;macOS 无此命令,直接走 nohup 分离进程。
    #[cfg(target_os = "linux")]
    {
        let unit_name = format!("api-monitor-agent-uninstall-{}", timestamp_ms);
        if let Ok(status) = Command::new("systemd-run")
            .args([
                "--unit",
                &unit_name,
                "--collect",
                "--quiet",
                "sh",
                &script_path.to_string_lossy(),
            ])
            .status()
        {
            if status.success() {
                return Ok(());
            }
        }
    }

    Command::new("sh")
        .args([
            "-c",
            &format!(
                "nohup sh {} >/tmp/api-monitor-agent-uninstall.log 2>&1 &",
                sh_quote(&script_path.to_string_lossy())
            ),
        ])
        .spawn()
        .map_err(|e| format!("启动 Agent 卸载进程失败: {}", e))?;
    Ok(())
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn validate_self_uninstall_dir(install_dir: &std::path::Path) -> Result<(), String> {
    let expected = std::path::Path::new("/opt/api-monitor-agent");
    if install_dir != expected {
        return Err(format!(
            "拒绝清理非标准 Agent 安装目录: {}",
            install_dir.display()
        ));
    }
    Ok(())
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn render_self_uninstall_script(
    install_dir: &std::path::Path,
    script_path: &std::path::Path,
    agent_pid: u32,
    service_kind: &str,
) -> String {
    format!(
        r#"#!/bin/sh
set -eu
LOG="/tmp/api-monitor-agent-uninstall.log"
exec >>"$LOG" 2>&1
echo "API Monitor Agent uninstall started at $(date)"
INSTALL_DIR={install_dir}
SCRIPT_PATH={script_path}
AGENT_PID={agent_pid}
SERVICE_KIND={service_kind}
LAUNCHD_LABEL={launchd_label}
LAUNCHD_PLIST={launchd_plist}

if [ "$(id -u)" -eq 0 ]; then
    SUDO=""
elif command -v sudo >/dev/null 2>&1; then
    SUDO="sudo"
else
    echo "Error: Agent uninstall needs root or sudo"
    exit 1
fi

case "$INSTALL_DIR" in
    "/opt/api-monitor-agent") ;;
    *)
        echo "Error: unsafe Agent install directory"
        exit 1
        ;;
esac

# Give the Agent enough time to return the accepted task result before its
# control connection is stopped.
sleep 2
if [ "$SERVICE_KIND" = "launchd" ]; then
    # macOS:先摘掉 launchd 服务与 plist,再删安装目录。服务仍注册时 KeepAlive
    # 会立刻把旧进程重新拉起,所以顺序不能反。
    $SUDO launchctl bootout "system/$LAUNCHD_LABEL" >/dev/null 2>&1 || true
    $SUDO launchctl unload "$LAUNCHD_PLIST" >/dev/null 2>&1 || true
    $SUDO kill "$AGENT_PID" 2>/dev/null || true
    $SUDO rm -f "$LAUNCHD_PLIST"
    $SUDO rm -rf -- "$INSTALL_DIR"
elif command -v systemctl >/dev/null 2>&1 && systemctl list-unit-files api-monitor-agent.service >/dev/null 2>&1; then
    # Defensive cleanup: the control plane normally removes these resources
    # first, but self-uninstall must never leave a publishable proxy service
    # running if the orchestration sequence was interrupted.
    for UNIT_PATH in /etc/systemd/system/api-monitor-proxy@*.service; do
        [ -e "$UNIT_PATH" ] || continue
        UNIT_NAME="$(basename "$UNIT_PATH")"
        $SUDO systemctl disable --now "$UNIT_NAME" || true
        $SUDO rm -f -- "$UNIT_PATH"
    done
    $SUDO systemctl disable --now api-monitor-cloudflared.service 2>/dev/null || true
    $SUDO rm -f /etc/systemd/system/api-monitor-cloudflared.service
    $SUDO rm -rf -- "$INSTALL_DIR/runtimes"
    $SUDO rm -rf -- /opt/api-monitor/proxy /etc/api-monitor/proxy /var/lib/api-monitor/proxy
    $SUDO rm -rf -- /opt/api-monitor/cloudflared /etc/api-monitor/cloudflared
    $SUDO rm -rf -- /opt/api-monitor-relay /etc/api-monitor-relay
    $SUDO rm -rf -- /opt/api-monitor-auth-proxy /opt/api-monitor-stun
    $SUDO systemctl disable --now api-monitor-relay.service 2>/dev/null || true
    $SUDO rm -f /etc/systemd/system/api-monitor-relay.service
    # Remove only the now-empty managed parent. rmdir deliberately preserves it
    # if another API Monitor component still owns files below it.
    $SUDO rmdir /opt/api-monitor 2>/dev/null || true

    # Remove the durable installation before stopping the running process. The
    # control plane treats the socket disconnect as the uninstall confirmation,
    # so the unit and install directory must already be gone at that point.
    $SUDO systemctl disable api-monitor-agent.service || true
    $SUDO rm -f /etc/systemd/system/api-monitor-agent.service /usr/lib/systemd/system/api-monitor-agent.service
    $SUDO rm -rf /etc/systemd/system/api-monitor-agent.service.d
    $SUDO rm -rf -- "$INSTALL_DIR"
    $SUDO systemctl stop api-monitor-agent.service || true
    $SUDO systemctl daemon-reload || true
    $SUDO systemctl reset-failed api-monitor-agent.service 2>/dev/null || true
else
    $SUDO rm -rf -- "$INSTALL_DIR"
    $SUDO kill "$AGENT_PID" 2>/dev/null || true
fi

rm -f -- "$SCRIPT_PATH"
echo "API Monitor Agent uninstall completed at $(date)"
"#,
        install_dir = sh_quote(&install_dir.to_string_lossy()),
        script_path = sh_quote(&script_path.to_string_lossy()),
        agent_pid = agent_pid,
        service_kind = sh_quote(service_kind),
        launchd_label = sh_quote(MACOS_LAUNCHD_LABEL),
        launchd_plist = sh_quote(MACOS_LAUNCHD_PLIST),
    )
}

#[cfg(not(any(target_os = "linux", target_os = "macos")))]
fn schedule_self_uninstall() -> Result<(), String> {
    Err("当前平台暂不支持 Agent 自卸载".to_string())
}

#[cfg(target_os = "windows")]
fn schedule_self_update_windows(
    exe_path: &std::path::Path,
    download_url: &str,
    expected_sha256: &str,
    timestamp_ms: u128,
) -> Result<(), String> {
    let install_dir = exe_path
        .parent()
        .ok_or_else(|| "无法获取 Agent 安装目录".to_string())?;
    let script_path =
        std::env::temp_dir().join(format!("api-monitor-agent-upgrade-{}.ps1", timestamp_ms));
    // 注意：下载临时文件名必须以 .exe 结尾。PowerShell 5.1 无法直接运行
    // 非 .exe 后缀的文件（如 .download），`& $TempAgentPath --version` 会报
    // "Cannot run a document in the middle of a pipeline"，导致自更新中止。
    let temp_agent = install_dir.join("api-monitor-agent.new.exe");
    let launch_vbs = install_dir.join("launch.vbs");
    let agent_pid = std::process::id();

    let script = format!(
        r#"$ErrorActionPreference = "Stop"
$LogPath = Join-Path $env:TEMP "api-monitor-agent-upgrade.log"
Start-Transcript -Path $LogPath -Append | Out-Null
Write-Host "API Monitor Agent self-update started at $(Get-Date -Format o)"
$AgentPath = {agent_path}
$TempAgentPath = {temp_agent}
$DownloadUrl = {download_url}
$ExpectedSha256 = {expected_sha256}
$LaunchVbs = {launch_vbs}
$AgentPid = {agent_pid}
$ResultPath = Join-Path $env:TEMP "api-monitor-agent-upgrade-result.json"

function Write-UpgradeResult([string]$state, [string]$detail) {{
    $payload = @{{ state = $state; error = $detail }}
    if ($state -eq "succeeded") {{
        Remove-Item $payload.error -ErrorAction SilentlyContinue
        $payload = @{{ state = $state; version = $detail }}
    }}
    try {{
        Set-Content -Path $ResultPath -Value ($payload | ConvertTo-Json -Compress) -Encoding UTF8 -ErrorAction SilentlyContinue
    }} catch {{}}
}}

try {{
    if (Test-Path $TempAgentPath) {{
        Remove-Item -Path $TempAgentPath -Force -ErrorAction SilentlyContinue
    }}
    Invoke-WebRequest -Uri $DownloadUrl -OutFile $TempAgentPath -UseBasicParsing

    # 完整性校验必须在执行之前：没有它，拿到面板控制权的一方只要把
    # DownloadUrl 指向自己的地址，就能让所有主机执行任意二进制。
    $actualSha256 = (Get-FileHash -Path $TempAgentPath -Algorithm SHA256).Hash.ToLower()
    if ($actualSha256 -ne $ExpectedSha256) {{
        Write-UpgradeResult "failed" "Agent 二进制校验失败：期望 $ExpectedSha256，实际 $actualSha256"
        exit 1
    }}

    $newVersion = (& $TempAgentPath --version 2>&1 | Select-Object -Last 1)

    Start-Sleep -Seconds 2
    # launch.vbs 现在是自动重启的守护循环，先停掉它，避免停掉 Agent 后它又把旧二进制拉起来。
    Get-CimInstance Win32_Process -Filter "Name = 'wscript.exe'" -ErrorAction SilentlyContinue |
        Where-Object {{ $_.CommandLine -and $_.CommandLine -like "*$LaunchVbs*" }} |
        ForEach-Object {{ Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }}
    $running = Get-Process -Id $AgentPid -ErrorAction SilentlyContinue
    if ($running) {{
        Write-Host "Stopping current Agent PID $AgentPid"
        Stop-Process -Id $AgentPid -Force -ErrorAction SilentlyContinue
        Wait-Process -Id $AgentPid -Timeout 10 -ErrorAction SilentlyContinue
    }}

    for ($i = 0; $i -lt 20; $i++) {{
        if (!(Get-Process -Id $AgentPid -ErrorAction SilentlyContinue)) {{
            break
        }}
        Start-Sleep -Milliseconds 500
    }}

    if (Get-Process -Id $AgentPid -ErrorAction SilentlyContinue) {{
        throw "current Agent process did not stop"
    }}

    if (Test-Path $AgentPath) {{
        for ($i = 0; $i -lt 20; $i++) {{
            try {{
                Remove-Item -Path $AgentPath -Force
                break
            }} catch {{
                if ($i -eq 19) {{ throw }}
                Start-Sleep -Milliseconds 500
            }}
        }}
    }}
    Move-Item -Path $TempAgentPath -Destination $AgentPath -Force

    if (Test-Path $LaunchVbs) {{
        Start-Process -FilePath "wscript.exe" -ArgumentList "`"$LaunchVbs`"" -WindowStyle Hidden
    }} else {{
        Start-Process -FilePath $AgentPath -ArgumentList "-b" -WindowStyle Hidden
    }}
    Write-UpgradeResult "succeeded" "$newVersion"
    Write-Host "API Monitor Agent self-update completed"
}} catch {{
    Write-UpgradeResult "failed" $_.Exception.Message
    Write-Host "API Monitor Agent self-update failed: $_"
    exit 1
}} finally {{
    Stop-Transcript | Out-Null
}}
"#,
        agent_path = ps_quote(&exe_path.to_string_lossy()),
        temp_agent = ps_quote(&temp_agent.to_string_lossy()),
        download_url = ps_quote(download_url),
        expected_sha256 = ps_quote(expected_sha256),
        launch_vbs = ps_quote(&launch_vbs.to_string_lossy()),
        agent_pid = agent_pid,
    );
    fs::write(&script_path, script).map_err(|e| format!("写入升级脚本失败: {}", e))?;
    Command::new("powershell")
        .args([
            "-NoProfile",
            "-ExecutionPolicy",
            "Bypass",
            "-WindowStyle",
            "Hidden",
            "-File",
            &script_path.to_string_lossy(),
        ])
        .spawn()
        .map_err(|e| format!("启动 Windows 自更新进程失败: {}", e))?;
    Ok(())
}

#[cfg(not(target_os = "windows"))]
fn schedule_self_update_windows(
    _exe_path: &std::path::Path,
    _download_url: &str,
    _expected_sha256: &str,
    _timestamp_ms: u128,
) -> Result<(), String> {
    Err("Windows self-update is not available on this platform".to_string())
}

#[cfg(not(target_os = "windows"))]
fn render_self_update_unix_script(
    exe_path: &std::path::Path,
    download_url: &str,
    expected_sha256: &str,
    service_kind: &str,
) -> String {
    let agent_pid = std::process::id();
    format!(
        r#"#!/bin/sh
set -eu
LOG="/tmp/api-monitor-agent-upgrade.log"
RESULT_FILE="/tmp/api-monitor-agent-upgrade-result.json"
exec >>"$LOG" 2>&1
echo "API Monitor Agent self-update started at $(date)"
AGENT_PATH={agent_path}
DOWNLOAD_URL={download_url}
EXPECTED_SHA256={expected_sha256}
AGENT_PID={agent_pid}
SERVICE_KIND={service_kind}
LAUNCHD_LABEL={launchd_label}
LAUNCHD_PLIST={launchd_plist}
TMP_AGENT="$(mktemp /tmp/api-monitor-agent.XXXXXX)"
cleanup() {{
    rm -f "$TMP_AGENT"
}}
trap cleanup EXIT

write_result_failed() {{
    msg="$1"
    printf '{{"state":"failed","error":"%s"}}' "$msg" > "$RESULT_FILE" 2>/dev/null || true
}}

if command -v curl >/dev/null 2>&1; then
    curl -fL --retry 3 --connect-timeout 20 -o "$TMP_AGENT" "$DOWNLOAD_URL" || {{ write_result_failed "下载 Agent 二进制失败，请检查面板下载地址与网络连通性"; exit 1; }}
elif command -v wget >/dev/null 2>&1; then
    wget -O "$TMP_AGENT" "$DOWNLOAD_URL" || {{ write_result_failed "下载 Agent 二进制失败，请检查面板下载地址与网络连通性"; exit 1; }}
else
    write_result_failed "curl 与 wget 均不可用"
    exit 1
fi

# 完整性校验必须在 chmod/执行之前。没有校验，拿到面板控制权的一方只要把
# DOWNLOAD_URL 指向自己的地址，就能让所有主机执行任意二进制 —— 那是全机 RCE。
# sha256sum / shasum 都不可用时按失败处理，绝不"跳过校验继续装"。
if command -v sha256sum >/dev/null 2>&1; then
    ACTUAL_SHA256="$(sha256sum "$TMP_AGENT" | awk '{{print $1}}')"
elif command -v shasum >/dev/null 2>&1; then
    ACTUAL_SHA256="$(shasum -a 256 "$TMP_AGENT" | awk '{{print $1}}')"
else
    write_result_failed "缺少 sha256sum/shasum，无法校验下载的 Agent 二进制"
    exit 1
fi

if [ "$ACTUAL_SHA256" != "$EXPECTED_SHA256" ]; then
    write_result_failed "Agent 二进制校验失败：期望 $EXPECTED_SHA256，实际 $ACTUAL_SHA256"
    exit 1
fi

chmod +x "$TMP_AGENT"
NEW_VERSION="$("$TMP_AGENT" --version 2>/dev/null | tail -n 1 || true)"

if [ "$(id -u)" -eq 0 ]; then
    SUDO=""
elif command -v sudo >/dev/null 2>&1; then
    SUDO="sudo"
else
    write_result_failed "自更新需要 root 或 sudo 权限"
    exit 1
fi

sleep 2
HAS_SYSTEMD_SERVICE=0
if [ "$SERVICE_KIND" = "launchd" ]; then
    # launchd:先摘掉服务再换二进制。KeepAlive 会在服务仍注册时把旧进程重新拉起,
    # 因此 bootout/unload 必须在替换前完成;bootout 失败时回退到 unload(旧系统)。
    $SUDO launchctl bootout "system/$LAUNCHD_LABEL" >/dev/null 2>&1 || true
    $SUDO launchctl unload "$LAUNCHD_PLIST" >/dev/null 2>&1 || true
elif command -v systemctl >/dev/null 2>&1 && $SUDO systemctl list-unit-files api-monitor-agent.service >/dev/null 2>&1; then
    HAS_SYSTEMD_SERVICE=1
    $SUDO systemctl stop api-monitor-agent.service || true
else
    kill "$AGENT_PID" 2>/dev/null || true
fi

sleep 1
$SUDO install -m 0755 "$TMP_AGENT" "$AGENT_PATH"

if [ "$HAS_SYSTEMD_SERVICE" = "1" ]; then
    # 老主机的 unit 可能是旧模板，用 drop-in 补齐看门狗与重启策略，
    # 不重写 ExecStart/密钥，升级后即可生效。
    $SUDO mkdir -p /etc/systemd/system/api-monitor-agent.service.d
    $SUDO tee /etc/systemd/system/api-monitor-agent.service.d/10-watchdog.conf >/dev/null <<'WATCHDOG_EOF'
[Unit]
StartLimitIntervalSec=0

[Service]
Restart=always
RestartSec=5
WatchdogSec=90
WATCHDOG_EOF
fi

printf '{{"state":"succeeded","version":"%s"}}' "$NEW_VERSION" > "$RESULT_FILE" 2>/dev/null || true

if [ "$SERVICE_KIND" = "launchd" ]; then
    $SUDO chmod 644 "$LAUNCHD_PLIST" 2>/dev/null || true
    $SUDO launchctl bootstrap "system" "$LAUNCHD_PLIST" >/dev/null 2>&1 \
        || $SUDO launchctl load -w "$LAUNCHD_PLIST" >/dev/null 2>&1 || true
    $SUDO launchctl kickstart -k "system/$LAUNCHD_LABEL" >/dev/null 2>&1 || true
    # plist 缺失(例如 Agent 以手动前台方式启动)时 launchd 拉不起来,退回 nohup,
    # 至少保证升级后进程继续运行。
    if ! $SUDO launchctl print "system/$LAUNCHD_LABEL" >/dev/null 2>&1 \
        && ! $SUDO launchctl list 2>/dev/null | grep -q "$LAUNCHD_LABEL"; then
        nohup "$AGENT_PATH" >/tmp/api-monitor-agent.log 2>&1 &
    fi
elif [ "$HAS_SYSTEMD_SERVICE" = "1" ]; then
    $SUDO systemctl daemon-reload || true
    $SUDO systemctl start api-monitor-agent.service
else
    nohup "$AGENT_PATH" >/tmp/api-monitor-agent.log 2>&1 &
fi

echo "API Monitor Agent self-update completed at $(date)"
"#,
        agent_path = sh_quote(&exe_path.to_string_lossy()),
        download_url = sh_quote(download_url),
        expected_sha256 = sh_quote(expected_sha256),
        agent_pid = agent_pid,
        service_kind = sh_quote(service_kind),
        launchd_label = sh_quote(MACOS_LAUNCHD_LABEL),
        launchd_plist = sh_quote(MACOS_LAUNCHD_PLIST),
    )
}

/// 写好并拉起升级脚本（systemd-run 优先，退化为 nohup）。
#[cfg(not(target_os = "windows"))]
fn schedule_self_update_unix(
    exe_path: &std::path::Path,
    download_url: &str,
    expected_sha256: &str,
    timestamp_ms: u128,
) -> Result<(), String> {
    let script_path =
        std::env::temp_dir().join(format!("api-monitor-agent-upgrade-{}.sh", timestamp_ms));
    let script =
        render_self_update_unix_script(exe_path, download_url, expected_sha256, SERVICE_KIND);
    fs::write(&script_path, script).map_err(|e| format!("写入升级脚本失败: {}", e))?;

    // systemd-run 只在 Linux 存在;macOS 无此命令,直接走 nohup 分离进程。
    #[cfg(target_os = "linux")]
    {
        let unit_name = format!("api-monitor-agent-upgrade-{}", timestamp_ms);
        if let Ok(status) = Command::new("systemd-run")
            .args([
                "--unit",
                &unit_name,
                "--collect",
                "--quiet",
                "sh",
                &script_path.to_string_lossy(),
            ])
            .status()
        {
            if status.success() {
                return Ok(());
            }
        }
    }

    Command::new("sh")
        .args([
            "-c",
            &format!(
                "nohup sh {} >/tmp/api-monitor-agent-upgrade.log 2>&1 &",
                sh_quote(&script_path.to_string_lossy())
            ),
        ])
        .spawn()
        .map_err(|e| format!("启动自更新进程失败: {}", e))?;
    Ok(())
}

#[cfg(target_os = "windows")]
fn schedule_self_update_unix(
    _exe_path: &std::path::Path,
    _download_url: &str,
    _expected_sha256: &str,
    _timestamp_ms: u128,
) -> Result<(), String> {
    Err("Unix self-update is not available on this platform".to_string())
}

/// 生成 Windows `launch.vbs`：循环等待 Agent 退出并 3 秒后重启，
/// 覆盖崩溃、卡死自检退出等场景（Windows 没有 systemd/launchd 可用）。
#[cfg(any(target_os = "windows", test))]
fn render_windows_launch_vbs(
    exe_path: &str,
    server_url: &str,
    server_id: &str,
    agent_key: &str,
    file_roots: &str,
) -> String {
    format!(
        "Set WshShell = CreateObject(\"WScript.Shell\")\nSet WshEnv = WshShell.Environment(\"PROCESS\")\nIf \"{roots}\" <> \"\" Then WshEnv(\"API_MONITOR_FILE_ROOTS\") = \"{roots}\"\nDo\n    WshShell.Run \"\"\"{exe}\"\" -s \"\"{url}\"\" --id \"\"{id}\"\" -k \"\"{key}\"\" -b\", 0, True\n    WScript.Sleep 3000\nLoop\n",
        roots = file_roots,
        exe = exe_path,
        url = server_url,
        id = server_id,
        key = agent_key,
    )
}

/// 老版本安装的 `launch.vbs` 只启动一次 Agent，不会在退出后拉起。
/// 新版本启动时若发现旁边存在旧脚本，就原地升级为循环守护脚本，
/// 让已安装主机在升级后也能获得进程级自恢复（下次登录生效）。
#[cfg(target_os = "windows")]
fn ensure_windows_launch_supervisor(config: &Config) {
    let Ok(exe_path) = std::env::current_exe() else {
        return;
    };
    let Some(dir) = exe_path.parent() else {
        return;
    };
    let vbs_path = dir.join("launch.vbs");
    if !vbs_path.exists() {
        return;
    }
    let file_roots = std::env::var("API_MONITOR_FILE_ROOTS").unwrap_or_default();
    let content = render_windows_launch_vbs(
        &exe_path.to_string_lossy(),
        &config.server_url,
        &config.server_id,
        &config.agent_key,
        &file_roots,
    );
    if let Ok(existing) = fs::read_to_string(&vbs_path) {
        if existing.replace("\r\n", "\n") == content {
            return;
        }
    }
    let _ = fs::write(&vbs_path, content);
}

#[cfg(not(target_os = "windows"))]
fn ensure_windows_launch_supervisor(_config: &Config) {}

fn persist_runtime_config(config: &Config) {
    let Some(path) = agent_config_path() else {
        return;
    };
    let body = serde_json::json!({
        "serverUrl": config.server_url,
        "serverId": config.server_id,
        "agentKey": config.agent_key,
        "reportInterval": config.report_interval,
        "debug": config.debug,
    });
    if let Ok(json) = serde_json::to_string_pretty(&body) {
        let _ = fs::write(&path, json);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = fs::set_permissions(&path, fs::Permissions::from_mode(0o600));
        }
    }
}

fn agent_config_path() -> Option<PathBuf> {
    Some(config::agent_base_dir().join("config.json"))
}

/// 自动清理历史安装/升级产生的陈旧备份文件与临时下载文件
/// （如 .previous、*.prev.exe、*.download* 等）。
///
/// 注意：**不能**删 `*.bak-*`。升级脚本正是把旧二进制备份成
/// `api-monitor-agent.bak-<版本>`，并在同目录写 `ROLLBACK.txt` 指向它。
/// 历史上这里把 `.bak-` 也当作残留清理，导致 Agent 一启动就把刚做好的
/// 回滚副本删掉 —— 用户按 ROLLBACK.txt 操作时会发现备份文件不存在，
/// 回滚彻底失效。备份文件保留成本很低（一个旧版本二进制），
/// 但丢掉它意味着升级出问题时无路可退。
fn cleanup_legacy_backups() {
    let base = config::agent_base_dir();
    let Ok(entries) = fs::read_dir(&base) else {
        return;
    };
    for entry in entries.flatten() {
        let path = entry.path();
        if !path.is_file() {
            continue;
        }
        let Some(name) = path.file_name().and_then(|n| n.to_str()) else {
            continue;
        };
        if is_legacy_artifact(name) {
            let _ = fs::remove_file(&path);
        }
    }
}

/// 判断安装目录下的文件名是否为可安全删除的历史残留（临时下载文件）。
///
/// 备份二进制（`*.bak-*` / `.previous` / `.prev.exe`）**不在此列**：
/// 它们是 ROLLBACK.txt 的回滚依据，必须保留到用户主动清理或下一次成功升级。
fn is_legacy_artifact(name: &str) -> bool {
    // 临时下载：*.download / *.download.exe
    let is_download = name.ends_with(".download")
        || name.ends_with(".download.exe")
        || (name.starts_with("api-monitor-agent.") && name.contains(".download.exe"));
    // .previous / .prev.exe 属于更早期的升级器遗留（不配 ROLLBACK.txt，
    // 也没有任何代码再引用它们），可以安全清理。
    let is_orphan_previous = name.ends_with(".previous") || name.ends_with(".prev.exe");
    is_download || is_orphan_previous
}

#[cfg(target_os = "windows")]
fn ps_quote(value: &str) -> String {
    format!("'{}'", value.replace('\'', "''"))
}

#[cfg(not(target_os = "windows"))]
fn sh_quote(value: &str) -> String {
    format!("'{}'", value.replace('\'', "'\"'\"'"))
}

async fn handle_pty_start(
    task_id: &str,
    data: &str,
    pty_sessions: Arc<Mutex<HashMap<String, Arc<PtySession>>>>,
    tx: OutboundQueues,
    config: Config,
) -> Result<(), String> {
    let req: PtyStartPayload = serde_json::from_str(data).unwrap_or(PtyStartPayload {
        cols: None,
        rows: None,
        command: None,
        args: None,
        terminal_stream_v2: None,
        stream_id: None,
        stream_token: None,
    });
    if req.terminal_stream_v2.unwrap_or(false) {
        if let (Some(stream_id), Some(stream_token)) =
            (req.stream_id.clone(), req.stream_token.clone())
        {
            return handle_pty_start_v2(
                task_id,
                req,
                pty_sessions,
                config,
                stream_id,
                stream_token,
            )
            .await;
        }
    }
    let cols = req.cols.unwrap_or(80);
    let rows = req.rows.unwrap_or(24);

    let session_result = if let Some(command) = req.command {
        PtySession::new_with_command(cols, rows, command, req.args.unwrap_or_default())
    } else {
        PtySession::new(cols, rows)
    };

    let session = match session_result {
        Ok(session) => Arc::new(session),
        Err(err) => {
            let _ = tx
                .send_high(format_event(
                    EVENT_AGENT_PTY_STATUS,
                    &PtyStatusPayload {
                        id: task_id.to_string(),
                        status: "error".to_string(),
                        error: Some(err.clone()),
                    },
                ))
                .await;
            return Err(err);
        }
    };

    // Insert session
    pty_sessions
        .lock()
        .unwrap()
        .insert(task_id.to_string(), session.clone());

    // Spawn reading thread
    let mut reader = match session.try_clone_reader() {
        Ok(reader) => reader,
        Err(err) => {
            pty_sessions.lock().unwrap().remove(task_id);
            let _ = tx
                .send_high(format_event(
                    EVENT_AGENT_PTY_STATUS,
                    &PtyStatusPayload {
                        id: task_id.to_string(),
                        status: "error".to_string(),
                        error: Some(err.clone()),
                    },
                ))
                .await;
            return Err(err);
        }
    };
    let task_id_str = task_id.to_string();
    let pty_sessions_cleanup = pty_sessions.clone();
    let _ = tx
        .send_high(format_event(
            EVENT_AGENT_PTY_STATUS,
            &PtyStatusPayload {
                id: task_id.to_string(),
                status: "ready".to_string(),
                error: None,
            },
        ))
        .await;

    std::thread::spawn(move || {
        let mut buf = [0u8; 8192];
        loop {
            match reader.read(&mut buf) {
                Ok(n) if n > 0 => {
                    let text = String::from_utf8_lossy(&buf[..n]).to_string();
                    let payload = PtyDataPayload {
                        id: task_id_str.clone(),
                        data: text,
                    };
                    let msg = format_event(EVENT_AGENT_PTY_DATA, &payload);
                    tx.send_low_lossy(msg);
                    if tx.is_closed() {
                        break;
                    }
                }
                _ => break,
            }
        }
        // Cleanup on exit
        pty_sessions_cleanup.lock().unwrap().remove(&task_id_str);
    });

    Ok(())
}

async fn handle_pty_start_v2(
    task_id: &str,
    req: PtyStartPayload,
    pty_sessions: Arc<Mutex<HashMap<String, Arc<PtySession>>>>,
    config: Config,
    stream_id: String,
    stream_token: String,
) -> Result<(), String> {
    let cols = req.cols.unwrap_or(80);
    let rows = req.rows.unwrap_or(24);
    let session_result = if let Some(command) = req.command {
        PtySession::new_with_command(cols, rows, command, req.args.unwrap_or_default())
    } else {
        PtySession::new(cols, rows)
    };
    let session = Arc::new(session_result?);
    pty_sessions
        .lock()
        .unwrap()
        .insert(task_id.to_string(), session.clone());

    let url = terminal_stream_url(&config, &stream_id, &stream_token)?;
    let connect_result = tokio::time::timeout(Duration::from_secs(20), connect_async(url)).await;
    let (ws_stream, _) = match connect_result {
        Ok(Ok(pair)) => pair,
        Ok(Err(err)) => {
            pty_sessions.lock().unwrap().remove(task_id);
            return Err(format!("终端独立通道连接失败: {}", err));
        }
        Err(_) => {
            pty_sessions.lock().unwrap().remove(task_id);
            return Err("终端独立通道连接超时".to_string());
        }
    };
    let (mut ws_writer, mut ws_reader) = ws_stream.split();

    send_terminal_stream_message(
        &mut ws_writer,
        TerminalStreamMessage {
            message_type: "ready".to_string(),
            data: None,
            cols: None,
            rows: None,
        },
    )
    .await?;

    let mut reader = match session.try_clone_reader() {
        Ok(reader) => reader,
        Err(err) => {
            let _ = send_terminal_stream_message(
                &mut ws_writer,
                TerminalStreamMessage {
                    message_type: "error".to_string(),
                    data: Some(err.clone()),
                    cols: None,
                    rows: None,
                },
            )
            .await;
            pty_sessions.lock().unwrap().remove(task_id);
            return Err(err);
        }
    };

    let (pty_tx, mut pty_rx) = mpsc::channel::<String>(256);
    let task_id_cleanup = task_id.to_string();
    let pty_sessions_cleanup = pty_sessions.clone();
    std::thread::spawn(move || {
        let mut buf = [0u8; 8192];
        loop {
            match reader.read(&mut buf) {
                Ok(n) if n > 0 => {
                    let text = String::from_utf8_lossy(&buf[..n]).to_string();
                    match pty_tx.try_send(text) {
                        Ok(()) => {}
                        Err(mpsc::error::TrySendError::Full(_)) => {}
                        Err(mpsc::error::TrySendError::Closed(_)) => break,
                    }
                }
                _ => break,
            }
        }
        pty_sessions_cleanup
            .lock()
            .unwrap()
            .remove(&task_id_cleanup);
    });

    // Agent 侧主动保活。
    // 背景：tungstenite 0.26 的 WebSocketConfig 还没有 ping_interval 字段
    // （0.27+ 才有），只能自己起 ticker 发 Ping。这条链路是长连接直连，
    // 网络闪断时 TCP 会长期处于半开状态：双方都不报错、数据也过不来，
    // 表现为「终端卡住但界面仍显示已连接」。定时 Ping 让写端尽早暴露失败。
    let mut ping_ticker = tokio::time::interval(Duration::from_secs(15));
    // 第一次 tick 会立即触发，先消耗掉避免刚建连就发。
    ping_ticker.tick().await;

    loop {
        tokio::select! {
            Some(data) = pty_rx.recv() => {
                if send_terminal_stream_message(
                    &mut ws_writer,
                    TerminalStreamMessage {
                        message_type: "data".to_string(),
                        data: Some(data),
                        cols: None,
                        rows: None,
                    },
                ).await.is_err() {
                    break;
                }
            }
            _ = ping_ticker.tick() => {
                // 写 Ping 失败即代表链路已死，直接退出让上层重连。
                if ws_writer.send(Message::Ping(Vec::new().into())).await.is_err() {
                    break;
                }
            }
            inbound = ws_reader.next() => {
                match inbound {
                    Some(Ok(Message::Text(text))) => {
                        if let Ok(msg) = serde_json::from_str::<TerminalStreamMessage>(&text) {
                            match msg.message_type.as_str() {
                                "input" => {
                                    if let Some(data) = msg.data {
                                        let _ = session.write(data.as_bytes());
                                    }
                                }
                                "resize" => {
                                    if let (Some(cols), Some(rows)) = (msg.cols, msg.rows) {
                                        let _ = session.resize(cols, rows);
                                    }
                                }
                                // 应用层心跳：服务端/代理会吞掉 WS 控制帧时，
                                // 前端改发 JSON ping，这里回 pong 维持链路。
                                "ping" => {
                                    let _ = send_terminal_stream_message(
                                        &mut ws_writer,
                                        TerminalStreamMessage {
                                            message_type: "pong".to_string(),
                                            data: None,
                                            cols: None,
                                            rows: None,
                                        },
                                    ).await;
                                }
                                "pong" => {}
                                "stop" => break,
                                _ => {}
                            }
                        }
                    }
                    Some(Ok(Message::Ping(payload))) => {
                        // 手动回应 Ping：部分代理只是转发控制帧，语义仍需对端回 Pong。
                        if ws_writer.send(Message::Pong(payload)).await.is_err() {
                            break;
                        }
                    }
                    Some(Ok(Message::Close(_))) | None => break,
                    Some(Err(_)) => break,
                    _ => {}
                }
            }
        }
    }

    pty_sessions.lock().unwrap().remove(task_id);
    Ok(())
}

async fn send_terminal_stream_message<W>(
    writer: &mut W,
    msg: TerminalStreamMessage,
) -> Result<(), String>
where
    W: futures_util::Sink<Message> + Unpin,
    W::Error: std::fmt::Display,
{
    let json = serde_json::to_string(&msg).map_err(|e| e.to_string())?;
    writer
        .send(Message::Text(json.into()))
        .await
        .map_err(|e| e.to_string())
}

fn terminal_stream_url(
    config: &Config,
    stream_id: &str,
    stream_token: &str,
) -> Result<String, String> {
    let mut url =
        url::Url::parse(&config.server_url).map_err(|e| format!("服务端 URL 无效: {}", e))?;
    let scheme = match url.scheme() {
        "https" => "wss",
        "http" => "ws",
        other => return Err(format!("不支持的服务端 URL 协议: {}", other)),
    };
    url.set_scheme(scheme)
        .map_err(|_| "设置终端 WebSocket 协议失败".to_string())?;
    url.set_path("/ws/agent-terminal");
    url.query_pairs_mut()
        .clear()
        .append_pair("server_id", &config.server_id)
        .append_pair("stream_id", stream_id)
        .append_pair("token", stream_token);
    Ok(url.to_string())
}

async fn get_task_progress(
    data: &str,
    task_progress: Arc<Mutex<HashMap<String, TaskProgress>>>,
) -> Result<String, String> {
    #[derive(Deserialize)]
    struct GetProgressReq {
        #[serde(rename = "task_id")]
        task_id: String,
    }
    let req: GetProgressReq =
        serde_json::from_str(data).map_err(|e| format!("解析请求失败: {}", e))?;

    let progress_map = task_progress.lock().unwrap();
    let prog = progress_map
        .get(&req.task_id)
        .ok_or_else(|| format!("任务不存在: {}", req.task_id))?;

    serde_json::to_string(prog).map_err(|e| format!("序列化结果失败: {}", e))
}

async fn handle_docker_container_update(
    task_id: String,
    data: String,
    task_progress: Arc<Mutex<HashMap<String, TaskProgress>>>,
    tx: OutboundQueues,
    docker_bridge: Arc<tokio::sync::Mutex<DockerBridge>>,
) {
    #[derive(Deserialize)]
    struct ContainerUpdateReq {
        #[serde(rename = "container_id")]
        container_id: String,
        #[serde(rename = "container_name")]
        container_name: String,
        image: Option<String>,
    }

    let req: ContainerUpdateReq = match serde_json::from_str(&data) {
        Ok(r) => r,
        Err(e) => {
            send_task_error(&task_id, &format!("解析请求失败: {}", e), tx).await;
            return;
        }
    };

    let name = format!("更新容器: {}", req.container_name);
    let mut progress = TaskProgress {
        task_id: task_id.clone(),
        name,
        percentage: 0,
        message: "正在准备...".to_string(),
        detail_msg: String::new(),
        is_done: false,
        is_error: false,
    };
    update_progress_state(
        &task_id,
        progress.clone(),
        task_progress.clone(),
        tx.clone(),
    )
    .await;

    let bridge = docker_bridge.lock().await;
    let docker_client = match &bridge.docker {
        Some(d) => d,
        None => {
            finish_with_error(
                &task_id,
                &mut progress,
                "Docker 客户端不可用",
                task_progress,
                tx,
            )
            .await;
            return;
        }
    };

    progress.percentage = 5;
    progress.message = "获取容器配置...".to_string();
    update_progress_state(
        &task_id,
        progress.clone(),
        task_progress.clone(),
        tx.clone(),
    )
    .await;

    let inspect = match docker_client
        .inspect_container(&req.container_id, None)
        .await
    {
        Ok(ins) => ins,
        Err(e) => {
            finish_with_error(
                &task_id,
                &mut progress,
                &format!("获取容器配置失败: {}", e),
                task_progress,
                tx,
            )
            .await;
            return;
        }
    };

    let labels = inspect.config.as_ref().and_then(|c| c.labels.as_ref());

    let project_label = labels
        .and_then(|l| l.get("com.docker.compose.project"))
        .map(|s| s.as_str())
        .unwrap_or("");
    let service_label = labels
        .and_then(|l| l.get("com.docker.compose.service"))
        .map(|s| s.as_str())
        .unwrap_or("");
    let working_dir = labels
        .and_then(|l| l.get("com.docker.compose.project.working_dir"))
        .map(|s| s.as_str())
        .unwrap_or("");
    let config_file = labels
        .and_then(|l| l.get("com.docker.compose.project.config_files"))
        .map(|s| s.as_str())
        .unwrap_or("");

    let is_compose = !project_label.is_empty() && !service_label.is_empty();

    let tx_clone = tx.clone();
    let task_progress_clone = task_progress.clone();
    let task_id_clone = task_id.clone();

    let progress_for_closure = progress.clone();
    let update_progress_fn = move |percentage: i32, message: &str, detail_msg: &str| {
        let mut prog = progress_for_closure.clone();
        prog.percentage = percentage;
        prog.message = message.to_string();
        prog.detail_msg = detail_msg.to_string();
        if percentage >= 100 {
            prog.is_done = true;
        }

        let tx = tx_clone.clone();
        let task_progress = task_progress_clone.clone();
        let tid = task_id_clone.clone();
        tokio::spawn(async move {
            update_progress_state(&tid, prog, task_progress, tx).await;
        });
    };

    let result = if is_compose {
        bridge
            .update_container_compose(
                project_label,
                service_label,
                working_dir,
                config_file,
                &req.container_name,
                update_progress_fn,
            )
            .await
    } else {
        let new_image = req
            .image
            .clone()
            .or_else(|| inspect.config.as_ref().and_then(|c| c.image.clone()))
            .unwrap_or_default();
        if new_image.is_empty() {
            Err("缺少镜像信息".to_string())
        } else {
            bridge
                .update_container_standalone(
                    &req.container_id,
                    &req.container_name,
                    &new_image,
                    update_progress_fn,
                )
                .await
        }
    };

    match result {
        Ok(_) => {
            let res_payload = TaskResultPayload {
                id: task_id.clone(),
                task_type: 24,
                successful: true,
                data: if is_compose {
                    format!("Compose 容器 {} 更新成功", req.container_name)
                } else {
                    "容器更新成功".to_string()
                },
                delay: 0,
                exit_code: None,
            };
            let msg = format_event(EVENT_AGENT_TASK_RESULT, &res_payload);
            let _ = tx.send_normal(msg).await;
        }
        Err(e) => {
            let mut prog = TaskProgress {
                task_id: task_id.clone(),
                name: format!("更新容器: {}", req.container_name),
                percentage: progress.percentage,
                message: progress.message.clone(),
                detail_msg: progress.detail_msg.clone(),
                is_done: true,
                is_error: true,
            };
            finish_with_error(&task_id, &mut prog, &e, task_progress, tx).await;
        }
    }
}

async fn update_progress_state(
    task_id: &str,
    progress: TaskProgress,
    task_progress: Arc<Mutex<HashMap<String, TaskProgress>>>,
    tx: OutboundQueues,
) {
    {
        let mut map = task_progress.lock().unwrap();
        map.insert(task_id.to_string(), progress.clone());
    }
    let msg = format_event(EVENT_AGENT_TASK_PROGRESS, &progress);
    let _ = tx.send_normal(msg).await;
}

async fn finish_with_error(
    task_id: &str,
    progress: &mut TaskProgress,
    err_msg: &str,
    task_progress: Arc<Mutex<HashMap<String, TaskProgress>>>,
    tx: OutboundQueues,
) {
    progress.message = err_msg.to_string();
    progress.is_done = true;
    progress.is_error = true;
    update_progress_state(task_id, progress.clone(), task_progress, tx.clone()).await;

    send_task_error(task_id, err_msg, tx).await;
}

async fn send_task_error(task_id: &str, err_msg: &str, tx: OutboundQueues) {
    let res_payload = TaskResultPayload {
        id: task_id.to_string(),
        task_type: 24,
        successful: false,
        data: err_msg.to_string(),
        delay: 0,
        exit_code: None,
    };
    let msg = format_event(EVENT_AGENT_TASK_RESULT, &res_payload);
    let _ = tx.send_normal(msg).await;
}

/// 转义 plist XML 文本节点里的特殊字符。plist 是 XML,未转义时一旦出现 `&`
/// 就会让 launchd 解析失败。
#[cfg(target_os = "macos")]
fn plist_escape(value: &str) -> String {
    value
        .replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
}

#[cfg(target_os = "macos")]
fn launchd_environment_xml() -> String {
    match std::env::var("API_MONITOR_FILE_ROOTS") {
        Ok(value) if !value.is_empty() => format!(
            "  <key>EnvironmentVariables</key>\n  <dict>\n    <key>API_MONITOR_FILE_ROOTS</key>\n    <string>{}</string>\n  </dict>\n",
            plist_escape(&value)
        ),
        _ => String::new(),
    }
}

/// 生成 macOS LaunchDaemon plist。与面板安装脚本里的模板保持同一份字段,
/// 否则 CLI 安装与脚本安装会写出行为不一致的服务。
#[cfg(target_os = "macos")]
fn render_macos_launchd_plist(server_url: &str, server_id: &str, agent_key: &str) -> String {
    let install_dir = crate::config::agent_base_dir();
    let exe = install_dir.join("api-monitor-agent").to_string_lossy().to_string();
    let workdir = install_dir.to_string_lossy().to_string();
    format!(
        r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>{label}</string>
  <key>ProgramArguments</key>
  <array>
    <string>{exe}</string>
    <string>-s</string>
    <string>{server_url}</string>
    <string>--id</string>
    <string>{server_id}</string>
    <string>-k</string>
    <string>{agent_key}</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>WorkingDirectory</key>
  <string>{workdir}</string>
  <key>StandardOutPath</key>
  <string>/var/log/api-monitor-agent.log</string>
  <key>StandardErrorPath</key>
  <string>/var/log/api-monitor-agent.log</string>
{env}</dict>
</plist>
"#,
        label = plist_escape(MACOS_LAUNCHD_LABEL),
        exe = plist_escape(&exe),
        server_url = plist_escape(server_url),
        server_id = plist_escape(server_id),
        agent_key = plist_escape(agent_key),
        workdir = plist_escape(&workdir),
        env = launchd_environment_xml(),
    )
}

#[cfg(target_os = "macos")]
fn macos_install_launchd(cli: &CliArgs) -> Result<(), String> {
    let server_url = cli
        .server_url
        .clone()
        .filter(|v| !v.is_empty())
        .ok_or_else(|| "install 需要 --server".to_string())?;
    let server_id = cli
        .server_id
        .clone()
        .filter(|v| !v.is_empty())
        .ok_or_else(|| "install 需要 --id".to_string())?;
    let agent_key = cli
        .agent_key
        .clone()
        .filter(|v| !v.is_empty())
        .ok_or_else(|| "install 需要 --key".to_string())?;
    if unsafe { libc::geteuid() } != 0 {
        return Err("install 需要 root 权限(写入 /Library/LaunchDaemons)".to_string());
    }

    let plist = render_macos_launchd_plist(&server_url, &server_id, &agent_key);
    fs::write(MACOS_LAUNCHD_PLIST, plist)
        .map_err(|e| format!("写入 launchd plist 失败: {}", e))?;
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(
            MACOS_LAUNCHD_PLIST,
            fs::Permissions::from_mode(0o644),
        );
    }

    // 先摘掉旧服务,避免 bootstrap 报 already loaded。
    let label = format!("system/{}", MACOS_LAUNCHD_LABEL);
    let _ = Command::new("launchctl")
        .args(["bootout", label.as_str()])
        .status();
    let _ = Command::new("launchctl")
        .args(["unload", MACOS_LAUNCHD_PLIST])
        .status();

    let status = Command::new("launchctl")
        .args(["bootstrap", "system", MACOS_LAUNCHD_PLIST])
        .status()
        .map_err(|e| format!("执行 launchctl bootstrap 失败: {}", e))?;
    if !status.success() {
        // 旧版 macOS 没有 bootstrap/bootout,回退到 load -w。
        let fallback = Command::new("launchctl")
            .args(["load", "-w", MACOS_LAUNCHD_PLIST])
            .status()
            .map_err(|e| format!("执行 launchctl load 失败: {}", e))?;
        if !fallback.success() {
            return Err("launchctl 加载服务失败".to_string());
        }
    }
    let _ = Command::new("launchctl")
        .args(["kickstart", "-k", label.as_str()])
        .status();
    println!("✅ 已写入 launchd 服务并启动: {}", MACOS_LAUNCHD_PLIST);
    Ok(())
}

#[cfg(target_os = "macos")]
fn macos_uninstall_launchd() -> Result<(), String> {
    if unsafe { libc::geteuid() } != 0 {
        return Err("uninstall 需要 root 权限".to_string());
    }
    let label = format!("system/{}", MACOS_LAUNCHD_LABEL);
    let _ = Command::new("launchctl")
        .args(["bootout", label.as_str()])
        .status();
    let _ = Command::new("launchctl")
        .args(["unload", MACOS_LAUNCHD_PLIST])
        .status();
    let _ = fs::remove_file(MACOS_LAUNCHD_PLIST);
    println!("✅ 已移除 launchd 服务: {}", MACOS_LAUNCHD_PLIST);
    Ok(())
}

fn handle_action(action: &str, cli: &CliArgs) -> Result<(), String> {
    if action == "sample" || action == "probe" {
        let mut collector = Collector::new();
        let mut state = collector.collect_state();
        // 一次性采样也带自监控：运维用 `sample` 排查时，能同时看到
        // 「主机指标」和「Agent 自身开销」，不用另跑 perf。
        let source = SelfMetricsSource::new();
        let snapshot = source.snapshot();
        state.self_metrics = Some(AgentSelfMetrics {
            rss_bytes: snapshot.rss_bytes,
            cpu_percent: snapshot.cpu_percent,
            ..AgentSelfMetrics::default()
        });
        let json = serde_json::to_string_pretty(&state)
            .map_err(|e| format!("serialize sample state failed: {}", e))?;
        println!("{}", json);
        return Ok(());
    }

    match action {
        "upgrade" | "self-update" => {
            let config = Config::load(cli)?;
            let payload = UpgradePayload::default();
            let download_url = resolve_upgrade_download_url(&config, &payload)?;
            // 手动触发（CLI）没有面板给的 sha256，就去下载地址旁边取 .sha256 sidecar，
            // 与首次安装脚本（agent.go 的 install 脚本）用的是同一份校验和。
            let expected_sha256 = match cli.sha256.clone() {
                Some(value) => normalize_sha256(Some(&value))?,
                // handle_action 是同步函数，而 main 本身是 #[tokio::main]：
                // 直接 block_on 会 panic（不能在运行时里嵌套 block_on），
                // 也不能用 reqwest::blocking。与 relay 分支同样处理——另起线程。
                None => {
                    let url = download_url.clone();
                    std::thread::spawn(move || {
                        let rt = tokio::runtime::Builder::new_current_thread()
                            .enable_all()
                            .build()
                            .map_err(|e| format!("build runtime: {e}"))?;
                        rt.block_on(fetch_remote_sha256(&url))
                    })
                    .join()
                    .map_err(|_| "获取校验和的线程异常退出".to_string())??
                }
            };
            schedule_self_update(&download_url, &expected_sha256)?;
            println!("✅ Agent 自更新已在后台安排");
            println!("   下载地址: {}", download_url);
            println!("   校验和:   {}", expected_sha256);
            println!(
                "   日志: {}",
                if cfg!(target_os = "windows") {
                    "%TEMP%\\api-monitor-agent-upgrade.log"
                } else {
                    "/tmp/api-monitor-agent-upgrade.log"
                }
            );
            Ok(())
        }
        "install" => {
            #[cfg(target_os = "windows")]
            {
                let exe_path = std::env::current_exe().map_err(|e| e.to_string())?;
                let exe_dir = exe_path
                    .parent()
                    .ok_or_else(|| "无法获取可执行文件目录".to_string())?;
                let vbs_path = exe_dir.join("launch.vbs");

                let vbs_content = format!(
                    "Set WshShell = CreateObject(\"WScript.Shell\")\nDo\n    WshShell.Run \"\"\"{}\"\" -b\", 0, True\n    WScript.Sleep 3000\nLoop\n",
                    exe_path.display()
                );
                std::fs::write(&vbs_path, vbs_content)
                    .map_err(|e| format!("写入 launch.vbs 失败: {}", e))?;

                let cmd_str = format!("wscript.exe \"{}\"", vbs_path.display());
                let output = std::process::Command::new("reg")
                    .args([
                        "add",
                        "HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Run",
                        "/v",
                        "APIMonitorAgent",
                        "/t",
                        "REG_SZ",
                        "/d",
                        &cmd_str,
                        "/f",
                    ])
                    .output()
                    .map_err(|e| format!("执行 reg.exe 失败: {}", e))?;

                if output.status.success() {
                    println!("✅ 成功设置为用户级开机自启!");
                    println!(
                        "   注册表路径: HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Run"
                    );
                    println!("   自启动脚本: {}", vbs_path.display());
                    Ok(())
                } else {
                    Err(format!(
                        "注册表写入失败: {}",
                        String::from_utf8_lossy(&output.stderr)
                    ))
                }
            }
            #[cfg(target_os = "macos")]
            {
                macos_install_launchd(cli)
            }
            #[cfg(not(any(target_os = "windows", target_os = "macos")))]
            {
                Err("install 命令在 Linux 上由面板安装脚本负责".to_string())
            }
        }
        "uninstall" | "remove" => {
            #[cfg(target_os = "windows")]
            {
                if let Ok(exe_path) = std::env::current_exe() {
                    if let Some(exe_dir) = exe_path.parent() {
                        let vbs_path = exe_dir.join("launch.vbs");
                        let _ = std::fs::remove_file(vbs_path);
                    }
                }

                let _ = std::process::Command::new("reg")
                    .args([
                        "delete",
                        "HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Run",
                        "/v",
                        "APIMonitorAgent",
                        "/f",
                    ])
                    .output();

                println!("✅ 已成功取消用户级开机自启且清理了自启脚本");
                Ok(())
            }
            #[cfg(target_os = "macos")]
            {
                macos_uninstall_launchd()
            }
            #[cfg(not(any(target_os = "windows", target_os = "macos")))]
            {
                Err("uninstall 命令在 Linux 上由面板卸载流程负责".to_string())
            }
        }
        "svc-install" | "svc-uninstall" | "start" | "stop" => {
            println!(
                "[Agent] {} 动作由外部系统服务管理器处理，在此跳过并返回成功。",
                action
            );
            Ok(())
        }
        // relay 已合并进本二进制：`api-monitor-agent relay --listen ... --config ...`
        // 保留独立进程/独立 systemd 服务，因此 relay 崩溃或重启不影响 agent 主进程。
        //
        // 注意：不能在这里 build 新 runtime 再 block_on —— main 本身是
        // #[tokio::main]，嵌套启动 runtime 会直接 panic。
        "relay" => {
            let listen = cli
                .relay_listen
                .clone()
                .or_else(|| std::env::var("API_MONITOR_RELAY_ADDR").ok())
                .unwrap_or_else(|| "127.0.0.1:18080".to_string());
            let config = cli
                .relay_config
                .clone()
                .unwrap_or_else(|| "/etc/api-monitor-relay/config.json".to_string());
            let token = cli
                .relay_mgmt_token
                .clone()
                .or_else(|| std::env::var("API_MONITOR_RELAY_TOKEN").ok())
                .filter(|t| !t.is_empty());
            // handle_action 是同步函数：用一个独立线程跑 relay，避免嵌套 runtime。
            let (tx, rx) = std::sync::mpsc::channel();
            std::thread::spawn(move || {
                let rt = match tokio::runtime::Builder::new_multi_thread()
                    .enable_all()
                    .build()
                {
                    Ok(rt) => rt,
                    Err(e) => {
                        let _ = tx.send(Err(format!("build relay runtime: {e}")));
                        return;
                    }
                };
                let res = rt.block_on(relay_server::run(
                    &listen,
                    std::path::Path::new(&config),
                    token,
                ));
                let _ = tx.send(res);
            });
            rx.recv().unwrap_or_else(|e| Err(format!("relay thread: {e}")))
        }
        _ => Err(format!("不支持的动作: {}", action)),
    }
}

#[cfg(target_os = "windows")]
extern "system" {
    fn GetConsoleWindow() -> *mut std::ffi::c_void;
    fn ShowWindow(hWnd: *mut std::ffi::c_void, nCmdShow: i32) -> i32;
}

/// 把进程设为 Per-Monitor V2 DPI 感知。
///
/// 必须早于任何依赖 DPI 的调用（窗口创建、GetSystemMetrics、EnumDisplayMonitors）。
/// 一旦进程的 DPI 感知被确定（清单或首次 API 调用），后续调用会以
/// ERROR_ACCESS_DENIED 失败，因此这里逐级回退：PMv2 → System Aware → 放弃。
/// 全部失败时保持系统默认（DPI-unaware），远程桌面坐标会退化为虚拟化坐标，
/// 但不会 panic。
#[cfg(target_os = "windows")]
fn ensure_dpi_awareness() {
    use windows_sys::Win32::UI::HiDpi::{
        SetProcessDpiAwareness, SetProcessDpiAwarenessContext,
        DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, PROCESS_SYSTEM_DPI_AWARE,
    };
    unsafe {
        if SetProcessDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2) != 0 {
            return;
        }
        // 老系统（< Windows 10 1703）没有 PMv2 上下文，退到系统级感知即可
        // 保证与主显示器物理像素一致。
        let _ = SetProcessDpiAwareness(PROCESS_SYSTEM_DPI_AWARE);
    }
}

#[cfg(target_os = "windows")]
fn hide_console_window() {
    unsafe {
        let hwnd = GetConsoleWindow();
        if !hwnd.is_null() {
            ShowWindow(hwnd, 0); // 0 = SW_HIDE
        }
    }
}

#[cfg(not(target_os = "windows"))]
fn hide_console_window() {}

/// 把旧 relay 风格的单横线长选项（`-listen` / `-config` / `-mgmt-token`）
/// 规整为 clap 认识的 `--xxx`。
///
/// 只处理这三个已知选项，其余单横线参数（如 `-s` / `-k` 等短选项）原样保留，
/// 避免误改写。幂等：已经是双横线的不会被二次处理。
fn normalize_legacy_relay_args(args: Vec<std::ffi::OsString>) -> Vec<std::ffi::OsString> {
    const LEGACY: [&str; 3] = ["-listen", "-config", "-mgmt-token"];
    args.into_iter()
        .map(|arg| {
            let Some(text) = arg.to_str() else { return arg };
            for legacy in LEGACY {
                if text == legacy {
                    return std::ffi::OsString::from(format!("-{}", legacy));
                }
                // 同时支持 `-listen=127.0.0.1:18080` 形式
                if let Some(rest) = text.strip_prefix(&format!("{legacy}=")) {
                    return std::ffi::OsString::from(format!("-{}={rest}", legacy));
                }
            }
            arg
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn legacy_relay_single_dash_args_are_normalized() {
        // 原 Go relay 用 flag 包，unit 里写的是 `-listen` / `-config`。
        // 若不改写，clap 会报 "unexpected argument '-l'"，relay 无限重启。
        let input: Vec<std::ffi::OsString> = ["agent", "relay", "-listen", "127.0.0.1:18080",
            "-config", "/etc/api-monitor-relay/config.json", "-mgmt-token", "tk"]
            .iter().map(std::ffi::OsString::from).collect();
        let out = normalize_legacy_relay_args(input);
        let got: Vec<String> = out.iter().map(|a| a.to_string_lossy().into_owned()).collect();
        assert_eq!(got, vec!["agent", "relay", "--listen", "127.0.0.1:18080",
            "--config", "/etc/api-monitor-relay/config.json", "--mgmt-token", "tk"]);

        // `-opt=value` 形式同样要处理
        let input: Vec<std::ffi::OsString> = ["agent", "relay", "-listen=127.0.0.1:18080"]
            .iter().map(std::ffi::OsString::from).collect();
        let got: Vec<String> = normalize_legacy_relay_args(input)
            .iter().map(|a| a.to_string_lossy().into_owned()).collect();
        assert_eq!(got, vec!["agent", "relay", "--listen=127.0.0.1:18080"]);

        // 短选项与正常参数不能被改写
        let input: Vec<std::ffi::OsString> = ["agent", "-s", "https://x", "--id", "abc"]
            .iter().map(std::ffi::OsString::from).collect();
        let got: Vec<String> = normalize_legacy_relay_args(input)
            .iter().map(|a| a.to_string_lossy().into_owned()).collect();
        assert_eq!(got, vec!["agent", "-s", "https://x", "--id", "abc"]);
    }

    #[test]
    fn prefer_ipv4_addresses_moves_ipv4_before_ipv6() {
        let mut addrs = vec![
            "[2a09:8280:1::133:c3fa:0]:443".parse().unwrap(),
            "66.241.124.67:443".parse().unwrap(),
        ];

        prefer_ipv4_addresses(&mut addrs);

        assert!(addrs[0].is_ipv4());
        assert!(addrs[1].is_ipv6());
    }

    // ---- 自更新完整性校验（issue #74）----
    //
    // 这里守的是「下载内容与预期不符时绝不执行」这条安全边界。
    // 升级脚本是以字符串模板拼出来的，无法在单测里真跑一遍 install，
    // 所以直接断言脚本内容包含校验步骤与失败退出路径。

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn unix_upgrade_script_verifies_sha256_before_executing() {
        let script = render_self_update_unix_script(
            std::path::Path::new("/opt/api-monitor-agent/api-monitor-agent"),
            "https://panel.example.com/agent/agent-linux-arm64",
            "9f2c1e0b7a4d3c5e6f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6",
            SERVICE_KIND,
        );

        // 校验和必须写进脚本
        assert!(script.contains(
            "EXPECTED_SHA256='9f2c1e0b7a4d3c5e6f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6'"
        ));
        // 必须有实际比对
        assert!(script.contains("sha256sum") && script.contains("ACTUAL_SHA256"));
        assert!(
            script.contains(r#"[ "$ACTUAL_SHA256" != "$EXPECTED_SHA256" ]"#),
            "脚本必须比对实际与期望的校验和"
        );
        // 不匹配要写失败结果并退出，不能继续 install
        assert!(script.contains("Agent 二进制校验失败"));
        // chmod/执行必须在校验之后：定位两个位置比较先后
        let verify_at = script.find("ACTUAL_SHA256").expect("有校验步骤");
        let chmod_at = script.find("chmod +x").expect("有 chmod");
        assert!(
            verify_at < chmod_at,
            "校验必须发生在 chmod 之前，否则已经执行过未校验的二进制"
        );
    }

    /// 缺少 sha256sum/shasum 时必须失败，而不是跳过校验。
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn unix_upgrade_script_fails_when_no_checksum_tool_available() {
        let script = render_self_update_unix_script(
            std::path::Path::new("/opt/api-monitor-agent/api-monitor-agent"),
            "https://panel.example.com/agent/agent-linux-arm64",
            "9f2c1e0b7a4d3c5e6f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6",
            SERVICE_KIND,
        );
        assert!(script.contains("缺少 sha256sum/shasum"));
    }

    #[test]
    fn normalize_sha256_accepts_lowercase_and_normalizes_case() {
        let digest = "9F2C1E0B7A4D3C5E6F8091A2B3C4D5E6F708192A3B4C5D6E7F8091A2B3C4D5E6";
        assert_eq!(
            normalize_sha256(Some(digest)).unwrap(),
            digest.to_ascii_lowercase()
        );
        // 前后空白要容忍（sidecar 文件常带换行）
        assert!(normalize_sha256(Some(&format!("  {digest}  \n"))).is_ok());
    }

    #[test]
    fn normalize_sha256_rejects_missing_or_malformed() {
        // 缺失必须报错，绝不能返回 Ok("") 从而跳过校验
        assert!(normalize_sha256(None).is_err());
        assert!(normalize_sha256(Some("")).is_err());
        assert!(normalize_sha256(Some("   ")).is_err());
        // 长度不对
        assert!(normalize_sha256(Some("abc")).is_err());
        // 64 位但含非 hex 字符
        let bad = "z".repeat(64);
        assert!(normalize_sha256(Some(&bad)).is_err());
    }

    /// 升级 payload 里的 sha256 字段要能被反序列化出来。
    #[test]
    fn upgrade_payload_deserializes_sha256() {
        let payload: UpgradePayload = serde_json::from_str(
            r#"{"download_url":"https://x/agent","sha256":"9f2c1e0b7a4d3c5e6f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6"}"#,
        )
        .expect("decode payload");
        assert_eq!(
            payload.sha256.as_deref(),
            Some("9f2c1e0b7a4d3c5e6f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6")
        );
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn self_uninstall_removes_installation_before_stopping_agent() {
        let script = render_self_uninstall_script(
            std::path::Path::new("/opt/api-monitor-agent"),
            std::path::Path::new("/tmp/api-monitor-agent-uninstall-test.sh"),
            1234,
            SERVICE_KIND,
        );

        let disable = script
            .find("systemctl disable api-monitor-agent.service")
            .expect("service must be disabled");
        let remove_unit = script
            .find("rm -f /etc/systemd/system/api-monitor-agent.service")
            .expect("systemd unit must be removed");
        // 脚本现在同时含 launchd / systemd 两个分支,这里只校验 systemd 分支内的顺序:
        // 先移走 unit 文件,再删安装目录,最后才停进程。
        let remove_install = script[remove_unit..]
            .find("rm -rf -- \"$INSTALL_DIR\"")
            .map(|offset| remove_unit + offset)
            .expect("install directory must be removed in systemd branch");
        let safety_guard = script
            .find("case \"$INSTALL_DIR\" in")
            .expect("install directory must be guarded");
        let stop = script
            .find("systemctl stop api-monitor-agent.service")
            .expect("service must be stopped");
        let remove_proxy = script
            .find("rm -rf -- /opt/api-monitor/proxy")
            .expect("managed proxy resources must be removed");
        let remove_empty_parent = script
            .find("rmdir /opt/api-monitor")
            .expect("empty managed parent must be removed");

        assert!(safety_guard < remove_install);
        assert!(safety_guard < remove_proxy);
        assert!(remove_proxy < remove_empty_parent);
        assert!(remove_proxy < stop);
        assert!(disable < remove_unit);
        assert!(remove_unit < remove_install);
        assert!(remove_install < stop);
        assert!(script.contains("\"/opt/api-monitor-agent\""));
        assert!(script.contains("rm -f -- \"$SCRIPT_PATH\""));
    }

    #[cfg(any(target_os = "linux", target_os = "macos"))]
    #[test]
    fn self_uninstall_only_accepts_managed_install_directory() {
        assert!(
            validate_self_uninstall_dir(std::path::Path::new("/opt/api-monitor-agent")).is_ok()
        );
        for unsafe_dir in ["/", "/opt", "/usr/bin", "/tmp/api-monitor-agent"] {
            assert!(validate_self_uninstall_dir(std::path::Path::new(unsafe_dir)).is_err());
        }
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn unix_upgrade_script_installs_systemd_watchdog_dropin() {
        let script = render_self_update_unix_script(
            std::path::Path::new("/opt/api-monitor-agent/api-monitor-agent"),
            "https://example.com/agent-linux-arm64",
            "deadbeef",
            "systemd",
        );
        assert!(script.contains("/etc/systemd/system/api-monitor-agent.service.d/10-watchdog.conf"));
        assert!(script.contains("WatchdogSec=90"));
        assert!(script.contains("Restart=always"));
        assert!(script.contains("StartLimitIntervalSec=0"));
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn self_uninstall_removes_systemd_watchdog_dropin() {
        let script = render_self_uninstall_script(
            std::path::Path::new("/opt/api-monitor-agent"),
            std::path::Path::new("/tmp/api-monitor-agent-uninstall-test.sh"),
            1234,
            SERVICE_KIND,
        );
        assert!(script.contains("rm -rf /etc/systemd/system/api-monitor-agent.service.d"));
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn launchd_self_update_script_uses_launchctl() {
        let script = render_self_update_unix_script(
            std::path::Path::new("/opt/api-monitor-agent/api-monitor-agent"),
            "https://example.com/agent-darwin-arm64",
            "deadbeef",
            "launchd",
        );
        assert!(script.contains("SERVICE_KIND='launchd'"));
        assert!(script.contains("launchctl bootout \"system/$LAUNCHD_LABEL\""));
        assert!(script.contains("launchctl bootstrap \"system\" \"$LAUNCHD_PLIST\""));
        assert!(script.contains("launchctl kickstart -k \"system/$LAUNCHD_LABEL\""));
        assert!(script.contains("shasum -a 256"));
        assert!(script.contains("/Library/LaunchDaemons/com.apimonitor.agent.plist"));
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn launchd_self_uninstall_removes_plist_before_install_dir() {
        let script = render_self_uninstall_script(
            std::path::Path::new("/opt/api-monitor-agent"),
            std::path::Path::new("/tmp/api-monitor-agent-uninstall-test.sh"),
            1234,
            "launchd",
        );
        let bootout = script
            .find("launchctl bootout")
            .expect("launchd service must be stopped");
        let remove_plist = script
            .find("rm -f \"$LAUNCHD_PLIST\"")
            .expect("launchd plist must be removed");
        let remove_install = script
            .find("rm -rf -- \"$INSTALL_DIR\"")
            .expect("install directory must be removed");
        assert!(bootout < remove_plist);
        assert!(remove_plist < remove_install);
        assert!(script.contains("/Library/LaunchDaemons/com.apimonitor.agent.plist"));
    }

    #[test]
    fn windows_launch_vbs_restarts_agent_in_loop() {
        let vbs = render_windows_launch_vbs(
            r"C:\Program Files\APIMonitorAgent\api-monitor-agent.exe",
            "https://panel.example.com",
            "host-1",
            "agent-key",
            r"C:\data",
        );
        assert!(vbs.contains("Do\n    WshShell.Run \"\"\"C:\\Program Files\\APIMonitorAgent\\api-monitor-agent.exe\"\" -s \"\"https://panel.example.com\"\" --id \"\"host-1\"\" -k \"\"agent-key\"\" -b\", 0, True\n    WScript.Sleep 3000\nLoop"));
        assert!(vbs.contains(r#"WshEnv("API_MONITOR_FILE_ROOTS") = "C:\data""#));
    }

    #[test]
    fn legacy_artifact_matches_upgrade_leftovers_only() {
        // 临时下载文件：必须被清理
        for legacy in [
            "api-monitor-agent.download",
            "api-monitor-agent.0123456789abcdef.download.exe",
            "runtime.download",
            // 更早期升级器的孤儿备份（不配 ROLLBACK.txt，无代码引用）
            "api-monitor-agent.previous",
            "api-monitor-agent.prev.exe",
        ] {
            assert!(is_legacy_artifact(legacy), "{legacy} should be cleaned");
        }
        // 升级备份：绝不能被自动清理。
        // 它们正是 ROLLBACK.txt 里写的回滚源，删掉就等于让回滚失效。
        for keep in [
            "api-monitor-agent.bak-20260101",
            "api-monitor-agent.bak-api-monitor-agent_0.6.36",
        ] {
            assert!(
                !is_legacy_artifact(keep),
                "{keep} 是 ROLLBACK.txt 的回滚目标，必须保留"
            );
        }
        // 正常文件：绝不能被误删
        for keep in [
            "api-monitor-agent",
            "api-monitor-agent.exe",
            "config.json",
            "aiagent_processes.json",
            "launch.vbs",
            "apimon-snapshot.db.gz",
            "ROLLBACK.txt",
        ] {
            assert!(!is_legacy_artifact(keep), "{keep} must be kept");
        }
    }

    // ---- execute_command_in：大输出 / 并发流 / 超时 / cwd ----

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn execute_command_returns_large_stdout_without_deadlock() {
        // 回归：旧实现先 wait() 再读管道，输出超过 64KB 管道缓冲时子进程阻塞在
        // write、父进程阻塞在 wait，只能等满超时。这里 1.2MB 输出必须在超时前返回。
        let started = Instant::now();
        let (output, code) = execute_command_in("seq 1 200000", 20, None)
            .await
            .expect("大输出命令不应死锁");
        assert_eq!(code, Some(0));
        assert!(started.elapsed() < Duration::from_secs(20), "不应等满超时");
        assert!(output.contains("200000"), "尾部输出不应丢失");
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn execute_command_keeps_stdout_and_stderr_together() {
        // 回归：旧实现先读完 stdout 再读 stderr，stderr 写满 64KB 时同样死锁。
        let (output, code) = execute_command_in(
            "for i in $(seq 1 20000); do echo 'err line' >&2; done; echo done",
            20,
            None,
        )
        .await
        .expect("大量 stderr 不应死锁");
        assert_eq!(code, Some(0));
        assert!(output.contains("err line"), "stderr 内容应合并进输出");
        assert!(output.contains("done"), "stdout 内容应保留");
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn execute_command_truncates_oversized_output_with_marker() {
        // 输出上限：超过 COMMAND_OUTPUT_LIMIT 时截断并显式标注，避免撑爆 WS 帧与 SQLite。
        let (output, _) = execute_command_in("head -c 1000000 /dev/zero | tr '\\0' 'a'", 20, None)
            .await
            .expect("超大输出应正常返回截断结果");
        assert!(output.contains("输出已截断"), "必须显式标注截断");
        assert!(
            output.len() < COMMAND_OUTPUT_LIMIT + 4096,
            "输出不应超过上限太多，实际 {}",
            output.len()
        );
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn execute_command_timeout_kills_process_group() {
        // 回归：超时只 kill 直接子进程会留下后台孙进程。整组终止后标记文件不应出现。
        let marker = format!("/tmp/api-monitor-agent-timeout-{}", std::process::id());
        let _ = std::fs::remove_file(&marker);
        let command = format!("(sleep 3; touch {}) & sleep 30", marker);
        let err = execute_command_in(&command, 1, None)
            .await
            .expect_err("应超时");
        assert!(err.contains("Command timed out"), "错误信息应说明超时：{}", err);
        tokio::time::sleep(Duration::from_secs(4)).await;
        assert!(
            !std::path::Path::new(&marker).exists(),
            "后台孙进程未被回收，仍写入了标记文件"
        );
        let _ = std::fs::remove_file(&marker);
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn execute_command_respects_cwd() {
        let (output, code) = execute_command_in("pwd", 10, Some("/tmp")).await.expect("pwd");
        assert_eq!(code, Some(0));
        assert!(output.trim().ends_with("/tmp"), "cwd 未生效：{}", output.trim());
    }

    #[test]
    fn command_output_truncates_on_char_boundary() {
        // 截断点落在多字节字符中间时应回退到边界，而不是产出替换字符。
        let mut output = CommandOutput::default();
        let chunk = "中".repeat(COMMAND_OUTPUT_LIMIT);
        output.push(chunk.as_bytes());
        let text = output.finish();
        assert!(!text.contains('\u{FFFD}'), "不应出现替换字符");
        assert!(text.contains("输出已截断"));
    }

    #[test]
    fn command_output_keeps_multibyte_tail_intact() {
        // 回归：早期 trim_utf8_tail 无条件后退到前导字节之前，
        // 输出恰好以完整多字节字符结尾时（如 `printf 中`）会整段丢掉。
        let text = "中文".to_string();
        let mut output = CommandOutput::default();
        output.push(text.as_bytes());
        let finished = output.finish();
        assert_eq!(finished, "中文", "完整的多字节尾部必须原样保留");

        // 单字符同理
        let mut single = CommandOutput::default();
        single.push("中".as_bytes());
        assert_eq!(single.finish(), "中");
    }

    #[test]
    fn trim_utf8_tail_keeps_complete_chars_trims_partial() {
        assert_eq!(trim_utf8_tail("中".as_bytes()), "中".as_bytes());
        assert_eq!(trim_utf8_tail(b"abc"), b"abc");
        assert_eq!(trim_utf8_tail(b""), b"");
        // "中" 的前两个字节 = 不完整的 3 字节序列，应被裁掉
        let partial = &"中".as_bytes()[..2];
        assert_eq!(trim_utf8_tail(partial), b"");
        // "a" + "中" 的前两个字节 → 只保留 "a"
        let mut mixed = Vec::from("a".as_bytes());
        mixed.extend_from_slice(partial);
        assert_eq!(trim_utf8_tail(&mixed), b"a");
    }

    #[test]
    fn command_output_keeps_tail_when_over_limit() {
        // 超限时必须保留尾部：报错与退出摘要都在末尾，只留头部等于丢掉诊断信息。
        let mut output = CommandOutput::default();
        output.push(b"HEAD-MARKER\n");
        for _ in 0..200 {
            output.push(&vec![b'a'; COMMAND_READ_CHUNK]);
        }
        output.push(b"\nTAIL-MARKER\n");
        let text = output.finish();
        assert!(text.starts_with("HEAD-MARKER"), "应保留头部");
        assert!(text.trim_end().ends_with("TAIL-MARKER"), "应保留尾部");
        assert!(text.len() <= COMMAND_OUTPUT_LIMIT + 1024, "总长受上限约束");
    }
}
