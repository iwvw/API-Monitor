export function normalizeAgentInstallOs(osType = 'linux') {
  const value = String(osType || '').trim().toLowerCase();
  if (value === 'win' || value === 'windows' || value === 'powershell') {
    return 'win';
  }
  if (value === 'macos' || value === 'mac' || value === 'osx' || value === 'darwin') {
    return 'macos';
  }
  return 'linux';
}

export function isWindowsAgentInstallOs(osType = 'linux') {
  return normalizeAgentInstallOs(osType) === 'win';
}

export function buildAgentInstallEndpoint({
  baseUrl = '',
  serverId = '',
  agentKey = '',
  protocol = 'https',
  osType = 'linux',
} = {}) {
  const normalizedBaseUrl = String(baseUrl || '').trim().replace(/\/+$/, '');
  if (!normalizedBaseUrl || !serverId || !agentKey) return '';

  const normalizedProtocol = encodeURIComponent(protocol || 'https');
  const normalizedOs = normalizeAgentInstallOs(osType);

  return `${normalizedBaseUrl}/api/server/agent/install/${normalizedOs}/${serverId}/${agentKey}?protocol=${normalizedProtocol}`;
}

export function buildAgentInstallCommand(options = {}) {
  const installUrl = buildAgentInstallEndpoint(options);
  if (!installUrl) return '';

  if (isWindowsAgentInstallOs(options.osType)) {
    return `powershell -c "irm ${installUrl} | iex"`;
  }

  return `curl -fsSL ${installUrl} | bash`;
}

export function getAgentInstallExecutionHint(osType = 'linux') {
  if (isWindowsAgentInstallOs(osType)) {
    return '请在 Windows PowerShell 中执行(勿用 CMD/bash/zsh)。';
  }

  if (normalizeAgentInstallOs(osType) === 'macos') {
    return '请在 macOS「终端」中执行(勿用 PowerShell;首次安装需要 sudo 权限)。';
  }

  return '请在 Linux 终端中执行(勿用 PowerShell)。';
}
