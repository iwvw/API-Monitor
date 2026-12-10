package raccoon

// 本文件实现「客户端身份」与「会话/轮次头」：让中继出去的上游请求看起来来自
// 官方桌面客户端，而不是第三方反代。
//
// ── 为什么必须伪装客户端身份（2026-12 官方插件 0.1.26 实测）──
// 小浣熊风控用业务码 200109（HTTP 429）拒掉「非官方客户端访问」的请求，判定依据
// 就是请求头是哪家客户端发的。旧实现带的 `User-Agent: api-monitor/raccoon-plugin`
// 恰好落在这个判定里，账号会被临时限制数小时。0.1.26 的做法是照抄官方桌面端
// （1.3.0）内置 agent（box-agent 1.0.7 / openai-python 2.8.0）的整套请求头：
//
//	User-Agent: AsyncOpenAI/Python 2.8.0
//	X-Stainless-Lang / Package-Version / OS / Arch / Runtime / Runtime-Version / Async
//	x-stainless-retry-count / x-stainless-read-timeout
//	x-client-name: @raccoon/office-desktop
//	x-client-platform: desktop-<os>-<arch>
//	x-client-version: v1.3.0
//	x-client-channel: official
//
// ── 会话/轮次头 ─────────────────────────────────────────────
// 桌面端每次对话都会带：
//
//	X-RACCOON-Call-Kind: session_turn
//	X-RACCOON-Session-ID: <会话标识>
//	X-RACCOON-Turn-ID:    <会话标识>-turn-<第几条 user 消息>
//
// 会话标识优先取上游调用方透传进来的会话头（网关不一定转发），拿不到时按
// 「账号 + 首条 user 文本」做稳定哈希，保证同一会话多轮落到同一个 ID。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
)

const (
	// clientAppVersion 是官方桌面端版本（风控按客户端版本判定，需跟随官方）。
	clientAppVersion = "1.3.0"
	// clientPackage 是官方桌面端的包名。
	clientPackage = "@raccoon/office-desktop"
	// openaiPythonVersion 是官方桌面端内置 agent 使用的 openai-python 版本。
	openaiPythonVersion = "2.8.0"
	// cpythonVersion 是官方桌面端内置 agent 的 Python 运行时版本。
	cpythonVersion = "3.12.13"
	// readTimeoutSeconds 是官方桌面端 LLM 请求的读超时（box_agent.config）。
	readTimeoutSeconds = "1200.0"
	// officialClientChannel 是官方发行渠道标识。
	officialClientChannel = "official"
)

// inboundSessionHeaders 是上游调用方可能用来传会话标识的请求头（按优先级）。
var inboundSessionHeaders = []string{
	"X-Raccoon-Session-ID",
	"X-Opencode-Session-ID",
	"X-OpenCode-Session-ID",
	"X-Session-ID",
	"Session-Id",
	"X-Conversation-ID",
}

// clientPlatform 把运行时平台映射成官方客户端的 x-client-platform 取值。
func clientPlatform() string {
	os := "unknown"
	switch runtime.GOOS {
	case "darwin":
		os = "macos"
	case "windows":
		os = "windows"
	case "linux":
		os = "linux"
	}
	arch := "unknown"
	switch runtime.GOARCH {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	case "386":
		arch = "x86"
	case "arm":
		arch = "arm"
	}
	return "desktop-" + os + "-" + arch
}

// stainlessOS / stainlessArch 是 openai-python 的平台命名。
func stainlessOS() string {
	switch runtime.GOOS {
	case "darwin":
		return "MacOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	}
	return "Other:" + runtime.GOOS
}

func stainlessArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "x32"
	case "arm":
		return "arm"
	}
	return "other:" + runtime.GOARCH
}

// clientIdentityHeaders 返回官方桌面端对话请求的整套客户端身份头。
func clientIdentityHeaders() map[string]string {
	return map[string]string{
		"Accept":                      "application/json",
		"User-Agent":                  "AsyncOpenAI/Python " + openaiPythonVersion,
		"X-Stainless-Lang":            "python",
		"X-Stainless-Package-Version": openaiPythonVersion,
		"X-Stainless-OS":              stainlessOS(),
		"X-Stainless-Arch":            stainlessArch(),
		"X-Stainless-Runtime":         "CPython",
		"X-Stainless-Runtime-Version": cpythonVersion,
		"X-Stainless-Async":           "async:asyncio",
		"x-stainless-retry-count":     "0",
		"x-stainless-read-timeout":    readTimeoutSeconds,
		"x-client-name":               clientPackage,
		"x-client-platform":           clientPlatform(),
		"x-client-version":            "v" + clientAppVersion,
		"x-client-channel":            officialClientChannel,
	}
}

// sessionFromHeaders 从入站请求头里取会话标识。
func sessionFromHeaders(h http.Header) string {
	for _, name := range inboundSessionHeaders {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			return truncate(v, 128)
		}
	}
	return ""
}

// chatSeed 从请求体里提取「首条 user 文本」与「user 消息条数」，供会话/轮次
// 标识派生。只解析 messages，不改动原始请求体（避免大整数精度损失）。
func chatSeed(fields map[string]json.RawMessage) (string, int) {
	raw, ok := fields["messages"]
	if !ok {
		return "", 0
	}
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &messages); err != nil {
		return "", 0
	}
	seed := ""
	users := 0
	for _, msg := range messages {
		if msg.Role != "user" {
			continue
		}
		users++
		if seed == "" {
			seed = strings.TrimSpace(textOfContent(msg.Content))
		}
	}
	return seed, users
}

// textOfContent 把 OpenAI 的 content（字符串或 parts 数组）拼成纯文本。
func textOfContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// uuidish 用 sha256 生成稳定的 UUIDv4 形态标识（官方客户端用的就是 UUID 形态）。
func uuidish(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// sessionFor 决定本次请求的会话标识：优先透传入站头，否则按账号 + 首条 user 文本派生。
func sessionFor(h http.Header, seed, accountID string) string {
	if s := sessionFromHeaders(h); s != "" {
		return s
	}
	if accountID == "" || seed == "" {
		return ""
	}
	return uuidish("xiaohuanxiong-session|" + accountID + "\x00" + seed)
}

// turnOf 用会话标识与 user 消息条数生成轮次 ID。
func turnOf(session string, users int) string {
	if session == "" || users <= 0 {
		return ""
	}
	return session + "-turn-" + strconv.Itoa(users)
}

// applyRelayHeaders 把客户端身份头与（可选）会话/轮次头写进上游请求。
func applyRelayHeaders(req *http.Request, inbound http.Header, fields map[string]json.RawMessage, accountID, token string) {
	for k, v := range clientIdentityHeaders() {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	seed, users := chatSeed(fields)
	session := sessionFor(inbound, seed, accountID)
	req.Header.Set("X-RACCOON-Call-Kind", "session_turn")
	if session != "" {
		req.Header.Set("X-RACCOON-Session-ID", session)
		if turn := turnOf(session, users); turn != "" {
			req.Header.Set("X-RACCOON-Turn-ID", turn)
		}
	}
}
