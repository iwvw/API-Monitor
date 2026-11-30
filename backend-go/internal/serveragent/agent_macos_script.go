package serveragent

import (
	"database/sql"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/response"
)

// macOS 上 Agent 以 launchd LaunchDaemon 托管。label 与 plist 路径必须与
// agent-rust 里的 MACOS_LAUNCHD_LABEL / MACOS_LAUNCHD_PLIST 保持一致,否则
// 面板安装、Agent 自更新与自卸载会各写各的服务定义。
const (
	macosLaunchdLabel = "com.apimonitor.agent"
	macosLaunchdPlist = "/Library/LaunchDaemons/com.apimonitor.agent.plist"
)

// getMacOSAgentInstallScript 生成 macOS 安装脚本(launchd 托管)。
func (s *Service) getMacOSAgentInstallScript(w http.ResponseWriter, r *http.Request, db *sql.DB, accountID string, agentKey string) {
	var name, host string
	var port int
	err := db.QueryRowContext(r.Context(), "SELECT name, host, port FROM server_accounts WHERE id = ?", accountID).Scan(&name, &host, &port)
	if err == sql.ErrNoRows {
		response.Error(w, http.StatusNotFound, "Account not found")
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	storedKey, err := s.getOrGenerateAgentKeyForServer(r.Context(), db, accountID)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "Failed to get agent key: "+err.Error())
		return
	}
	if agentKey != storedKey {
		response.Error(w, http.StatusUnauthorized, "Invalid agent key")
		return
	}

	proto, serverURL := s.resolveInstallOrigin(r.Context(), db, r, "")
	serverBaseURL := fmt.Sprintf("%s://%s", proto, serverURL)
	agentDownloadBaseURL := s.resolveAgentDownloadBaseURL(r.Context(), db, serverBaseURL)
	installScriptURL := fmt.Sprintf("%s/api/server/agent/install/macos/%s/%s?protocol=%s&base_url=%s", serverBaseURL, accountID, agentKey, proto, url.QueryEscape(serverBaseURL))

	script := fmt.Sprintf(`#!/bin/bash
# API Monitor Agent install script (macOS / launchd)
# Host: %s (%s:%d)
# Generated at: %s

set -e

INSTALL_DIR="/opt/api-monitor-agent"
SERVER_URL="%s://%s"
AGENT_DOWNLOAD_BASE_URL="%s"
SERVER_ID="%s"
AGENT_KEY="%s"
TARGET_HOST_NAME="%s"
LAUNCHD_LABEL="%s"
PLIST_PATH="%s"
INSTALL_SCRIPT_URL="%s"

echo "Installing API Monitor Agent..."
echo "Target host: $TARGET_HOST_NAME"
echo "Server: $SERVER_URL"

if [ "$(uname -s)" != "Darwin" ]; then
    echo "Error: this installer is for macOS only"
    exit 1
fi

if [ "$(id -u)" -eq 0 ]; then
    SUDO=""
else
    if ! command -v sudo >/dev/null 2>&1; then
        echo "Error: this installer must run as root or on a system with sudo installed"
        exit 1
    fi
    SUDO="sudo"
fi

# 如果 Agent 服务已经加载,从 Agent 终端里重装会杀掉当前连接。先把自己
# 重新拉起为独立进程再继续,和 Linux 安装脚本的 systemd-run 分支意图一致。
if [ "${API_MONITOR_AGENT_INSTALL_DETACHED:-0}" != "1" ]; then
    if $SUDO launchctl print "system/$LAUNCHD_LABEL" >/dev/null 2>&1 || $SUDO launchctl list 2>/dev/null | grep -q "$LAUNCHD_LABEL"; then
        echo "Detected running Agent service. Scheduling detached installer..."
        nohup /bin/sh -c "export API_MONITOR_AGENT_INSTALL_DETACHED=1; curl -fsSL '$INSTALL_SCRIPT_URL' | bash" >/tmp/api-monitor-agent-install.log 2>&1 &
        echo "Detached installer scheduled. Installation will continue in the background."
        echo "Install log: /tmp/api-monitor-agent-install.log"
        # 本脚本常经 curl ... | bash 调用;立即关闭 stdin 会让 curl 报 error 23
        # (write body failed),所以先把管道读空再退出。
        cat >/dev/null || true
        exit 0
    fi
fi

ARCH=$()
case "$(uname -m)" in
    x86_64)
        AGENT_ARCH="amd64"
        ;;
    aarch64|arm64)
        AGENT_ARCH="arm64"
        ;;
    *)
        echo "Error: unsupported architecture $(uname -m)"
        exit 1
        ;;
esac

for REQUIRED_COMMAND in curl shasum; do
    command -v "$REQUIRED_COMMAND" >/dev/null 2>&1 || { echo "Error: $REQUIRED_COMMAND is required"; exit 1; }
done

AGENT_URL="$AGENT_DOWNLOAD_BASE_URL/agent-darwin-$AGENT_ARCH"
CHECKSUM_URL="$AGENT_URL.sha256"
echo "Downloading Agent..."
TMP_AGENT="$(mktemp /tmp/api-monitor-agent.XXXXXX)"
TMP_CHECKSUM="$(mktemp /tmp/api-monitor-agent-checksum.XXXXXX)"
trap 'rm -f "$TMP_AGENT" "$TMP_CHECKSUM"' EXIT
$SUDO curl -fsSL -o "$TMP_AGENT" "$AGENT_URL" || {
    echo "Error: failed to download Agent binary"
    echo "URL: $AGENT_URL"
    exit 1
}

if $SUDO curl -fsSL -o "$TMP_CHECKSUM" "$CHECKSUM_URL"; then
    EXPECTED_SHA256="$(awk '{print $1}' "$TMP_CHECKSUM")"
    ACTUAL_SHA256="$(shasum -a 256 "$TMP_AGENT" | awk '{print $1}')"
    [ "$EXPECTED_SHA256" = "$ACTUAL_SHA256" ] || {
        echo "Error: Agent checksum verification failed"
        exit 1
    }
else
    echo "Error: signed release checksum is unavailable"
    exit 1
fi

$SUDO chmod +x "$TMP_AGENT"

$SUDO "$TMP_AGENT" --version || {
    echo "Error: Agent binary failed to run"
    exit 1
}

$SUDO mkdir -p "$INSTALL_DIR"

PREVIOUS_AGENT="$INSTALL_DIR/api-monitor-agent.previous"
if [ -f "$INSTALL_DIR/api-monitor-agent" ]; then
    $SUDO cp -f "$INSTALL_DIR/api-monitor-agent" "$PREVIOUS_AGENT"
fi

echo "Removing old launchd service..."
$SUDO launchctl bootout "system/$LAUNCHD_LABEL" >/dev/null 2>&1 || true
$SUDO launchctl unload "$PLIST_PATH" >/dev/null 2>&1 || true
$SUDO rm -f "$PLIST_PATH"
$SUDO pkill -f "$INSTALL_DIR/api-monitor-agent" 2>/dev/null || true
sleep 1

$SUDO rm -f "$INSTALL_DIR/api-monitor-agent"
$SUDO install -m 0755 "$TMP_AGENT" "$INSTALL_DIR/api-monitor-agent"

echo "Creating launchd service..."
$SUDO tee "$PLIST_PATH" > /dev/null <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$LAUNCHD_LABEL</string>
	<key>ProgramArguments</key>
	<array>
		<string>$INSTALL_DIR/api-monitor-agent</string>
		<string>-s</string>
		<string>$SERVER_URL</string>
		<string>--id</string>
		<string>$SERVER_ID</string>
		<string>-k</string>
		<string>$AGENT_KEY</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>WorkingDirectory</key>
	<string>$INSTALL_DIR</string>
	<key>StandardOutPath</key>
	<string>/var/log/api-monitor-agent.log</string>
	<key>StandardErrorPath</key>
	<string>/var/log/api-monitor-agent.log</string>
%s</dict>
</plist>
PLIST
$SUDO chmod 644 "$PLIST_PATH"

# bootstrap/bootout 是 10.11+ 的接口;旧系统回退到 load -w。
$SUDO launchctl bootstrap "system" "$PLIST_PATH" >/dev/null 2>&1 || $SUDO launchctl load -w "$PLIST_PATH" || {
    echo "Error: failed to load launchd service"
    exit 1
}
$SUDO launchctl kickstart -k "system/$LAUNCHD_LABEL" >/dev/null 2>&1 || true
sleep 1

if ! $SUDO launchctl print "system/$LAUNCHD_LABEL" >/dev/null 2>&1 && ! $SUDO launchctl list | grep -q "$LAUNCHD_LABEL"; then
    echo "Error: api-monitor-agent failed to start"
    $SUDO launchctl print "system/$LAUNCHD_LABEL" 2>&1 || true
    tail -n 50 /var/log/api-monitor-agent.log 2>/dev/null || true
    if [ -f "$PREVIOUS_AGENT" ]; then
        echo "Rolling back Agent binary..."
        $SUDO install -m 0755 "$PREVIOUS_AGENT" "$INSTALL_DIR/api-monitor-agent"
        $SUDO launchctl bootstrap "system" "$PLIST_PATH" >/dev/null 2>&1 || $SUDO launchctl load -w "$PLIST_PATH" || true
    fi
    exit 1
fi

echo ""
echo "======================================"
echo "Agent installation completed."
echo "======================================"
echo ""
echo "Install dir: $INSTALL_DIR"
echo "Server ID: $SERVER_ID"
echo "LaunchDaemon: $PLIST_PATH"
echo ""
echo "Useful commands:"
echo "  Status:  sudo launchctl print system/$LAUNCHD_LABEL"
echo "  Restart: sudo launchctl kickstart -k system/$LAUNCHD_LABEL"
echo "  Stop:    sudo launchctl bootout system/$LAUNCHD_LABEL"
echo "  Logs:    tail -f /var/log/api-monitor-agent.log"
echo ""
`,
		name, host, port,
		time.Now().Format("2006-01-02 15:04:05"),
		proto, serverURL,
		agentDownloadBaseURL,
		accountID,
		agentKey,
		name,
		macosLaunchdLabel,
		macosLaunchdPlist,
		installScriptURL,
		s.macosFileRootsPlistEntry(),
	)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=install-agent-%s.sh", accountID))
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(script))
}

// macosFileRootsPlistEntry 生成 launchd plist 的 EnvironmentVariables 片段。
// 与 Linux systemd unit 的 Environment= 行对应;无配置时返回空串。
func (s *Service) macosFileRootsPlistEntry() string {
	value := s.agentFileRootsEnvValue(false)
	if value == "" {
		return ""
	}
	return "\t<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>API_MONITOR_FILE_ROOTS</key>\n\t\t<string>" +
		html.EscapeString(value) +
		"</string>\n\t</dict>\n"
}