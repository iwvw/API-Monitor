package modelhub

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/response"
	"github.com/iwvw/api-monitor/backend-go/internal/secure"
)

func (s *Service) getEndpointModels(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer db.Close()

	// 模型列表拉取使用独立短超时，避免上游无响应时拖住整个操作。
	modelsCtx, modelsCancel := context.WithTimeout(ctx, 10*time.Second)
	defer modelsCancel()

	var baseURL, apiKey string
	var apiKeysRaw, modelsURLRaw, upstreamTypeRaw sql.NullString
	var headersRaw, proxyRaw, proxyPoolIDRaw, protocolRaw sql.NullString
	var proxyEnabledInt, forceProxyInt int
	// models_url 为 NULL（插件注册等历史行）时按空串处理。
	err = db.QueryRowContext(ctx, "SELECT base_url, models_url, api_key, api_keys, headers, proxy_pool, proxy_pool_id, proxy_enabled, force_proxy, protocol, upstream_type FROM modelhub_endpoints WHERE id = ?", id).Scan(&baseURL, &modelsURLRaw, &apiKey, &apiKeysRaw, &headersRaw, &proxyRaw, &proxyPoolIDRaw, &proxyEnabledInt, &forceProxyInt, &protocolRaw, &upstreamTypeRaw)
	if err != nil {
		response.JSON(w, http.StatusNotFound, map[string]string{"error": "端点不存在"})
		return
	}
	modelsURL := modelsURLRaw.String
	apiKey = secure.SecureDecrypt(apiKey)
	// 端点可配置多把 key:逐把尝试拉取模型列表,避免第一把失效 key 直接失败。
	apiKeys := cleanKeyList(append([]string{apiKey}, decodeEndpointAPIKeys(apiKeysRaw)...))
	upstreamType := normalizeUpstreamType(upstreamTypeRaw.String)
	ep := auxEndpoint{
		id:           id,
		pool:         decodeProxyPool(proxyRaw),
		proxyPoolID:  proxyPoolIDRaw.String,
		proxyEnabled: proxyEnabledInt == 1,
		forceProxy:   forceProxyInt == 1,
		protocol:     protocolRaw.String,
	}

	requestHeaders := decodeEndpointHeaders(headersRaw)
	if len(apiKeys) == 0 {
		apiKeys = []string{""}
	}
	var modelsList []string
	var pricing PricingMap
	var metadata ModelMetadataMap
	var listErr error
	for _, key := range apiKeys {
		modelsList, pricing, metadata, listErr = s.listModelsWithPricing(modelsCtx, baseURL, key, ep, modelsURL, upstreamType, requestHeaders)
		if listErr == nil {
			break
		}
	}
	if listErr != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": listErr.Error()})
		return
	}

	checkedAt := time.Now().Format(time.RFC3339)

	if upstreamType == upstreamTypeVertex {
		// Vertex AI 不提供模型列表端点，models 全部来自手动添加：刷新时
		// 保留现有列表（不覆盖），仅更新 last_checked。
		var modelsRaw, pricingRaw, metadataRaw, enabledRaw, disabledRaw sql.NullString
		_ = db.QueryRowContext(ctx, "SELECT models, pricing, model_metadata, enabled_models, disabled_models FROM modelhub_endpoints WHERE id = ?", id).Scan(&modelsRaw, &pricingRaw, &metadataRaw, &enabledRaw, &disabledRaw)
		existing := []string{}
		if modelsRaw.Valid && modelsRaw.String != "" {
			_ = json.Unmarshal([]byte(modelsRaw.String), &existing)
		}
		existingPricing := PricingMap{}
		if pricingRaw.Valid && pricingRaw.String != "" {
			_ = json.Unmarshal([]byte(pricingRaw.String), &existingPricing)
		}
		existingMetadata := ModelMetadataMap{}
		if metadataRaw.Valid && metadataRaw.String != "" {
			_ = json.Unmarshal([]byte(metadataRaw.String), &existingMetadata)
		}
		existingEnabled := endpointWhitelist(existing, enabledRaw, disabledRaw)
		_, _ = db.ExecContext(ctx, "UPDATE modelhub_endpoints SET last_checked = ? WHERE id = ?", checkedAt, id)
		s.invalidateRouteCache()
		response.JSON(w, http.StatusOK, map[string]interface{}{
			"success":        true,
			"models":         existing,
			"enabledModels":  existingEnabled,
			"disabledModels": subtractModels(existing, existingEnabled),
			"pricing":        existingPricing,
			"metadata":       existingMetadata,
		})
		return
	}

	if len(modelsList) == 0 {
		// 拉取「成功」但上游返回空列表：视为上游异常/临时响应，保留库中旧模型
		// 与旧定价，避免一次空响应清空 models。仅更新 last_checked。
		_, _ = db.ExecContext(ctx, "UPDATE modelhub_endpoints SET last_checked = ? WHERE id = ?", checkedAt, id)
		s.invalidateRouteCache()
		var emptyModelsRaw, emptyPricingRaw, emptyEnabledRaw, emptyDisabledRaw, emptyMetadataRaw sql.NullString
		_ = db.QueryRowContext(ctx, "SELECT models, pricing, enabled_models, disabled_models, model_metadata FROM modelhub_endpoints WHERE id = ?", id).Scan(&emptyModelsRaw, &emptyPricingRaw, &emptyEnabledRaw, &emptyDisabledRaw, &emptyMetadataRaw)
		existing := []string{}
		if emptyModelsRaw.Valid && strings.TrimSpace(emptyModelsRaw.String) != "" {
			_ = json.Unmarshal([]byte(emptyModelsRaw.String), &existing)
		}
		existingPricing := PricingMap{}
		if emptyPricingRaw.Valid && strings.TrimSpace(emptyPricingRaw.String) != "" {
			_ = json.Unmarshal([]byte(emptyPricingRaw.String), &existingPricing)
		}
		existingEnabled := endpointWhitelist(existing, emptyEnabledRaw, emptyDisabledRaw)
		existingMetadata := ModelMetadataMap{}
		if emptyMetadataRaw.Valid && strings.TrimSpace(emptyMetadataRaw.String) != "" {
			_ = json.Unmarshal([]byte(emptyMetadataRaw.String), &existingMetadata)
		}
		response.JSON(w, http.StatusOK, map[string]interface{}{
			"success":        true,
			"models":         existing,
			"enabledModels":  existingEnabled,
			"disabledModels": subtractModels(existing, existingEnabled),
			"pricing":        existingPricing,
			"metadata":       existingMetadata,
			"emptyUpstream":  true,
		})
		return
	}

	modelsJSON, _ := json.Marshal(modelsList)
	pricingJSON, _ := json.Marshal(pricing)
	metadataJSON, _ := json.Marshal(metadata)

	// 白名单模式：刷新只更新上游完整目录 models，不修改已初始化的启用白名单。
	// enabled_models 为 NULL 时按历史黑名单迁移；空端点首次拿到目录则整体启用。
	var curModelsRaw, enabledRaw, disabledRaw sql.NullString
	enabledJSON := ""
	disabledJSON := ""
	whitelist := []string{}
	if err := db.QueryRowContext(ctx, "SELECT models, enabled_models, disabled_models FROM modelhub_endpoints WHERE id = ?", id).Scan(&curModelsRaw, &enabledRaw, &disabledRaw); err == nil {
		whitelist = endpointWhitelistForRefresh(enabledRaw, curModelsRaw, disabledRaw, modelsList)
		enabledJSON = endpointWhitelistJSON(whitelist)
		disabledJSON = endpointDisabledJSON(modelsList, whitelist)
	}
	if enabledJSON != "" {
		_, _ = db.ExecContext(ctx, "UPDATE modelhub_endpoints SET models = ?, pricing = ?, model_metadata = ?, enabled_models = ?, disabled_models = ?, last_checked = ? WHERE id = ?", string(modelsJSON), string(pricingJSON), string(metadataJSON), enabledJSON, disabledJSON, checkedAt, id)
	} else {
		_, _ = db.ExecContext(ctx, "UPDATE modelhub_endpoints SET models = ?, pricing = ?, model_metadata = ?, last_checked = ? WHERE id = ?", string(modelsJSON), string(pricingJSON), string(metadataJSON), checkedAt, id)
	}
	s.invalidateRouteCache()

	res := map[string]interface{}{
		"success": true,
		"models":  modelsList,
	}
	if enabledJSON != "" {
		res["enabledModels"] = whitelist
		res["disabledModels"] = subtractModels(modelsList, whitelist)
	}
	response.JSON(w, http.StatusOK, res)
}

// setOf 把切片转成 map[string]bool 去重。
func setOf(items []string) map[string]bool {
	s := make(map[string]bool, len(items))
	for _, i := range items {
		s[i] = true
	}
	return s
}

// mergeNewModelDisabled 返回「新出现模型默认停用」合并后的停用名单：newModels 里
// 不在 oldModels 的模型并入 disabled。用于新增/自动同步上游模型时保持默认关闭。
func mergeNewModelDisabled(oldModels, newModels, disabled []string) []string {
	oldSet := setOf(oldModels)
	out := setOf(disabled)
	for _, m := range newModels {
		if !oldSet[m] {
			out[m] = true
		}
	}
	list := make([]string, 0, len(out))
	for m := range out {
		list = append(list, m)
	}
	sort.Strings(list)
	return list
}

func (s *Service) toggleEndpointModel(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Model   string `json:"model"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.JSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		response.JSON(w, http.StatusBadRequest, map[string]string{"error": "模型名称必填"})
		return
	}

	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer db.Close()

	var modelsRaw, enabledRaw, disabledRaw sql.NullString
	err = db.QueryRowContext(ctx, "SELECT models, enabled_models, disabled_models FROM modelhub_endpoints WHERE id = ?", id).Scan(&modelsRaw, &enabledRaw, &disabledRaw)
	if err != nil {
		response.JSON(w, http.StatusNotFound, map[string]string{"error": "端点不存在"})
		return
	}

	models, _ := parseModelList(modelsRaw)
	enabledSet := make(map[string]bool)
	for _, m := range endpointWhitelist(models, enabledRaw, disabledRaw) {
		enabledSet[m] = true
	}
	if req.Enabled {
		enabledSet[model] = true
	} else {
		delete(enabledSet, model)
	}
	next := make([]string, 0, len(enabledSet))
	for m := range enabledSet {
		next = append(next, m)
	}
	next = normalizeModelList(next)
	disabled := subtractModels(models, next)

	_, err = db.ExecContext(ctx, "UPDATE modelhub_endpoints SET enabled_models = ?, disabled_models = ? WHERE id = ?", endpointWhitelistJSON(next), endpointDisabledJSON(models, next), id)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.invalidateRouteCache()

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success":        true,
		"model":          model,
		"enabled":        req.Enabled,
		"enabledModels":  next,
		"disabledModels": disabled,
	})
}

// toggleEndpointModelsBatch 批量启用/停用端点上的多个模型。
// 单次「读-改-写」原子完成，避免前端并发逐个 toggle 时互相覆盖丢失。
func (s *Service) toggleEndpointModelsBatch(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Models  []string `json:"models"`
		Enabled bool     `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.JSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cleaned := make([]string, 0, len(req.Models))
	seen := make(map[string]bool, len(req.Models))
	for _, m := range req.Models {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		cleaned = append(cleaned, trimmed)
	}
	if len(cleaned) == 0 {
		response.JSON(w, http.StatusBadRequest, map[string]string{"error": "模型列表不能为空"})
		return
	}

	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer db.Close()

	var modelsRaw, enabledRaw, disabledRaw sql.NullString
	err = db.QueryRowContext(ctx, "SELECT models, enabled_models, disabled_models FROM modelhub_endpoints WHERE id = ?", id).Scan(&modelsRaw, &enabledRaw, &disabledRaw)
	if err != nil {
		response.JSON(w, http.StatusNotFound, map[string]string{"error": "端点不存在"})
		return
	}

	models, _ := parseModelList(modelsRaw)
	enabledSet := make(map[string]bool)
	for _, m := range endpointWhitelist(models, enabledRaw, disabledRaw) {
		enabledSet[m] = true
	}
	for _, m := range cleaned {
		if req.Enabled {
			enabledSet[m] = true
		} else {
			delete(enabledSet, m)
		}
	}

	next := make([]string, 0, len(enabledSet))
	for m := range enabledSet {
		next = append(next, m)
	}
	next = normalizeModelList(next)
	disabled := subtractModels(models, next)

	_, err = db.ExecContext(ctx, "UPDATE modelhub_endpoints SET enabled_models = ?, disabled_models = ? WHERE id = ?", endpointWhitelistJSON(next), endpointDisabledJSON(models, next), id)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.invalidateRouteCache()

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success":        true,
		"enabled":        req.Enabled,
		"enabledModels":  next,
		"disabledModels": disabled,
	})
}

// addEndpointModels 手动维护端点模型列表。Vertex AI 等上游不提供模型列表端点
// （无法自动拉取），需要用户手动添加/修改模型名。默认追加合并（去重）；replace=true
// 时为全量替换（文本框内容即最终列表，删除行后提交即可移除模型）。
// 入参支持一次粘贴多个模型名（逗号/换行/分号分隔）。
func (s *Service) addEndpointModels(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Models  []string `json:"models"`
		Replace bool     `json:"replace"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.JSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cleaned := make([]string, 0, len(req.Models))
	seen := make(map[string]bool, len(req.Models))
	for _, m := range req.Models {
		for _, piece := range strings.FieldsFunc(m, func(c rune) bool { return c == ',' || c == '\n' || c == ';' }) {
			trimmed := strings.TrimSpace(piece)
			if trimmed == "" || seen[trimmed] {
				continue
			}
			seen[trimmed] = true
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 && !req.Replace {
		response.JSON(w, http.StatusBadRequest, map[string]string{"error": "模型名称不能为空"})
		return
	}

	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer db.Close()

	var modelsRaw, enabledRaw, disabledRaw sql.NullString
	err = db.QueryRowContext(ctx, "SELECT models, enabled_models, disabled_models FROM modelhub_endpoints WHERE id = ?", id).Scan(&modelsRaw, &enabledRaw, &disabledRaw)
	if err != nil {
		response.JSON(w, http.StatusNotFound, map[string]string{"error": "端点不存在"})
		return
	}

	oldModels, _ := parseModelList(modelsRaw)
	var next []string
	if req.Replace {
		// 全量替换：提交列表即最终目录；白名单保持不变，新增模型不在白名单内默认停用。
		next = normalizeModelList(cleaned)
	} else {
		existingSet := make(map[string]bool, len(oldModels)+len(cleaned))
		for _, m := range oldModels {
			existingSet[m] = true
		}
		for _, m := range cleaned {
			existingSet[m] = true
		}
		next = make([]string, 0, len(existingSet))
		for m := range existingSet {
			next = append(next, m)
		}
		next = normalizeModelList(next)
	}
	// 尚未初始化白名单的空端点首次拿到目录时整体启用；已初始化的白名单保持不变。
	enabled := endpointWhitelist(oldModels, enabledRaw, disabledRaw)
	if !enabledRaw.Valid && len(oldModels) == 0 {
		enabled = normalizeModelList(next)
	}

	modelsJSON, _ := json.Marshal(next)
	_, err = db.ExecContext(ctx, "UPDATE modelhub_endpoints SET models = ?, enabled_models = ?, disabled_models = ? WHERE id = ?", string(modelsJSON), endpointWhitelistJSON(enabled), endpointDisabledJSON(next, enabled), id)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.invalidateRouteCache()

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success":        true,
		"models":         next,
		"enabledModels":  enabled,
		"disabledModels": subtractModels(next, enabled),
	})
}
