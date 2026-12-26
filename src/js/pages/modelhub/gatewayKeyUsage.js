import { currencySymbol, getAuthHeaders } from './utils.js';

export const formatUsageDuration = ms => {
  const value = Number(ms);
  if (!(value > 0)) return '—';
  return `${(value / 1000).toFixed(2)}s`;
};

export const formatUsageCost = (amount, currency) => {
  const value = Number(amount) || 0;
  if (!(value > 0)) return '0';
  const symbol = currencySymbol(currency);
  if (value >= 0.01) return `${symbol}${value.toFixed(2)}`;
  const fixed = value.toFixed(8).replace(/0+$/, '').replace(/\.$/, '');
  return `${symbol}${fixed || '0'}`;
};

export const formatUsageCosts = costs => {
  if (!Array.isArray(costs) || costs.length === 0) return '0';
  return costs.map(item => formatUsageCost(item?.amount, item?.currency)).join(' / ');
};

export const formatUsageNumber = value => {
  const num = Number(value) || 0;
  return num.toLocaleString('en-US', { useGrouping: false });
};

export const gatewayKeyUsageExportUrl = (keyId, format = 'csv') =>
  `/api/modelhub/keys/${encodeURIComponent(keyId)}/usage/export?format=${encodeURIComponent(format)}`;

export const gatewayKeyUsageFilename = (key, extension, now = new Date()) => {
  const safeName =
    String(key?.name || key?.id || 'key')
      .trim()
      .replace(/[\\/:*?"<>|\s]+/g, '-')
      .replace(/^-+|-+$/g, '')
      .slice(0, 48) || 'key';
  const pad = value => String(value).padStart(2, '0');
  const stamp = `${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}${pad(now.getSeconds())}`;
  return `gateway-key-usage-${safeName}-${stamp}.${extension}`;
};

const downloadBlob = (filename, blob) => {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  // Safari/Firefox 在 click 后立即 revoke 会取消下载，延迟回收对象 URL。
  setTimeout(() => URL.revokeObjectURL(url), 4000);
};

// 默认导出逐请求明细：文件由后端流式生成，避免大 Key 的日志在浏览器里拼装。
export const exportGatewayKeyUsage = async (
  key,
  format,
  { fetcher = fetch, download = downloadBlob, now = new Date() } = {}
) => {
  if (!key?.id) throw new Error('缺少密钥 ID');
  const response = await fetcher(gatewayKeyUsageExportUrl(key.id, format), {
    headers: getAuthHeaders(),
  });
  if (!response.ok) {
    const data = await response.json().catch(() => ({}));
    throw new Error(data.error || `HTTP ${response.status}`);
  }
  const blob = await response.blob();
  download(gatewayKeyUsageFilename(key, format, now), blob);
  return blob;
};
