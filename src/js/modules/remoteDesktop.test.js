import { describe, expect, it, vi } from 'vitest';
import {
  buildRemoteDesktopPopupFeatures,
  canOpenRemoteDesktop,
  openRemoteDesktopWindow,
  remoteDesktopPath,
  remoteDesktopWindowName,
} from './remoteDesktop.js';

describe('remote desktop capability', () => {
  it('only enables online Windows agents that advertise the feature', () => {
    expect(canOpenRemoteDesktop({ status: 'online', platform: 'windows', agent_capabilities: { remote_desktop_v1: true } })).toBe(true);
    expect(canOpenRemoteDesktop({ status: 'online', platform: 'win32', agent_capabilities: { remote_desktop_v1: true } })).toBe(true);
    // 后端只认 remote_desktop_v1，仅有 video_v2 不能作为入口依据。
    expect(canOpenRemoteDesktop({ status: 'online', platform: 'windows', agent_capabilities: { remote_desktop_video_v2: true } })).toBe(false);
    expect(canOpenRemoteDesktop({ status: 'online', platform: 'linux', agent_capabilities: { remote_desktop_v1: true } })).toBe(false);
    expect(canOpenRemoteDesktop({ status: 'offline', platform: 'Windows', agent_capabilities: { remote_desktop_v1: true } })).toBe(false);
    expect(canOpenRemoteDesktop({ status: 'online', platform: 'Windows' })).toBe(false);
  });

  it('builds an encoded new-tab route', () => {
    expect(remoteDesktopPath('server/a')).toBe('/remote-desktop/server%2Fa');
  });

  it('builds a stable popup window name and centered popup features', () => {
    expect(remoteDesktopWindowName('srv/01:win')).toBe('api_monitor_rd_srv_01_win');
    const features = buildRemoteDesktopPopupFeatures({
      availWidth: 1920,
      availHeight: 1080,
      availLeft: 0,
      availTop: 0,
    });
    expect(features).toContain('popup=yes');
    expect(features).toContain('width=1600');
    expect(features).toContain('height=929');
    expect(features).toContain('left=160');
    expect(features).toContain('top=76');
  });

  it('opens a reusable popup window on desktop and focuses it', () => {
    const focus = vi.fn();
    const open = vi.fn(() => ({ focus }));
    const fakeWin = {
      innerWidth: 1440,
      screen: { availWidth: 1920, availHeight: 1080, availLeft: 0, availTop: 0 },
      open,
    };
    openRemoteDesktopWindow('win-1', fakeWin);
    expect(open).toHaveBeenCalledTimes(1);
    expect(open.mock.calls[0][0]).toBe('/remote-desktop/win-1');
    expect(open.mock.calls[0][1]).toBe('api_monitor_rd_win-1');
    expect(open.mock.calls[0][2]).toContain('popup=yes');
    expect(focus).toHaveBeenCalledTimes(1);
  });

  it('falls back to a normal tab when popup is blocked', () => {
    const open = vi.fn()
      .mockReturnValueOnce(null)
      .mockReturnValueOnce({ focus: vi.fn() });
    const fakeWin = {
      innerWidth: 1440,
      screen: { availWidth: 1920, availHeight: 1080 },
      open,
    };
    openRemoteDesktopWindow('win-2', fakeWin);
    expect(open).toHaveBeenCalledTimes(2);
    expect(open.mock.calls[1]).toEqual(['/remote-desktop/win-2', '_blank']);
  });
});
