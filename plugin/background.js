importScripts('utils.js', 'domain-matcher.js');

const { httpErrorMessage } = globalThis.ApiMonitorPluginUtils;

const DEFAULT_CONFIG = {
  serverUrl: '',
  token: '',
  showFillButton: true,
  masterEnabled: true
};

const FETCH_TIMEOUT_MS = 8000;
const ACCOUNT_CACHE_TTL_MS = 1000;
const accountCache = new Map();
const inFlightRequests = new Map();

chrome.storage.sync.remove(['password', 'serverUrl'], () => {
  void chrome.runtime.lastError;
});

chrome.storage.onChanged.addListener((changes) => {
  if (changes.serverUrl || changes.token) {
    accountCache.clear();
    inFlightRequests.clear();
  }
});

async function getConfig() {
  const result = await chrome.storage.local.get(['serverUrl', 'token', 'showFillButton', 'masterEnabled']);
  return {
    serverUrl: result.serverUrl || DEFAULT_CONFIG.serverUrl,
    token: result.token || '',
    showFillButton: result.showFillButton !== undefined ? result.showFillButton : DEFAULT_CONFIG.showFillButton,
    masterEnabled: result.masterEnabled !== undefined ? result.masterEnabled : DEFAULT_CONFIG.masterEnabled
  };
}

function adjustCachedResult(result, elapsedSeconds) {
  if (!result || !Array.isArray(result.data) || elapsedSeconds <= 0) return result;
  return {
    ...result,
    data: result.data.map((account) => {
      if (!account || String(account.otp_type || '').toLowerCase() === 'hotp') return account;
      const remaining = Number(account.remaining);
      if (!Number.isFinite(remaining)) return account;
      return { ...account, remaining: Math.max(0, remaining - elapsedSeconds) };
    })
  };
}

async function requestTotpAccounts(config) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), FETCH_TIMEOUT_MS);
  try {
    const response = await fetch(`${config.serverUrl}/api/totp/accounts?withCodes=true`, {
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json',
        Authorization: `Bearer ${config.token}`
      },
      signal: controller.signal
    });

    if (!response.ok) {
      return { success: false, error: httpErrorMessage(response.status) };
    }

    let data;
    try {
      data = await response.json();
    } catch {
      return { success: false, error: '服务器返回了无效的响应' };
    }
    if (data && data.success === false) {
      return { success: false, error: data.error || '请求失败' };
    }
    return data;
  } catch (error) {
    if (error && error.name === 'AbortError') {
      return { success: false, error: '请求超时，请检查服务器连接' };
    }
    return { success: false, error: '网络错误: ' + (error?.message || '无法连接服务器') };
  } finally {
    clearTimeout(timer);
  }
}

async function fetchTotpAccounts() {
  const config = await getConfig();
  if (!config.serverUrl) {
    return { success: false, error: '请先配置服务器地址' };
  }
  if (!config.token) {
    return { success: false, error: '请先完成插件安全配对' };
  }

  const cacheKey = `${config.serverUrl}|${config.token}`;
  const now = Date.now();
  const cached = accountCache.get(cacheKey);
  if (cached && cached.expiresAt > now) {
    const elapsedSeconds = Math.floor((now - cached.fetchedAt) / 1000);
    return adjustCachedResult(cached.result, elapsedSeconds);
  }
  if (inFlightRequests.has(cacheKey)) {
    return inFlightRequests.get(cacheKey);
  }

  const request = requestTotpAccounts(config).then((result) => {
    if (result && result.success) {
      const fetchedAt = Date.now();
      accountCache.set(cacheKey, {
        result,
        fetchedAt,
        expiresAt: fetchedAt + ACCOUNT_CACHE_TTL_MS
      });
      if (accountCache.size > 20) {
        for (const [key, entry] of accountCache) {
          if (entry.expiresAt <= fetchedAt) accountCache.delete(key);
        }
      }
    }
    return result;
  });
  inFlightRequests.set(cacheKey, request);
  try {
    return await request;
  } finally {
    inFlightRequests.delete(cacheKey);
  }
}

chrome.runtime.onMessage.addListener((message, sender, sendResponse) => {
  if (!sender || sender.id !== chrome.runtime.id) return false;
  if (!message || typeof message !== 'object') return false;

  if (message.type === 'GET_ACCOUNTS') {
    fetchTotpAccounts().then((result) => {
      let response = result;
      if (result.success && sender.tab) {
        const match = ApiMonitorDomainMatcher.matchAccounts(result.data, {
          tabUrl: sender.tab.url,
          frameUrl: sender.url,
          frameHostname: message.frameHostname,
        });
        response = {
          ...result,
          matched: match.matches,
          matchContext: match.context,
        };
      }
      sendResponse(response);
    }).catch((error) => {
      sendResponse({ success: false, error: '内部错误: ' + (error?.message || '未知错误') });
    });
    return true;
  }

  if (message.type === 'GET_CONFIG') {
    getConfig().then((config) => sendResponse({
      showFillButton: config.showFillButton,
      masterEnabled: config.masterEnabled,
    })).catch((error) => {
      sendResponse({ showFillButton: false, masterEnabled: true, error: error?.message || '读取配置失败' });
    });
    return true;
  }

  return false;
});
