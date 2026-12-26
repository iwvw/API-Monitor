package config

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/iwvw/api-monitor/backend-go/internal/secure"
)

type Config struct {
	Version              string
	Environment          string
	Host                 string
	Port                 int
	LegacyBaseURL        string
	DistDir              string
	PublicDir            string
	DataDir              string
	DBName               string
	SecureCookies        bool
	AllowLocalShellTasks bool
	CORSAllowedOrigins   []string
	TrustedProxyCIDRs    []string
	AdminAIDefaultModel  string
	// GatewayBodyMaxBytes 是模型网关（模型网关转发入口）可接受的请求体上限；
	// 小内存主机上全量读入 body 会放大 3 倍内存，超限请求直接 413。
	// 环境变量 GATEWAY_BODY_MAX_MB（默认 16）配置。
	GatewayBodyMaxBytes int64
	// RequestDecompressMaxBytes 是「解压后」请求体的上限：客户端可用
	// Content-Encoding: gzip/br/zstd 压缩上传（大 prompt 常压 5~10 倍），
	// 解压后超过该值按 413 处理，用于防解压炸弹。
	// 环境变量 REQUEST_DECOMPRESS_MAX_MB（默认 32）配置。
	RequestDecompressMaxBytes int64
	// AgentFileRoots 是下发给 Agent 的额外文件白名单根目录（逗号分隔）。
	// 注入到安装脚本后，Agent 以 API_MONITOR_FILE_ROOTS 读取，仅这些目录
	// 可与默认沙箱一并被面板文件管理访问；为空时不注入，保持历史行为。
	// 环境变量 API_MONITOR_AGENT_FILE_ROOTS 配置。
	AgentFileRoots []string
	// AgentDownloadURL 是 Agent 二进制的默认下载源(如公开 release 的
	// .../releases/download/<tag>)。镜像不再内置 Agent 二进制,构建期通过
	// AGENT_DOWNLOAD_URL 注入;用户设置里的 agent_download_url 仍优先。
	// 为空时回退到「面板自身 /agent」(老镜像/本地离线场景)。
	AgentDownloadURL string
	// BitifulPresignURL 是 Bitiful 预签名服务地址，留空时使用
	// https://send.bitiful.com；自建 s3-presigned-api-server 时可覆盖。
	// 环境变量 API_MONITOR_BITIFUL_PRESIGN_URL 配置。
	BitifulPresignURL string
	// PublicCORS 控制「无需凭据的文档类接口」是否回显任意 Origin 的 CORS 头。
	// 打开后 /api/openapi.json、/api/system/openapi.json、/health 可被外部
	// AI 连接器 / Postman Web / 浏览器端工具直接读取；这些接口都不依赖会话
	// Cookie，回显 Origin 不构成 CSRF 风险。
	// 环境变量 API_MONITOR_PUBLIC_CORS（默认 true）配置。
	PublicCORS bool
}

func Load(version string) Config {
	root := repoRoot()
	environment := strings.ToLower(envString("APP_ENV", envString("NODE_ENV", "development")))
	return Config{
		Version:                   version,
		Environment:               environment,
		Host:                      envString("GO_HOST", "0.0.0.0"),
		Port:                      envInt("GO_PORT", envInt("PORT", 3000)),
		LegacyBaseURL:             strings.TrimRight(os.Getenv("NODE_LEGACY_URL"), "/"),
		DistDir:                   envPath(root, "DIST_DIR", filepath.Join(root, "dist")),
		PublicDir:                 envPath(root, "PUBLIC_DIR", filepath.Join(root, "public")),
		DataDir:                   envPath(root, "DATA_DIR", filepath.Join(root, "data")),
		DBName:                    envString("DB_NAME", "data.db"),
		SecureCookies:             envBool("SECURE_COOKIES", environment == "production"),
		AllowLocalShellTasks:      envBool("ALLOW_LOCAL_SHELL_TASKS", environment != "production"),
		CORSAllowedOrigins:        envList("CORS_ALLOWED_ORIGINS"),
		TrustedProxyCIDRs:         trustedProxyCIDRs(),
		AdminAIDefaultModel:       envString("ADMIN_AI_DEFAULT_MODEL", ""),
		GatewayBodyMaxBytes:       int64(envInt("GATEWAY_BODY_MAX_MB", 16)) * 1024 * 1024,
		RequestDecompressMaxBytes: int64(envInt("REQUEST_DECOMPRESS_MAX_MB", 32)) * 1024 * 1024,
		AgentFileRoots:            envList("API_MONITOR_AGENT_FILE_ROOTS"),
		PublicCORS:                envBool("API_MONITOR_PUBLIC_CORS", true),
		AgentDownloadURL:          envString("AGENT_DOWNLOAD_URL", ""),
		BitifulPresignURL:         envString("API_MONITOR_BITIFUL_PRESIGN_URL", ""),
	}
}

func (c Config) IsProduction() bool {
	return strings.EqualFold(strings.TrimSpace(c.Environment), "production")
}

func (c Config) ValidateSecurity() error {
	encryptionKey := strings.TrimSpace(os.Getenv("ENCRYPTION_KEY"))
	if encryptionKey == "" {
		if c.IsProduction() || secure.StrictEncryptionRequired() {
			return fmt.Errorf("ENCRYPTION_KEY is required; set it to a random string of at least 32 characters")
		}
		if !secure.AllowInsecureDefaultKey() {
			log.Printf("SECURITY WARNING: ENCRYPTION_KEY is not set; all sensitive fields are encrypted with the built-in default key. Set ENCRYPTION_KEY to a random string of at least 32 characters before production; set %s=1 to acknowledge this for local development only.", secure.InsecureDefaultKeyEnv)
		}
	}
	if c.IsProduction() {
		if len(encryptionKey) < 32 {
			return fmt.Errorf("production requires ENCRYPTION_KEY with at least 32 characters")
		}
		if len(strings.TrimSpace(os.Getenv("JWT_SECRET"))) < 32 {
			return fmt.Errorf("production requires JWT_SECRET with at least 32 characters")
		}
	}
	return nil
}

func (c Config) LocalShellTasksAllowed() bool {
	// Config literals used by tests and local embedders predate Environment.
	// Preserve their development behavior while loaded production config is explicit.
	if strings.TrimSpace(c.Environment) == "" {
		return true
	}
	return c.AllowLocalShellTasks
}

func (c Config) ListenAddress() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
}

func (c Config) DatabasePath() string {
	return filepath.Join(c.DataDir, c.DBName)
}

func repoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}

	for {
		// 检查项目根目录标记：package.json + backend-go/
		if exists(filepath.Join(wd, "package.json")) && exists(filepath.Join(wd, "backend-go")) {
			return wd
		}
		// 运行时镜像只保留 /app/api-monitor 和 /app/dist，没有源码树标记。
		if exists(filepath.Join(wd, "dist", "index.html")) {
			return wd
		}
		parent := filepath.Dir(wd)
		if parent == wd {
			return wd
		}
		wd = parent
	}
}

func envString(name, fallback string) string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	return value
}

func envPath(root, name, fallback string) string {
	value := envString(name, fallback)
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(root, value)
}

func envInt(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func envBool(name string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func envList(name string) []string {
	values := strings.Split(os.Getenv(name), ",")
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result = append(result, strings.TrimRight(value, "/"))
		}
	}
	return result
}

// defaultTrustedProxyCIDRs 是 TRUSTED_PROXY_CIDRS 未显式配置时的回退集合。
// 目标部署形态是「反向代理/容器网关 → Go 后端」，代理与后端总是经回环或
// 私有网段直连；若这里为空，requestClientIP 会退回到代理自身的地址，导致
// 所有真实客户端被视为同一来源（登录限流退化为全局单桶，任何人都能锁死
// 登录）。显式配置该变量会完全覆盖这些默认值；配置为 none 表示不信任任何
// 代理（仅适用于后端直接暴露、无前置代理的场景）。
var defaultTrustedProxyCIDRs = []string{
	"127.0.0.0/8",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"fc00::/7",
}

func trustedProxyCIDRs() []string {
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXY_CIDRS"))
	if raw == "" {
		return append([]string(nil), defaultTrustedProxyCIDRs...)
	}
	if strings.EqualFold(raw, "none") {
		return nil
	}
	return envList("TRUSTED_PROXY_CIDRS")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
