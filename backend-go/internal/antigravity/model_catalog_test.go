package antigravity

import (
	"encoding/json"
	"strings"
	"testing"

	engineag "github.com/iwvw/api-monitor/backend-go/internal/antigravity/engine/pkg/antigravity"
)

// TestQuotaBucketZeroIsSerialized 钉住「真 0%」与「字段缺失」的区别。
//
// RemainingFraction 之前是 float64 + omitempty：上游把窗口用到 0 时返回的
// 就是数字 0，omitempty 会把 0 当空值整个删掉，前端于是拿到 undefined 显示
// 「—」，看起来像没数据而不是已耗尽。
func TestQuotaBucketZeroIsSerialized(t *testing.T) {
	zero := 0.0
	raw, err := json.Marshal(engineag.UserQuotaBucket{DisplayName: "Weekly", RemainingFraction: &zero})
	if err != nil {
		t.Fatalf("marshal 失败: %v", err)
	}
	if !strings.Contains(string(raw), `"remainingFraction":0`) {
		t.Fatalf("已耗尽的 bucket 必须序列化出 0, got %s", raw)
	}

	// 字段缺失时不应凭空造出 0。
	rawMissing, err := json.Marshal(engineag.UserQuotaBucket{DisplayName: "Weekly"})
	if err != nil {
		t.Fatalf("marshal 失败: %v", err)
	}
	if strings.Contains(string(rawMissing), "remainingFraction") {
		t.Fatalf("缺失的 fraction 不应出现在 JSON 里, got %s", rawMissing)
	}
}

// TestQuotaWeightOfKeepsExhaustedBucket 确认「已耗尽」不会被当成「无数据」跳过。
func TestQuotaWeightOfKeepsExhaustedBucket(t *testing.T) {
	zero := 0.0
	view := &QuotaView{Groups: []engineag.UserQuotaGroup{{
		Buckets: []engineag.UserQuotaBucket{{RemainingFraction: &zero}},
	}}}
	// 只剩一个 0% 窗口时，权重必须是 0 而不是「无数据」。
	if got := quotaWeightOf(view); got != 0 {
		t.Fatalf("quotaWeightOf = %v, want 0", got)
	}

	// 混入缺失字段的 bucket 时，应按已有数据算最小比例，不被 nil 拉低成 0。
	half := 0.5
	mixed := &QuotaView{Groups: []engineag.UserQuotaGroup{{
		Buckets: []engineag.UserQuotaBucket{
			{RemainingFraction: nil},
			{RemainingFraction: &half},
		},
	}}}
	if got := quotaWeightOf(mixed); got != 0.5 {
		t.Fatalf("quotaWeightOf(mixed) = %v, want 0.5（nil 不应被当成 0）", got)
	}
}

// TestFilterExposedModelsDropsInternalCodenames 覆盖模型目录的命名空间过滤。
//
// 上游 fetchAvailableModels 会把内部实验代号一起返回（例如
// tab_jump_flash_lite_preview、chat_20706）；同时上游会不断新增正式模型
// （例如 gemini-4-carbon/hydrogen/neon），这些必须自动保留，不能依赖硬编码清单。
func TestFilterExposedModelsDropsInternalCodenames(t *testing.T) {
	upstream := map[string]engineag.ModelInfo{
		"claude-sonnet-4-6":                 {DisplayName: "Claude Sonnet 4.6"},
		"gemini-4-argon-high":               {DisplayName: "Gemini 4 Argon"},
		"gpt-oss-120b-medium":               {DisplayName: "GPT-OSS 120B"},
		"gemini-4-carbon-high":              {DisplayName: "Gemini 4 Carbon"},
		"gemini-4-hydrogen-xhigh":           {DisplayName: "Gemini 4 Hydrogen"},
		"gemini-4-neon-xhigh":               {DisplayName: "Gemini 4 Neon"},
		"tab_jump_flash_lite_preview":       {DisplayName: "internal"},
		"tab_flash_lite_preview":            {DisplayName: "internal"},
		"chat_20706":                        {DisplayName: "internal"},
		"gemini-3-flash-agent":              {DisplayName: "internal"},
		"gemini-pro-agent":                  {DisplayName: "internal"},
		"gemini-2.5-flash-thinking":         {DisplayName: "Claude/Gemini thinking"},
		"some-undocumented-experimental-id": {DisplayName: "internal"},
	}

	got := engineag.FilterExposedModels(upstream)

	keep := []string{
		"claude-sonnet-4-6", "gemini-4-argon-high", "gpt-oss-120b-medium",
		"gemini-4-carbon-high", "gemini-4-hydrogen-xhigh", "gemini-4-neon-xhigh",
		"gemini-2.5-flash-thinking",
	}
	for _, id := range keep {
		if _, ok := got[id]; !ok {
			t.Errorf("公开命名空间模型 %q 不应被过滤掉", id)
		}
	}
	drop := []string{
		"tab_jump_flash_lite_preview", "tab_flash_lite_preview", "chat_20706",
		"gemini-3-flash-agent", "gemini-pro-agent", "some-undocumented-experimental-id",
	}
	for _, id := range drop {
		if _, ok := got[id]; ok {
			t.Errorf("内部实验代号 %q 不应对外暴露", id)
		}
	}

	// 不得修改入参（调用方还可能在别处用它）。
	if len(upstream) != 13 {
		t.Errorf("FilterExposedModels 不应修改入参, got %d entries", len(upstream))
	}
}

// TestFilterExposedModelsEmpty 空输入原样返回，不 panic。
func TestFilterExposedModelsEmpty(t *testing.T) {
	if got := engineag.FilterExposedModels(nil); got != nil {
		t.Fatalf("nil 输入应返回 nil, got %v", got)
	}
	if got := engineag.FilterExposedModels(map[string]engineag.ModelInfo{}); len(got) != 0 {
		t.Fatalf("空 map 应返回空 map, got %v", got)
	}
}

// TestIsExposedModelCaseInsensitive 上游模型 ID 大小写不一定稳定。
func TestIsExposedModelCaseInsensitive(t *testing.T) {
	if !engineag.IsExposedModel("Claude-Sonnet-4-6") {
		t.Error("大小写不同的公开模型应被识别")
	}
	if !engineag.IsExposedModel("gemini-4-neon-xhigh") {
		t.Error("上游新增的公开模型应被识别（无需改代码）")
	}
	if engineag.IsExposedModel("tab_jump_flash_lite_preview") {
		t.Error("内部代号不应暴露")
	}
	if engineag.IsExposedModel("gemini-3-flash-agent") {
		t.Error("agent 内部变体不应暴露")
	}
	if engineag.IsExposedModel("") {
		t.Error("空 ID 不应暴露")
	}
}

// TestCollapseThinkingVariants 覆盖「同一底座的思考档位变体折叠成基础名」。
//
// 上游对同一模型的不同思考强度各发一个 ID，直接列出会让模型列表非常杂乱；
// 折叠后每个底座只保留一个「基础名」条目，具体档位留到请求时解析。
func TestCollapseThinkingVariants(t *testing.T) {
	upstream := map[string]engineag.ModelInfo{
		"gemini-4-hydrogen-low":          {DisplayName: "Gemini 4 Hydrogen (Low)"},
		"gemini-4-hydrogen-medium":       {DisplayName: "Gemini 4 Hydrogen (Medium)"},
		"gemini-4-hydrogen-high":         {DisplayName: "Gemini 4 Hydrogen (High)"},
		"gemini-4-hydrogen-xhigh":        {DisplayName: "Gemini 4 Hydrogen (XHigh)"},
		"gemini-4-carbon-low":            {},
		"gemini-4-carbon-medium":         {},
		"gemini-4-carbon-high":           {},
		"gemini-4-hydrogen-tiered-high":  {},
		"gemini-4-hydrogen-tiered-xhigh": {},
		"gpt-oss-120b-medium":            {},
		"gemini-4-hydrogen-sonar":        {},
		"gemini-3-flash":                 {},
	}

	got := engineag.CollapseThinkingVariants(upstream)

	keep := []string{
		"gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-hydrogen-tiered",
		"gpt-oss-120b-medium", "gemini-4-hydrogen-sonar", "gemini-3-flash",
	}
	for _, id := range keep {
		if _, ok := got[id]; !ok {
			t.Errorf("折叠后应保留基础名 %q", id)
		}
	}
	for _, id := range []string{
		"gemini-4-hydrogen-low", "gemini-4-hydrogen-medium", "gemini-4-hydrogen-high", "gemini-4-hydrogen-xhigh",
		"gemini-4-carbon-low", "gemini-4-carbon-medium", "gemini-4-carbon-high",
		"gemini-4-hydrogen-tiered-high", "gemini-4-hydrogen-tiered-xhigh",
	} {
		if _, ok := got[id]; ok {
			t.Errorf("档位变体 %q 不应单独出现", id)
		}
	}
	if dn := got["gemini-4-hydrogen"].DisplayName; dn != "Gemini 4 Hydrogen" {
		t.Errorf("折叠后展示名 = %q, want Gemini 4 Hydrogen（去掉档位括号）", dn)
	}
	// 不得修改入参。
	if len(upstream) != 12 {
		t.Errorf("CollapseThinkingVariants 不应修改入参, got %d entries", len(upstream))
	}
}

// TestThinkingVariantLevels 覆盖「基础名 → 可用档位（从高到低）」。
func TestThinkingVariantLevels(t *testing.T) {
	upstream := map[string]engineag.ModelInfo{
		"gemini-4-hydrogen-low":    {},
		"gemini-4-hydrogen-medium": {},
		"gemini-4-hydrogen-high":   {},
		"gemini-4-hydrogen-xhigh":  {},
		"gemini-4-carbon-low":      {},
		"gemini-4-carbon-medium":   {},
		"gemini-4-carbon-high":     {},
		"gpt-oss-120b-medium":      {},
	}
	levels := engineag.ThinkingVariantLevels(upstream)
	got := levels["gemini-4-hydrogen"]
	want := []string{"xhigh", "high", "medium", "low"}
	if len(got) != len(want) {
		t.Fatalf("hydrogen levels = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("hydrogen levels = %v, want %v", got, want)
		}
	}
	if _, ok := levels["gpt-oss-120b"]; ok {
		t.Error("单变体不应出现在档位表里")
	}
}

// TestResolveThinkingVariant 覆盖「基础名 + 档位 → 具体上游变体」。
func TestResolveThinkingVariant(t *testing.T) {
	s := &Service{}
	s.setModelVariants(map[string][]string{
		"gemini-4-hydrogen": {"xhigh", "high", "medium", "low"},
		"gemini-4-carbon":   {"high", "medium", "low"},
	})
	cases := []struct{ base, level, want string }{
		{"gemini-4-hydrogen", "low", "gemini-4-hydrogen-low"},
		{"gemini-4-hydrogen", "xhigh", "gemini-4-hydrogen-xhigh"},
		{"gemini-4-hydrogen", "", "gemini-4-hydrogen-high"}, // 默认 high
		{"gemini-4-hydrogen", "minimal", "gemini-4-hydrogen-low"},
		{"gemini-4-carbon", "xhigh", "gemini-4-carbon-high"}, // 无 xhigh，回落 high
		{"gemini-3-flash", "high", ""},                       // 非折叠底座
	}
	for _, c := range cases {
		if got := s.resolveThinkingVariant(c.base, c.level); got != c.want {
			t.Errorf("resolveThinkingVariant(%q,%q) = %q, want %q", c.base, c.level, got, c.want)
		}
	}
}

// TestStaticDisplayName 确认静态目录能给出可信展示名（上游 displayName 对存量模型不可靠）。
func TestStaticDisplayName(t *testing.T) {
	cases := map[string]string{
		"gemini-2.5-flash":        "Gemini 2.5 Flash",
		"Gemini-2.5-Flash":        "Gemini 2.5 Flash", // 大小写不敏感
		"gemini-3.8-flash-tiered": "Gemini 3.8 Flash (Tiered)",
		"claude-opus-5-5-high":    "Claude Opus 5.5 (High)",
		"gemini-4-hydrogen-sonar": "", // 未登记，交给上游
	}
	for id, want := range cases {
		if got := engineag.StaticDisplayName(id); got != want {
			t.Errorf("StaticDisplayName(%q) = %q, want %q", id, got, want)
		}
	}
}

// TestDescribeModelThinking 覆盖对外思考元数据的推导：
// 折叠变体底座 / 静态 thinkingLevel 模型 / budget 模型 / 上游布尔回退。
func TestDescribeModelThinking(t *testing.T) {
	// 折叠底座：来自 ThinkingVariantLevels（从高到低）。
	got := engineag.DescribeModelThinking("gemini-4-hydrogen", engineag.ModelInfo{}, []string{"xhigh", "high", "medium", "low"})
	if got == nil || got.Mode != "levels" || got.DefaultEffort != "high" {
		t.Fatalf("hydrogen meta = %+v", got)
	}
	if strings.Join(got.Efforts, ",") != "low,medium,high,xhigh" {
		t.Errorf("hydrogen efforts = %v, want 升序 low..xhigh", got.Efforts)
	}

	// 静态 thinkingLevel 模型。
	if g := engineag.DescribeModelThinking("gemini-3-flash", engineag.ModelInfo{}, nil); g == nil || g.Mode != "levels" || !g.CanDisable {
		t.Errorf("gemini-3-flash meta = %+v", g)
	}

	// budget 模型（Claude）。
	if g := engineag.DescribeModelThinking("claude-sonnet-4-6", engineag.ModelInfo{}, nil); g == nil || g.Mode != "budget" || !g.CanDisable || g.BudgetMax == 0 {
		t.Errorf("claude meta = %+v", g)
	}

	// 未登记但上游声明 supportsThinking=true → 保守按 budget 能力暴露。
	yes := true
	if g := engineag.DescribeModelThinking("gemini-9-unknown", engineag.ModelInfo{SupportsThinking: &yes}, nil); g == nil || !g.Supported {
		t.Errorf("unknown supportsThinking meta = %+v", g)
	}

	// 无任何思考能力 → nil。
	if g := engineag.DescribeModelThinking("gemini-9-unknown", engineag.ModelInfo{}, nil); g != nil {
		t.Errorf("no thinking should be nil, got %+v", g)
	}
}
