package raccoon

// 本文件实现「思考档位」：把 OpenAI 标准 reasoning_effort 映射到小浣熊私有字段
// raccoon_thinking_level（level_1..level_5），并从模型目录的 params.raccoon_thinking
// 读取每个模型实际发布的档位集合。
//
// ── 上游事实（2026-12 官方插件 @magpie-community/opencode-raccoon-auth 0.1.26）──
//   - 上游不认 reasoning_effort；它读的是私有字段 raccoon_thinking_level。
//   - 目录条目 params.raccoon_thinking 形如：
//     {"supported":true,"can_disable":true,"default_level":"level_3",
//      "display_levels":[{"value":"level_1","label":"Minimal"}, ...]}
//   - 各模型发布的档位不一样（有的只有 1/3/5），缺档时**向上取最近一档**，
//     超过上限取最高档。向上取的原因与 qoder 一致：按低档请求被静默降级成
//     「不思考」会明显损失质量。
//   - reasoning_effort 绝不能透传给上游：上游把它当另一个开关读，收到之后
//     思考反而变少（实测 sn-deepseek-v4-1-flash-1017：带档位 452 tokens，
//     不带 409）。所以已知档位时无论映射成什么，都要删掉该字段。

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// effortLevel 是 OpenAI 档位名对应的 level 序号（上游默认展示的 5 档）。
var effortLevel = map[string]int{
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"max":     5,
	"xhigh":   5,
}

// ThinkingLevel 是一个可选档位（value 是上游取值如 level_3，label 是展示名）。
type ThinkingLevel struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// ThinkingConfig 是某模型发布的思考档位（目录 params.raccoon_thinking 归一而成）。
type ThinkingConfig struct {
	Supported    bool            `json:"supported"`
	CanDisable   bool            `json:"canDisable,omitempty"`
	DefaultLevel string          `json:"defaultLevel,omitempty"`
	Levels       []ThinkingLevel `json:"levels,omitempty"`
}

// parseThinkingConfig 把目录里的 params.raccoon_thinking 归一为 ThinkingConfig；
// 不支持思考时返回 nil。
func parseThinkingConfig(raw *upstreamThinking) *ThinkingConfig {
	if raw == nil {
		return nil
	}
	cfg := &ThinkingConfig{
		Supported:    raw.Supported,
		CanDisable:   raw.CanDisable,
		DefaultLevel: strings.TrimSpace(raw.DefaultLevel),
	}
	for _, l := range raw.DisplayLevels {
		value := strings.TrimSpace(firstNonEmpty(l.Value, l.Level))
		if value == "" {
			continue
		}
		cfg.Levels = append(cfg.Levels, ThinkingLevel{Value: value, Label: strings.TrimSpace(l.Label)})
	}
	if !cfg.Supported && len(cfg.Levels) == 0 {
		return nil
	}
	return cfg
}

// levelNumber 取 level_N 里的 N；非该形态返回 0（排序时排在最前）。
func levelNumber(value string) int {
	v := strings.ToLower(strings.TrimSpace(value))
	v = strings.TrimPrefix(v, "level")
	v = strings.TrimLeft(v, "_-")
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

// sortedLevels 返回按 level 序号升序排列的档位副本。
func sortedLevels(levels []ThinkingLevel) []ThinkingLevel {
	out := append([]ThinkingLevel(nil), levels...)
	sort.SliceStable(out, func(i, j int) bool {
		return levelNumber(out[i].Value) < levelNumber(out[j].Value)
	})
	return out
}

// levelForEffort 把档位名映射到该模型发布的某个档位；无档位或映射不出时返回 ""。
//
// 返回 "off" 表示关闭思考（仅当上游允许关闭）。缺档时向上取最近一档，超过
// 上限取最高档。
func levelForEffort(effort string, cfg *ThinkingConfig) string {
	name := strings.ToLower(strings.TrimSpace(effort))
	if name == "" || cfg == nil {
		return ""
	}
	levels := sortedLevels(cfg.Levels)
	if len(levels) == 0 {
		return ""
	}
	if name == "off" || name == "none" || name == "disabled" {
		if cfg.CanDisable {
			return "off"
		}
		return ""
	}
	// 调用方可能直接给 level_3 / 3 / Medium 这类取值。
	for _, l := range levels {
		if strings.EqualFold(l.Value, name) ||
			strings.EqualFold(l.Label, name) ||
			strconv.Itoa(levelNumber(l.Value)) == name {
			return l.Value
		}
	}
	target, ok := effortLevel[name]
	if !ok {
		return ""
	}
	numbers := make([]int, 0, len(levels))
	for _, l := range levels {
		numbers = append(numbers, levelNumber(l.Value))
	}
	for _, l := range levels {
		if levelNumber(l.Value) >= target {
			return l.Value
		}
	}
	// 档位不是 level_N 的形态：按列表位置线性插值。
	index := int(math.Round(float64((len(levels)-1)*(target-1)) / 4))
	if index < 0 {
		index = 0
	}
	if index >= len(levels) {
		index = len(levels) - 1
	}
	return levels[index].Value
}

// applyThinkingLevel 改写请求体：按 reasoning_effort 落成 raccoon_thinking_level，
// 并删除 reasoning_effort。cfg 为 nil 时返回 false（不动请求体）。
//
// 返回值 changed 表示请求体需要按 out 重新序列化。
func applyThinkingLevel(fields map[string]interface{}, cfg *ThinkingConfig) bool {
	if cfg == nil || len(cfg.Levels) == 0 {
		return false
	}
	changed := false
	effort := ""
	if raw, ok := fields["reasoning_effort"].(string); ok {
		effort = strings.TrimSpace(raw)
	}
	level := levelForEffort(effort, cfg)
	switch {
	case level == "off":
		// 上游的 off 并不能让「默认思考」的模型停下，只能退回模型默认档。
		if _, exists := fields["raccoon_thinking_level"]; exists {
			delete(fields, "raccoon_thinking_level")
			changed = true
		}
	case level != "":
		if cur, _ := fields["raccoon_thinking_level"].(string); cur != level {
			fields["raccoon_thinking_level"] = level
			changed = true
		}
	}
	if _, exists := fields["reasoning_effort"]; exists {
		delete(fields, "reasoning_effort")
		changed = true
	}
	return changed
}

// thinkingMetaOf 把档位配置转成对外的思考元数据（与网关其它插件的 thinking 同形，
// 供 /v1/models 与网关端点元数据消费）。
func thinkingMetaOf(cfg *ThinkingConfig) map[string]interface{} {
	if cfg == nil || (!cfg.Supported && len(cfg.Levels) == 0) {
		return nil
	}
	levels := sortedLevels(cfg.Levels)
	efforts := make([]string, 0, len(levels))
	for _, l := range levels {
		// 对外统一用 OpenAI 档位名，缺档时同一个档位会映射到更高一档，这里去重。
		switch levelNumber(l.Value) {
		case 1:
			efforts = appendUnique(efforts, "minimal")
		case 2:
			efforts = appendUnique(efforts, "low")
		case 3:
			efforts = appendUnique(efforts, "medium")
		case 4:
			efforts = appendUnique(efforts, "high")
		case 5:
			efforts = appendUnique(efforts, "max")
		default:
			efforts = appendUnique(efforts, strings.ToLower(strings.TrimSpace(l.Value)))
		}
	}
	meta := map[string]interface{}{
		"supported": true,
		"mode":      "levels",
	}
	if len(efforts) > 0 {
		meta["efforts"] = efforts
	}
	if cfg.DefaultLevel != "" {
		if n := levelNumber(cfg.DefaultLevel); n > 0 {
			meta["defaultEffort"] = effortNameOf(n)
		}
	}
	if cfg.CanDisable {
		meta["canDisable"] = true
	}
	return meta
}

// effortNameOf 把 level 序号转回 OpenAI 档位名。
func effortNameOf(n int) string {
	switch n {
	case 1:
		return "minimal"
	case 2:
		return "low"
	case 3:
		return "medium"
	case 4:
		return "high"
	default:
		return "max"
	}
}

func appendUnique(list []string, v string) []string {
	for _, existing := range list {
		if existing == v {
			return list
		}
	}
	return append(list, v)
}
