const WINDOWS_PATTERN = /windows|win32|win64/i;

export function remoteDesktopPlatform(server = {}) {
  return String(server.platform || server.info?.platform || server.metadata?.platform || '').trim();
}

// 后端创建会话时只校验 remote_desktop_v1（backend-go/internal/serveragent/remote_desktop.go），
// 前端入口判定必须与之对齐，否则会出现按钮可点但创建必然失败的假阳性。
export function hasRemoteDesktopCapability(server = {}) {
  return server.agent_capabilities?.remote_desktop_v1 === true
    || server.capabilities?.remote_desktop_v1 === true;
}

export function canOpenRemoteDesktop(server = {}) {
  const online = server.is_online === true || server.agent_online === true || server.status === 'online';
  return online && WINDOWS_PATTERN.test(remoteDesktopPlatform(server)) && hasRemoteDesktopCapability(server);
}

export function remoteDesktopPath(serverId) {
  return `/remote-desktop/${encodeURIComponent(String(serverId || '').trim())}`;
}

// 为同一台主机生成稳定的窗口名，重复点击「远程桌面」时浏览器会复用并聚焦
// 已有弹窗，避免误开多个窗口互相顶掉会话（superseded）。
export function remoteDesktopWindowName(serverId) {
  const safe = String(serverId || '').trim().replace(/[^a-zA-Z0-9_-]/g, '_');
  return `api_monitor_rd_${safe || 'default'}`;
}

// 计算独立精简弹窗尺寸与居中位置。
// 注意调用 window.open 时不能附带 noopener/noreferrer：同源路由无跨站风险，
// 且浏览器规范规定带 noopener 会强制忽略 popup=yes 与尺寸参数、退化为普通
// 新标签页并使 window.open 返回 null（无法聚焦已有窗口）。
export function buildRemoteDesktopPopupFeatures(screenInfo = {}) {
  const availWidth = Math.max(640, Number(screenInfo.availWidth || screenInfo.width || 1440));
  const availHeight = Math.max(480, Number(screenInfo.availHeight || screenInfo.height || 900));
  const availLeft = Number(screenInfo.availLeft || 0);
  const availTop = Number(screenInfo.availTop || 0);

  const width = Math.min(availWidth, Math.min(1600, Math.max(960, Math.round(availWidth * 0.86))));
  const height = Math.min(availHeight, Math.min(1000, Math.max(600, Math.round(availHeight * 0.86))));
  const left = Math.round(availLeft + Math.max(0, (availWidth - width) / 2));
  const top = Math.round(availTop + Math.max(0, (availHeight - height) / 2));

  return [
    'popup=yes',
    `width=${width}`,
    `height=${height}`,
    `left=${left}`,
    `top=${top}`,
    'resizable=yes',
    'scrollbars=no',
    'toolbar=no',
    'menubar=no',
    'location=no',
    'status=no',
  ].join(',');
}

export function openRemoteDesktopWindow(serverId, win = typeof window !== 'undefined' ? window : null) {
  const url = remoteDesktopPath(serverId);
  if (!win || typeof win.open !== 'function') return null;

  const isMobileViewport = Boolean(
    (typeof win.innerWidth === 'number' && win.innerWidth > 0 && win.innerWidth < 768)
    || win.matchMedia?.('(pointer: coarse)')?.matches,
  );
  if (isMobileViewport) {
    return win.open(url, '_blank');
  }

  const targetName = remoteDesktopWindowName(serverId);
  const features = buildRemoteDesktopPopupFeatures(win.screen || {});
  const popup = win.open(url, targetName, features);
  if (popup) {
    try {
      popup.focus?.();
    } catch {
      // 部分浏览器策略下 focus 可能被限制，忽略即可。
    }
    return popup;
  }
  // 弹窗被拦截时降级为新标签页，保证用户点击一定有反馈。
  return win.open(url, '_blank');
}
