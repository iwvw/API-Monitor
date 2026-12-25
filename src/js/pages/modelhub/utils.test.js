import { describe, expect, it } from 'vitest';
import {
  MIN_GENERATION_MS,
  activeModelIdsForEndpoint,
  disabledModelIdsForEndpoint,
  formatCompact,
  formatTokensAxis,
  logOutputSpeedText,
  resolveAxisTicks,
} from './utils.js';

describe('模型白名单工具函数', () => {
  it('enabledModels 存在时只把白名单内且仍在目录中的模型算作启用', () => {
    const endpoint = {
      models: [{ id: 'a' }, { id: 'b' }, { id: 'c' }],
      enabledModels: ['a', 'missing'],
      disabledModels: [],
    };
    expect(activeModelIdsForEndpoint(endpoint)).toEqual(['a']);
    expect(disabledModelIdsForEndpoint(endpoint)).toEqual(['b', 'c']);
  });

  it('enabledModels 为空数组表示全部停用', () => {
    const endpoint = { models: ['a', 'b'], enabledModels: [], disabledModels: [] };
    expect(activeModelIdsForEndpoint(endpoint)).toEqual([]);
    expect(disabledModelIdsForEndpoint(endpoint)).toEqual(['a', 'b']);
  });

  it('历史数据缺少 enabledModels 时回退 disabledModels 黑名单语义', () => {
    const endpoint = { models: ['a', 'b', 'c'], disabledModels: ['b', 'b'] };
    expect(activeModelIdsForEndpoint(endpoint)).toEqual(['a', 'c']);
    expect(disabledModelIdsForEndpoint(endpoint)).toEqual(['b']);
  });
});

describe('resolveAxisTicks', () => {
  it('词元轴刻度落在 1/2/5×10^k 上,标签互不相同', () => {
    const ticks = resolveAxisTicks([1200000, 275000000, 0], formatTokensAxis);
    expect(ticks).toEqual({ min: 0, max: 300000000, interval: 50000000 });

    const labels = [];
    for (let value = ticks.min; value <= ticks.max; value += ticks.interval) {
      labels.push(formatTokensAxis(value));
    }
    expect(labels).toEqual(['0', '5千万', '1亿', '1.5亿', '2亿', '2.5亿', '3亿']);
    expect(new Set(labels).size).toBe(labels.length);
  });

  it('万/亿量级的计数轴也不会出现重复标签', () => {
    const ticks = resolveAxisTicks([18000], value => formatCompact(value, 0));
    expect(ticks).toEqual({ min: 0, max: 20000, interval: 10000 });

    const labels = [];
    for (let value = ticks.min; value <= ticks.max; value += ticks.interval) {
      labels.push(formatCompact(value, 0));
    }
    expect(labels).toEqual(['0', '1万', '2万']);
  });

  it('每个候选间隔都会撞标签时返回 null,交回图表库默认分割', () => {
    expect(resolveAxisTicks([10], () => '同')).toBeNull();
  });

  it('空数据、全零、含负值或缺少格式化函数时不接管刻度', () => {
    expect(resolveAxisTicks([], formatTokensAxis)).toBeNull();
    expect(resolveAxisTicks([0, 0], formatTokensAxis)).toBeNull();
    expect(resolveAxisTicks([-5, 3], formatTokensAxis)).toBeNull();
    expect(resolveAxisTicks([1], null)).toBeNull();
    expect(resolveAxisTicks(null, formatTokensAxis)).toBeNull();
  });
});

describe('formatTokensAxis', () => {
  it('整单位不带小数,非整单位保留 1 位', () => {
    expect(formatTokensAxis(0)).toBe('0');
    expect(formatTokensAxis(999)).toBe('999');
    expect(formatTokensAxis(12000)).toBe('1.2万');
    expect(formatTokensAxis(50000000)).toBe('5千万');
    expect(formatTokensAxis(100000000)).toBe('1亿');
    expect(formatTokensAxis(150000000)).toBe('1.5亿');
    expect(formatTokensAxis(12000000)).toBe('1.2千万');
  });
});

// logOutputSpeedText 的口径对齐 OpenRouter 的 tok/s：输出词元 ÷（总耗时 − 首字耗时）；
// 仅对流式（可观测首字）计算，且生成阶段短于 200ms 时不下结论（合并帧下发会把速度
// 算成投递方式）。
describe('logOutputSpeedText', () => {
  it('按 输出词元 ÷ 生成耗时 计算，参考例：1000 词元 / 8s = 125', () => {
    expect(
      logOutputSpeedText({ stream: true, completionTokens: 1000, latencyMs: 12000, ttfbMs: 4000 })
    ).toBe('125');
  });

  it('非流式无首字（ttfb=0）不计算，返回 null', () => {
    expect(
      logOutputSpeedText({ stream: false, completionTokens: 500, latencyMs: 5000, ttfbMs: 0 })
    ).toBeNull();
  });

  it('缺少 stream 字段时不计算，返回 null', () => {
    expect(
      logOutputSpeedText({ completionTokens: 500, latencyMs: 5000, ttfbMs: 1000 })
    ).toBeNull();
  });

  it(`生成阶段短于 ${MIN_GENERATION_MS}ms 返回 null（不打印虚高速度）`, () => {
    // 上游把整段回复合并成一帧：167 词元、首字与末字相差 1ms。
    expect(
      logOutputSpeedText({ stream: true, completionTokens: 167, latencyMs: 58829, ttfbMs: 58828 })
    ).toBeNull();
  });

  it(`生成阶段恰好 ${MIN_GENERATION_MS}ms 仍可计算`, () => {
    expect(
      logOutputSpeedText({ stream: true, completionTokens: 100, latencyMs: 1200, ttfbMs: 1000 })
    ).toBe('500');
  });

  it('无输出词元返回 null', () => {
    expect(
      logOutputSpeedText({ stream: true, completionTokens: 0, latencyMs: 5000, ttfbMs: 1000 })
    ).toBeNull();
  });

  it('首字耗时大于等于总耗时（无法计时）返回 null', () => {
    expect(
      logOutputSpeedText({ stream: true, completionTokens: 100, latencyMs: 2000, ttfbMs: 2000 })
    ).toBeNull();
    expect(
      logOutputSpeedText({ stream: true, completionTokens: 100, latencyMs: 2000, ttfbMs: 3000 })
    ).toBeNull();
  });

  it('低于 100 tok/s 保留一位小数', () => {
    expect(
      logOutputSpeedText({ stream: true, completionTokens: 10, latencyMs: 2000, ttfbMs: 1000 })
    ).toBe('10.0');
  });
});
