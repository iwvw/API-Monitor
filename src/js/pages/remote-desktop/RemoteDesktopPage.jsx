import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Button } from '@cloudflare/kumo/components/button';
import { DesktopDisplay, RefreshCw, X } from '../../components/Icons.jsx';
import {
  TOUCH_LONG_PRESS_MS,
  TOUCH_PINCH_SLOP,
  TOUCH_SCROLL_SLOP,
  TOUCH_TAP_MAX_MS,
  TOUCH_TAP_SLOP,
  consumeScrollDelta,
  isDoubleTap,
  nextPinchTransform,
  nextRemoteDesktopProfile,
  normalizedTrackpadDelta,
  normalizedVideoPoint,
  normalizedDesktopFps,
  pointDistance,
  remoteCursorPoint,
  remoteDesktopProfileForPreset,
  trackpadButtonMessage,
  trackpadPixelDelta,
} from '../../modules/remoteDesktopTouch.js';
import { ICE_SERVERS, SIGNAL_POLL_MS } from './constants.js';
import FloatingControlBar from './FloatingControlBar.jsx';
import {
  accumulateWheelDelta,
  buildShortcutKeyEvents,
  isInteractiveTarget,
} from './inputHelpers.js';
import { readDesktopPreferences, writeDesktopPreferences } from './preferences.js';
import {
  apiRequest,
  authHeaders,
  candidateTypeLabel,
  serverIdFromPath,
  stateLabel,
} from './utils.js';

const KEYBOARD_LOCK_KEYS = [
  'Escape',
  'Tab',
  'MetaLeft',
  'MetaRight',
  'AltLeft',
  'AltRight',
  'KeyW',
  'KeyT',
  'KeyN',
  'KeyR',
  'F11',
];

const TOOLBAR_AUTO_HIDE_MS = 2200;
const NOTICE_AUTO_HIDE_MS = 2600;

export default function RemoteDesktopPage() {
  const serverId = useMemo(serverIdFromPath, []);
  const [serverName, setServerName] = useState(serverId);
  const [state, setState] = useState('initializing');
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [videoReady, setVideoReady] = useState(false);
  const [fillMode, setFillMode] = useState('contain');
  const [isFullscreen, setIsFullscreen] = useState(false);
  const [keyboardLocked, setKeyboardLocked] = useState(false);
  const keyboardLockSupported = useMemo(
    () => typeof navigator !== 'undefined' && typeof navigator.keyboard?.lock === 'function',
    [],
  );
  const [viewTransform, setViewTransform] = useState({ scale: 1, x: 0, y: 0 });
  const [controlEnabled, setControlEnabled] = useState(true);
  // 画质档、帧率、触摸模式与悬浮栏固定状态从本地偏好恢复：刷新/重连后保持用户选择。
  // 必须在任何用到 desktopPreferences 的 useState 之前求值。
  const desktopPreferences = useMemo(readDesktopPreferences, []);
  const [toolbarPinned, setToolbarPinned] = useState(desktopPreferences.toolbarPinned);
  const toolbarPinnedRef = useRef(desktopPreferences.toolbarPinned);
  toolbarPinnedRef.current = toolbarPinned;
  const [toolbarVisible, setToolbarVisible] = useState(true);
  const [shortcutMenuOpen, setShortcutMenuOpen] = useState(false);
  const [controlCenterOpen, setControlCenterOpen] = useState(false);
  const hasOpenMenuRef = useRef(false);
  hasOpenMenuRef.current = shortcutMenuOpen || controlCenterOpen;
  const [touchInputMode, setTouchInputMode] = useState(desktopPreferences.touchMode);
  const touchModeRef = useRef(desktopPreferences.touchMode);
  touchModeRef.current = touchInputMode;
  const [qualityPreset, setQualityPreset] = useState(desktopPreferences.preset);
  const [fpsLimit, setFpsLimit] = useState(desktopPreferences.fps);
  const [clipboardSync, setClipboardSync] = useState(false);
  const clipboardSyncRef = useRef(false);
  clipboardSyncRef.current = clipboardSync;
  const [controlAcknowledged, setControlAcknowledged] = useState(false);
  // Agent 是否支持原生触摸注入（由 input-ack 通告）。旧版 Agent 不带该字段，
  // 此时保持 null = 「未知」，不弹任何提示，避免对旧版本误报。
  const [nativeTouchSupported, setNativeTouchSupported] = useState(null);
  // 控制协议 v1:Agent 在会话建立时下发显示器清单与视频档位上限;
  // 旧版 Agent 不带 capabilities 时这里保持空,UI 不显示显示器选择。
  const [monitors, setMonitors] = useState([]);
  const [monitor, setMonitor] = useState(0);
  const [videoStatus, setVideoStatus] = useState(null);
  const [stats, setStats] = useState({
    rtt: 0,
    local: '',
    remote: '',
    localLabel: '',
    remoteLabel: '',
    fps: 0,
    receivedFps: 0,
    droppedFps: 0,
    loss: 0,
    bufferMs: 0,
    bitrate: 0,
  });

  const desktopAreaRef = useRef(null);
  const surfaceRef = useRef(null);
  const videoRef = useRef(null);
  const peerRef = useRef(null);
  const channelRef = useRef(null);
  const pointerChannelRef = useRef(null);
  const sessionRef = useRef('');
  const stoppedRef = useRef(false);
  const connectionGenerationRef = useRef(0);
  const autoReconnectRef = useRef(0);
  const lastSignalRef = useRef(0);
  const pendingLocalIceRef = useRef([]);
  const pendingRemoteIceRef = useRef([]);
  // 同一会话同一 generation 的在途信令轮询。connect() 的首次短轮询与常驻长轮询
  // 循环可能同时读同一批信号（两次都从同一 since 游标拉取，会重复应用 answer/ICE）。
  // 并发调用直接复用同一个在途 Promise（而非各发一次请求），按 sessionId+generation
  // 作用域，使重连时新会话的轮询不被旧会话的在途长轮询挡住。
  const signalPollInFlightRef = useRef(null);
  const previousVideoStatsRef = useRef(null);
  // 「是否以触摸为主」仅由主指针类型决定。不能用 navigator.maxTouchPoints > 0：
  // 那表示「设备具备触摸能力」，而不是「用户在用触摸操作」——带触摸屏的 Windows
  // 笔记本、装了 Precision Touchpad 的台式机会因此被误判为移动端，档位被静默压到
  // 30fps / 6Mbps，用户在 UI 上选 60 FPS 也永远上不去。
  const coarsePointerRef = useRef(Boolean(window.matchMedia?.('(pointer: coarse)').matches));
  const baseProfileRef = useRef(remoteDesktopProfileForPreset(
    desktopPreferences.preset,
    coarsePointerRef.current,
    desktopPreferences.fps,
  ));
  const streamProfileRef = useRef(baseProfileRef.current);
  const qualityPresetRef = useRef(desktopPreferences.preset);
  const fpsLimitRef = useRef(desktopPreferences.fps);
  const monitorRef = useRef(0);
  monitorRef.current = monitor;
  const healthyIntervalsRef = useRef(0);
  const pointerFrameRef = useRef(0);
  const absolutePointerFrameRef = useRef(0);
  const pendingAbsolutePointerRef = useRef(null);
  // 绝对 hover 帧的单调序号：不可靠通道会乱序，Agent 据此丢弃过期帧。
  const absolutePointerSequenceRef = useRef(0);
  const pendingRelativePointerRef = useRef({ x: 0, y: 0 });
  const pointerSequenceRef = useRef(0);
  const lastPointerAckRef = useRef(0);
  const cursorPositionRef = useRef({ x: 0.5, y: 0.5 });
  // 远程光标覆盖层。Agent 不再把系统光标烧进视频帧（capture_cursor: false），
  // 前端也曾在 3af70f46 移除了虚拟光标——两者叠加导致远程光标完全不可见，
  // 触屏下完全没有定位反馈。这里用本地已知位置直接驱动一个覆盖层，零延迟。
  const cursorOverlayRef = useRef(null);
  const cursorVisibleRef = useRef(false);
  // placeCursorOverlay 只读 ref：connect() 里的 pointer-position 回调是 useCallback
  // 捕获的，若直接读 fillMode 状态会拿到旧值，覆盖层在切换「填满/适应」后错位。
  const fillModeRef = useRef(fillMode);
  fillModeRef.current = fillMode;
  const syncCursorOverlayRef = useRef(null);
  const touchGestureRef = useRef(null);
  const lastTapRef = useRef(null);
  const longPressTimerRef = useRef(0);
  const ignoreMouseUntilRef = useRef(0);
  const viewTransformRef = useRef(viewTransform);
  const remoteInputRef = useRef(null);
  const remoteInputValueRef = useRef('');
  const remoteComposingRef = useRef(false);
  const lastSentClipboardRef = useRef('');
  const lastReceivedClipboardRef = useRef('');
  const skipAutoReconnectRef = useRef(false);
  // 本会话是否已被同一主机的新连接接管。接管是正常结果而非错误：停止轮询并
  // 提供「重新接管」入口，不自动重连（自动重连会与新页签互相抢占）。
  const supersededRef = useRef(false);
  const connectRef = useRef(null);
  const unmountedRef = useRef(false);
  // 追踪已按下的键盘键与鼠标键，失焦/切标签/关闭控制时自动补发释放，防卡键。
  const pressedKeysRef = useRef(new Map());
  const pressedButtonsRef = useRef(new Set());
  const wheelRemainderRef = useRef({ x: 0, y: 0 });
  const wheelResetTimerRef = useRef(0);
  const toolbarHideTimerRef = useRef(0);
  const noticeTimerRef = useRef(0);
  const pointerInsideVideoRef = useRef(false);
  // 与后端 REMOTE_DESKTOP_ICE_SERVERS 同步的 ICE 列表；首次建会话若发现后端
  // 下发了自定义 STUN/TURN，会更新此 ref 并立即用新配置重建一次连接。
  const iceServersRef = useRef(ICE_SERVERS);

  const showNotice = useCallback((message) => {
    if (noticeTimerRef.current) window.clearTimeout(noticeTimerRef.current);
    setNotice(message);
    if (message) {
      noticeTimerRef.current = window.setTimeout(() => {
        noticeTimerRef.current = 0;
        setNotice('');
      }, NOTICE_AUTO_HIDE_MS);
    }
  }, []);

  const persistPreferences = useCallback((overrides = {}) => {
    writeDesktopPreferences({
      preset: overrides.preset ?? qualityPresetRef.current,
      fps: overrides.fps ?? fpsLimitRef.current,
      touchMode: overrides.touchMode ?? touchModeRef.current,
      toolbarPinned: overrides.toolbarPinned ?? toolbarPinnedRef.current,
    });
  }, []);

  const clearToolbarHideTimer = useCallback(() => {
    if (toolbarHideTimerRef.current) {
      window.clearTimeout(toolbarHideTimerRef.current);
      toolbarHideTimerRef.current = 0;
    }
  }, []);

  const scheduleToolbarHide = useCallback((delay = TOOLBAR_AUTO_HIDE_MS) => {
    clearToolbarHideTimer();
    if (toolbarPinnedRef.current || hasOpenMenuRef.current) return;
    toolbarHideTimerRef.current = window.setTimeout(() => {
      toolbarHideTimerRef.current = 0;
      if (!toolbarPinnedRef.current && !hasOpenMenuRef.current) {
        setToolbarVisible(false);
      }
    }, delay);
  }, [clearToolbarHideTimer]);

  const handleToolbarEnter = useCallback(() => {
    clearToolbarHideTimer();
    setToolbarVisible(true);
    // 移入悬浮栏时立刻恢复本地指针并隐藏远程光标覆盖层，避免双光标。
    pointerInsideVideoRef.current = false;
    if (surfaceRef.current) surfaceRef.current.style.cursor = 'default';
    if (cursorOverlayRef.current) cursorOverlayRef.current.style.display = 'none';
    cursorVisibleRef.current = false;
  }, [clearToolbarHideTimer]);

  const handleToolbarLeave = useCallback(() => {
    scheduleToolbarHide();
  }, [scheduleToolbarHide]);

  const handleToolbarExpand = useCallback(() => {
    clearToolbarHideTimer();
    setToolbarVisible(true);
  }, [clearToolbarHideTimer]);

  const handleShortcutMenuOpenChange = useCallback((open) => {
    setShortcutMenuOpen(open);
    const anyOpen = open || controlCenterOpen;
    hasOpenMenuRef.current = anyOpen;
    if (anyOpen) {
      clearToolbarHideTimer();
      setToolbarVisible(true);
    } else {
      surfaceRef.current?.focus({ preventScroll: true });
      scheduleToolbarHide();
    }
  }, [clearToolbarHideTimer, controlCenterOpen, scheduleToolbarHide]);

  const handleControlCenterOpenChange = useCallback((open) => {
    setControlCenterOpen(open);
    const anyOpen = open || shortcutMenuOpen;
    hasOpenMenuRef.current = anyOpen;
    if (anyOpen) {
      clearToolbarHideTimer();
      setToolbarVisible(true);
    } else {
      surfaceRef.current?.focus({ preventScroll: true });
      scheduleToolbarHide();
    }
  }, [clearToolbarHideTimer, scheduleToolbarHide, shortcutMenuOpen]);

  const toggleToolbarPin = useCallback(() => {
    setToolbarPinned((prev) => {
      const next = !prev;
      toolbarPinnedRef.current = next;
      persistPreferences({ toolbarPinned: next });
      if (next) {
        clearToolbarHideTimer();
        setToolbarVisible(true);
      } else {
        scheduleToolbarHide(1200);
      }
      return next;
    });
  }, [clearToolbarHideTimer, persistPreferences, scheduleToolbarHide]);

  const sendControl = useCallback((payload, { reliable = false } = {}) => {
    const highFrequency = payload.type === 'pointer'
      || payload.type === 'pointer-relative'
      || payload.type === 'wheel'
      || ((payload.type === 'pointer-contact' || payload.type === 'touch-contact') && payload.action === 'move');
    const fastChannel = pointerChannelRef.current;
    // 移动类事件优先走不可靠通道；但按钮/首尾帧等「必须送达」的包即使被显式
    // 要求可靠，也不应该因为高频通道拥塞就整包丢弃，因此兜底到可靠通道。
    const channel = !reliable && highFrequency && fastChannel?.readyState === 'open'
      ? fastChannel
      : channelRef.current;
    if (!controlEnabled || channel?.readyState !== 'open') return false;
    // 丢弃阈值只作用于不可靠通道：可靠通道上的移动帧不能丢，否则触摸拖动的
    // 首尾位置会缺失。不可靠通道拥塞时直接丢弃最新帧，下一帧会覆盖。
    if (highFrequency && channel === fastChannel && channel.bufferedAmount > 16 * 1024) return false;
    channel.send(JSON.stringify(payload));
    return true;
  }, [controlEnabled]);

  const requestPointerPosition = useCallback(() => {
    pointerSequenceRef.current = (pointerSequenceRef.current + 1) >>> 0;
    sendControl({
      type: 'pointer-query',
      sequence: pointerSequenceRef.current,
    }, { reliable: true });
  }, [sendControl]);

  const updateViewTransform = useCallback((next) => {
    viewTransformRef.current = next;
    setViewTransform(next);
  }, []);

  const resetViewTransform = useCallback(() => {
    updateViewTransform({ scale: 1, x: 0, y: 0 });
  }, [updateViewTransform]);

  const clearLongPress = useCallback(() => {
    if (longPressTimerRef.current) window.clearTimeout(longPressTimerRef.current);
    longPressTimerRef.current = 0;
  }, []);

  const postSignal = useCallback(async (signal, peer, generation) => {
    if (peer !== peerRef.current || generation !== connectionGenerationRef.current || stoppedRef.current) return;
    const sessionId = sessionRef.current;
    if (!sessionId) {
      pendingLocalIceRef.current.push(signal);
      return;
    }
    await apiRequest(`/api/server/remote-desktop/sessions/${encodeURIComponent(sessionId)}/signals`, {
      method: 'POST',
      headers: authHeaders(true),
      body: JSON.stringify({ signal }),
    });
  }, []);

  const bindChannel = useCallback((channel, peer, generation) => {
    channelRef.current = channel;
    channel.onopen = () => {
      if (peer !== peerRef.current || generation !== connectionGenerationRef.current) return;
      setState('connected');
      setError('');
      surfaceRef.current?.focus();
      channel.send(JSON.stringify({ type: 'video-config', ...streamProfileRef.current, monitor: monitorRef.current }));
    };
    channel.onclose = () => {
      if (peer === peerRef.current && generation === connectionGenerationRef.current) setState('closed');
    };
    channel.onerror = () => {
      if (peer !== peerRef.current || generation !== connectionGenerationRef.current) return;
      setState('failed');
      setError('P2P 数据通道异常。网络可能存在对称 NAT、CGNAT 或 UDP 防火墙。');
    };
  }, []);

  const applyRemoteSignal = useCallback(async (signal, sessionId, generation) => {
    if (sessionRef.current !== sessionId || generation !== connectionGenerationRef.current) return;
    const peer = peerRef.current;
    if (!peer || !signal) return;
    if (signal.kind === 'answer') {
      // 重复/回放的 answer 会在 stable 状态下再次 setRemoteDescription，抛
      // "Called in wrong state: stable"（首次 poll 与常驻长轮询循环可能竞争同一批
      // 信号，双方都读到同一个 answer）。只有仍持有本地 offer 时才应用，重复的直接忽略。
      if (peer.signalingState !== 'have-local-offer') return;
      await peer.setRemoteDescription(signal.sdp);
      for (const candidate of pendingRemoteIceRef.current.splice(0)) {
        await peer.addIceCandidate(candidate).catch(() => {});
      }
    } else if (signal.kind === 'ice' && signal.candidate) {
      if (peer.remoteDescription) await peer.addIceCandidate(signal.candidate).catch(() => {});
      else pendingRemoteIceRef.current.push(signal.candidate);
    } else if (signal.kind === 'error') {
      setState('error');
      setError(signal.message || 'Windows Agent 启动远程桌面失败');
    }
  }, []);

  const pollSignals = useCallback((sessionId, generation, longPoll = false) => {
    if (!sessionId || stoppedRef.current || sessionRef.current !== sessionId || generation !== connectionGenerationRef.current) return Promise.resolve(true);
    const pollKey = `${generation}:${sessionId}`;
    const inFlight = signalPollInFlightRef.current;
    if (inFlight && inFlight.key === pollKey) return inFlight.promise;
    const promise = (async () => {
      try {
        const data = await apiRequest(`/api/server/remote-desktop/sessions/${encodeURIComponent(sessionId)}/signals?since=${lastSignalRef.current}&wait=${longPoll ? 15000 : 0}`, {
          headers: authHeaders(),
          cache: 'no-store',
        });
        if (sessionRef.current !== sessionId || generation !== connectionGenerationRef.current) return true;
        if (data.state) setState(data.state);
        for (const item of data.signals || []) {
          if (sessionRef.current !== sessionId || generation !== connectionGenerationRef.current) return true;
          lastSignalRef.current = Math.max(lastSignalRef.current, Number(item.id) || 0);
          await applyRemoteSignal(item.payload, sessionId, generation);
        }
        return true;
      } catch (err) {
        // 会话被同一主机的新连接接管：后端返回 409 + reason=superseded。这不是
        // 错误状态，而是「另一处已接管」的正常结果——必须停止轮询并提示，同时
        // 绝不能落入自动重连（否则两个页签会互相抢占形成重连风暴）。
        if (err.status === 409 && err.reason === 'superseded') {
          supersededRef.current = true;
          skipAutoReconnectRef.current = true;
          setState('superseded');
          setError('');
          return false;
        }
        if (!stoppedRef.current && sessionRef.current === sessionId && generation === connectionGenerationRef.current) {
          setError(err.message || '信令同步失败');
        }
        // 会话已不存在（404/409）：让调用方停止轮询该会话，避免对已失效的会话
        // 无延迟死循环重试（例如同一主机在另一标签页被重新创建时旧会话会被回收）。
        return err.status !== 404 && err.status !== 409;
      } finally {
        if (signalPollInFlightRef.current?.key === pollKey) signalPollInFlightRef.current = null;
      }
    })();
    signalPollInFlightRef.current = { key: pollKey, promise };
    return promise;
  }, [applyRemoteSignal]);

  const releaseMediaResources = useCallback(() => {
    channelRef.current?.close?.();
    pointerChannelRef.current?.close?.();
    peerRef.current?.close?.();
    channelRef.current = null;
    pointerChannelRef.current = null;
    peerRef.current = null;
    previousVideoStatsRef.current = null;
    pendingAbsolutePointerRef.current = null;
    pendingRelativePointerRef.current = { x: 0, y: 0 };
    if (videoRef.current) videoRef.current.srcObject = null;
    setVideoReady(false);
  }, []);

  const closeSession = useCallback(async () => {
    connectionGenerationRef.current += 1;
    stoppedRef.current = true;
    // 不在这里重置 autoReconnectRef：closeSession 每次 connect() 都会调用，
    // 重置它会让「连续失败上限」永久失效。该计数由 scheduleAutoReconnect 递增、
    // 连接成功时清零；用户主动重连走 manualReconnect 显式获得新预算。
    const sessionId = sessionRef.current;
    sessionRef.current = '';
    releaseMediaResources();
    pointerSequenceRef.current = 0;
    lastPointerAckRef.current = 0;
    if (sessionId) {
      await fetch(`/api/server/remote-desktop/sessions/${encodeURIComponent(sessionId)}`, {
        method: 'DELETE',
        headers: authHeaders(),
        keepalive: true,
      }).catch(() => {});
    }
  }, [releaseMediaResources]);

  // Retry a failed P2P attempt after a short backoff. Under a global proxy /
  // TUN the first hole-punch often fails while later attempts (after ICE has
  // gathered more candidates) succeed. Keep retrying (with capped attempts)
  // so transient link changes do not dead-end the session.
  const scheduleAutoReconnect = useCallback(() => {
    if (stoppedRef.current) return;
    if (autoReconnectRef.current >= 8) return;
    autoReconnectRef.current += 1;
    const attempt = autoReconnectRef.current;
    window.setTimeout(() => {
      if (stoppedRef.current || attempt !== autoReconnectRef.current) return;
      connectRef.current?.();
    }, 500 * attempt);
  }, []);

  // 用户主动重连（「重新连接」/「重新接管」按钮）：给一次全新的重试预算。
  // 自动重连有 8 次上限，避免 Agent 长期离线时无界重试；但用户显式点击是明确
  // 意图，不应被此前的连续失败计数挡住。
  const manualReconnect = useCallback(() => {
    autoReconnectRef.current = 0;
    connectRef.current?.();
  }, []);

  const connect = useCallback(async () => {
    await closeSession();
    if (unmountedRef.current) return;
    const generation = connectionGenerationRef.current;
    stoppedRef.current = false;
    skipAutoReconnectRef.current = false;
    supersededRef.current = false;
    setState('initializing');
    setError('');
    setControlAcknowledged(false);
    setNativeTouchSupported(null);
    baseProfileRef.current = remoteDesktopProfileForPreset(
      qualityPresetRef.current,
      coarsePointerRef.current,
      fpsLimitRef.current,
    );
    streamProfileRef.current = baseProfileRef.current;
    healthyIntervalsRef.current = 0;
    lastSignalRef.current = 0;
    pendingLocalIceRef.current = [];
    pendingRemoteIceRef.current = [];
    // 此处不重置 autoReconnectRef：它是「连续失败次数」，由 scheduleAutoReconnect
    // 递增、只有真正连上（connectionstate = connected）才清零。若在此重置，
    // 自愈重连永远触达不到 8 次上限，Agent 长期离线时会无界重试。
    try {
      // 并行获取主机名称，不阻塞 WebRTC Offer 与会话创建（省去一个串行 RTT）。
      apiRequest(`/api/server/s/${encodeURIComponent(serverId)}`, { headers: authHeaders(), cache: 'no-store' })
        .then((server) => {
          if (generation !== connectionGenerationRef.current) return;
          if (server?.name || server?.hostname) {
            setServerName(server.name || server.hostname);
          }
        })
        .catch(() => {});
      const peer = new RTCPeerConnection({ iceServers: iceServersRef.current, iceCandidatePoolSize: 4 });
      peerRef.current = peer;
      peer.onconnectionstatechange = () => {
        if (peer !== peerRef.current || generation !== connectionGenerationRef.current) return;
        const next = peer.connectionState;
        if (next === 'connected') {
          setState('connected');
          autoReconnectRef.current = 0;
        } else if (next === 'failed') {
          setState('failed');
          scheduleAutoReconnect();
        } else if (next === 'disconnected') {
          setState('disconnected');
          // ICE may recover on its own after a brief probe; only auto-reconnect
          // on the hard `failed` state to avoid thundering reconnect loops.
        } else if (next === 'closed') {
          setState('closed');
        }
      };
      peer.onicecandidate = (event) => {
        if (event.candidate) postSignal({ kind: 'ice', candidate: event.candidate.toJSON() }, peer, generation).catch(() => {});
      };
      peer.ontrack = (event) => {
        if (peer !== peerRef.current || generation !== connectionGenerationRef.current || event.track.kind !== 'video') return;
        const receiver = event.receiver;
        try {
          // 不锁定抖动缓冲。原实现把 playoutDelayHint / jitterBufferTarget 强制为 0，
          // 等于不给解码器任何余量，网络一抖就卡顿并被判定为劣化而降码率。
          // playoutDelayHint 是可空属性，重置为 undefined 交还 UA 决定（LiveKit 客户端
          // 默认就是这么做的）；jitterBufferTarget 不可为空，因此完全不设置、保留 UA 默认。
          if ('playoutDelayHint' in receiver) receiver.playoutDelayHint = undefined;
        } catch {
          // Some mobile browsers expose these experimental hints as read-only.
        }
        const stream = event.streams[0] || new MediaStream([event.track]);
        if (videoRef.current) {
          videoRef.current.srcObject = stream;
          videoRef.current.play().catch(() => {});
        }
      };
      peer.addTransceiver('video', { direction: 'recvonly' });
      const channel = peer.createDataChannel('remote-desktop', { ordered: true });
      bindChannel(channel, peer, generation);
      pointerChannelRef.current = peer.createDataChannel('remote-pointer', { ordered: false, maxRetransmits: 0 });
      const handleControlMessage = (event) => {
        if (peer !== peerRef.current || generation !== connectionGenerationRef.current) return;
        if (typeof event.data === 'string') {
          try {
            const meta = JSON.parse(event.data);
            if (meta.type === 'input-ack') {
              setControlAcknowledged(true);
              // Agent 通告的触摸注入能力。不支持时「直接触摸」会静默失效，
              // 这里记录一下供 UI 降级提示（缺字段视为不支持，兼容旧 Agent）。
              if (typeof meta.native_touch === 'boolean') setNativeTouchSupported(meta.native_touch);
            }
            if (meta.type === 'capabilities') {
              // 显示器清单(含分辨率);旧 Agent 不发该消息,保持空列表。
              if (Array.isArray(meta.monitors)) setMonitors(meta.monitors);
            }
            if (meta.type === 'video-status') {
              setVideoStatus({
                fps: Number(meta.fps || 0),
                bitrate: Number(meta.bitrate || 0),
                maxLongEdge: Number(meta.maxLongEdge || 0),
                monitor: Number(meta.monitor || 0),
              });
            }
            if (meta.type === 'clipboard') {
              const text = String(meta.text || '');
              lastReceivedClipboardRef.current = text;
              lastSentClipboardRef.current = text;
              // 自动同步关闭时不覆盖本地剪贴板（保护本地图片/富文本内容）；
              // 「剪贴板」按钮的本地->远程方向始终可用。
              if (clipboardSyncRef.current) {
                navigator.clipboard?.writeText?.(text).catch(() => {});
              }
            }
            if (meta.type === 'pointer-position' && Number(meta.sequence || 0) >= lastPointerAckRef.current) {
              lastPointerAckRef.current = Number(meta.sequence || 0);
              cursorPositionRef.current = {
                x: Math.max(0, Math.min(1, Number(meta.x || 0))),
                y: Math.max(0, Math.min(1, Number(meta.y || 0))),
              };
              // 远端光标可能被主机本地操作移动，回传位置也要同步覆盖层。
              // 首次回传同时负责让覆盖层出现（用户还没动过鼠标时也有定位反馈）。
              syncCursorOverlayRef.current?.();
            }
          } catch {
            // Ignore unknown control messages.
          }
        }
      };
      channel.onmessage = handleControlMessage;
      pointerChannelRef.current.onmessage = handleControlMessage;
      const offer = await peer.createOffer();
      await peer.setLocalDescription(offer);
      setState('connecting');
      const created = await apiRequest('/api/server/remote-desktop/sessions', {
        method: 'POST',
        headers: authHeaders(true),
        // 连同初始档位一起下发，使首帧就按用户选定的画质档 + 帧率档编码，
        // 而不是先按 Agent 默认档跑一段再由 video-config 纠正。
        body: JSON.stringify({
          serverId,
          offer: peer.localDescription,
          profile: baseProfileRef.current,
        }),
      });
      if (generation !== connectionGenerationRef.current || peer !== peerRef.current) {
        await fetch(`/api/server/remote-desktop/sessions/${encodeURIComponent(created.sessionId)}`, {
          method: 'DELETE', headers: authHeaders(), keepalive: true,
        }).catch(() => {});
        return;
      }
      sessionRef.current = created.sessionId;
      // 若后端通过 REMOTE_DESKTOP_ICE_SERVERS 下发了自定义 STUN/TURN 且与当前
      // PeerConnection 配置不同，缓存后立即用新配置重建一次，确保浏览器侧同样生效。
      if (Array.isArray(created.iceServers) && created.iceServers.length > 0) {
        const nextJson = JSON.stringify(created.iceServers);
        if (nextJson !== JSON.stringify(iceServersRef.current)) {
          iceServersRef.current = created.iceServers;
          connectRef.current?.();
          return;
        }
      }
      for (const signal of pendingLocalIceRef.current.splice(0)) await postSignal(signal, peer, generation);
      // 首次拉取：若会话在建立瞬间就被同主机的新连接接管（另一个页签同时接管），
      // 进入「已被接管」终态。这不是错误，也不自动重连——否则两个页签会互相
      // 抢占形成重连风暴；页面提供一键「重新接管」入口。
      const alive = await pollSignals(created.sessionId, generation);
      if (!alive && generation === connectionGenerationRef.current) {
        sessionRef.current = '';
        if (supersededRef.current) {
          setState('superseded');
          setError('');
        } else {
          // 会话在建立瞬间就失效：同样交给自动重连自愈，而不是要求用户刷新。
          setState('closed');
          setError('');
        }
      }
    } catch (err) {
      if (generation === connectionGenerationRef.current) {
        // superseded 已在 pollSignals 内处理为专门状态，这里不再覆盖为通用错误。
        if (!supersededRef.current) {
          setState('error');
          setError(err.message || '远程桌面初始化失败');
        }
        // 4xx 表示请求本身被拒绝（Agent 离线 / 不支持等），重试不会改变
        // 结果；网络类错误仍在可恢复范围内，保留自动重连。
        if (err.status === 400 || err.status === 409) {
          skipAutoReconnectRef.current = true;
        }
      }
    }
  }, [bindChannel, closeSession, pollSignals, postSignal, serverId]);
  connectRef.current = connect;

  useEffect(() => {
    connect();
    let signalLoopCancelled = false;
    const runSignalLoop = async () => {
      while (!signalLoopCancelled) {
        const sessionId = sessionRef.current;
        const generation = connectionGenerationRef.current;
        if (!sessionId) {
          await new Promise(resolve => window.setTimeout(resolve, SIGNAL_POLL_MS));
          continue;
        }
        const alive = await pollSignals(sessionId, generation, true);
        if (!alive) {
          // 仅当「正在轮询的会话仍是当前会话」时才判定为终态并退出。重连/刷新
          // 会让 closeSession 递增 generation 并清空 sessionRef，此时在途的旧会话
          // 长轮询会收到 404——那不是会话被回收，而是已被新会话取代，必须继续
          // 轮询，否则新会话将无人拉取 answer/ICE，导致重连后永远没有画面。
          const stillCurrent = !signalLoopCancelled
            && sessionRef.current === sessionId
            && generation === connectionGenerationRef.current;
          if (stillCurrent) {
            sessionRef.current = '';
            if (supersededRef.current) {
              // 被同主机的新连接接管：正常结果，停止轮询并提示接管，页面上的
              // 「重新接管」按钮可一键夺回。不自动重连——两个页签自动互相抢占
              // 会形成重连风暴。
              skipAutoReconnectRef.current = true;
              setState('superseded');
              setError('');
            } else {
              // 会话真的没了（后端重启、空闲回收、Agent 重连等）。这不是需要用户
              // 手动刷新的错误：清掉失效会话并置为 closed，由监听 state 的自动
              // 重连 effect 按退避序列重建会话，页面自行恢复。
              setState('closed');
              setError('');
            }
            break;
          }
          // 会话已被新连接取代：短暂等待后由下一轮循环接管新会话。
          await new Promise(resolve => window.setTimeout(resolve, SIGNAL_POLL_MS));
        }
      }
    };
    runSignalLoop();
    const statsTimer = window.setInterval(async () => {
      const peer = peerRef.current;
      if (!peer) return;
      const reports = await peer.getStats().catch(() => null);
      if (!reports) return;
      let pair;
      let localCandidate;
      let remoteCandidate;
      let video;
      reports.forEach((report) => {
        if (report.type === 'candidate-pair' && (report.selected || report.nominated) && report.state === 'succeeded') pair = report;
        if (report.type === 'inbound-rtp' && report.kind === 'video' && !report.isRemote) video = report;
      });
      if (pair) {
        localCandidate = reports.get(pair.localCandidateId);
        remoteCandidate = reports.get(pair.remoteCandidateId);
      }
      const now = performance.now();
      const previous = previousVideoStatsRef.current;
      const elapsedSeconds = previous ? Math.max(0.001, (now - previous.at) / 1000) : 0;
      const framesReceivedDelta = previous ? Math.max(0, Number(video?.framesReceived || 0) - previous.framesReceived) : 0;
      const decodedDelta = previous ? Math.max(0, Number(video?.framesDecoded || 0) - previous.framesDecoded) : 0;
      const droppedDelta = previous ? Math.max(0, Number(video?.framesDropped || 0) - previous.framesDropped) : 0;
      const bytesDelta = previous ? Math.max(0, Number(video?.bytesReceived || 0) - previous.bytesReceived) : 0;
      const receivedDelta = previous ? Math.max(0, Number(video?.packetsReceived || 0) - previous.packetsReceived) : 0;
      const lostDelta = previous ? Math.max(0, Number(video?.packetsLost || 0) - previous.packetsLost) : 0;
      const jitterCountDelta = previous ? Math.max(0, Number(video?.jitterBufferEmittedCount || 0) - previous.jitterCount) : 0;
      const jitterDelayDelta = previous ? Math.max(0, Number(video?.jitterBufferDelay || 0) - previous.jitterDelay) : 0;
      previousVideoStatsRef.current = video ? {
        at: now,
        framesReceived: Number(video.framesReceived || 0),
        framesDecoded: Number(video.framesDecoded || 0),
        framesDropped: Number(video.framesDropped || 0),
        bytesReceived: Number(video.bytesReceived || 0),
        packetsReceived: Number(video.packetsReceived || 0),
        packetsLost: Number(video.packetsLost || 0),
        jitterCount: Number(video.jitterBufferEmittedCount || 0),
        jitterDelay: Number(video.jitterBufferDelay || 0),
      } : null;
      const measuredFps = Number(video?.framesPerSecond || (elapsedSeconds ? decodedDelta / elapsedSeconds : 0));
      const measuredReceivedFps = elapsedSeconds ? framesReceivedDelta / elapsedSeconds : 0;
      const measuredDroppedFps = elapsedSeconds ? droppedDelta / elapsedSeconds : 0;
      const measuredLoss = receivedDelta + lostDelta ? (lostDelta / (receivedDelta + lostDelta)) * 100 : 0;
      const measuredBufferMs = jitterCountDelta ? (jitterDelayDelta / jitterCountDelta) * 1000 : 0;
      const measuredRtt = Math.round(Number(pair?.currentRoundTripTime || 0) * 1000);
      const videoPixels = (videoRef.current?.videoWidth || 1920) * (videoRef.current?.videoHeight || 1080);
      // 仅作为劣化下限的参考上限；真实编码档位由 Agent 按原生桌面像素决定。
      const nativeBitrate = videoPixels >= 8_294_400 ? 40_000_000
        : videoPixels >= 3_686_400 ? 28_000_000
          : videoPixels >= 2_073_600 ? 20_000_000
            : 12_000_000;
      const adaptation = nextRemoteDesktopProfile({
        loss: measuredLoss,
        rtt: measuredRtt,
        bufferMs: measuredBufferMs,
        droppedFps: measuredDroppedFps,
        nativeBitrate,
        healthyIntervals: healthyIntervalsRef.current,
        current: streamProfileRef.current,
        base: baseProfileRef.current,
      });
      const nextProfile = adaptation.profile;
      healthyIntervalsRef.current = adaptation.healthyIntervals;
      const currentProfile = streamProfileRef.current;
      if (nextProfile.fps !== currentProfile.fps
        || nextProfile.bitrate !== currentProfile.bitrate
        || nextProfile.maxLongEdge !== currentProfile.maxLongEdge) {
        streamProfileRef.current = nextProfile;
        const controlChannel = channelRef.current;
        if (controlChannel?.readyState === 'open') {
          controlChannel.send(JSON.stringify({ type: 'video-config', ...nextProfile, monitor: monitorRef.current }));
        }
      }
      setStats({
        rtt: measuredRtt,
        local: localCandidate ? `${localCandidate.candidateType || 'host'} · ${localCandidate.protocol || 'udp'}` : '',
        remote: remoteCandidate ? `${remoteCandidate.candidateType || 'host'} · ${remoteCandidate.protocol || 'udp'}` : '',
        localLabel: candidateTypeLabel(localCandidate ? `${localCandidate.candidateType || 'host'} · ${localCandidate.protocol || 'udp'}` : ''),
        remoteLabel: candidateTypeLabel(remoteCandidate ? `${remoteCandidate.candidateType || 'host'} · ${remoteCandidate.protocol || 'udp'}` : ''),
        fps: measuredFps,
        receivedFps: measuredReceivedFps,
        droppedFps: measuredDroppedFps,
        loss: measuredLoss,
        bufferMs: measuredBufferMs,
        bitrate: elapsedSeconds ? (bytesDelta * 8) / elapsedSeconds : 0,
      });
    }, 2000);
    return () => {
      signalLoopCancelled = true;
      window.clearInterval(statsTimer);
      unmountedRef.current = true;
      closeSession();
    };
  }, [closeSession, connect, pollSignals]);

  const releaseAllInputs = useCallback(() => {
    const channel = channelRef.current;
    const canSend = channel?.readyState === 'open';
    if (canSend) {
      for (const [, entry] of pressedKeysRef.current) {
        channel.send(JSON.stringify({
          type: 'key',
          key: entry.key,
          code: entry.code,
          action: 'up',
        }));
      }
      for (const button of pressedButtonsRef.current) {
        channel.send(JSON.stringify({
          type: 'mouse',
          button,
          action: 'up',
        }));
      }
    }
    pressedKeysRef.current.clear();
    pressedButtonsRef.current.clear();
  }, []);

  const unlockKeyboard = useCallback(() => {
    try {
      navigator.keyboard?.unlock?.();
    } catch {
      // 浏览器不支持时忽略。
    }
    setKeyboardLocked(false);
  }, []);

  const lockKeyboard = useCallback(async ({ silent = false } = {}) => {
    if (!keyboardLockSupported) return false;
    try {
      await navigator.keyboard.lock(KEYBOARD_LOCK_KEYS);
      setKeyboardLocked(true);
      if (!silent) showNotice('已锁定系统快捷键（长按 Esc 退出全屏）');
      return true;
    } catch {
      setKeyboardLocked(false);
      return false;
    }
  }, [keyboardLockSupported, showNotice]);

  const toggleKeyboardLock = useCallback(() => {
    if (keyboardLocked) {
      unlockKeyboard();
      showNotice('已释放系统快捷键锁定');
    } else {
      lockKeyboard();
    }
  }, [keyboardLocked, lockKeyboard, showNotice, unlockKeyboard]);

  // 同步弹出窗口标题，方便在任务栏与 Alt+Tab 列表中辨认主机。
  useEffect(() => {
    const previousTitle = document.title;
    document.title = serverName ? `${serverName} - 远程桌面` : '远程桌面';
    return () => {
      document.title = previousTitle;
    };
  }, [serverName]);

  // 视频就绪后，若控制栏未钉住，延迟自动收起进入纯画面沉浸态。
  useEffect(() => {
    if (!videoReady) {
      clearToolbarHideTimer();
      setToolbarVisible(true);
      return undefined;
    }
    surfaceRef.current?.focus({ preventScroll: true });
    scheduleToolbarHide();
    return undefined;
  }, [clearToolbarHideTimer, scheduleToolbarHide, videoReady]);

  useEffect(() => {
    const syncFullscreen = () => {
      const nextFullscreen = Boolean(document.fullscreenElement);
      setIsFullscreen(nextFullscreen);
      if (!nextFullscreen) {
        unlockKeyboard();
      } else if (controlEnabled && keyboardLockSupported) {
        lockKeyboard();
      }
    };
    document.addEventListener('fullscreenchange', syncFullscreen);
    return () => document.removeEventListener('fullscreenchange', syncFullscreen);
  }, [controlEnabled, keyboardLockSupported, lockKeyboard, unlockKeyboard]);

  // 切换为「仅观看」时立刻释放所有按下状态与键盘锁，防止远程卡键。
  useEffect(() => {
    if (!controlEnabled) {
      releaseAllInputs();
      unlockKeyboard();
    }
  }, [controlEnabled, releaseAllInputs, unlockKeyboard]);

  useEffect(() => () => {
    clearLongPress();
    clearToolbarHideTimer();
    if (noticeTimerRef.current) window.clearTimeout(noticeTimerRef.current);
    if (wheelResetTimerRef.current) window.clearTimeout(wheelResetTimerRef.current);
    if (pointerFrameRef.current) window.cancelAnimationFrame(pointerFrameRef.current);
    if (absolutePointerFrameRef.current) window.cancelAnimationFrame(absolutePointerFrameRef.current);
    unlockKeyboard();
  }, [clearLongPress, clearToolbarHideTimer, unlockKeyboard]);

  // 滚轮必须用原生非被动监听器，并用余量累加器适配笔记本触控板/平滑滚轮：
  // 1) React 19 把 root 上的 `wheel` 注册成 passive，preventDefault 会失效；
  // 2) Agent 按 (delta / 100).round() 换算，触控板单次 4~40px 会被舍成 0。
  useEffect(() => {
    const surface = surfaceRef.current;
    if (!surface) return undefined;
    const handleWheel = (event) => {
      event.preventDefault();
      const result = accumulateWheelDelta(
        wheelRemainderRef.current,
        event.deltaX,
        event.deltaY,
        event.deltaMode,
      );
      wheelRemainderRef.current = result.remainder;
      if (wheelResetTimerRef.current) window.clearTimeout(wheelResetTimerRef.current);
      wheelResetTimerRef.current = window.setTimeout(() => {
        wheelRemainderRef.current = { x: 0, y: 0 };
        wheelResetTimerRef.current = 0;
      }, 300);
      if (result.sendDeltaX || result.sendDeltaY) {
        sendControl({
          type: 'wheel',
          deltaX: result.sendDeltaX,
          deltaY: result.sendDeltaY,
        });
      }
    };
    surface.addEventListener('wheel', handleWheel, { passive: false });
    return () => surface.removeEventListener('wheel', handleWheel);
  }, [sendControl]);

  // 视频尺寸、填充模式、缩放/平移变化后，覆盖层坐标要跟着重算。
  useEffect(() => {
    if (!cursorVisibleRef.current) return undefined;
    placeCursorOverlay();
    const surface = surfaceRef.current;
    if (!surface || typeof ResizeObserver === 'undefined') return undefined;
    const observer = new ResizeObserver(() => placeCursorOverlay());
    observer.observe(surface);
    return () => observer.disconnect();
  }, [fillMode, viewTransform, videoReady]);

  useEffect(() => {
    const closeOnPageHide = (event) => {
      // 进入 bfcache（persisted）意味着页面可能被原样恢复，此时销毁会话会在
      // 用户返回标签页时留下一个已失效的连接；只在真正卸载时关闭。
      if (event.persisted) return;
      releaseAllInputs();
      closeSession();
    };
    window.addEventListener('pagehide', closeOnPageHide);
    return () => window.removeEventListener('pagehide', closeOnPageHide);
  }, [closeSession, releaseAllInputs]);

  // 失焦、切标签或拖出窗口松开鼠标时自动补发抬起事件，彻底消除远程卡键/卡左键。
  useEffect(() => {
    const handleWindowBlur = () => {
      releaseAllInputs();
    };
    const handleVisibilityChange = () => {
      if (document.hidden) releaseAllInputs();
    };
    const handleGlobalMouseUp = (event) => {
      if (!pressedButtonsRef.current.has(event.button)) return;
      pressedButtonsRef.current.delete(event.button);
      if (surfaceRef.current?.contains(event.target)) return;
      sendControl({ type: 'mouse', button: event.button, action: 'up' }, { reliable: true });
    };
    window.addEventListener('blur', handleWindowBlur);
    document.addEventListener('visibilitychange', handleVisibilityChange);
    window.addEventListener('mouseup', handleGlobalMouseUp, true);
    return () => {
      window.removeEventListener('blur', handleWindowBlur);
      document.removeEventListener('visibilitychange', handleVisibilityChange);
      window.removeEventListener('mouseup', handleGlobalMouseUp, true);
    };
  }, [releaseAllInputs, sendControl]);

  useEffect(() => {
    const handleKey = (event, action) => {
      if (!controlEnabled || !videoReady) return;
      const mapKey = event.code || event.key;
      // 已经向远程发过 down 的按键，即使松开时焦点已切到悬浮栏/菜单，也必须补发 up 防止卡键。
      if (action === 'up' && pressedKeysRef.current.has(mapKey)) {
        pressedKeysRef.current.delete(mapKey);
        sendControl({ type: 'key', key: event.key, code: event.code, action: 'up' }, { reliable: true });
        return;
      }
      // 忽略本地输入法组合态事件（例如 key='Process'），避免向远程发无效键。
      if (event.isComposing || event.key === 'Process' || event.keyCode === 229) return;
      // 只要焦点不在本地输入框、按钮或悬浮控制栏内，就直接透传按键，
      // 避免用户点击控制栏或页面边缘后敲键盘没反应。
      if (hasOpenMenuRef.current) return;
      if (isInteractiveTarget(document.activeElement) || isInteractiveTarget(event.target)) return;
      event.preventDefault();
      if (action === 'down') {
        pressedKeysRef.current.set(mapKey, { key: event.key, code: event.code });
      } else {
        pressedKeysRef.current.delete(mapKey);
      }
      sendControl({ type: 'key', key: event.key, code: event.code, action }, { reliable: true });
    };
    const keyDown = (event) => handleKey(event, 'down');
    const keyUp = (event) => handleKey(event, 'up');
    window.addEventListener('keydown', keyDown, true);
    window.addEventListener('keyup', keyUp, true);
    return () => {
      window.removeEventListener('keydown', keyDown, true);
      window.removeEventListener('keyup', keyUp, true);
    };
  }, [controlEnabled, sendControl, videoReady]);

  useEffect(() => {
    if (!videoReady) return undefined;
    const syncCursor = () => requestPointerPosition();
    syncCursor();
    // The Agent no longer burns the system cursor into the captured frames
    // (single-cursor layer). Poll the real remote pointer position so the
    // virtual cursor stays visible and tracks movements made outside this tab.
    // 500 ms keeps it responsive; the query travels over the P2P data channel,
    // so it costs no server bandwidth.
    const timer = window.setInterval(syncCursor, 500);
    return () => window.clearInterval(timer);
  }, [requestPointerPosition, videoReady]);

  const pointerPosition = (event, clampOutside = false) => {
    const rect = surfaceRef.current?.getBoundingClientRect();
    if (!rect) return null;
    const video = videoRef.current;
    return normalizedVideoPoint(
      event,
      rect,
      {
        width: video?.videoWidth || rect.width,
        height: video?.videoHeight || rect.height,
      },
      fillMode,
      viewTransformRef.current,
      clampOutside,
    );
  };

  // 所有「会移动远程光标」的包共用一个单调序号：hover 走不可靠通道、按钮与
  // 相对移动走可靠通道，跨通道没有顺序保证。Agent 用该序号丢弃比已处理更旧的
  // hover，避免点击后光标被迟到的旧 hover 拽走（表现为点偏）。
  const nextPointerSequence = () => {
    absolutePointerSequenceRef.current += 1;
    return absolutePointerSequenceRef.current;
  };

  // 把覆盖层光标放到当前归一化位置对应的屏幕点。
  //
  // 直接改 DOM style 而不是 setState：hover 是 60Hz 级别的更新，走 React 状态
  // 会把整页重渲染一遍。
  const placeCursorOverlay = () => {
    const element = cursorOverlayRef.current;
    if (!element) return;
    const rect = surfaceRef.current?.getBoundingClientRect();
    const video = videoRef.current;
    if (!rect) return;
    const point = remoteCursorPoint(
      cursorPositionRef.current,
      { width: rect.width, height: rect.height },
      { width: video?.videoWidth || rect.width, height: video?.videoHeight || rect.height },
      fillModeRef.current,
      viewTransformRef.current,
    );
    element.style.transform = `translate3d(${point.x}px, ${point.y}px, 0)`;
  };

  const showCursorOverlay = () => {
    if (cursorVisibleRef.current) return;
    cursorVisibleRef.current = true;
    if (cursorOverlayRef.current) cursorOverlayRef.current.style.display = 'block';
  };

  // 位置一变就同步覆盖层：鼠标 hover、点击、触摸拖动、触控板相对移动，
  // 以及 Agent 每 500ms 回传的真实光标位置，都汇聚到 cursorPositionRef。
  const syncCursorOverlay = () => {
    showCursorOverlay();
    placeCursorOverlay();
  };
  // connect() 里的 pointer-position 回调是 useCallback 捕获的，必须经由 ref
  // 调用，否则会拿到首次渲染时的闭包（且永远停在「不可见」状态）。
  syncCursorOverlayRef.current = syncCursorOverlay;

  const flushAbsolutePointer = () => {
    if (absolutePointerFrameRef.current) {
      window.cancelAnimationFrame(absolutePointerFrameRef.current);
      absolutePointerFrameRef.current = 0;
    }
    const latest = pendingAbsolutePointerRef.current;
    pendingAbsolutePointerRef.current = null;
    if (!latest) return;
    sendControl({
      type: 'pointer',
      ...latest,
      sequence: nextPointerSequence(),
    });
  };

  const scheduleAbsolutePointer = (position) => {
    cursorPositionRef.current = position;
    syncCursorOverlay();
    pendingAbsolutePointerRef.current = position;
    if (absolutePointerFrameRef.current) return;
    absolutePointerFrameRef.current = window.requestAnimationFrame(() => {
      absolutePointerFrameRef.current = 0;
      flushAbsolutePointer();
    });
  };

  const sendPointerContact = (position, action, button = 0) => {
    if (!position) return false;
    if (absolutePointerFrameRef.current) {
      window.cancelAnimationFrame(absolutePointerFrameRef.current);
      absolutePointerFrameRef.current = 0;
      pendingAbsolutePointerRef.current = null;
    }
    cursorPositionRef.current = position;
    syncCursorOverlay();
    return sendControl({
      type: 'pointer-contact',
      ...position,
      button,
      action,
      sequence: nextPointerSequence(),
    }, { reliable: true });
  };

  // 触控板模式的按钮消息不带坐标:相对移动(pointer-relative)与按钮都走
  // 可靠有序通道,WebRTC 保证两者顺序,光标已经在前面的移动帧里到位。
  // 若附带本地估算的位置,首次连接时 cursorPositionRef 还是默认的 (0.5,0.5),
  // 一上来轻点就会把光标瞬移到屏幕中心。
  const sendTrackpadButton = (action, button = 0) => (
    sendControl(trackpadButtonMessage(action, button), { reliable: true })
  );

  // M4: 任何失败终态（Agent 端显式报错、通道关闭、ICE 失败）都会通过 state
  // 变化触发自动重连；成功路径不会反复触发，手动关闭由 stoppedRef 阻断。
  // 每次 connect() 重置 autoReconnectRef，所以多数失败都能按退避序列收敛。
  // 确定性请求错误（Agent 离线 / 能力不足等 4xx）由 skipAutoReconnectRef
  // 标记后跳过重试，避免对必然失败的请求做无意义洪泛。
  useEffect(() => {
    if ((state === 'closed' || state === 'error' || state === 'failed') && !skipAutoReconnectRef.current) {
      scheduleAutoReconnect();
    }
  }, [state, scheduleAutoReconnect]);

  useEffect(() => {
    if (state === 'superseded') releaseMediaResources();
  }, [state, releaseMediaResources]);

  const sendLocalClipboard = async () => {
    if (!navigator.clipboard?.readText) {
      setError('浏览器无法读取剪贴板（需要 HTTPS 或 localhost）');
      return;
    }
    try {
      const text = await navigator.clipboard.readText();
      if (!text) {
        setError('本地剪贴板为空');
        return;
      }
      const sent = sendControl({ type: 'clipboard-set', text }, { reliable: true });
      if (!sent) {
        setError('控制通道未建立，剪贴板未发送');
        return;
      }
      lastSentClipboardRef.current = text;
      setError('');
      showNotice('已发送剪贴板文本到远程');
    } catch {
      setError('读取本地剪贴板失败');
    }
  };

  // S1: 本地复制/剪切后自动把剪贴板文本推到远程（DataChannel 直连，不过服务器）。
  useEffect(() => {
    if (!navigator.clipboard?.readText || !clipboardSync) return undefined;
    const syncLocalCopy = () => {
      window.setTimeout(async () => {
        if (stoppedRef.current) return;
        try {
          const text = await navigator.clipboard.readText();
          if (!text
            || text === lastSentClipboardRef.current
            || text === lastReceivedClipboardRef.current) return;
          const sent = sendControl({ type: 'clipboard-set', text }, { reliable: true });
          if (sent) lastSentClipboardRef.current = text;
        } catch {
          // 剪贴板权限被拒时静默（按钮路径会给出明确报错）。
        }
      }, 0);
    };
    document.addEventListener('copy', syncLocalCopy);
    document.addEventListener('cut', syncLocalCopy);
    return () => {
      document.removeEventListener('copy', syncLocalCopy);
      document.removeEventListener('cut', syncLocalCopy);
    };
  }, [clipboardSync, sendControl]);

  // 触摸手势的「移动」走不可靠通道（与鼠标 hover 同一条），按钮与首尾帧走
  // 可靠通道。手机上 touchmove 是 60–120Hz，全部塞进有序可靠通道会让触摸事件
  // 在 SCTP 发送队列里排队，手指停下后指针还要继续滑一段（越拖越飘的主因）。
  // 移动帧丢失无副作用：下一帧会带来更新的绝对坐标。
  const sendTouchContact = (position, action) => {
    if (!position) return false;
    if (absolutePointerFrameRef.current) {
      window.cancelAnimationFrame(absolutePointerFrameRef.current);
      absolutePointerFrameRef.current = 0;
      pendingAbsolutePointerRef.current = null;
    }
    cursorPositionRef.current = position;
    syncCursorOverlay();
    const moving = action === 'move';
    return sendControl(
      { type: 'touch-contact', ...position, action },
      { reliable: !moving },
    );
  };

  // 触摸手势进行中，浏览器仍会按 300ms 规则补发兼容鼠标事件（mousemove /
  // mousedown / mouseup）。只用「触摸后 800ms」的时间窗挡不住长按拖动，
  // 中途合成的 mousemove 会与 touch-contact 抢同一个光标，表现为拖动时
  // 指针跳回手指按下点。这里在窗口之外再按「手势是否仍在进行」过滤。
  const suppressSyntheticMouse = () => (
    Boolean(touchGestureRef.current) || performance.now() < ignoreMouseUntilRef.current
  );

  const setLocalCursorHidden = (hidden) => {
    if (pointerInsideVideoRef.current === hidden) return;
    pointerInsideVideoRef.current = hidden;
    if (surfaceRef.current) {
      surfaceRef.current.style.cursor = hidden && controlEnabled && videoReady ? 'none' : 'default';
    }
    if (!hidden && cursorOverlayRef.current) {
      cursorOverlayRef.current.style.display = 'none';
      cursorVisibleRef.current = false;
    }
  };

  const handlePointerMove = (event) => {
    if (suppressSyntheticMouse()) return;
    const position = pointerPosition(event);
    if (position) {
      setLocalCursorHidden(true);
      scheduleAbsolutePointer(position);
    } else {
      // 鼠标移到视频有效区域外的黑边时恢复本地光标，避免「鼠标隐身」。
      setLocalCursorHidden(false);
    }
  };

  const handlePointerLeave = () => {
    setLocalCursorHidden(false);
  };

  const handleMouse = (event, action) => {
    if (suppressSyntheticMouse()) return;
    event.preventDefault();
    surfaceRef.current?.focus({ preventScroll: true });
    if (action === 'down') {
      pressedButtonsRef.current.add(event.button);
    } else {
      pressedButtonsRef.current.delete(event.button);
    }
    const position = pointerPosition(event);
    if (position) {
      setLocalCursorHidden(true);
      sendPointerContact(position, action, event.button);
    } else if (action === 'up') {
      sendControl({ type: 'mouse', button: event.button, action: 'up' }, { reliable: true });
    }
  };

  const sendShortcut = useCallback((shortcut) => {
    if (!shortcut?.keys?.length) return;
    setShortcutMenuOpen(false);
    hasOpenMenuRef.current = controlCenterOpen;
    const events = buildShortcutKeyEvents(shortcut.keys);
    let ok = true;
    for (const payload of events) {
      if (!sendControl(payload, { reliable: true })) {
        ok = false;
        break;
      }
    }
    if (ok) {
      showNotice(`已发送 ${shortcut.combo}`);
      surfaceRef.current?.focus({ preventScroll: true });
      scheduleToolbarHide();
    } else {
      setError('控制通道未就绪，快捷键未发送');
    }
  }, [controlCenterOpen, scheduleToolbarHide, sendControl, showNotice]);

  const flushRelativePointer = () => {
    if (pointerFrameRef.current) {
      window.cancelAnimationFrame(pointerFrameRef.current);
      pointerFrameRef.current = 0;
    }
    const pending = pendingRelativePointerRef.current;
    pendingRelativePointerRef.current = { x: 0, y: 0 };
    const dx = Math.round(pending.x);
    const dy = Math.round(pending.y);
    if (!dx && !dy) return;
    sendControl({
      type: 'pointer-relative',
      dx,
      dy,
      sequence: nextPointerSequence(),
    }, { reliable: true });
  };

  const moveRelativePointer = (deltaX, deltaY, elapsedMs = 16) => {
    const rect = surfaceRef.current?.getBoundingClientRect();
    if (!rect) return;
    const normalizedDelta = normalizedTrackpadDelta(
      deltaX,
      deltaY,
      elapsedMs,
      rect,
      {
        width: videoRef.current?.videoWidth || rect.width,
        height: videoRef.current?.videoHeight || rect.height,
      },
    );
    const pixelDelta = trackpadPixelDelta(deltaX, deltaY, elapsedMs);
    const current = cursorPositionRef.current;
    const next = {
      x: Math.max(0, Math.min(1, current.x + normalizedDelta.x)),
      y: Math.max(0, Math.min(1, current.y + normalizedDelta.y)),
    };
    cursorPositionRef.current = next;
    syncCursorOverlay();
    pendingRelativePointerRef.current.x += pixelDelta.x;
    pendingRelativePointerRef.current.y += pixelDelta.y;
    if (pointerFrameRef.current) return;
    pointerFrameRef.current = window.requestAnimationFrame(() => {
      pointerFrameRef.current = 0;
      flushRelativePointer();
    });
  };

  const touchCenter = (touches) => ({
    x: (touches[0].clientX + touches[1].clientX) / 2,
    y: (touches[0].clientY + touches[1].clientY) / 2,
  });

  const touchDistance = (touches) => Math.hypot(
    touches[0].clientX - touches[1].clientX,
    touches[0].clientY - touches[1].clientY,
  );

  const touchCenterInSurface = (touches) => {
    const center = touchCenter(touches);
    const rect = surfaceRef.current?.getBoundingClientRect();
    return {
      x: center.x - (rect?.left || 0),
      y: center.y - (rect?.top || 0),
    };
  };

  const releaseTouchDrag = (gesture) => {
    if (gesture?.buttonDown) {
      if (!gesture.direct) flushRelativePointer();
      if (gesture.direct) sendTouchContact(gesture.position, 'up');
      else sendTrackpadButton('up');
      gesture.buttonDown = false;
    }
  };

  const handleTouchStart = (event) => {
    event.preventDefault();
    event.stopPropagation();
    ignoreMouseUntilRef.current = performance.now() + 800;
    surfaceRef.current?.focus({ preventScroll: true });
    const { touches } = event;
    if (touches.length === 1) {
      clearLongPress();
      const now = performance.now();
      const point = { at: now, x: touches[0].clientX, y: touches[0].clientY };
      const direct = touchInputMode === 'direct';
      const directPosition = direct ? pointerPosition(touches[0]) : null;
      if (direct && !directPosition) return;
      const doubleTapDrag = !direct && isDoubleTap(lastTapRef.current, point);
      const gesture = {
        kind: 'pointer',
        startX: point.x,
        startY: point.y,
        lastX: point.x,
        lastY: point.y,
        lastAt: now,
        moved: false,
        buttonDown: direct || doubleTapDrag,
        direct,
        position: directPosition,
        startedAt: now,
      };
      touchGestureRef.current = gesture;
      if (direct) {
        lastTapRef.current = null;
        sendTouchContact(directPosition, 'down');
      } else if (doubleTapDrag) {
        lastTapRef.current = null;
        flushRelativePointer();
        sendTrackpadButton('down');
        navigator.vibrate?.(8);
      } else {
        longPressTimerRef.current = window.setTimeout(() => {
          if (touchGestureRef.current !== gesture || gesture.moved || gesture.buttonDown) return;
          gesture.buttonDown = true;
          flushRelativePointer();
          sendTrackpadButton('down');
          navigator.vibrate?.(12);
        }, TOUCH_LONG_PRESS_MS);
      }
    } else if (touches.length === 2) {
      clearLongPress();
      releaseTouchDrag(touchGestureRef.current);
      const center = touchCenterInSurface(touches);
      const distance = touchDistance(touches);
      touchGestureRef.current = {
        kind: 'two-finger',
        startCenter: center,
        lastCenter: center,
        startDistance: distance,
        mode: '',
        maxMovement: 0,
        scrollRemainder: { x: 0, y: 0 },
        startTransform: viewTransformRef.current,
        startedAt: performance.now(),
      };
    }
  };

  const handleTouchMove = (event) => {
    event.preventDefault();
    event.stopPropagation();
    ignoreMouseUntilRef.current = performance.now() + 800;
    const gesture = touchGestureRef.current;
    const { touches } = event;
    if (!gesture) return;
    if (gesture.kind === 'pointer' && touches.length === 1) {
      const now = performance.now();
      const deltaX = touches[0].clientX - gesture.lastX;
      const deltaY = touches[0].clientY - gesture.lastY;
      const totalMovement = Math.hypot(
        touches[0].clientX - gesture.startX,
        touches[0].clientY - gesture.startY,
      );
      gesture.moved ||= totalMovement >= TOUCH_TAP_SLOP;
      if (gesture.moved) clearLongPress();
      if (gesture.direct) {
        const position = pointerPosition(touches[0], true);
        if (position) {
          gesture.position = position;
          sendTouchContact(position, 'move');
        }
      } else {
        moveRelativePointer(deltaX, deltaY, now - gesture.lastAt);
      }
      gesture.lastX = touches[0].clientX;
      gesture.lastY = touches[0].clientY;
      gesture.lastAt = now;
      return;
    }
    if (gesture.kind === 'two-finger' && touches.length === 2) {
      const center = touchCenterInSurface(touches);
      const distance = touchDistance(touches);
      const deltaX = center.x - gesture.lastCenter.x;
      const deltaY = center.y - gesture.lastCenter.y;
      const centerMovement = pointDistance(gesture.startCenter, center);
      const pinchMovement = Math.abs(distance - gesture.startDistance);
      gesture.maxMovement = Math.max(gesture.maxMovement, centerMovement, pinchMovement);
      if (!gesture.mode && pinchMovement >= TOUCH_PINCH_SLOP && pinchMovement > centerMovement) {
        gesture.mode = 'zoom';
      }
      if (!gesture.mode && centerMovement >= TOUCH_SCROLL_SLOP) {
        gesture.mode = 'scroll';
      }
      if (gesture.mode === 'zoom') {
        const rect = surfaceRef.current?.getBoundingClientRect();
        if (rect) {
          updateViewTransform(nextPinchTransform(
            gesture.startTransform,
            gesture.startCenter,
            center,
            gesture.startDistance,
            distance,
            rect,
          ));
        }
      } else if (gesture.mode === 'scroll') {
        const scroll = consumeScrollDelta(gesture.scrollRemainder, deltaX, deltaY);
        gesture.scrollRemainder = scroll.remainder;
        if (scroll.stepsX || scroll.stepsY) {
          sendControl({
            type: 'wheel',
            deltaX: -scroll.stepsX * 100,
            deltaY: -scroll.stepsY * 100,
          });
        }
      }
      gesture.lastCenter = center;
    }
  };

  const handleTouchEnd = (event) => {
    event.preventDefault();
    event.stopPropagation();
    ignoreMouseUntilRef.current = performance.now() + 800;
    const gesture = touchGestureRef.current;
    clearLongPress();
    if (!gesture || event.touches.length > 0) return;
    const now = performance.now();
    if (gesture.kind === 'pointer') {
      if (gesture.direct) {
        const finalTouch = event.changedTouches?.[0];
        const finalPosition = finalTouch ? pointerPosition(finalTouch, true) : null;
        if (finalPosition) gesture.position = finalPosition;
        releaseTouchDrag(gesture);
      } else if (gesture.buttonDown) {
        releaseTouchDrag(gesture);
      } else if (!gesture.moved && now - gesture.startedAt <= TOUCH_TAP_MAX_MS) {
        flushRelativePointer();
        sendTrackpadButton('click');
        lastTapRef.current = { at: now, x: gesture.startX, y: gesture.startY };
      }
    } else if (
      gesture.kind === 'two-finger'
      && !gesture.mode
      && gesture.maxMovement < TOUCH_TAP_SLOP
      && now - gesture.startedAt <= TOUCH_TAP_MAX_MS
    ) {
      flushRelativePointer();
      sendTrackpadButton('click', 2);
      navigator.vibrate?.(8);
    }
    touchGestureRef.current = null;
  };

  const handleTouchCancel = (event) => {
    event.preventDefault();
    clearLongPress();
    releaseTouchDrag(touchGestureRef.current);
    touchGestureRef.current = null;
  };

  const openSystemKeyboard = () => {
    remoteInputRef.current?.focus({ preventScroll: true });
  };

  const commitRemoteText = (nextValue) => {
    const previousValue = remoteInputValueRef.current;
    if (nextValue === previousValue) return;
    if (nextValue.startsWith(previousValue)) {
      const inserted = nextValue.slice(previousValue.length);
      if (inserted) sendControl({ type: 'text', text: inserted });
    } else if (previousValue.startsWith(nextValue)) {
      for (let index = 0; index < previousValue.length - nextValue.length; index += 1) {
        sendControl({ type: 'key', key: 'Backspace', code: 'Backspace', action: 'click' });
      }
    } else {
      // 光标在中间编辑/替换：先退格回到公共前缀，再插入新内容。
      let common = 0;
      while (common < previousValue.length
        && common < nextValue.length
        && previousValue[common] === nextValue[common]) common += 1;
      for (let index = 0; index < previousValue.length - common; index += 1) {
        sendControl({ type: 'key', key: 'Backspace', code: 'Backspace', action: 'click' });
      }
      const inserted = nextValue.slice(common);
      if (inserted) sendControl({ type: 'text', text: inserted });
    }
    remoteInputValueRef.current = nextValue;
  };

  const handleRemoteTextInput = (event) => {
    // 输入法组合期间不发送：此时输入框里是候选/拼音临时文本，提前发出会污染远程输入。
    if (remoteComposingRef.current) return;
    commitRemoteText(event.target.value);
  };

  const handleRemoteCompositionStart = () => {
    remoteComposingRef.current = true;
  };

  const handleRemoteCompositionEnd = (event) => {
    remoteComposingRef.current = false;
    commitRemoteText(event.target.value);
  };

  const toggleTouchInputMode = useCallback(() => {
    setTouchInputMode((mode) => {
      const next = mode === 'trackpad' ? 'direct' : 'trackpad';
      persistPreferences({ touchMode: next });
      return next;
    });
  }, [persistPreferences]);

  // 浏览器只允许 script-opened 窗口被 close()，直接调用对普通标签页静默无效，
  // 用户会以为「关不掉」。这里先尝试关闭，若页面仍在则返回上一页。
  const closeDesktop = () => {
    releaseAllInputs();
    unlockKeyboard();
    closeSession();
    window.close();
    window.setTimeout(() => {
      if (window.closed) return;
      if (window.history.length > 1) window.history.back();
      else window.location.assign('/');
    }, 60);
  };

  // 使用 documentElement 进入全屏，使 Kumo Popover（Portal 到 document.body）
  // 同样处于浏览器全屏 Top Layer 内，避免全屏时点击控制中心/快捷键被遮挡。
  const toggleFullscreen = () => {
    if (document.fullscreenElement) document.exitFullscreen();
    else document.documentElement?.requestFullscreen?.();
  };

  const toggleFillMode = () => {
    resetViewTransform();
    setFillMode(mode => mode === 'cover' ? 'contain' : 'cover');
  };

  // 选择画质档：更新基准档位并立即通过控制通道下发（分辨率 + 码率）。帧率由
  // 独立的 fps 档位控制，这里只刷新当前组合出的完整 profile。
  const applyQualityPreset = useCallback((presetId) => {
    qualityPresetRef.current = presetId;
    setQualityPreset(presetId);
    persistPreferences({ preset: presetId });
    const profile = remoteDesktopProfileForPreset(presetId, coarsePointerRef.current, fpsLimitRef.current);
    baseProfileRef.current = profile;
    streamProfileRef.current = profile;
    healthyIntervalsRef.current = 0;
    const controlChannel = channelRef.current;
    if (controlChannel?.readyState === 'open') {
      controlChannel.send(JSON.stringify({ type: 'video-config', ...profile, monitor: monitorRef.current }));
    }
  }, [persistPreferences]);

  // 帧率档位（30/60）。Agent 侧 video_config 会把 fps 钳制到 [30, 60]，60 是
  // 硬上限；NVENC 走 GPU 编码，1080p60 的额外开销主要在上行带宽而非主机 CPU。
  const applyFpsLimit = useCallback((nextFps) => {
    const normalized = normalizedDesktopFps(nextFps);
    fpsLimitRef.current = normalized;
    setFpsLimit(normalized);
    persistPreferences({ fps: normalized });
    const profile = remoteDesktopProfileForPreset(qualityPresetRef.current, coarsePointerRef.current, normalized);
    baseProfileRef.current = profile;
    streamProfileRef.current = profile;
    healthyIntervalsRef.current = 0;
    const controlChannel = channelRef.current;
    if (controlChannel?.readyState === 'open') {
      controlChannel.send(JSON.stringify({ type: 'video-config', ...profile, monitor: monitorRef.current }));
    }
  }, [persistPreferences]);

  // 切换采集显示器。Agent 会重启采集并重建编码器;旧 Agent 不识别 monitor,
  // 点击后无效果但不会报错(控制中心也不显示该分组)。
  const applyMonitor = useCallback((index) => {
    monitorRef.current = index;
    setMonitor(index);
    const controlChannel = channelRef.current;
    if (controlChannel?.readyState === 'open') {
      controlChannel.send(JSON.stringify({
        type: 'video-config',
        ...streamProfileRef.current,
        monitor: index,
      }));
    }
  }, []);

  const canRetryDirectly = !videoReady
    && (state === 'failed' || state === 'error' || state === 'closed' || state === 'disconnected');

  return (
    <div className="flex h-dvh w-screen min-h-0 flex-col overflow-hidden bg-kumo-strong text-kumo-default">
      <main ref={desktopAreaRef} className="relative flex min-h-0 flex-1 items-center justify-center overflow-hidden bg-kumo-strong">
        <FloatingControlBar
          serverName={serverName}
          state={state}
          stats={stats}
          videoReady={videoReady}
          videoStatus={videoStatus}
          monitors={monitors}
          monitor={monitor}
          qualityPreset={qualityPreset}
          fpsLimit={fpsLimit}
          fillMode={fillMode}
          viewTransform={viewTransform}
          controlEnabled={controlEnabled}
          controlAcknowledged={controlAcknowledged}
          clipboardSync={clipboardSync}
          touchInputMode={touchInputMode}
          nativeTouchSupported={nativeTouchSupported}
          isFullscreen={isFullscreen}
          keyboardLocked={keyboardLocked}
          keyboardLockSupported={keyboardLockSupported}
          toolbarPinned={toolbarPinned}
          toolbarVisible={toolbarVisible}
          shortcutMenuOpen={shortcutMenuOpen}
          controlCenterOpen={controlCenterOpen}
          onToolbarEnter={handleToolbarEnter}
          onToolbarLeave={handleToolbarLeave}
          onToolbarExpand={handleToolbarExpand}
          onToggleToolbarPin={toggleToolbarPin}
          onControlCenterOpenChange={handleControlCenterOpenChange}
          onShortcutMenuOpenChange={handleShortcutMenuOpenChange}
          onSendShortcut={sendShortcut}
          onToggleControl={() => setControlEnabled(value => !value)}
          onReconnect={manualReconnect}
          onApplyMonitor={applyMonitor}
          onApplyQualityPreset={applyQualityPreset}
          onApplyFpsLimit={applyFpsLimit}
          onToggleFillMode={toggleFillMode}
          onResetViewTransform={resetViewTransform}
          onOpenSystemKeyboard={openSystemKeyboard}
          onSendLocalClipboard={sendLocalClipboard}
          onToggleClipboardSync={() => setClipboardSync(value => !value)}
          onToggleTouchInputMode={toggleTouchInputMode}
          onToggleKeyboardLock={toggleKeyboardLock}
          onToggleFullscreen={toggleFullscreen}
          onCloseDesktop={closeDesktop}
        />

        <div
          ref={surfaceRef}
          tabIndex={0}
          className="relative flex h-full w-full items-center justify-center overflow-hidden outline-none"
          onMouseMove={handlePointerMove}
          onMouseLeave={handlePointerLeave}
          onMouseDown={(event) => handleMouse(event, 'down')}
          onMouseUp={(event) => handleMouse(event, 'up')}
          onContextMenu={(event) => event.preventDefault()}
          onTouchStart={handleTouchStart}
          onTouchMove={handleTouchMove}
          onTouchEnd={handleTouchEnd}
          onTouchCancel={handleTouchCancel}
          style={{
            touchAction: 'none',
            overscrollBehavior: 'contain',
            cursor: 'default',
          }}
        >
          <video
            ref={videoRef}
            autoPlay
            playsInline
            muted
            aria-label={`${serverName} 远程桌面`}
            onLoadedData={() => setVideoReady(true)}
            className={`h-full w-full select-none ${fillMode === 'cover' ? 'object-cover' : 'object-contain'} ${videoReady ? 'block' : 'hidden'}`}
            style={{
              transform: `translate3d(${viewTransform.x}px, ${viewTransform.y}px, 0) scale(${viewTransform.scale})`,
              transformOrigin: '0 0',
              willChange: viewTransform.scale > 1 ? 'transform' : 'auto',
            }}
          />
          {/*
            远程光标覆盖层。位置由 cursorPositionRef 直接驱动（本地输入即时更新，
            Agent 每 500ms 回传的真实位置也会同步），因此没有网络往返延迟。
            初始隐藏，等第一次移动或回传位置后再显示，避免刚连接就停在屏幕中心。
          */}
          <div
            ref={cursorOverlayRef}
            aria-hidden="true"
            className="pointer-events-none absolute left-0 top-0 z-20"
            style={{ display: 'none', willChange: 'transform' }}
          >
            {/*
              自绘箭头而不是复用图标组件：图标有内边距与 256 视图框，箭头尖端不
              在原点，会与真实的命中点产生固定偏移。这里让尖端正好落在 (0,0)。
            */}
            <svg viewBox="0 0 12 18" width="12" height="18" aria-hidden="true">
              <path
                d="M0 0 L0 13.6 L3.7 10.2 L6.2 15.9 L8.6 14.8 L6.1 9.3 L10.9 9.3 Z"
                className="fill-kumo-inverse stroke-kumo-strong"
                strokeWidth="1.2"
                strokeLinejoin="round"
              />
            </svg>
          </div>
          {state === 'superseded' && (
            <div className="flex flex-col items-center gap-3 px-4 text-center text-kumo-inverse/80">
              <DesktopDisplay className="h-12 w-12" />
              <div className="text-sm font-medium">已被其他页面接管</div>
              <div className="max-w-lg text-xs text-kumo-inverse/55">
                同一主机同时只允许一个远程桌面会话。另一处（其他窗口或设备）已接管该会话，本页已停止拉流。
                点击下方按钮可夺回控制权，原页面会随即让位。
              </div>
              <div className="flex items-center gap-2">
                <Button size="sm" variant="primary" onClick={manualReconnect}>重新接管</Button>
                <Button size="sm" variant="secondary" onClick={closeDesktop}>关闭窗口</Button>
              </div>
            </div>
          )}
          {!videoReady && state !== 'superseded' && (
            <div className="flex flex-col items-center gap-3 px-4 text-center text-kumo-inverse/80">
              <DesktopDisplay className="h-12 w-12" />
              <div className="text-sm font-medium">
                {serverName ? `${serverName} · ` : ''}{stateLabel(state)}
              </div>
              <div className="max-w-lg text-xs text-kumo-inverse/55">
                {canRetryDirectly
                  ? (error || '连接已中断或打洞失败。请确认主机在线、UDP 未被阻断，或稍后重试。')
                  : '正在交换公网候选地址并尝试 UDP 直连打洞，画面就绪后控制栏会自动收起到顶部边缘。'}
              </div>
              {canRetryDirectly && (
                <div className="flex items-center gap-2">
                  <Button size="sm" variant="primary" icon={<RefreshCw className="h-3.5 w-3.5" />} onClick={manualReconnect}>
                    重新连接
                  </Button>
                  <Button size="sm" variant="secondary" onClick={closeDesktop}>关闭窗口</Button>
                </div>
              )}
            </div>
          )}
        </div>

        {/* 顶部轻提示：放在悬浮控制栏下方，绝不遮挡底部 Windows 任务栏 */}
        {notice && !error && (
          <div
            data-rd-ui="true"
            className="pointer-events-none absolute left-1/2 top-14 z-30 -translate-x-1/2 rounded-full border border-kumo-line bg-kumo-base/90 px-3.5 py-1 text-xs font-medium text-kumo-strong shadow-md backdrop-blur-md"
          >
            {notice}
          </div>
        )}
        {error && (
          <div
            data-rd-ui="true"
            className="absolute left-1/2 top-14 z-30 flex max-w-xl -translate-x-1/2 items-center gap-2 rounded-lg border border-kumo-danger/40 bg-kumo-danger/95 px-3.5 py-1.5 text-xs font-medium text-kumo-inverse shadow-lg backdrop-blur-md"
          >
            <span className="min-w-0 truncate">{error}</span>
            <Button
              size="xs"
              shape="square"
              variant="ghost"
              className="text-kumo-inverse"
              icon={<X className="h-3.5 w-3.5" />}
              aria-label="关闭提示"
              onClick={() => setError('')}
            />
          </div>
        )}
      </main>
      <textarea
        data-ui-exception="remote-system-keyboard-input"
        ref={remoteInputRef}
        aria-label="远程键盘输入"
        inputMode="text"
        autoCapitalize="off"
        autoCorrect="off"
        value={remoteInputValueRef.current}
        onChange={handleRemoteTextInput}
        onCompositionStart={handleRemoteCompositionStart}
        onCompositionEnd={handleRemoteCompositionEnd}
        className="remote-system-keyboard-input fixed -left-[9999px] top-0 h-px w-px opacity-0"
      />
    </div>
  );
}
