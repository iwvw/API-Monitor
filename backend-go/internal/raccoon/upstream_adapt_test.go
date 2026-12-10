package raccoon

// 本文件覆盖 2026-12 上游适配的三块：思考档位映射、客户端身份/会话头、
// 以及 200109 风控限制的识别（官方插件 0.1.26 口径）。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// newTestThinking 构造一个发布 1/2/3/4/5 五档、可关闭的思考配置。
func newTestThinking() *ThinkingConfig {
	return &ThinkingConfig{
		Supported:    true,
		CanDisable:   true,
		DefaultLevel: "level_3",
		Levels: []ThinkingLevel{
			{Value: "level_1", Label: "Minimal"},
			{Value: "level_2", Label: "Low"},
			{Value: "level_3", Label: "Medium"},
			{Value: "level_4", Label: "High"},
			{Value: "level_5", Label: "Max"},
		},
	}
}

// TestLevelForEffort 验证 OpenAI 档位到上游 level_N 的一一映射。
func TestLevelForEffort(t *testing.T) {
	cfg := newTestThinking()
	cases := map[string]string{
		"minimal": "level_1",
		"low":     "level_2",
		"medium":  "level_3",
		"high":    "level_4",
		"max":     "level_5",
		"xhigh":   "level_5",
		"3":       "level_3",
		"level_2": "level_2",
		"off":     "off",
	}
	for effort, want := range cases {
		if got := levelForEffort(effort, cfg); got != want {
			t.Errorf("levelForEffort(%q) = %q, want %q", effort, got, want)
		}
	}
}

// TestLevelForEffortSkipsLevels 验证缺档时向上取最近一档（qwen4 只有 1/3/5）。
func TestLevelForEffortSkipsLevels(t *testing.T) {
	cfg := &ThinkingConfig{
		Supported: true,
		Levels: []ThinkingLevel{
			{Value: "level_1"}, {Value: "level_3"}, {Value: "level_5"},
		},
	}
	cases := map[string]string{
		"minimal": "level_1",
		"low":     "level_3",
		"medium":  "level_3",
		"high":    "level_5",
		"max":     "level_5",
		// 不允许关闭时 off 不映射。
		"off": "",
	}
	for effort, want := range cases {
		if got := levelForEffort(effort, cfg); got != want {
			t.Errorf("levelForEffort(%q) = %q, want %q", effort, got, want)
		}
	}
}

// TestApplyThinkingLevel 验证请求体改写：档位落成私有字段、reasoning_effort 必删。
func TestApplyThinkingLevel(t *testing.T) {
	cfg := newTestThinking()

	fields := map[string]interface{}{"model": "sn-glm-5-3", "reasoning_effort": "high"}
	if !applyThinkingLevel(fields, cfg) {
		t.Fatal("want changed")
	}
	if fields["raccoon_thinking_level"] != "level_4" {
		t.Errorf("level = %v, want level_4", fields["raccoon_thinking_level"])
	}
	if _, exists := fields["reasoning_effort"]; exists {
		t.Error("reasoning_effort 必须被删除（上游收到会少思考）")
	}

	// 无 reasoning_effort 时不写 level，但仍不携带该字段。
	plain := map[string]interface{}{"model": "sn-glm-5-3"}
	if applyThinkingLevel(plain, cfg) {
		t.Error("没有 reasoning_effort 时不应改动请求体")
	}
	if _, exists := plain["raccoon_thinking_level"]; exists {
		t.Error("不该凭空写 level")
	}

	// 未知模型（cfg=nil）不动请求体。
	unknown := map[string]interface{}{"reasoning_effort": "high"}
	if applyThinkingLevel(unknown, nil) {
		t.Error("cfg=nil 时不应改动请求体")
	}
	if unknown["reasoning_effort"] != "high" {
		t.Error("cfg=nil 时应原样保留")
	}
}

// TestThinkingMetaOf 验证对外思考元数据（/v1/models 的 thinking 字段）。
func TestThinkingMetaOf(t *testing.T) {
	meta := thinkingMetaOf(newTestThinking())
	if meta == nil {
		t.Fatal("want meta")
	}
	if meta["supported"] != true || meta["mode"] != "levels" {
		t.Errorf("meta = %+v", meta)
	}
	efforts, _ := meta["efforts"].([]string)
	if got := strings.Join(efforts, ","); got != "minimal,low,medium,high,max" {
		t.Errorf("efforts = %q", got)
	}
	if meta["canDisable"] != true {
		t.Error("canDisable 应透出")
	}
	if thinkingMetaOf(nil) != nil {
		t.Error("nil 配置应返回 nil")
	}
}

// TestParseThinkingConfig 验证 params.raccoon_thinking 解析（含 level 字段兜底）。
func TestParseThinkingConfig(t *testing.T) {
	var entry struct {
		Params *struct {
			ContextWindow   *float64          `json:"context_window"`
			MaxTokens       *float64          `json:"max_tokens"`
			RaccoonThinking *upstreamThinking `json:"raccoon_thinking"`
		} `json:"params"`
	}
	raw := `{"params":{"raccoon_thinking":{"supported":true,"can_disable":true,
		"default_level":"level_3","display_levels":[
		{"value":"level_1","label":"Minimal"},{"level":"level_5","label":"Max"}]}}}`
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	cfg := parseThinkingConfig(entry.Params.RaccoonThinking)
	if cfg == nil || !cfg.Supported || !cfg.CanDisable {
		t.Fatalf("cfg = %+v", cfg)
	}
	if len(cfg.Levels) != 2 || cfg.Levels[1].Value != "level_5" {
		t.Errorf("levels = %+v", cfg.Levels)
	}
	// 不支持的模型返回 nil。
	if got := parseThinkingConfig(&upstreamThinking{Supported: false}); got != nil {
		t.Errorf("unsupported 应返回 nil, got %+v", got)
	}
}

// TestClientIdentityHeaders 验证伪装官方客户端的请求头齐全。
func TestClientIdentityHeaders(t *testing.T) {
	h := clientIdentityHeaders()
	want := map[string]string{
		"User-Agent":                  "AsyncOpenAI/Python " + openaiPythonVersion,
		"X-Stainless-Lang":            "python",
		"X-Stainless-Runtime":         "CPython",
		"x-client-name":               clientPackage,
		"x-client-version":            "v" + clientAppVersion,
		"x-client-channel":            "official",
		"x-stainless-read-timeout":    readTimeoutSeconds,
		"X-Stainless-Runtime-Version": cpythonVersion,
	}
	for k, v := range want {
		if h[k] != v {
			t.Errorf("%s = %q, want %q", k, h[k], v)
		}
	}
	if !strings.HasPrefix(h["x-client-platform"], "desktop-") {
		t.Errorf("x-client-platform = %q", h["x-client-platform"])
	}
}

// TestApplyRelayHeaders 验证会话/轮次头：优先入站头，否则按账号+首条文本派生。
func TestApplyRelayHeaders(t *testing.T) {
	fields := map[string]json.RawMessage{
		"messages": json.RawMessage(`[{"role":"user","content":"你好"},{"role":"assistant","content":"hi"},{"role":"user","content":"继续"}]`),
	}

	req, _ := http.NewRequest(http.MethodPost, "https://xiaohuanxiong.com/api/web/llm/v2/chat/completions", nil)
	applyRelayHeaders(req, http.Header{}, fields, "user-1", "tok")
	if req.Header.Get("X-RACCOON-Call-Kind") != "session_turn" {
		t.Errorf("Call-Kind = %q", req.Header.Get("X-RACCOON-Call-Kind"))
	}
	session := req.Header.Get("X-RACCOON-Session-ID")
	if session == "" {
		t.Fatal("want derived session id")
	}
	if got := req.Header.Get("X-RACCOON-Turn-ID"); got != session+"-turn-2" {
		t.Errorf("Turn-ID = %q, want %q", got, session+"-turn-2")
	}
	if req.Header.Get("Authorization") != "Bearer tok" {
		t.Errorf("Authorization = %q", req.Header.Get("Authorization"))
	}

	// 同一账号 + 同一首条文本 → 会话稳定；不同账号 → 不同会话。
	req2, _ := http.NewRequest(http.MethodPost, "https://x", nil)
	applyRelayHeaders(req2, http.Header{}, fields, "user-1", "tok")
	if req2.Header.Get("X-RACCOON-Session-ID") != session {
		t.Error("同一会话应派生出相同 session id")
	}
	req3, _ := http.NewRequest(http.MethodPost, "https://x", nil)
	applyRelayHeaders(req3, http.Header{}, fields, "user-2", "tok")
	if req3.Header.Get("X-RACCOON-Session-ID") == session {
		t.Error("不同账号应派生出不同 session id")
	}

	// 入站会话头优先。
	inbound := http.Header{}
	inbound.Set("X-Session-ID", "host-session-abc")
	req4, _ := http.NewRequest(http.MethodPost, "https://x", nil)
	applyRelayHeaders(req4, inbound, fields, "user-1", "tok")
	if got := req4.Header.Get("X-RACCOON-Session-ID"); got != "host-session-abc" {
		t.Errorf("Session-ID = %q, want host-session-abc", got)
	}
}

// TestIsRestrictedPayload 验证 200109 风控识别（顶层 code / error.code / 文案）。
func TestIsRestrictedPayload(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"code":200109,"message":"检测到异常调用或非官方客户端访问"}`, true},
		{`{"error":{"code":200109,"message":"restricted"}}`, true},
		{`{"message":"limit [200109]"}`, true},
		{`{"code":200003,"message":"authorization_verify_error"}`, false},
		{`{"code":0}`, false},
		{``, false},
	}
	for _, c := range cases {
		if got, _ := isRestrictedPayload([]byte(c.body)); got != c.want {
			t.Errorf("isRestrictedPayload(%q) = %v, want %v", c.body, got, c.want)
		}
	}
}

// TestClaimStateOf 验证 daily_point_claim 状态解析。
func TestClaimStateOf(t *testing.T) {
	cases := map[string]string{
		`{"daily_point_claim":{"enabled":true,"status":"claimable"}}`:  "claimable",
		`{"daily_point_claim":{"enabled":true,"status":"claimed"}}`:    "claimed",
		`{"daily_point_claim":{"enabled":false,"status":"claimable"}}`: "",
		`{"daily_point_claim":{"status":"unknown"}}`:                   "",
		`{}`: "",
	}
	for body, want := range cases {
		if got := claimStateOf(json.RawMessage(body)); got != want {
			t.Errorf("claimStateOf(%s) = %q, want %q", body, got, want)
		}
	}
}
