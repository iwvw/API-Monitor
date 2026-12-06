import React from 'react';
import { Button } from '@cloudflare/kumo/components/button';
import { Popover } from '@cloudflare/kumo/components/popover';
import {
  ChevronDown,
  ClipboardText,
  DesktopDisplay,
  Lock,
  Maximize2,
  Pin,
  RefreshCw,
  Sliders,
  X,
} from '../../components/Icons.jsx';
import {
  DESKTOP_FPS_OPTIONS,
  DESKTOP_QUALITY_PRESETS,
} from '../../modules/remoteDesktopTouch.js';
import { latencyTone, REMOTE_SHORTCUTS } from './inputHelpers.js';
import { stateLabel } from './utils.js';

function statusDotClass(state, rtt) {
  if (state === 'error' || state === 'failed') return 'bg-kumo-danger';
  if (state !== 'connected') return 'bg-kumo-warning';
  const tone = latencyTone(rtt);
  if (tone === 'poor') return 'bg-kumo-danger';
  if (tone === 'warn') return 'bg-kumo-warning';
  return 'bg-kumo-success';
}

export default function FloatingControlBar({
  serverName,
  state,
  stats,
  videoReady,
  videoStatus,
  monitors,
  monitor,
  qualityPreset,
  fpsLimit,
  fillMode,
  viewTransform,
  controlEnabled,
  controlAcknowledged,
  clipboardSync,
  touchInputMode,
  nativeTouchSupported,
  isFullscreen,
  keyboardLocked,
  keyboardLockSupported,
  toolbarPinned,
  toolbarVisible,
  shortcutMenuOpen,
  controlCenterOpen,
  onToolbarEnter,
  onToolbarLeave,
  onToolbarExpand,
  onToggleToolbarPin,
  onControlCenterOpenChange,
  onShortcutMenuOpenChange,
  onSendShortcut,
  onToggleControl,
  onReconnect,
  onApplyMonitor,
  onApplyQualityPreset,
  onApplyFpsLimit,
  onToggleFillMode,
  onResetViewTransform,
  onOpenSystemKeyboard,
  onSendLocalClipboard,
  onToggleClipboardSync,
  onToggleTouchInputMode,
  onToggleKeyboardLock,
  onToggleFullscreen,
  onCloseDesktop,
}) {
  const stopCanvasPropagation = (event) => {
    event.stopPropagation();
  };

  const expanded = toolbarPinned || toolbarVisible || !videoReady;
  const dotClass = statusDotClass(state, stats.rtt);

  const renderControlCenter = () => (
    <div className="grid gap-3">
      <div className="grid gap-1">
        <div className="px-1 text-[11px] font-semibold uppercase tracking-wide text-kumo-subtle">连接</div>
        <div className="flex items-center gap-1.5 px-1 text-[11px] text-kumo-subtle">
          <span className={`inline-block h-2 w-2 rounded-full ${dotClass}`} />
          <span>{stateLabel(state)}</span>
        </div>
        <div className="px-1 text-[11px] text-kumo-subtle">
          延迟：{stats.rtt ? `${stats.rtt}ms` : '--'}
          {stats.fps > 0 ? ` · ${stats.fps.toFixed(0)} FPS` : ''}
          {stats.bitrate > 0 ? ` · ${(stats.bitrate / 1_000_000).toFixed(1)} Mbps` : ''}
          {stats.loss > 0.5 ? ` · 丢包 ${stats.loss.toFixed(1)}%` : ''}
        </div>
        <Button size="sm" variant={controlEnabled ? 'primary' : 'secondary'} className="w-full justify-start" onClick={onToggleControl}>
          {controlEnabled ? (controlAcknowledged ? '控制通道正常' : '控制已开启') : '仅观看'}
        </Button>
        <Button size="sm" variant="secondary" className="w-full justify-start" icon={<RefreshCw className="h-4 w-4" />} onClick={onReconnect}>
          重新连接
        </Button>
        {videoStatus && (
          <div className="px-1 text-[11px] text-kumo-subtle">
            生效：{videoStatus.maxLongEdge}px · {videoStatus.fps} FPS ·{' '}
            {videoStatus.bitrate ? `${(videoStatus.bitrate / 1_000_000).toFixed(1)} Mbps` : '码率协商中'} · 屏 {videoStatus.monitor + 1}
          </div>
        )}
        <div className="px-1 text-[11px] text-kumo-subtle">
          链路：{stats.local && stats.remote
            ? `${stats.localLabel || stats.local} ↔ ${stats.remoteLabel || stats.remote}`
            : 'ICE 协商中'}
        </div>
      </div>

      {monitors.length > 1 && (
        <div className="grid gap-1">
          <div className="px-1 text-[11px] font-semibold uppercase tracking-wide text-kumo-subtle">显示器</div>
          {monitors.map(item => (
            <Button
              key={item.index}
              size="sm"
              variant={monitor === item.index ? 'primary' : 'secondary'}
              className="w-full justify-start"
              onClick={() => onApplyMonitor(item.index)}
            >
              显示器 {Number(item.index) + 1} · {item.width}×{item.height}
            </Button>
          ))}
        </div>
      )}

      <div className="grid gap-1">
        <div className="px-1 text-[11px] font-semibold uppercase tracking-wide text-kumo-subtle">画质</div>
        <div className="grid grid-cols-4 gap-1">
          {DESKTOP_QUALITY_PRESETS.map(preset => (
            <Button
              key={preset.id}
              size="sm"
              variant={qualityPreset === preset.id ? 'primary' : 'secondary'}
              className="w-full px-1"
              onClick={() => onApplyQualityPreset(preset.id)}
            >
              {preset.label}
            </Button>
          ))}
        </div>
        <div className="grid grid-cols-2 gap-1">
          {DESKTOP_FPS_OPTIONS.map(option => (
            <Button
              key={option.id}
              size="sm"
              variant={fpsLimit === option.id ? 'primary' : 'secondary'}
              className="w-full"
              onClick={() => onApplyFpsLimit(option.id)}
            >
              {option.label}
            </Button>
          ))}
        </div>
        <Button size="sm" variant="secondary" className="w-full justify-start" onClick={onToggleFillMode}>
          {fillMode === 'cover' ? '画面：填满窗口' : '画面：完整适应'}
        </Button>
        {viewTransform.scale > 1 && (
          <Button size="sm" variant="secondary" className="w-full justify-start" onClick={onResetViewTransform}>
            重置缩放（{Math.round(viewTransform.scale * 100)}%）
          </Button>
        )}
      </div>

      <div className="grid gap-1">
        <div className="px-1 text-[11px] font-semibold uppercase tracking-wide text-kumo-subtle">输入与剪贴板</div>
        <Button size="sm" variant="secondary" className="w-full justify-start" onClick={onOpenSystemKeyboard}>
          唤起系统键盘
        </Button>
        <Button size="sm" variant="secondary" className="w-full justify-start" onClick={onSendLocalClipboard}>
          发送本地剪贴板到远程
        </Button>
        <Button
          size="sm"
          variant={clipboardSync ? 'primary' : 'secondary'}
          className="w-full justify-start"
          onClick={onToggleClipboardSync}
        >
          {clipboardSync ? '剪贴板自动同步：开' : '剪贴板自动同步：关'}
        </Button>
        <Button
          size="sm"
          variant={touchInputMode === 'trackpad' ? 'primary' : 'secondary'}
          className="w-full justify-start"
          onClick={onToggleTouchInputMode}
        >
          {touchInputMode === 'trackpad' ? '触屏：触控板模式' : '触屏：直接触摸模式'}
        </Button>
        {touchInputMode === 'direct' && nativeTouchSupported === false && (
          <div className="px-1 text-[11px] text-kumo-warning">主机不支持原生触摸注入，已按鼠标模拟</div>
        )}
      </div>
    </div>
  );

  return (
    <>
      {/* 顶部隐形热区：控制条收起时，鼠标划到窗口最顶边即可唤出，不遮挡远程内容 */}
      {!expanded && (
        <div
          data-rd-ui="true"
          className="absolute inset-x-0 top-0 z-30 flex h-3 justify-center"
          onMouseEnter={onToolbarEnter}
          onMouseDown={stopCanvasPropagation}
          onMouseUp={stopCanvasPropagation}
          onTouchStart={stopCanvasPropagation}
        >
          <Button
            size="xs"
            variant="secondary"
            className="h-4 rounded-t-none rounded-b-lg border-t-0 bg-kumo-base/80 px-3 py-0 text-[10px] shadow-sm backdrop-blur-md"
            aria-label="展开远程桌面控制栏"
            title="展开控制栏"
            onClick={onToolbarExpand}
          >
            <span className={`mr-1.5 inline-block h-1.5 w-1.5 rounded-full ${dotClass}`} />
            <span className="max-w-32 truncate">{serverName || '远程桌面'}</span>
            <ChevronDown className="ml-1 h-3 w-3 opacity-70" />
          </Button>
        </div>
      )}

      {/* 展开态顶部悬浮控制胶囊：位于全屏容器内，窗口化和全屏模式均可操作 */}
      <div
        data-rd-ui="true"
        className={`pointer-events-none absolute inset-x-0 top-2 z-30 flex justify-center px-2 transition-all ${
          expanded ? 'translate-y-0 opacity-100' : '-translate-y-full opacity-0'
        }`}
        onMouseDown={stopCanvasPropagation}
        onMouseUp={stopCanvasPropagation}
        onMouseMove={stopCanvasPropagation}
        onTouchStart={stopCanvasPropagation}
      >
        <div
          className={`flex max-w-full items-center gap-1.5 rounded-full border border-kumo-line bg-kumo-base/90 px-2.5 py-1 shadow-lg backdrop-blur-md ${
            expanded ? 'pointer-events-auto' : 'pointer-events-none'
          }`}
          onMouseEnter={onToolbarEnter}
          onMouseLeave={onToolbarLeave}
        >
          <div className="flex min-w-0 items-center gap-2 pr-1">
            <DesktopDisplay className="h-4 w-4 shrink-0 text-brand" />
            <span className="max-w-40 truncate text-xs font-semibold text-kumo-strong sm:max-w-52">
              {serverName || 'Windows 远程桌面'}
            </span>
            <span
              className={`inline-block h-2 w-2 shrink-0 rounded-full ${dotClass}`}
              role="img"
              title={stateLabel(state)}
              aria-label={stateLabel(state)}
            />
          </div>

          <div className="flex shrink-0 items-center gap-1 border-l border-kumo-line pl-1.5">
            <Popover open={shortcutMenuOpen} onOpenChange={onShortcutMenuOpenChange}>
              <Popover.Trigger
                render={(
                  <Button
                    size="sm"
                    variant="secondary"
                    className="h-7"
                    title="发送系统快捷键（Win / Alt+Tab / 任务管理器等）"
                    aria-label="发送系统快捷键"
                  >
                    快捷键
                  </Button>
                )}
              />
              <Popover.Content
                data-rd-ui="true"
                side="bottom"
                align="center"
                className="w-56 p-2"
                onClick={stopCanvasPropagation}
              >
                <Popover.Title className="mb-1.5 text-xs font-semibold text-kumo-strong">发送组合键到远程</Popover.Title>
                <div className="grid gap-1">
                  {REMOTE_SHORTCUTS.map(item => (
                    <Button
                      key={item.id}
                      size="sm"
                      variant="secondary"
                      className="w-full justify-between"
                      onClick={() => onSendShortcut(item)}
                    >
                      <span>{item.label}</span>
                      <span className="font-mono text-[11px] text-kumo-subtle">{item.combo}</span>
                    </Button>
                  ))}
                </div>
              </Popover.Content>
            </Popover>

            <Button
              size="sm"
              shape="square"
              variant="secondary"
              className="h-7 w-7"
              icon={<ClipboardText className="h-4 w-4" />}
              title="发送本地剪贴板文本到远程"
              aria-label="发送本地剪贴板"
              onClick={onSendLocalClipboard}
            />

            {isFullscreen && keyboardLockSupported && (
              <Button
                size="sm"
                shape="square"
                variant={keyboardLocked ? 'primary' : 'secondary'}
                className="h-7 w-7"
                icon={<Lock className="h-4 w-4" />}
                title={keyboardLocked ? '已锁定系统快捷键（长按 Esc 退出全屏），点击释放' : '锁定系统快捷键（Alt+Tab / Win / Ctrl+W）'}
                aria-label={keyboardLocked ? '释放系统快捷键锁定' : '锁定系统快捷键'}
                onClick={onToggleKeyboardLock}
              />
            )}

            <Popover open={controlCenterOpen} onOpenChange={onControlCenterOpenChange}>
              <Popover.Trigger
                render={(
                  <Button
                    size="sm"
                    shape="square"
                    variant="secondary"
                    className="h-7 w-7"
                    icon={<Sliders className="h-4 w-4" />}
                    title="控制中心（画质 / 帧率 / 显示器 / 输入设置）"
                    aria-label="控制中心"
                  />
                )}
              />
              <Popover.Content
                data-rd-ui="true"
                side="bottom"
                align="end"
                className="w-64 p-2.5"
                onClick={stopCanvasPropagation}
              >
                <Popover.Title className="mb-2 text-xs font-semibold text-kumo-strong">控制中心</Popover.Title>
                {renderControlCenter()}
              </Popover.Content>
            </Popover>

            <Button
              size="sm"
              shape="square"
              variant={toolbarPinned ? 'primary' : 'secondary'}
              className="h-7 w-7"
              icon={<Pin className="h-4 w-4" />}
              title={toolbarPinned ? '取消固定（鼠标离开自动收起）' : '固定控制栏'}
              aria-label={toolbarPinned ? '取消固定控制栏' : '固定控制栏'}
              onClick={onToggleToolbarPin}
            />

            <Button
              size="sm"
              shape="square"
              variant={isFullscreen ? 'primary' : 'secondary'}
              className="h-7 w-7"
              icon={<Maximize2 className="h-4 w-4" />}
              title={isFullscreen ? '退出全屏' : '全屏'}
              aria-label={isFullscreen ? '退出全屏' : '全屏'}
              onClick={onToggleFullscreen}
            />

            <Button
              size="sm"
              shape="square"
              variant="secondary"
              className="h-7 w-7"
              icon={<X className="h-4 w-4" />}
              title="关闭远程桌面"
              aria-label="关闭"
              onClick={onCloseDesktop}
            />
          </div>
        </div>
      </div>
    </>
  );
}
