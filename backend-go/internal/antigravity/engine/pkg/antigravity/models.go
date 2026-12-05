package antigravity

// Antigravity 模型目录与单模型额度。
//
// 运行时模型列表以 fetchAvailableModels 为准；这里的静态目录是上游不可达时的
// 兜底，同时为请求侧提供 per-model 的 maxOutputTokens 上限与 thinking 档位。
//
// 数据来源：CLIProxyAPI 的 internal/registry/models/models.json（antigravity 段）。
// 上游一旦调整模型清单，这里需要同步，否则会出现「目录里有、上游已下线」或者
// 「上游给了更大额度、我们按旧上限截断」两类问题。

import "strings"

// modelLimit 描述单模型的输出额度与 thinking 约束。
type modelLimit struct {
	// MaxCompletionTokens 是上游允许的 maxOutputTokens 上限。
	MaxCompletionTokens int
	// ThinkingMin / ThinkingMax 是该模型可用的 thinking budget 区间。
	// 0 表示该模型不提供 thinking 配置。
	ThinkingMin int
	ThinkingMax int
	// ThinkingLevels 非空表示该模型使用档位（low/medium/high）而非预算值。
	ThinkingLevels []string
	// SupportsWebSearch 表示模型原生支持 googleSearch 工具。
	SupportsWebSearch bool
}

// antigravityModelLimits 是模型 → 额度/能力表。
//
// 键为模型 ID 前缀匹配（按最长前缀命中），以便带后缀的变体
// （如 claude-opus-4-6-thinking-20260205）也能落到同一行。
var antigravityModelLimits = map[string]modelLimit{
	"claude-fable-5": {
		MaxCompletionTokens: 64000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-opus-5-5": {
		MaxCompletionTokens: 128000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-sonnet-5-5": {
		MaxCompletionTokens: 128000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-opus-4-8": {
		MaxCompletionTokens: 64000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-opus-4-7": {
		MaxCompletionTokens: 64000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-opus-4-6": {
		MaxCompletionTokens: 64000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-sonnet-4-6": {
		MaxCompletionTokens: 64000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-opus-4-5": {
		MaxCompletionTokens: 64000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-sonnet-4-5": {
		MaxCompletionTokens: 64000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"gemini-4-argon": {
		MaxCompletionTokens: 1048576,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"low", "medium", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-4-carbon": {
		MaxCompletionTokens: 262144,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"low", "medium", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-4-hydrogen": {
		MaxCompletionTokens: 262144,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"low", "medium", "high", "xhigh"},
		SupportsWebSearch:   true,
	},
	"gemini-4-neon": {
		MaxCompletionTokens: 262144,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"low", "medium", "high", "xhigh"},
		SupportsWebSearch:   true,
	},
	"gemini-3.8-flash": {
		MaxCompletionTokens: 65536,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"low", "medium", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-3.6-flash": {
		MaxCompletionTokens: 65536,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"minimal", "low", "medium", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-3.5-flash-lite": {
		MaxCompletionTokens: 65535,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"minimal", "low", "medium", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-3.1-flash-image": {
		MaxCompletionTokens: 65535,
		ThinkingMin:         128,
		ThinkingMax:         32768,
		ThinkingLevels:      []string{"minimal", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-3.1-flash-lite": {
		MaxCompletionTokens: 65535,
		ThinkingMin:         1,
		ThinkingMax:         65535,
		ThinkingLevels:      []string{"minimal", "low", "medium", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-3.1-pro": {
		MaxCompletionTokens: 65535,
		ThinkingMin:         128,
		ThinkingMax:         32768,
	},
	"gemini-3-pro": {
		MaxCompletionTokens: 65535,
		ThinkingMin:         128,
		ThinkingMax:         32768,
		SupportsWebSearch:   true,
	},
	"gemini-3-flash": {
		MaxCompletionTokens: 65536,
		ThinkingMin:         128,
		ThinkingMax:         32768,
		ThinkingLevels:      []string{"minimal", "low", "medium", "high"},
		SupportsWebSearch:   true,
	},
	"gemini-2.5-flash": {
		MaxCompletionTokens: 65535,
		ThinkingMin:         0,
		ThinkingMax:         Gemini25FlashThinkingBudgetLimit,
	},
	"gpt-oss-120b": {
		MaxCompletionTokens: 32768,
	},
}

// LookupModelLimit 按最长前缀匹配返回模型的额度约束。
func LookupModelLimit(modelID string) (modelLimit, bool) {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	if modelID == "" {
		return modelLimit{}, false
	}
	var (
		best  modelLimit
		bestN int
		found bool
	)
	for prefix, limit := range antigravityModelLimits {
		if !strings.HasPrefix(modelID, prefix) {
			continue
		}
		if len(prefix) > bestN {
			best, bestN, found = limit, len(prefix), true
		}
	}
	return best, found
}

// exposedModelPrefixes 允许对外暴露的模型命名空间（小写）。
//
// 上游 fetchAvailableModels 会返回大量内部实验代号（例如
// tab_jump_flash_lite_preview、chat_20706），直接透传会被当成正式模型暴露给
// 客户端，既容易误用也会随上游灰度随时消失。
//
// 这里不再维护「逐模型白名单」——那样上游每新增一个正式模型都得改代码
// （历史问题：上游已上 gemini-4-carbon/hydrogen/neon，白名单没跟上就被过滤掉）。
// 改为按公开命名空间放行：属于 gemini/claude/gpt-oss 家族的新模型自动出现，
// 再用一组内部代号规则挡掉实验/agent 变体。请求侧的额度与 thinking 约束仍由
// antigravityModelLimits 决定，与「是否暴露」解耦。
var exposedModelPrefixes = []string{"gemini-", "claude-", "gpt-oss-"}

// isInternalModelID 判断上游返回的模型 ID 是否属于内部/实验代号。
//
// 这些名字不是稳定的公开模型：tab_* 是补全模型，chat_<数字> 是编号实验模型，
// *-agent / *-agent-* 是 IDE/agent 专用变体。
func isInternalModelID(id string) bool {
	if strings.HasPrefix(id, "tab_") || strings.HasPrefix(id, "tab-") {
		return true
	}
	if strings.HasPrefix(id, "chat_") || strings.HasPrefix(id, "chat:") {
		return true
	}
	if strings.HasPrefix(id, "agent-") || strings.HasSuffix(id, "-agent") || strings.Contains(id, "-agent-") {
		return true
	}
	return false
}

// IsExposedModel 判断模型 ID 是否属于对外暴露的公开命名空间。
func IsExposedModel(modelID string) bool {
	id := strings.ToLower(strings.TrimSpace(modelID))
	if id == "" || isInternalModelID(id) {
		return false
	}
	for _, prefix := range exposedModelPrefixes {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

// FilterExposedModels 从上游返回的模型表中只保留对外暴露的条目。
//
// 返回的 map 是新 map，不修改入参。上游返回的公开命名空间新模型会自动保留；
// 内部实验代号会被丢弃。
func FilterExposedModels(models map[string]ModelInfo) map[string]ModelInfo {
	if len(models) == 0 {
		return models
	}
	filtered := make(map[string]ModelInfo, len(models))
	for id, info := range models {
		if !IsExposedModel(id) {
			continue
		}
		filtered[id] = info
	}
	return filtered
}

// thinkingLevelSuffixes 是「思考强度编码在模型名后缀」的档位，按从高到低排列。
//
// 上游会为同一模型的不同思考强度各发一个 ID（如 gemini-4-hydrogen-low/medium/high/xhigh），
// 直接列出会让模型列表非常杂乱。
var thinkingLevelSuffixes = []string{"-xhigh", "-high", "-medium", "-low"}

// splitThinkingLevel 把以思考档位后缀结尾的模型 ID 拆成 (base, suffix)。
// 不发以任何档位后缀结尾时 ok=false。
func splitThinkingLevel(id string) (base, suffix string, ok bool) {
	lower := strings.ToLower(strings.TrimSpace(id))
	for _, s := range thinkingLevelSuffixes {
		if strings.HasSuffix(lower, s) && len(lower) > len(s) {
			return lower[:len(lower)-len(s)], s, true
		}
	}
	return "", "", false
}

// ThinkingVariantLevels 返回「基础模型名 → 可选思考档位后缀（从高到低）」。
//
// 只收录有两个及以上档位变体的底座（单变体如 gpt-oss-120b-medium 不算）。
// 请求路由据此把基础名解析回具体上游变体。
func ThinkingVariantLevels(models map[string]ModelInfo) map[string][]string {
	grouped := map[string]map[string]bool{}
	for id := range models {
		base, suffix, ok := splitThinkingLevel(id)
		if !ok {
			continue
		}
		if grouped[base] == nil {
			grouped[base] = map[string]bool{}
		}
		grouped[base][suffix] = true
	}
	out := map[string][]string{}
	for base, set := range grouped {
		if len(set) < 2 {
			continue
		}
		// 按 thinkingLevelSuffixes 的高→低顺序输出（去掉前导 -，如 xhigh/high/...）。
		ordered := make([]string, 0, len(set))
		for _, s := range thinkingLevelSuffixes {
			if set[s] {
				ordered = append(ordered, strings.TrimPrefix(s, "-"))
			}
		}
		out[base] = ordered
	}
	return out
}

// defaultVariantSuffix 选择默认档位：优先 high，没有则用最高档（levels 已从高到低）。
func defaultVariantSuffix(levels []string) string {
	for _, l := range levels {
		if l == "high" {
			return "high"
		}
	}
	if len(levels) > 0 {
		return levels[0]
	}
	return "high"
}

// stripThinkingLevelLabel 去掉展示名末尾的档位括号（如 " (XHigh)"）。
func stripThinkingLevelLabel(name string) string {
	trimmed := strings.TrimSpace(name)
	lower := strings.ToLower(trimmed)
	for _, label := range []string{"(xhigh)", "(high)", "(medium)", "(low)"} {
		if strings.HasSuffix(lower, " "+label) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(label)-1])
		}
	}
	return trimmed
}

// CollapseThinkingVariants 把同一底座的多个思考强度变体折叠成一个「基础名」条目。
//
// 上游会为同一模型的不同思考强度各发一个 ID（gemini-4-hydrogen-low/medium/high/xhigh），
// 直接列出会让模型列表非常杂乱。这里按底座折叠成基础名（gemini-4-hydrogen），
// 展示名里的档位括号也一并去掉；具体档位留到请求时按 reasoning_effort / thinking.level
// 解析（见 ThinkingVariantLevels）。只有确实有多个档位变体的底座才折叠，单变体
// （如 gpt-oss-120b-medium）原样保留。被折叠的档位仍可按原 ID 直接调用。
func CollapseThinkingVariants(models map[string]ModelInfo) map[string]ModelInfo {
	if len(models) == 0 {
		return models
	}
	variants := ThinkingVariantLevels(models)
	collapsed := make(map[string]ModelInfo, len(models))
	handled := map[string]bool{}
	for id, info := range models {
		base, _, ok := splitThinkingLevel(id)
		levels, isVariant := variants[base]
		if !ok || !isVariant {
			collapsed[id] = info
			continue
		}
		if handled[base] {
			continue
		}
		handled[base] = true
		chosen := models[base+"-"+defaultVariantSuffix(levels)]
		chosen.DisplayName = stripThinkingLevelLabel(chosen.DisplayName)
		collapsed[base] = chosen
	}
	return collapsed
}

// staticDisplayNames 是静态目录里登记的「模型 ID → 展示名」（小写 id）。
var staticDisplayNames = func() map[string]string {
	names := make(map[string]string)
	add := func(list []modelDef) {
		for _, m := range list {
			if m.DisplayName != "" {
				names[strings.ToLower(m.ID)] = m.DisplayName
			}
		}
	}
	add(claudeModels)
	add(geminiModels)
	add(ossModels)
	return names
}()

// ModelThinkingMeta 是对外暴露的模型思考能力描述，便于其他 Agent 或客户端
// （如生成 opencode variants、配置推理档位）直接消费，不用再硬编码模型家族规则。
type ModelThinkingMeta struct {
	// Supported 表示该模型是否支持思考/推理。
	Supported bool `json:"supported"`
	// Mode 为 "levels"（离散档位）或 "budget"（token 预算）；不支持思考时为空。
	Mode string `json:"mode,omitempty"`
	// Efforts 是允许的思考强度档位（升序，如 ["low","medium","high","xhigh"]）。
	Efforts []string `json:"efforts,omitempty"`
	// DefaultEffort 是未指定档位时的默认档位（有档位时通常为 "high" 或 "medium"）。
	DefaultEffort string `json:"defaultEffort,omitempty"`
	// CanDisable 表示是否允许通过 reasoning_effort="none" / thinking.type="disabled" 关闭思考。
	CanDisable bool `json:"canDisable,omitempty"`
	// BudgetMin / BudgetMax 是 budget 模式下允许的 token 区间（0 表示未限制或非 budget 模式）。
	BudgetMin int `json:"budgetMin,omitempty"`
	BudgetMax int `json:"budgetMax,omitempty"`
}

// DescribeModelThinking 综合「折叠变体档位 + 静态额度/能力表 + 上游 ModelInfo」
// 给出某模型对外的思考元数据。variantLevels 来自 ThinkingVariantLevels（可为 nil）。
func DescribeModelThinking(modelID string, mi ModelInfo, variantLevels []string) *ModelThinkingMeta {
	// 1) 折叠底座：明确有多个档位变体（如 gemini-4-hydrogen → low/medium/high/xhigh）。
	if len(variantLevels) > 0 {
		// variantLevels 从高到低，对外升序展示更符合配置习惯。
		asc := make([]string, len(variantLevels))
		for i, l := range variantLevels {
			asc[len(variantLevels)-1-i] = l
		}
		def := defaultVariantSuffix(variantLevels)
		return &ModelThinkingMeta{
			Supported:     true,
			Mode:          "levels",
			Efforts:       asc,
			DefaultEffort: def,
			CanDisable:    false,
		}
	}

	limit, hasLimit := LookupModelLimit(modelID)
	// 2) 非折叠但支持 thinkingLevel 的模型（如 gemini-3-flash、gemini-3.5-flash-lite）。
	if hasLimit && len(limit.ThinkingLevels) > 0 {
		efforts := append([]string(nil), limit.ThinkingLevels...)
		return &ModelThinkingMeta{
			Supported:     true,
			Mode:          "levels",
			Efforts:       efforts,
			DefaultEffort: "medium",
			CanDisable:    true,
		}
	}

	// 3) budget 模式模型（如 claude-*-4-6、gemini-2.5-flash）。
	if hasLimit && limit.ThinkingMax > 0 {
		return &ModelThinkingMeta{
			Supported:     true,
			Mode:          "budget",
			Efforts:       []string{"low", "medium", "high"},
			DefaultEffort: "medium",
			CanDisable:    true,
			BudgetMin:     limit.ThinkingMin,
			BudgetMax:     limit.ThinkingMax,
		}
	}

	// 4) 未在静态表登记的新模型：若上游明确声明 supportsThinking=true，保守按 budget
	//    能力暴露（request_transformer 会接受 low/medium/high 与 none）。
	if mi.SupportsThinking != nil && *mi.SupportsThinking {
		return &ModelThinkingMeta{
			Supported:     true,
			Mode:          "budget",
			Efforts:       []string{"low", "medium", "high"},
			DefaultEffort: "medium",
			CanDisable:    true,
		}
	}

	return nil
}

// StaticDisplayName 返回静态目录登记的展示名，未登记返回空串。
//
// 上游 fetchAvailableModels 的 displayName 并不总是可信：实测会把存量
// gemini-2.5-flash 标成「Gemini 3.5 Flash Lite」，部分条目（如
// gemini-4-hydrogen-sonar）直接为空。对静态目录里已登记的公开模型，用它作为
// 权威展示名；未登记的新模型才回退到上游返回的 displayName。
func StaticDisplayName(modelID string) string {
	return staticDisplayNames[strings.ToLower(strings.TrimSpace(modelID))]
}

// MaxCompletionTokensFor 返回模型允许的最大输出 tokens。
// 未知模型回落到历史默认值，避免改变既有行为。
func MaxCompletionTokensFor(modelID string) int {
	if limit, ok := LookupModelLimit(modelID); ok && limit.MaxCompletionTokens > 0 {
		return limit.MaxCompletionTokens
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelID)), "claude-") {
		return maxOutputTokensClaude
	}
	return maxOutputTokensUpperBound
}

// clampThinkingBudget 按模型能力收紧 thinking budget。
//
// 返回 (budget, keep)：keep=false 表示该模型的 thinking 配置应整体移除
// （budget 低于模型最小值，上游会以 400 拒绝）。
func clampThinkingBudget(modelID string, budget int) (int, bool) {
	limit, ok := LookupModelLimit(modelID)
	if !ok {
		return budget, true
	}
	// 负数表示「动态预算」，由上游决定，不做区间裁剪。
	if budget < 0 {
		return budget, true
	}
	if limit.ThinkingMin > 0 && budget > 0 && budget < limit.ThinkingMin {
		return 0, false
	}
	if limit.ThinkingMax > 0 && budget > limit.ThinkingMax {
		budget = limit.ThinkingMax
	}
	return budget, true
}
