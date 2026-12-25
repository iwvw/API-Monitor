package raccoon

// 本文件实现模型目录的对外视图与逐模型启停。

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/iwvw/api-monitor/backend-go/internal/modelwhitelist"
)

// ModelInfo 是模型目录里的一项：上游模型名（即对外模型名，无别名映射）、
// 实时倍率与思考档位。
type ModelInfo struct {
	ID string `json:"id"`
	// BillingMultiplier 是标准倍率（billing_multiplier）。
	BillingMultiplier *float64 `json:"billingMultiplier,omitempty"`
	// BillingEffectiveMultiplier 是实时生效倍率（billing_effective_multiplier）。
	// 用指针区分「上游明确给 0（免费）」与「上游未提供」。
	BillingEffectiveMultiplier *float64 `json:"billingEffectiveMultiplier,omitempty"`
	// Thinking 是该模型发布的思考档位（params.raccoon_thinking）；未发布时为 nil。
	Thinking *ThinkingConfig `json:"thinking,omitempty"`
}

// effectiveMultiplier 返回实时倍率；上游未给时回落到标准倍率，均无则 nil。
func (m ModelInfo) effectiveMultiplier() *float64 {
	if m.BillingEffectiveMultiplier != nil {
		return m.BillingEffectiveMultiplier
	}
	return m.BillingMultiplier
}

// thinkingConfigOf 按上游模型 id（可带前缀）查目录里的思考档位；找不到返回 nil。
func (s *Service) thinkingConfigOf(model string) *ThinkingConfig {
	name := strings.TrimSpace(s.stripModelPrefix(strings.TrimSpace(model)))
	if name == "" {
		return nil
	}
	for _, m := range s.catalog() {
		if strings.EqualFold(m.ID, name) {
			return m.Thinking
		}
	}
	return nil
}

func normalizeEnabledModels(names []string) []string {
	return modelwhitelist.Normalize(names)
}

// effectiveEnabledSet 返回当前生效的白名单集合；EnabledModels 为 nil 时按旧黑名单
// 语义计算（当前目录 - 停用模型），供存量设置首次初始化前读取。
func (s *Service) effectiveEnabledSet(st Settings) map[string]bool {
	out := map[string]bool{}
	if st.EnabledModels != nil {
		for _, name := range modelwhitelist.Normalize(st.EnabledModels) {
			out[name] = true
		}
		return out
	}
	disabled := s.disabledMatchTokens()
	for _, m := range s.catalog() {
		if !disabled[strings.ToLower(m.ID)] {
			out[s.prefixModel(m.ID)] = true
		}
	}
	return out
}

// cachedCatalog 返回已经成功回源并缓存过的目录（不含静态兜底表），
// 用于首次白名单初始化，避免用静态快照提前锁定启用范围。
func (s *Service) cachedCatalog() []ModelInfo {
	s.modelMu.Lock()
	cached := append([]ModelInfo(nil), s.models...)
	s.modelMu.Unlock()
	return cached
}

// ensureModelWhitelist 首次拿到目录后把旧启用列表持久化为白名单，之后新增模型默认停用。
func (s *Service) ensureModelWhitelist(ctx context.Context) {
	s.initModelWhitelist(ctx, s.cachedCatalog())
}

// initModelWhitelist 使用给定上游目录初始化白名单；目录为空时保持 nil 哨兵。
func (s *Service) initModelWhitelist(ctx context.Context, models []ModelInfo) {
	st := s.Settings()
	if st.EnabledModels != nil || len(models) == 0 {
		return
	}
	disabled := s.disabledMatchTokens()
	enabled := make([]string, 0, len(models))
	for _, m := range models {
		if !disabled[strings.ToLower(m.ID)] {
			enabled = append(enabled, s.prefixModel(m.ID))
		}
	}
	st.EnabledModels = normalizeEnabledModels(enabled)
	_ = s.SaveSettings(ctx, st)
}

// isModelEnabled 判断给定模型名（可带前缀）是否启用：必须在目录内且命中白名单。
func (s *Service) isModelEnabled(model string) bool {
	name := strings.TrimSpace(s.stripModelPrefix(strings.TrimSpace(model)))
	if name == "" {
		return false
	}
	matched := ""
	for _, m := range s.catalog() {
		if strings.EqualFold(m.ID, name) {
			matched = m.ID
			break
		}
	}
	if matched == "" {
		return false
	}
	st := s.Settings()
	if st.EnabledModels == nil {
		return !s.disabledMatchTokens()[strings.ToLower(matched)]
	}
	return s.effectiveEnabledSet(st)[s.prefixModel(matched)]
}

// disabledMatchTokens 返回停用名单归一化的 token 集合（小写、去前缀）。
func (s *Service) disabledMatchTokens() map[string]bool {
	set := map[string]bool{}
	for _, d := range s.Settings().DisabledModels {
		name := strings.TrimSpace(s.stripModelPrefix(strings.TrimSpace(d)))
		if name != "" {
			set[strings.ToLower(name)] = true
		}
	}
	return set
}

// enabledModelIDs 返回对外（带前缀）且在白名单内的模型 ID 列表，作为已接入网关
// 端点 models/enabled_models 列的权威值。
func (s *Service) enabledModelIDs() []string {
	models := s.catalog()
	enabled := s.effectiveEnabledSet(s.Settings())
	out := make([]string, 0, len(models))
	for _, m := range models {
		id := s.prefixModel(m.ID)
		if enabled[id] {
			out = append(out, id)
		}
	}
	return out
}

func (s *Service) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
		return
	}
	s.refreshCatalogAsync()
	s.ensureModelWhitelist(r.Context())
	models := s.catalog()
	enabled := s.effectiveEnabledSet(s.Settings())
	out := make([]map[string]interface{}, 0, len(models))
	for _, m := range models {
		id := s.prefixModel(m.ID)
		entry := map[string]interface{}{
			"id":      id,
			"enabled": enabled[id],
		}
		if eff := m.effectiveMultiplier(); eff != nil {
			entry["multiplier"] = *eff
		}
		out = append(out, entry)
	}
	responseJSON(w, map[string]interface{}{
		"success":       true,
		"upstreamReady": s.upstreamReady(),
		"models":        out,
	})
}

func (s *Service) handleToggleModel(w http.ResponseWriter, r *http.Request, modelID string) {
	if r.Method != http.MethodPost {
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		responseJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "缺少 enabled"})
		return
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		responseJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "缺少模型 ID"})
		return
	}
	if err := s.setModelsEnabled(r.Context(), []string{modelID}, *body.Enabled); err != nil {
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	responseJSON(w, map[string]interface{}{"success": true})
}

func (s *Service) handleBatchToggleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
		return
	}
	var body struct {
		Enabled *bool    `json:"enabled"`
		Models  []string `json:"models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		responseJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "缺少 enabled"})
		return
	}
	if err := s.setModelsEnabled(r.Context(), body.Models, *body.Enabled); err != nil {
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	responseJSON(w, map[string]interface{}{"success": true})
}

// setModelsEnabled 把给定模型名批量置为启用/停用并持久化。
func (s *Service) setModelsEnabled(ctx context.Context, ids []string, enabled bool) error {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	s.ensureModelWhitelist(ctx)
	st := s.Settings()
	enabledSet := map[string]bool{}
	for _, name := range st.EnabledModels {
		enabledSet[name] = true
	}
	disabled := map[string]bool{}
	for _, d := range st.DisabledModels {
		disabled[d] = true
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		prefixed := s.prefixModel(strings.TrimSpace(s.stripModelPrefix(id)))
		if enabled {
			enabledSet[prefixed] = true
			// 同步清理旧停用名单（含旧前缀残留），保持兼容接口一致。
			aliases := modelAliasSet(s.catalog(), s.stripModelPrefix(id))
			for existing := range disabled {
				if aliases[strings.ToLower(strings.TrimSpace(s.stripModelPrefix(existing)))] {
					delete(disabled, existing)
				}
			}
		} else {
			delete(enabledSet, prefixed)
			disabled[prefixed] = true
		}
	}
	nextEnabled := make([]string, 0, len(enabledSet))
	for k := range enabledSet {
		nextEnabled = append(nextEnabled, k)
	}
	st.EnabledModels = normalizeEnabledModels(nextEnabled)
	st.DisabledModels = st.DisabledModels[:0]
	for k := range disabled {
		st.DisabledModels = append(st.DisabledModels, k)
	}
	sort.Strings(st.DisabledModels)
	return s.SaveSettings(ctx, st)
}

// modelAliasSet 返回目录中同名模型（大小写不敏感）的 token 集合。
func modelAliasSet(models []ModelInfo, name string) map[string]bool {
	n := strings.ToLower(strings.TrimSpace(name))
	set := map[string]bool{}
	for _, m := range models {
		if strings.ToLower(m.ID) == n {
			set[n] = true
			break
		}
	}
	return set
}
