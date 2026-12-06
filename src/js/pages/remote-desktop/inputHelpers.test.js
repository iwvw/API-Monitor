import { describe, expect, it } from 'vitest';
import {
  accumulateWheelDelta,
  buildShortcutKeyEvents,
  isInteractiveTarget,
  latencyTone,
  normalizeWheelDelta,
  REMOTE_SHORTCUTS,
} from './inputHelpers.js';

describe('remote desktop inputHelpers', () => {
  it('builds press-in-order and release-in-reverse key sequences', () => {
    const taskMgr = REMOTE_SHORTCUTS.find(item => item.id === 'task-manager');
    const events = buildShortcutKeyEvents(taskMgr.keys);
    expect(events).toEqual([
      { type: 'key', key: 'Control', code: 'ControlLeft', action: 'down' },
      { type: 'key', key: 'Shift', code: 'ShiftLeft', action: 'down' },
      { type: 'key', key: 'Escape', code: 'Escape', action: 'down' },
      { type: 'key', key: 'Escape', code: 'Escape', action: 'up' },
      { type: 'key', key: 'Shift', code: 'ShiftLeft', action: 'up' },
      { type: 'key', key: 'Control', code: 'ControlLeft', action: 'up' },
    ]);
  });

  it('normalizes wheel delta modes to pixel equivalents', () => {
    expect(normalizeWheelDelta(12, 0)).toBe(12);
    expect(normalizeWheelDelta(3, 1)).toBe(99);
    expect(normalizeWheelDelta(-1, 2)).toBe(-400);
  });

  it('accumulates fine trackpad wheel deltas until threshold is reached', () => {
    const first = accumulateWheelDelta({ x: 0, y: 0 }, 0, 25, 0, 60);
    expect(first.sendDeltaY).toBe(0);
    expect(first.remainder.y).toBe(25);

    const second = accumulateWheelDelta(first.remainder, 0, 40, 0, 60);
    expect(second.sendDeltaY).toBe(100);
    expect(second.remainder.y).toBe(5);

    // 反向滚动应立即丢弃残留正向余量
    const reverse = accumulateWheelDelta(second.remainder, 0, -60, 0, 60);
    expect(reverse.sendDeltaY).toBe(-100);
    expect(reverse.remainder.y).toBe(0);
  });

  it('detects interactive elements and remote-desktop UI chrome', () => {
    expect(isInteractiveTarget({ tagName: 'INPUT' })).toBe(true);
    expect(isInteractiveTarget({ tagName: 'BUTTON' })).toBe(true);
    expect(isInteractiveTarget({ tagName: 'DIV', isContentEditable: true })).toBe(true);
    expect(isInteractiveTarget({ tagName: 'DIV', closest: () => ({}) })).toBe(true);
    expect(isInteractiveTarget({ tagName: 'DIV', closest: () => null })).toBe(false);
    expect(isInteractiveTarget(null)).toBe(false);
  });

  it('classifies RTT into latency tones', () => {
    expect(latencyTone(0)).toBe('neutral');
    expect(latencyTone(28)).toBe('good');
    expect(latencyTone(95)).toBe('warn');
    expect(latencyTone(210)).toBe('poor');
  });
});
