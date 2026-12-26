const {
  escapeHTML,
  formatCode,
  isHotpAccount,
  accountPeriod,
  accountDeadline,
  remainingSeconds,
  progressPercent,
} = globalThis.ApiMonitorPluginUtils;

window.addEventListener('DOMContentLoaded', () => {
    const mainEl = document.getElementById('main');
    const accountCountEl = document.getElementById('accountCount');
    const toastEl = document.getElementById('toast');
    const searchInput = document.getElementById('searchInput');
    const toggleMaster = document.getElementById('toggleMaster');
    const btnToggleFill = document.getElementById('btnToggleFill');
    const btnSettings = document.getElementById('btnSettings');

    let refreshInterval = null;
    let allAccounts = [];
    let accountById = new Map();
    let rows = new Map();
    let renderedSignature = '';
    let refreshing = false;
    let lastRefreshAttemptAt = 0;
    let state = {
        showFillButton: true,
        masterEnabled: true
    };

    function showToast(message) {
        if (!toastEl) return;
        toastEl.textContent = message || '已复制';
        toastEl.classList.add('show');
        setTimeout(() => toastEl.classList.remove('show'), 2000);
    }

    async function copyToClipboard(text) {
        try { await navigator.clipboard.writeText(text); return true; } catch {
            const input = document.createElement('input'); input.value = text;
            document.body.appendChild(input); input.select();
            const success = document.execCommand('copy'); document.body.removeChild(input);
            return success;
        }
    }

    function filteredAccounts() {
        const term = (searchInput?.value || '').trim().toLowerCase();
        const filtered = allAccounts.filter((acc) =>
            !term
            || (acc.issuer || '').toLowerCase().includes(term)
            || (acc.account || '').toLowerCase().includes(term)
        );
        return { term, filtered };
    }

    function accountSignature(term, accounts) {
        return `${term}|${accounts.map((acc) =>
            `${acc.id}|${acc.issuer || ''}|${acc.account || ''}|${acc.otp_type || ''}`
        ).join(',')}`;
    }

    function updateProgressBars() {
        const now = Date.now();
        const expired = allAccounts.some((acc) =>
            !acc._hotp && remainingSeconds(acc._deadline, now) <= 0
        );
        rows.forEach((row, id) => {
            const acc = accountById.get(id);
            if (!acc || acc._hotp || !row.bar) return;
            const remaining = remainingSeconds(acc._deadline, now);
            row.bar.style.width = `${progressPercent(remaining, acc._period)}%`;
            row.bar.classList.toggle('low', remaining <= 5);
        });
        if (expired && !refreshing && now - lastRefreshAttemptAt > 3000) {
            refreshing = true;
            lastRefreshAttemptAt = now;
            loadAccounts(false, true);
        }
    }

    function renderAccounts() {
        const { term, filtered } = filteredAccounts();
        renderedSignature = accountSignature(term, filtered);
        if (accountCountEl) accountCountEl.textContent = `(${filtered.length})`;
        rows = new Map();
        if (filtered.length === 0) {
            mainEl.innerHTML = `<div class="state-panel">${term ? '未找到结果' : '暂无账号'}</div>`;
            return;
        }

        const groups = {};
        filtered.forEach((acc) => {
            const issuer = acc.issuer || '其他';
            if (!groups[issuer]) groups[issuer] = [];
            groups[issuer].push(acc);
        });

        const sortedIssuers = Object.keys(groups).sort((a, b) =>
            groups[b].length - groups[a].length || a.localeCompare(b)
        );

        let html = '';
        sortedIssuers.forEach((issuer) => {
            html += `<div class="group-header">${escapeHTML(issuer)}</div>`;
            html += groups[issuer].map((acc) => {
                const progress = acc._hotp
                    ? '<div class="hotp-tag">HOTP</div>'
                    : '<div class="account-progress"><div class="progress-bar"></div></div>';
                return `
                <div class="account-item" data-code="${escapeHTML(acc.currentCode || '')}" data-account-id="${escapeHTML(acc.id)}" role="button" tabindex="0">
                    <div class="account-info">
                        <span class="issuer">${escapeHTML(acc.account || '未命名')}</span>
                        <span class="account-name">${escapeHTML(acc.issuer || '其他')}</span>
                    </div>
                    <div class="code-container">
                        <div class="code">${escapeHTML(formatCode(acc.currentCode))}</div>
                        ${progress}
                    </div>
                </div>`;
            }).join('');
        });
        mainEl.innerHTML = html;

        mainEl.querySelectorAll('.account-item').forEach((item) => {
            const id = item.dataset.accountId;
            rows.set(id, {
                item,
                codeEl: item.querySelector('.code'),
                bar: item.querySelector('.progress-bar'),
            });
            const activate = async () => {
                if (item.dataset.code && await copyToClipboard(item.dataset.code)) {
                    showToast();
                    setTimeout(() => window.close(), 800);
                }
            };
            item.onclick = activate;
            item.addEventListener('keydown', (event) => {
                if (event.key === 'Enter' || event.key === ' ') {
                    event.preventDefault();
                    activate();
                }
            });
        });
        updateProgressBars();
    }

    function updateRenderedAccounts() {
        rows.forEach((row, id) => {
            const acc = accountById.get(id);
            if (!acc) return;
            row.item.dataset.code = acc.currentCode || '';
            if (row.codeEl) row.codeEl.textContent = formatCode(acc.currentCode);
        });
    }

    function setAccounts(accounts) {
        const now = Date.now();
        allAccounts = (Array.isArray(accounts) ? accounts : []).map((acc) => ({
            ...acc,
            _period: accountPeriod(acc),
            _hotp: isHotpAccount(acc),
            _deadline: accountDeadline(acc, now),
        }));
        accountById = new Map(allAccounts.map((acc) => [String(acc.id ?? ''), acc]));
        const { term, filtered } = filteredAccounts();
        const signature = accountSignature(term, filtered);
        if (signature === renderedSignature && rows.size > 0) {
            updateRenderedAccounts();
            updateProgressBars();
            return;
        }
        renderAccounts();
    }

    function loadAccounts(showLoading = true, silent = false) {
        if (!mainEl) return;
        if (showLoading) mainEl.innerHTML = '<div class="state-panel">同步中...</div>';
        chrome.runtime.sendMessage({ type: 'GET_ACCOUNTS' }, (response) => {
            if (chrome.runtime.lastError || !response || !response.success) {
                refreshing = false;
                if (silent && allAccounts.length > 0) return;
                mainEl.replaceChildren(Object.assign(document.createElement('div'), {
                    className: 'state-panel error',
                    textContent: response?.error || '连接失败'
                }));
                return;
            }
            refreshing = false;
            setAccounts(response.data || []);
            if (!refreshInterval) {
                refreshInterval = setInterval(updateProgressBars, 1000);
            }
        });
    }

    function updateFillBtnUI() {
        if (!btnToggleFill) return;
        btnToggleFill.style.opacity = state.showFillButton ? '1' : '0.3';
        btnToggleFill.style.color = state.showFillButton ? 'var(--accent-color)' : 'var(--text-sub)';
    }

    chrome.storage.local.get(['masterEnabled', 'showFillButton'], (res) => {
        state.masterEnabled = res.masterEnabled !== false;
        state.showFillButton = res.showFillButton !== false;

        if (toggleMaster) toggleMaster.checked = state.masterEnabled;
        updateFillBtnUI();
        loadAccounts();
    });

    if (toggleMaster) {
        toggleMaster.onchange = () => {
            state.masterEnabled = toggleMaster.checked;
            chrome.storage.local.set({ masterEnabled: state.masterEnabled });
            showToast(state.masterEnabled ? '已开启全局识别' : '识别已全局禁用');
        };
    }

    if (btnToggleFill) {
        btnToggleFill.onclick = () => {
            state.showFillButton = !state.showFillButton;
            chrome.storage.local.set({ showFillButton: state.showFillButton });
            updateFillBtnUI();
            showToast(state.showFillButton ? '图标已启用' : '图标已隐藏');
        };
    }

    if (searchInput) {
        searchInput.oninput = () => renderAccounts();
    }

    if (btnSettings) {
        btnSettings.onclick = () => chrome.runtime.openOptionsPage();
    }
});
