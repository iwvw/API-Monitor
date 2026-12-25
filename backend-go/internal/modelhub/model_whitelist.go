package modelhub

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
)

// endpointWhitelist 返回端点生效的启用模型白名单。
// enabled_models 为 NULL 表示历史数据或尚未首次拉取目录：历史行按
// models - disabled_models 还原，避免升级后把原有启用列表丢掉。
func endpointWhitelist(models []string, enabledRaw, disabledRaw sql.NullString) []string {
	if enabledRaw.Valid {
		return parseModelListJSON(enabledRaw.String)
	}
	disabled, _ := parseModelList(disabledRaw)
	return subtractModels(models, disabled)
}

// endpointWhitelistForRefresh 计算刷新/首次拉取目录后的白名单。
// enabled_models 已初始化时保持不变，新模型天然不在白名单内；
// 历史行保留旧启用列表；真正首次拿到目录的空端点把当前目录整体启用。
func endpointWhitelistForRefresh(enabledRaw, oldModelsRaw, disabledRaw sql.NullString, newModels []string) []string {
	if enabledRaw.Valid {
		return parseModelListJSON(enabledRaw.String)
	}
	oldModels, _ := parseModelList(oldModelsRaw)
	disabled, _ := parseModelList(disabledRaw)
	if len(oldModels) > 0 {
		return subtractModels(oldModels, disabled)
	}
	if len(disabled) > 0 {
		return subtractModels(newModels, disabled)
	}
	return append([]string(nil), newModels...)
}

func parseModelListJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return []string{}
	}
	return normalizeModelList(out)
}

func parseModelList(raw sql.NullString) ([]string, bool) {
	if !raw.Valid {
		return []string{}, false
	}
	return parseModelListJSON(raw.String), true
}

func normalizeModelList(items []string) []string {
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

func subtractModels(models, excluded []string) []string {
	excludedSet := make(map[string]bool, len(excluded))
	for _, m := range excluded {
		excludedSet[m] = true
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		if !excludedSet[m] {
			out = append(out, m)
		}
	}
	return normalizeModelList(out)
}

func modelListContains(list []string, model string) bool {
	for _, item := range list {
		if item == model {
			return true
		}
	}
	return false
}

// endpointModelEnabled 判断模型是否在端点白名单内。
// EnabledModels 为 nil 时兼容未初始化结构体/旧测试，回退旧黑名单语义。
func endpointModelEnabled(ep Endpoint, model string) bool {
	if ep.EnabledModels != nil {
		return modelListContains(ep.EnabledModels, model)
	}
	return !isModelDisabled(ep.DisabledModels, model)
}

func endpointWhitelistJSON(enabled []string) string {
	data, _ := json.Marshal(normalizeModelList(enabled))
	return string(data)
}

func endpointDisabledJSON(models, enabled []string) string {
	data, _ := json.Marshal(subtractModels(models, enabled))
	return string(data)
}

// endpointDisabledView 生成对外展示的停用镜像。enabled_models 已初始化时严格按
// models - enabled_models 推导；历史行（NULL）额外保留原 disabled_models 中不在
// 目录内的条目，保证旧数据导出/展示不丢字段。
func endpointDisabledView(models, enabled []string, enabledRaw, disabledRaw sql.NullString) []string {
	disabled := subtractModels(models, enabled)
	if enabledRaw.Valid {
		return disabled
	}
	legacy, _ := parseModelList(disabledRaw)
	catalog := make(map[string]bool, len(models))
	for _, m := range models {
		catalog[m] = true
	}
	for _, m := range legacy {
		if !catalog[m] {
			disabled = append(disabled, m)
		}
	}
	return normalizeModelList(disabled)
}

// backfillEndpointEnabledModels 把存量端点的启用列表从旧黑名单一次性迁成白名单。
// models 为空的行保持 NULL，留待首次拉取目录时按「首次目录整体启用」处理。
func backfillEndpointEnabledModels(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id, models, disabled_models FROM modelhub_endpoints WHERE enabled_models IS NULL`)
	if err != nil {
		return err
	}
	type legacyRow struct {
		id            string
		enabledModels []string
	}
	updates := []legacyRow{}
	for rows.Next() {
		var id string
		var modelsRaw, disabledRaw sql.NullString
		if err := rows.Scan(&id, &modelsRaw, &disabledRaw); err != nil {
			rows.Close()
			return err
		}
		models, _ := parseModelList(modelsRaw)
		if len(models) == 0 {
			continue
		}
		disabled, _ := parseModelList(disabledRaw)
		updates = append(updates, legacyRow{id: id, enabledModels: subtractModels(models, disabled)})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, u := range updates {
		if _, err := db.ExecContext(ctx, `UPDATE modelhub_endpoints SET enabled_models = ? WHERE id = ? AND enabled_models IS NULL`, endpointWhitelistJSON(u.enabledModels), u.id); err != nil {
			return err
		}
	}
	return nil
}
