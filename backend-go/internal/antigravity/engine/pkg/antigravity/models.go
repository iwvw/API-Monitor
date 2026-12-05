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
	"claude-opus-5-5-high": {
		MaxCompletionTokens: 128000,
		ThinkingMin:         1024,
		ThinkingMax:         64000,
	},
	"claude-sonnet-5-5-high": {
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

// thinkingLevelRank 返回档位高低排名（越小越高），未识别返回最大。
func thinkingLevelRank(suffix string) int {
	for i, s := range thinkingLevelSuffixes {
		if s == suffix {
			return i
		}
	}
	return len(thinkingLevelSuffixes)
}

// CollapseThinkingVariants 把同一底座的多个思考强度变体折叠成一个条目。
//
// 规则：只有当某个底座确实存在多个档位变体时才折叠（只保留档位最高的那个），
// 否则保持原名。例如 gemini-4-hydrogen-{low,medium,high,xhigh} 折叠为
// gemini-4-hydrogen-xhigh；而 gpt-oss-120b-medium 虽以 -medium 结尾但没有兄弟
// 变体，原样保留。被隐藏的档位仍可按原 ID 直接调用（中继不做白名单拦截），
// 只是不再出现在模型列表里，避免列表被「每个强度一个模型」刷屏。
func CollapseThinkingVariants(models map[string]ModelInfo) map[string]ModelInfo {
	if len(models) == 0 {
		return models
	}
	// base -> 该底座最长的档位后缀排名（越小越高），用 rank 选代表。
	bestRankByBase := map[string]int{}
	multiByBase := map[string]int{}
	for id := range models {
		base, suffix, ok := splitThinkingLevel(id)
		if !ok {
			continue
		}
		multiByBase[base]++
		rank := thinkingLevelRank(suffix)
		if cur, seen := bestRankByBase[base]; !seen || rank < cur {
			bestRankByBase[base] = rank
		}
	}

	collapsed := make(map[string]ModelInfo, len(models))
	for id, info := range models {
		base, suffix, ok := splitThinkingLevel(id)
		// 单变体（或非档位后缀）原样保留。
		if !ok || multiByBase[base] < 2 {
			collapsed[id] = info
			continue
		}
		// 多变体：只保留档位最高的变体。
		if thinkingLevelRank(suffix) == bestRankByBase[base] {
			collapsed[id] = info
		}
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
