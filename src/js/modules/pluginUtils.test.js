const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

/* global describe, expect, it */

function loadUtils() {
  const source = fs.readFileSync(path.join(__dirname, '..', '..', '..', 'plugin', 'utils.js'), 'utf8');
  const context = { URL };
  context.globalThis = context;
  vm.runInNewContext(source, context);
  return context.ApiMonitorPluginUtils;
}

describe('browser extension shared utils', () => {
  const utils = loadUtils();

  it('formats 6-digit and 8-digit codes', () => {
    expect(utils.formatCode('123456')).toBe('123 456');
    expect(utils.formatCode('12345678')).toBe('1234 5678');
    expect(utils.formatCode('')).toBe('------');
    expect(utils.formatCode('12345')).toBe('12345');
  });

  it('escapes HTML attribute and text content', () => {
    expect(utils.escapeHTML(`<a href="x" title='y'>&`)).toBe('&lt;a href=&quot;x&quot; title=&#39;y&#39;&gt;&amp;');
  });

  it('computes TOTP deadlines and progress with per-account periods', () => {
    const totp = { otp_type: 'totp', period: 60, remaining: 45 };
    const deadline = utils.accountDeadline(totp, 1000);
    expect(deadline).toBe(46000);
    expect(utils.remainingSeconds(deadline, 16000)).toBe(30);
    expect(utils.remainingSeconds(deadline, 46000)).toBe(0);
    expect(utils.progressPercent(30, 60)).toBe(50);
    expect(utils.progressPercent(0, 60)).toBe(0);
    expect(utils.progressPercent(99, 60)).toBe(100);
    expect(utils.accountPeriod({ period: 0 })).toBe(30);
    expect(utils.accountDeadline({ otp_type: 'totp', period: 30, remaining: 0 }, 1000)).toBe(1000);
    expect(utils.accountDeadline({ otp_type: 'totp', period: 60 }, 1000)).toBe(61000);
    expect(utils.isHotpAccount({ otp_type: 'hotp' })).toBe(true);
    expect(utils.accountDeadline({ otp_type: 'hotp', counter: 1 }, 1000)).toBe(0);
  });

  it('validates and normalizes server URLs', () => {
    expect(utils.validateServerUrl('https://api.example.com///')).toEqual({
      ok: true,
      url: 'https://api.example.com',
    });
    expect(utils.validateServerUrl('http://localhost:3000').ok).toBe(true);
    expect(utils.validateServerUrl('http://127.0.0.1:3000').ok).toBe(true);
    expect(utils.validateServerUrl('http://[::1]:3000').ok).toBe(true);
    expect(utils.validateServerUrl('http://192.168.1.10:3000')).toEqual({
      ok: false,
      error: '非本机服务器必须使用 HTTPS',
    });
    expect(utils.validateServerUrl('ftp://example.com').ok).toBe(false);
    expect(utils.validateServerUrl('not a url').ok).toBe(false);
  });

  it('maps common HTTP statuses to actionable messages', () => {
    expect(utils.httpErrorMessage(401)).toContain('重新配对');
    expect(utils.httpErrorMessage(404)).toContain('服务器地址');
    expect(utils.httpErrorMessage(500)).toBe('服务器错误: 500');
    expect(utils.httpErrorMessage(418)).toBe('请求失败: 418');
  });
});
