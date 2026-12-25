// Package modelwhitelist 提供插件模型白名单的通用规范化与集合运算。
// 白名单字段为 nil 表示“尚未初始化”，空切片表示“已初始化但全部停用”。
package modelwhitelist

import (
	"sort"
	"strings"
)

// Normalize 去空白、去重并排序；非 nil 输入始终返回非 nil 结果。
func Normalize(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

// Contains 判断模型是否在白名单中。
func Contains(list []string, model string) bool {
	for _, item := range list {
		if item == model {
			return true
		}
	}
	return false
}

// Subtract 返回 models 中不在 disabled 里的元素（去重排序、非 nil）。
func Subtract(models, disabled []string) []string {
	blocked := make(map[string]bool, len(disabled))
	for _, item := range disabled {
		blocked[item] = true
	}
	out := make([]string, 0, len(models))
	for _, item := range models {
		if !blocked[item] {
			out = append(out, item)
		}
	}
	return Normalize(out)
}
