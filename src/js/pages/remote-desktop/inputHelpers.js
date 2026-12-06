// 远程桌面桌面端键鼠、滚轮与快捷键纯函数辅助。

export const WHEEL_UNIT_PX = 60;
export const AGENT_WHEEL_STEP = 100;

// 常用 Windows 快捷组合键（键名均与 agent-rust/src/remote_desktop.rs 的 browser_key 对齐）。
export const REMOTE_SHORTCUTS = [
  {
    id: 'win',
    label: '开始菜单',
    combo: 'Win',
    keys: [{ key: 'Meta', code: 'MetaLeft' }],
  },
  {
    id: 'alt-tab',
    label: '切换窗口',
    combo: 'Alt+Tab',
    keys: [
      { key: 'Alt', code: 'AltLeft' },
      { key: 'Tab', code: 'Tab' },
    ],
  },
  {
    id: 'task-manager',
    label: '任务管理器',
    combo: 'Ctrl+Shift+Esc',
    keys: [
      { key: 'Control', code: 'ControlLeft' },
      { key: 'Shift', code: 'ShiftLeft' },
      { key: 'Escape', code: 'Escape' },
    ],
  },
  {
    id: 'show-desktop',
    label: '显示桌面',
    combo: 'Win+D',
    keys: [
      { key: 'Meta', code: 'MetaLeft' },
      { key: 'd', code: 'KeyD' },
    ],
  },
  {
    id: 'explorer',
    label: '文件资源管理器',
    combo: 'Win+E',
    keys: [
      { key: 'Meta', code: 'MetaLeft' },
      { key: 'e', code: 'KeyE' },
    ],
  },
  {
    id: 'run-dialog',
    label: '运行对话框',
    combo: 'Win+R',
    keys: [
      { key: 'Meta', code: 'MetaLeft' },
      { key: 'r', code: 'KeyR' },
    ],
  },
  {
    id: 'lock-screen',
    label: '锁定屏幕',
    combo: 'Win+L',
    keys: [
      { key: 'Meta', code: 'MetaLeft' },
      { key: 'l', code: 'KeyL' },
    ],
  },
  {
    id: 'close-window',
    label: '关闭当前窗口',
    combo: 'Alt+F4',
    keys: [
      { key: 'Alt', code: 'AltLeft' },
      { key: 'F4', code: 'F4' },
    ],
  },
];

// 生成组合键的「顺序按下 -> 逆序抬起」控制消息序列。
export function buildShortcutKeyEvents(keys = []) {
  const valid = keys.filter(item => item && item.key);
  const downs = valid.map(item => ({
    type: 'key',
    key: item.key,
    code: item.code || '',
    action: 'down',
  }));
  const ups = [...valid].reverse().map(item => ({
    type: 'key',
    key: item.key,
    code: item.code || '',
    action: 'up',
  }));
  return [...downs, ...ups];
}

// 浏览器 wheel 事件有 3 种 deltaMode：0=像素，1=行，2=页。统一换算为像素。
export function normalizeWheelDelta(delta, deltaMode = 0) {
  const value = Number(delta || 0);
  if (!Number.isFinite(value) || value === 0) return 0;
  if (deltaMode === 1) return value * 33;
  if (deltaMode === 2) return value * 400;
  return value;
}

// 滚轮余量累加器：
// Agent 侧按 (delta / 100).round() 换算 WHEEL_DELTA，笔记本触控板或平滑滚轮
// 单次 delta 往往只有 4~40px，直接发送会被四舍五入为 0 导致完全滚不动。
// 这里把细粒度增量累加到余量中，攒够一格（默认 60px）再以 100 的整数倍发出，
// 反向滚动时立刻清空反方向余量以避免手感延迟。
export function accumulateWheelDelta(
  remainder = { x: 0, y: 0 },
  deltaX = 0,
  deltaY = 0,
  deltaMode = 0,
  unitPx = WHEEL_UNIT_PX,
) {
  const threshold = Math.max(1, Number(unitPx) || WHEEL_UNIT_PX);
  const nx = normalizeWheelDelta(deltaX, deltaMode);
  const ny = normalizeWheelDelta(deltaY, deltaMode);

  let accX = Number(remainder?.x || 0);
  let accY = Number(remainder?.y || 0);
  if (nx !== 0 && accX !== 0 && Math.sign(nx) !== Math.sign(accX)) accX = 0;
  if (ny !== 0 && accY !== 0 && Math.sign(ny) !== Math.sign(accY)) accY = 0;

  accX += nx;
  accY += ny;

  const stepsX = accX >= 0 ? Math.floor(accX / threshold) : Math.ceil(accX / threshold);
  const stepsY = accY >= 0 ? Math.floor(accY / threshold) : Math.ceil(accY / threshold);

  return {
    sendDeltaX: stepsX * AGENT_WHEEL_STEP,
    sendDeltaY: stepsY * AGENT_WHEEL_STEP,
    remainder: {
      x: accX - stepsX * threshold,
      y: accY - stepsY * threshold,
    },
  };
}

// 判断当前焦点/目标元素是否是本地交互控件（输入框、按钮或悬浮控制栏内）。
// 只要不在这些控件上，键盘事件就可以直接透传到远程桌面，避免用户点完按钮
// 或页面边缘后敲键盘没反应。
export function isInteractiveTarget(element) {
  if (!element || typeof element !== 'object') return false;
  const tag = String(element.tagName || '').toUpperCase();
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || tag === 'BUTTON' || tag === 'A') {
    return true;
  }
  if (element.isContentEditable) return true;
  if (typeof element.closest === 'function') {
    if (element.closest('[data-rd-ui="true"], [role="dialog"], [role="menu"]')) {
      return true;
    }
  }
  return false;
}

export function latencyTone(rtt) {
  const value = Number(rtt || 0);
  if (value <= 0) return 'neutral';
  if (value < 60) return 'good';
  if (value < 150) return 'warn';
  return 'poor';
}
