(function exposePluginUtils(root) {
  'use strict';

  function escapeHTML(value) {
    return String(value ?? '').replace(/[&<>"']/g, (char) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
    }[char]));
  }

  function formatCode(code) {
    const raw = String(code || '').replace(/\s+/g, '');
    if (!raw) return '------';
    if (raw.length === 6) return `${raw.slice(0, 3)} ${raw.slice(3)}`;
    if (raw.length === 8) return `${raw.slice(0, 4)} ${raw.slice(4)}`;
    return raw;
  }

  function isHotpAccount(account) {
    return String(account?.otp_type || '').toLowerCase() === 'hotp';
  }

  function accountPeriod(account) {
    const period = Number(account?.period);
    return Number.isFinite(period) && period > 0 ? period : 30;
  }

  function accountDeadline(account, fetchedAt) {
    if (!account || isHotpAccount(account)) return 0;
    const remaining = Number(account.remaining);
    const base = Number.isFinite(remaining) && remaining >= 0 ? remaining : accountPeriod(account);
    return Number(fetchedAt) + base * 1000;
  }

  function remainingSeconds(deadline, now) {
    if (!deadline) return 0;
    return Math.max(0, Math.ceil((Number(deadline) - Number(now)) / 1000));
  }

  function progressPercent(remaining, period) {
    const total = Number(period) > 0 ? Number(period) : 30;
    const current = Math.max(0, Math.min(total, Number(remaining) || 0));
    return Math.round((current / total) * 1000) / 10;
  }

  function normalizeServerUrl(value) {
    return String(value || '').trim().replace(/\/+$/, '');
  }

  function normalizeHostname(value) {
    return String(value || '').trim().toLowerCase().replace(/^\[|\]$/g, '');
  }

  function isLoopbackHostname(hostname) {
    const host = normalizeHostname(hostname);
    return host === 'localhost' || host === '127.0.0.1' || host === '::1';
  }

  function validateServerUrl(value) {
    const serverUrl = normalizeServerUrl(value);
    if (!serverUrl) return { ok: false, error: '请输入服务器地址' };
    let parsed;
    try {
      parsed = new URL(serverUrl);
    } catch {
      return { ok: false, error: '服务器地址格式无效' };
    }
    if (!parsed.hostname) return { ok: false, error: '服务器地址格式无效' };
    if (parsed.protocol !== 'https:' && !(parsed.protocol === 'http:' && isLoopbackHostname(parsed.hostname))) {
      return { ok: false, error: '非本机服务器必须使用 HTTPS' };
    }
    return { ok: true, url: serverUrl };
  }

  function httpErrorMessage(status) {
    const code = Number(status);
    if (code === 401 || code === 403) {
      return '配对凭据无效、已过期或主程序当前没有有效登录会话，请在插件设置中重新配对';
    }
    if (code === 404) return '服务器地址不正确或接口不可用';
    if (code >= 500) return `服务器错误: ${code}`;
    return `请求失败: ${code}`;
  }

  root.ApiMonitorPluginUtils = {
    escapeHTML,
    formatCode,
    isHotpAccount,
    accountPeriod,
    accountDeadline,
    remainingSeconds,
    progressPercent,
    normalizeServerUrl,
    normalizeHostname,
    isLoopbackHostname,
    validateServerUrl,
    httpErrorMessage,
  };
})(globalThis);
