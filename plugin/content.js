const {
  escapeHTML,
  formatCode,
  isHotpAccount,
  accountPeriod,
  accountDeadline,
  remainingSeconds,
  progressPercent,
} = globalThis.ApiMonitorPluginUtils;

let showFillButton = false;
let masterEnabled = true;

const inputControllers = new Map();
const buttonControllers = new Map();
const ignoredInputs = new Set();
let observer = null;
let scanTimer = null;
let lastScanAt = 0;
let alignScheduled = false;
let globalAlignListening = false;
let activePickerCleanup = null;

function isContextValid() {
  return typeof chrome !== 'undefined' && chrome.runtime && !!chrome.runtime.id;
}

function getAttrs(target) {
  return [
    target.name,
    target.id,
    target.placeholder,
    target.autocomplete,
    target.getAttribute('aria-label'),
    target.className,
  ].filter(Boolean).map((value) => String(value).toLowerCase());
}

function is2FAInput(target) {
  if (target.dataset.apiMonitorIgnore === 'true') return false;

  const isInput = target.tagName === 'INPUT'
    && ['text', 'tel', 'number', 'password'].includes(target.type);
  const className = typeof target.className === 'string' ? target.className : '';
  const isCustomBox = target.tagName === 'DIV'
    && (className.includes('hwid-input-area') || className.includes('sixInputArea'));
  if (!isInput && !isCustomBox) return false;

  const autocomplete = String(target.autocomplete || '').toLowerCase();
  if (autocomplete === 'current-password' || autocomplete === 'new-password') return false;
  if (autocomplete === 'one-time-code') return true;

  const attrs = getAttrs(target);
  const strongHints = [
    'otp', '2fa', 'totp', 'mfa', 'authenticator', 'token',
    '验证码', '两步验证', '动态码', '动态口令', '安全令牌',
  ];
  if (strongHints.some((hint) => attrs.some((attr) => attr.includes(hint)))) return true;

  let parent = target.parentElement;
  for (let depth = 0; depth < 5 && parent; depth++) {
    const parentClass = typeof parent.className === 'string' ? parent.className.toLowerCase() : '';
    const parentId = String(parent.id || '').toLowerCase();
    if (
      parentClass.includes('mfa') || parentClass.includes('2fa') || parentClass.includes('otp')
      || parentClass.includes('sixinputarea') || parentClass.includes('hwid-input-area')
      || parentId.includes('mfa') || parentId.includes('2fa') || parentId.includes('otp')
    ) {
      return true;
    }
    parent = parent.parentElement;
  }

  const isDigitBox = target.maxLength === 1
    || (target.size === 1 && !target.maxLength)
    || isCustomBox;
  if (isDigitBox) {
    const group = getDigitGroup(target);
    if (group.length >= 4) return true;
  }

  if (target.type === 'password') return false;

  const weakHints = ['code', 'verification', 'verify', 'pin', '验证', '校验', '口令'];
  const hasWeakHint = weakHints.some((hint) => attrs.some((attr) => attr.includes(hint)));
  if (!hasWeakHint) return false;

  const negativeHints = ['search', 'username', 'user name', 'captcha'];
  if (negativeHints.some((hint) => attrs.some((attr) => attr.includes(hint)))) return false;

  const maxLength = parseInt(target.maxLength, 10);
  if (maxLength >= 4 && maxLength <= 10) return true;
  if (target.inputMode === 'numeric' || target.type === 'number') return true;
  if (attrs.some((attr) => attr.includes('verification') || attr.includes('verify'))) return true;
  return false;
}

function getDigitGroup(input) {
  if (!input || !input.parentElement) return [];
  let bestGroup = [input];
  let parent = input.parentElement;
  let depth = 0;

  while (parent && depth < 5) {
    const smallInputs = Array.from(parent.querySelectorAll('input, div.hwid-input-area, div.sixInputArea'))
      .filter((el) => {
        const className = typeof el.className === 'string' ? el.className : '';
        const isShort = el.offsetWidth > 0 && el.offsetWidth < 66;
        const isSingleChar = el.maxLength === 1
          || (el.size === 1 && !el.maxLength)
          || className.includes('hwid-input-area')
          || className.includes('sixInputArea');
        return isShort || isSingleChar;
      });

    if (smallInputs.length >= 4 && smallInputs.length <= 12 && smallInputs.includes(input)) {
      const firstRect = smallInputs[0].getBoundingClientRect();
      const lastRect = smallInputs[smallInputs.length - 1].getBoundingClientRect();
      if (Math.abs(firstRect.top - lastRect.top) < 40) {
        bestGroup = smallInputs;
        break;
      }
    }
    parent = parent.parentElement;
    depth++;
  }
  return bestGroup;
}

function safeSendMessage(message, callback) {
  if (!isContextValid()) return;
  try {
    chrome.runtime.sendMessage(message, (response) => {
      if (chrome.runtime.lastError) return;
      if (callback) callback(response);
    });
  } catch {}
}

function scheduleAlign() {
  if (alignScheduled) return;
  alignScheduled = true;
  const run = () => {
    alignScheduled = false;
    Array.from(buttonControllers.values()).forEach((controller) => controller.align());
  };
  if (typeof requestAnimationFrame === 'function') requestAnimationFrame(run);
  else setTimeout(run, 16);
}

function syncGlobalAlignListeners() {
  const shouldListen = buttonControllers.size > 0;
  if (shouldListen && !globalAlignListening) {
    window.addEventListener('resize', scheduleAlign, { passive: true });
    document.addEventListener('scroll', scheduleAlign, { capture: true, passive: true });
    globalAlignListening = true;
  } else if (!shouldListen && globalAlignListening) {
    window.removeEventListener('resize', scheduleAlign);
    document.removeEventListener('scroll', scheduleAlign, true);
    globalAlignListening = false;
  }
}

function createFillButton(input) {
  if (buttonControllers.has(input)) return;

  const btn = document.createElement('button');
  btn.className = 'api-monitor-2fa-btn';
  btn.textContent = '2FA';
  btn.title = '一键填充 2FA 验证码';
  btn.type = 'button';

  const resizeObserver = typeof ResizeObserver === 'function'
    ? new ResizeObserver(() => scheduleAlign())
    : null;

  const controller = {
    input,
    btn,
    align() {
      if (!input.isConnected) {
        controller.destroy();
        return;
      }
      const rect = input.getBoundingClientRect();
      if (rect.width === 0 || rect.height === 0 || window.getComputedStyle(input).display === 'none') {
        if (btn.style.display !== 'none') btn.style.display = 'none';
        btn.classList.remove('visible');
        return;
      }
      const top = `${rect.top + window.scrollY + (rect.height - 24) / 2}px`;
      const left = `${rect.left + window.scrollX + rect.width - 32}px`;
      if (btn.style.top !== top) btn.style.top = top;
      if (btn.style.left !== left) btn.style.left = left;
      if (btn.style.display !== 'flex') btn.style.display = 'flex';
      btn.classList.add('visible');
    },
    destroy() {
      if (resizeObserver) resizeObserver.disconnect();
      btn.remove();
      buttonControllers.delete(input);
      delete input.dataset.btnAdded;
      syncGlobalAlignListeners();
    },
  };

  btn.addEventListener('click', (event) => {
    event.preventDefault();
    event.stopPropagation();
    showCodePicker(input);
  });

  document.body.appendChild(btn);
  input.dataset.btnAdded = 'true';
  buttonControllers.set(input, controller);
  if (resizeObserver) resizeObserver.observe(input);
  syncGlobalAlignListeners();
  controller.align();
}

function removeButton(input) {
  const controller = buttonControllers.get(input);
  if (controller) controller.destroy();
}

function removeButtons() {
  Array.from(buttonControllers.values()).forEach((controller) => controller.destroy());
}

function cleanupOrphanInputs() {
  for (const [input, controller] of inputControllers) {
    if (!input.isConnected) {
      controller.abort();
      inputControllers.delete(input);
      removeButton(input);
    }
  }
  for (const input of Array.from(buttonControllers.keys())) {
    if (!input.isConnected) removeButton(input);
  }
  for (const input of Array.from(ignoredInputs)) {
    if (!input.isConnected) ignoredInputs.delete(input);
  }
}

function attachInputListeners(input) {
  const controller = new AbortController();
  const { signal } = controller;
  let focusTimer = null;

  const clearFocusTimer = () => {
    if (focusTimer) {
      clearTimeout(focusTimer);
      focusTimer = null;
    }
  };

  input.addEventListener('focus', () => {
    if (!isContextValid() || !masterEnabled) return;
    if (input.dataset.justFilled === 'true') {
      input.dataset.justFilled = 'false';
      return;
    }
    clearFocusTimer();
    focusTimer = setTimeout(() => {
      focusTimer = null;
      if (input.isConnected && masterEnabled && isContextValid()) showCodePicker(input);
    }, 150);
  }, { signal });

  if (input.tagName === 'DIV') {
    input.style.cursor = 'pointer';
    input.addEventListener('click', () => {
      if (masterEnabled) showCodePicker(input);
    }, { signal });
  }

  signal.addEventListener('abort', clearFocusTimer, { once: true });
  inputControllers.set(input, controller);
}

function scanInputs() {
  if (!isContextValid() || !masterEnabled) return;
  cleanupOrphanInputs();
  document.querySelectorAll('input, div.hwid-input-area, div.sixInputArea').forEach((input) => {
    if (inputControllers.has(input)) {
      if (showFillButton && input.dataset.apiMonitor2fa === 'true' && !buttonControllers.has(input)) {
        createFillButton(input);
      }
      return;
    }
    if (input.dataset.scanAdded === 'true') {
      if (showFillButton && input.dataset.apiMonitor2fa === 'true' && !buttonControllers.has(input)) {
        createFillButton(input);
      }
      return;
    }
    if (!is2FAInput(input)) return;
    input.dataset.scanAdded = 'true';
    const group = getDigitGroup(input);
    if (group.length > 1 && group[0] !== input) {
      input.dataset.apiMonitorIgnore = 'true';
      ignoredInputs.add(input);
      return;
    }
    input.dataset.apiMonitor2fa = 'true';
    attachInputListeners(input);
    if (showFillButton) createFillButton(input);
  });
  if (buttonControllers.size > 0) scheduleAlign();
}

function scheduleScan() {
  if (scanTimer) return;
  const delay = Math.max(0, 150 - (Date.now() - lastScanAt));
  scanTimer = setTimeout(() => {
    scanTimer = null;
    lastScanAt = Date.now();
    if (masterEnabled && isContextValid()) scanInputs();
  }, delay);
}

function startObserver() {
  if (!isContextValid() || observer || !document.body) return;
  observer = new MutationObserver(() => {
    if (!masterEnabled || !isContextValid()) return;
    scheduleScan();
  });
  observer.observe(document.body, { childList: true, subtree: true });
}

function stopObserver() {
  if (!observer) return;
  observer.disconnect();
  observer = null;
}

function closePicker() {
  if (!activePickerCleanup) return;
  const cleanup = activePickerCleanup;
  activePickerCleanup = null;
  cleanup();
}

function setNativeValue(el, value) {
  if (el.tagName !== 'INPUT') {
    el.textContent = value;
    return;
  }
  const descriptor = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(el), 'value')
    || Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
  if (descriptor && descriptor.set) descriptor.set.call(el, value);
  else el.value = value;
}

function dispatchInputEvents(el) {
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
}

function fillInputCode(input, code) {
  const cleanCode = String(code || '').replace(/\s+/g, '');
  if (!cleanCode) return;
  const group = getDigitGroup(input);
  if (group.length > 1) {
    const digits = cleanCode.split('');
    group.forEach((el, index) => {
      if (!digits[index]) return;
      setNativeValue(el, digits[index]);
      dispatchInputEvents(el);
    });
    return;
  }
  input.dataset.justFilled = 'true';
  setNativeValue(input, cleanCode);
  dispatchInputEvents(input);
}

function renderPickerList(container, accounts, input, onClose) {
  container.innerHTML = accounts.map((acc) => {
    const code = acc.currentCode || '';
    const hotp = acc._hotp || isHotpAccount(acc);
    const progress = hotp
      ? '<div class="api-monitor-2fa-hotp">HOTP</div>'
      : '<div class="api-monitor-2fa-progress-container"><div class="api-monitor-2fa-progress-bar"></div></div>';
    return `
      <div class="account-item" data-code="${escapeHTML(code)}" data-account-id="${escapeHTML(acc.id)}" role="button" tabindex="0">
        <div class="api-monitor-2fa-info">
          <div class="api-monitor-2fa-account">${escapeHTML(acc.account || '未命名')}</div>
          <div class="api-monitor-2fa-issuer">${escapeHTML(acc.issuer || '其他')}</div>
        </div>
        <div class="api-monitor-2fa-code-wrapper">
          <div class="api-monitor-2fa-code">${escapeHTML(formatCode(code))}</div>
          ${progress}
        </div>
      </div>`;
  }).join('');

  const rows = new Map();
  container.querySelectorAll('.account-item').forEach((item) => {
    const id = item.dataset.accountId;
    rows.set(id, {
      item,
      bar: item.querySelector('.api-monitor-2fa-progress-bar'),
    });
    const activate = () => {
      fillInputCode(input, item.dataset.code);
      onClose();
    };
    item.addEventListener('click', activate);
    item.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        activate();
      }
    });
  });
  return rows;
}

function renderPickerEmpty(container, text) {
  const emptyState = document.createElement('div');
  emptyState.className = 'empty';
  emptyState.textContent = text;
  container.replaceChildren(emptyState);
}

function renderPickerNoMatch(container, hostname, onShowAll) {
  container.replaceChildren();
  const emptyState = document.createElement('div');
  emptyState.className = 'empty';
  emptyState.textContent = hostname ? `未找到与 ${hostname} 匹配的账号` : '未找到匹配账号';
  const showAllButton = document.createElement('button');
  showAllButton.className = 'api-monitor-2fa-show-all';
  showAllButton.type = 'button';
  showAllButton.textContent = '显示全部账号';
  showAllButton.addEventListener('click', onShowAll);
  emptyState.appendChild(showAllButton);
  container.appendChild(emptyState);
}

function showCodePicker(input) {
  if (!isContextValid() || !masterEnabled) return;
  closePicker();

  const picker = document.createElement('div');
  picker.className = 'api-monitor-2fa-picker';
  picker.innerHTML = '<div class="api-monitor-2fa-list-container" id="api-2fa-list"><div class="loading">加载中...</div></div>';
  document.body.appendChild(picker);

  const rect = input.getBoundingClientRect();
  const pickerHeight = 280;
  const spaceBelow = window.innerHeight - rect.bottom;
  if (spaceBelow < pickerHeight && rect.top > spaceBelow) {
    picker.style.bottom = `${window.innerHeight - rect.top - window.scrollY + 8}px`;
    picker.style.top = 'auto';
    picker.classList.add('pop-up');
  } else {
    picker.style.top = `${rect.bottom + window.scrollY + 8}px`;
  }
  picker.style.left = `${Math.max(16, Math.min(rect.left + window.scrollX, window.innerWidth - 260))}px`;
  picker.style.width = `${Math.max(rect.width, 240)}px`;

  const listCont = picker.querySelector('#api-2fa-list');
  let closed = false;
  let progressTimer = null;
  let rows = new Map();
  let recordById = new Map();
  let lastResponse = null;
  let showAll = false;
  let refreshing = false;
  let lastRefreshAttemptAt = 0;

  const closeHandler = (event) => {
    if (!picker.contains(event.target) && event.target !== input) closePicker();
  };
  const keyHandler = (event) => {
    if (event.key === 'Escape') closePicker();
  };

  activePickerCleanup = () => {
    closed = true;
    if (progressTimer) {
      clearInterval(progressTimer);
      progressTimer = null;
    }
    document.removeEventListener('mousedown', closeHandler);
    document.removeEventListener('keydown', keyHandler);
    picker.remove();
  };
  setTimeout(() => {
    if (closed) return;
    document.addEventListener('mousedown', closeHandler);
    document.addEventListener('keydown', keyHandler);
  }, 10);

  function buildRecords(accounts) {
    const now = Date.now();
    const records = (Array.isArray(accounts) ? accounts : []).map((acc) => ({
      ...acc,
      _period: accountPeriod(acc),
      _hotp: isHotpAccount(acc),
      _deadline: accountDeadline(acc, now),
    }));
    recordById = new Map(records.map((acc) => [String(acc.id ?? ''), acc]));
    return records;
  }

  function stopTimer() {
    if (!progressTimer) return;
    clearInterval(progressTimer);
    progressTimer = null;
  }

  function tick() {
    if (closed) return;
    const now = Date.now();
    let expired = false;
    rows.forEach((row, id) => {
      const acc = recordById.get(id);
      if (!acc || acc._hotp || !row.bar) return;
      const remaining = remainingSeconds(acc._deadline, now);
      if (remaining <= 0) expired = true;
      row.bar.style.width = `${progressPercent(remaining, acc._period)}%`;
      row.bar.classList.toggle('low', remaining <= 5);
    });
    if (expired && !refreshing && now - lastRefreshAttemptAt > 3000) {
      refreshing = true;
      lastRefreshAttemptAt = now;
      loadAccounts(true);
    }
  }

  function startTimer() {
    if (closed) return;
    stopTimer();
    if (!rows.size) return;
    tick();
    if (Array.from(recordById.values()).some((acc) => !acc._hotp)) {
      progressTimer = setInterval(tick, 1000);
    }
  }

  function loadAccounts(silent) {
    if (!silent) {
      const loading = document.createElement('div');
      loading.className = 'loading';
      loading.textContent = '加载中...';
      listCont.replaceChildren(loading);
    }
    safeSendMessage({ type: 'GET_ACCOUNTS', frameHostname: window.location.hostname }, (response) => {
      if (closed) return;
      refreshing = false;
      if (!response || !response.success) {
        if (silent && lastResponse) return;
        const error = document.createElement('div');
        error.className = 'error';
        error.textContent = response?.error || '获取失败';
        listCont.replaceChildren(error);
        stopTimer();
        return;
      }
      const available = Array.isArray(response.data) ? response.data : [];
      const matched = Array.isArray(response.matched) ? response.matched : [];
      lastResponse = { data: available, matched, matchContext: response.matchContext };
      if (showAll) {
        const records = buildRecords(available);
        if (!records.length) {
          renderPickerEmpty(listCont, '暂无账号');
          stopTimer();
          return;
        }
        rows = renderPickerList(listCont, records, input, closePicker);
      } else if (!matched.length) {
        buildRecords([]);
        rows = new Map();
        if (!available.length) {
          renderPickerEmpty(listCont, '暂无账号');
          stopTimer();
          return;
        }
        renderPickerNoMatch(
          listCont,
          response.matchContext?.hostname || window.location.hostname,
          () => {
            showAll = true;
            const records = buildRecords(available);
            rows = renderPickerList(listCont, records, input, closePicker);
            startTimer();
          },
        );
      } else {
        const records = buildRecords(matched);
        rows = renderPickerList(listCont, records, input, closePicker);
      }
      startTimer();
    });
  }

  loadAccounts(false);
}

function removeAll() {
  closePicker();
  stopObserver();
  if (scanTimer) {
    clearTimeout(scanTimer);
    scanTimer = null;
  }
  for (const [input, controller] of inputControllers) {
    controller.abort();
    inputControllers.delete(input);
    delete input.dataset.scanAdded;
    delete input.dataset.apiMonitor2fa;
    delete input.dataset.apiMonitorIgnore;
    delete input.dataset.justFilled;
  }
  for (const input of ignoredInputs) {
    delete input.dataset.scanAdded;
    delete input.dataset.apiMonitorIgnore;
  }
  ignoredInputs.clear();
  removeButtons();
  document.querySelectorAll('.api-monitor-2fa-btn, .api-monitor-2fa-picker').forEach((el) => el.remove());
}

safeSendMessage({ type: 'GET_CONFIG' }, (config) => {
  if (!config) return;
  showFillButton = config.showFillButton !== false;
  masterEnabled = config.masterEnabled !== false;
  if (!isContextValid()) return;
  if (!masterEnabled) {
    removeAll();
    return;
  }
  startObserver();
  scanInputs();
});

if (isContextValid() && chrome.storage && chrome.storage.onChanged) {
  chrome.storage.onChanged.addListener((changes, areaName) => {
    if (areaName && areaName !== 'local') return;
    if (changes.masterEnabled) {
      masterEnabled = changes.masterEnabled.newValue !== false;
      if (!masterEnabled) removeAll();
      else {
        startObserver();
        scanInputs();
      }
    }
    if (changes.showFillButton) {
      showFillButton = changes.showFillButton.newValue !== false;
      if (masterEnabled) {
        if (showFillButton) scanInputs();
        else removeButtons();
      }
    }
  });
}
