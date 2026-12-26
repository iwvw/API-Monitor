import { describe, expect, it, vi } from 'vitest';
import {
  exportGatewayKeyUsage,
  formatUsageCost,
  formatUsageCosts,
  formatUsageDuration,
  gatewayKeyUsageExportUrl,
  gatewayKeyUsageFilename,
} from './gatewayKeyUsage.js';

describe('gatewayKeyUsage 导出工具', () => {
  it('耗时与费用按用量详情格式展示', () => {
    expect(formatUsageDuration(0)).toBe('—');
    expect(formatUsageDuration(9988)).toBe('9.99s');
    expect(formatUsageCost(0.732019, 'CNY')).toBe('¥0.73');
    expect(formatUsageCost(0.000000186, 'USD')).toBe('$0.00000019');
    expect(formatUsageCosts([{ currency: 'CNY', amount: 0.732019 }])).toBe('¥0.73');
    expect(formatUsageCosts([])).toBe('0');
  });

  it('导出地址指向逐请求明细接口并编码参数', () => {
    expect(gatewayKeyUsageExportUrl('gk_1', 'csv')).toBe(
      '/api/modelhub/keys/gk_1/usage/export?format=csv'
    );
    expect(gatewayKeyUsageExportUrl('gk/1?x', 'json')).toBe(
      '/api/modelhub/keys/gk%2F1%3Fx/usage/export?format=json'
    );
  });

  it('默认导出逐请求明细并按 JSON 响应下载文件', async () => {
    const blob = new Blob(['{"requests":[]}'], { type: 'application/json' });
    const fetcher = vi.fn().mockResolvedValue({
      ok: true,
      blob: vi.fn().mockResolvedValue(blob),
    });
    const download = vi.fn();
    const now = new Date(2026, 11, 25, 17, 46, 9);
    const result = await exportGatewayKeyUsage(
      { id: 'gk_1', name: 'open/cc:测试' },
      'json',
      { fetcher, download, now }
    );

    expect(fetcher).toHaveBeenCalledWith(
      '/api/modelhub/keys/gk_1/usage/export?format=json',
      expect.objectContaining({ headers: expect.any(Object) })
    );
    expect(download).toHaveBeenCalledWith(
      'gateway-key-usage-open-cc-测试-20261225-174609.json',
      blob
    );
    expect(result).toBe(blob);
  });

  it('导出接口报错时抛出后端错误信息', async () => {
    const fetcher = vi.fn().mockResolvedValue({
      ok: false,
      status: 404,
      json: vi.fn().mockResolvedValue({ error: '网关密钥不存在' }),
    });
    await expect(
      exportGatewayKeyUsage({ id: 'gk_1', name: 'opencc' }, 'csv', {
        fetcher,
        download: vi.fn(),
      })
    ).rejects.toThrow('网关密钥不存在');
  });

  it('导出文件名会清理非法字符并附加本地时间戳', () => {
    const now = new Date(2026, 11, 25, 17, 46, 9);
    expect(gatewayKeyUsageFilename({ name: 'open/cc:测试' }, 'csv', now)).toBe(
      'gateway-key-usage-open-cc-测试-20261225-174609.csv'
    );
    expect(gatewayKeyUsageFilename({ name: '   ' }, 'json', now)).toBe(
      'gateway-key-usage-key-20261225-174609.json'
    );
  });
});
