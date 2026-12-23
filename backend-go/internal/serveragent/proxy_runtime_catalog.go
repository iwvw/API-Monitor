package serveragent

// Managed proxy runtime releases are deliberately pinned. Updating them is a
// reviewed application release, never a runtime lookup of GitHub's `latest`.
type proxyRuntimeRelease struct {
	Runtime     string
	Version     string
	AMD64URL    string
	AMD64SHA256 string
	ARM64URL    string
	ARM64SHA256 string
	AssetFormat string
}

var managedProxyRuntimeCatalog = map[string]proxyRuntimeRelease{
	"sing-box": {
		// Version 是「上游版本 + 本仓库构建序号」。am4 = 用 Go 1.27.5 重新构建
		// 同一份审计过的 sing-box 1.13.14 源码（修复 GO-2026-7052 的 net/http2
		// 工具链漏洞）。构建序号写进 Version，各主机才会把旧构建判定为需要升级。
		Runtime: "sing-box", Version: "1.13.14-am4",
		AMD64URL: "https://github.com/iwvw/API-Monitor/releases/download/managed-runtime-v1.13.14-am4/sing-box-1.13.14-linux-amd64", AMD64SHA256: "df7d1d9fa79f488fd57457b5d022a84a9666f32155018b3d023accc6c14cf75a",
		ARM64URL: "https://github.com/iwvw/API-Monitor/releases/download/managed-runtime-v1.13.14-am4/sing-box-1.13.14-linux-arm64", ARM64SHA256: "759a7f4393922b05c921c05c5c59abe8ac469be53b74b88ad4f15ad7339804aa",
		AssetFormat: "binary",
	},
}

func managedProxyRuntime(runtime string) (proxyRuntimeRelease, bool) {
	// The internal data plane is intentionally uniform. sing-box supports both
	// VLESS REALITY/XTLS Vision and Hysteria2, avoiding two independent core
	// installation and security-update paths.
	if runtime == "xray" || runtime == "singbox" {
		runtime = "sing-box"
	}
	release, ok := managedProxyRuntimeCatalog[runtime]
	return release, ok
}
