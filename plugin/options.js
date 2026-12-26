const { validateServerUrl, httpErrorMessage } = globalThis.ApiMonitorPluginUtils;

const form = document.getElementById('settingsForm');
const serverUrlInput = document.getElementById('serverUrl');
const tokenInput = document.getElementById('token');
const showFillButtonInput = document.getElementById('showFillButton');
const messageEl = document.getElementById('message');
let messageTimer = null;

chrome.storage.local.get(['serverUrl', 'token', 'showFillButton'], (result) => {
  if (result.serverUrl) {
    serverUrlInput.value = result.serverUrl;
  }
  if (result.token) {
    tokenInput.value = result.token;
  }
  showFillButtonInput.checked = result.showFillButton !== false;
});

function showMessage(text, type) {
  if (messageTimer) clearTimeout(messageTimer);
  messageEl.textContent = text;
  messageEl.className = 'message ' + type;
  messageEl.style.display = 'block';

  messageTimer = setTimeout(() => {
    messageEl.style.display = 'none';
    messageTimer = null;
  }, 5000);
}

function saveSettings(serverUrl, token, showFillButton, onSaved) {
  chrome.storage.local.set({ serverUrl, token, showFillButton }, () => {
    if (chrome.runtime.lastError) {
      showMessage('保存设置失败: ' + chrome.runtime.lastError.message, 'error');
      return;
    }
    if (onSaved) onSaved();
  });
}

form.addEventListener('submit', async (e) => {
  e.preventDefault();

  const validation = validateServerUrl(serverUrlInput.value);
  if (!validation.ok) {
    showMessage(validation.error, 'error');
    return;
  }
  const serverUrl = validation.url;
  let token = tokenInput.value.trim();
  const showFillButton = showFillButtonInput.checked;

  if (!token.startsWith('akp_') && !token.startsWith('pair_')) {
    showMessage('请输入 pair_ 配对码或 akp_ 插件 API Key', 'error');
    return;
  }

  let pairingClaimed = false;
  try {
    if (token.startsWith('pair_')) {
      const pairingResponse = await fetch(`${serverUrl}/api/auth/plugin-pairings/claim`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code: token })
      });
      const pairingResult = await pairingResponse.json().catch(() => ({}));
      const issuedToken = pairingResult.data?.token || pairingResult.token || '';
      if (!pairingResponse.ok || !issuedToken.startsWith('akp_')) {
        showMessage(pairingResult.error || '配对码无效、已使用或已过期', 'error');
        return;
      }
      token = issuedToken;
      tokenInput.value = token;
      pairingClaimed = true;
    }
    const response = await fetch(`${serverUrl}/api/totp/accounts`, {
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${token}`
      }
    });
    const data = await response.json().catch(() => ({}));

    if (!response.ok) {
      if (pairingClaimed) {
        saveSettings(serverUrl, token, showFillButton, () => {
          showMessage('配对凭据已保存，但当前无法验证连接：' + httpErrorMessage(response.status), 'warning');
        });
        return;
      }
      showMessage(httpErrorMessage(response.status), 'error');
      return;
    }

    if (!data.success) {
      if (pairingClaimed) {
        saveSettings(serverUrl, token, showFillButton, () => {
          showMessage('配对凭据已保存，但验证失败：' + (data.error || '认证失败'), 'warning');
        });
        return;
      }
      showMessage(data.error || '认证失败，请先登录主程序并检查 API Key', 'error');
      return;
    }

    saveSettings(serverUrl, token, showFillButton, () => {
      showMessage('设置已保存', 'success');
      setTimeout(() => {
        window.close();
      }, 1000);
    });
  } catch (error) {
    if (pairingClaimed) {
      saveSettings(serverUrl, token, showFillButton, () => {
        showMessage('配对凭据已保存，但网络异常: ' + error.message, 'warning');
      });
      return;
    }
    showMessage('网络错误: ' + error.message, 'error');
  }
});
