package workbuddy

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/modelwhitelist"
)

// modelsInternal 返回当前模型目录快照（未加对外前缀）。
// 只读缓存，不回源；目录由 refreshCatalog 负责刷新。
func (s *Service) modelsInternal() []ModelInfo {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	return append([]ModelInfo(nil), s.modelCache...)
}

// catalog 返回可用的**合并**模型目录：缓存新鲜时直接用缓存；过期时按区域回源刷新。
// 回源失败时返回上一份快照而不是空列表，避免上游抖动让 /v1/models 变空；
// 首次拉取成功前返回空列表（这是合法状态，不是错误）。
func (s *Service) catalog(ctx context.Context) []ModelInfo {
	s.modelMu.Lock()
	if len(s.modelCache) > 0 && time.Since(s.modelCacheAt) < modelCacheTTL {
		cached := append([]ModelInfo(nil), s.modelCache...)
		s.modelMu.Unlock()
		return cached
	}
	s.modelMu.Unlock()

	merged, sets := s.refreshCatalogs(ctx)
	if merged == nil {
		return s.modelsInternal()
	}
	s.storeCatalogSnapshot(merged, sets)
	// 首次拿到目录时把存量黑名单迁移成白名单并持久化，之后新增模型默认停用。
	s.initModelWhitelist(ctx, merged)
	// 目录刷新后同步到已接入网关端点：models 写完整目录，enabled_models 写白名单。
	s.syncLinkedEndpointModels(ctx)
	return merged
}

// storeCatalogSnapshot 把一次回源结果同时写进三份缓存：合并视图、各区域原始目录、
// 供选号过滤的区域模型集合。catalog 回源后与后台刷新共用这一处，避免两边各写一遍
// 而漏掉某一项（区域模型集合漏写会让「该区域是否提供该模型」长期停在旧值）。
// 返回本次写入的合并目录。
func (s *Service) storeCatalogSnapshot(merged []ModelInfo, sets map[string][]ModelInfo) []ModelInfo {
	s.modelMu.Lock()
	s.modelCache = merged
	s.modelCacheAt = time.Now()
	s.modelCacheByRegion = sets
	s.regionModelSet = buildRegionModelSet(sets)
	s.modelMu.Unlock()
	return merged
}

// containsRegion 判断区域列表里是否含某个区域。
func containsRegion(list []string, region string) bool {
	for _, r := range list {
		if normalizeRegion(r) == normalizeRegion(region) {
			return true
		}
	}
	return false
}

// regionModelSetFor 返回某区域的模型集合（无则 nil）。仅测试与诊断用。
func (s *Service) regionModelSetFor(region string) map[string]bool {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	return s.regionModelSet[normalizeRegion(region)]
}

// refreshCatalogs 拉取各区域目录并合并。
// 返回 (合并视图, 区域→原始目录)。两个区域都拉不到时返回 (nil, nil)，调用方保留旧快照。
func (s *Service) refreshCatalogs(ctx context.Context) ([]ModelInfo, map[string][]ModelInfo) {
	byRegion := map[string][]ModelInfo{}
	anyOK := false
	for _, region := range regionOrder {
		models, err := s.fetchCatalog(ctx, region)
		if err != nil {
			// 单区域失败：沿用该区域上一份快照（若有），不阻塞另一区域。
			if prev := s.regionCatalog(region); len(prev) > 0 {
				byRegion[region] = prev
				anyOK = true
			}
			continue
		}
		byRegion[region] = models
		anyOK = true
	}
	if !anyOK {
		return nil, nil
	}
	return mergeCatalogs(byRegion), byRegion
}

// regionCatalog 返回某区域上一份目录快照。
func (s *Service) regionCatalog(region string) []ModelInfo {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	if s.modelCacheByRegion == nil {
		return nil
	}
	return s.modelCacheByRegion[normalizeRegion(region)]
}

// normalizeModelName 归一化型号名用于跨区域对齐：小写、去空白。
// 上游对同一型号在两区域可能给不同 id，但显示名一致（如 Kimi-K3）。
func normalizeModelName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// mergeCatalogs 把各区域目录合并成一份对外视图（按模型 id 去重）：
//   - 以 regionOrder 首个区域（国内版 cn）为基，保留其元数据（显示名/倍率）；
//   - 其余区域（办公版 wb、国际版 intl）同 id 合并区域标记，独有 id 追加（元数据取该区域）；
//   - 每个模型标记**型号级**可用区域（Regions，按 displayName 判定：同一型号多个区域
//     都有即为共用，即使各区域 id 不同）、**该 id 级**区域（IDRegions）与型号级
//     InternationalOnly（仅国际版提供）。
//
// 为什么要按型号名而不是 id 判定：上游对同一型号在不同区域用不同 id
// （Kimi-K3 = kimi-k3-1 / kimi-k3；Hy3 = hy3 / hy3-x / hy3），只按 id 会把
// 同一型号错拆成「各区域独有」多行。路由仍按 id（在 regionModelSet 里），
// 展示标签按型号名，两者语义分离。
func mergeCatalogs(byRegion map[string][]ModelInfo) []ModelInfo {
	// 型号名（归一化）→ 出现过的区域集合。
	nameRegions := map[string]map[string]bool{}
	mark := func(models []ModelInfo, region string) {
		for _, m := range models {
			key := normalizeModelName(firstNonEmpty(m.DisplayName, m.ID))
			if key == "" {
				continue
			}
			if nameRegions[key] == nil {
				nameRegions[key] = map[string]bool{}
			}
			nameRegions[key][region] = true
		}
	}
	for _, region := range regionOrder {
		mark(byRegion[region], region)
	}

	regionsFor := func(m ModelInfo) []string {
		set := nameRegions[normalizeModelName(firstNonEmpty(m.DisplayName, m.ID))]
		out := make([]string, 0, len(set))
		// 按 regionOrder 固定顺序，便于前端稳定展示。
		for _, region := range regionOrder {
			if set[region] {
				out = append(out, region)
			}
		}
		return out
	}

	total := 0
	for _, region := range regionOrder {
		total += len(byRegion[region])
	}
	merged := make([]ModelInfo, 0, total)
	index := map[string]int{}
	add := func(m ModelInfo, idRegion string) {
		m.IDRegions = []string{idRegion}
		m.Regions = regionsFor(m)
		m.InternationalOnly = len(m.Regions) == 1 && m.Regions[0] == regionIntl
		m.RegionMeta = map[string]RegionModelMeta{
			idRegion: {
				Thinking:      m.Thinking,
				Promotion:     m.Promotion,
				Tier:          m.Tier,
				CreditsParsed: m.CreditsParsed,
			},
		}
		merged = append(merged, m)
		index[m.ID] = len(merged) - 1
	}

	// 首个区域（国内版）打底，其余区域同 id 合并区域标记、独有 id 追加。
	//
	// **倍率需要标注区域来源**（关键）：实测办公版（wb）的 /v3/config 目录完全不返回
	// credits 字段（37/37 缺失），而 cn 与 intl 几乎全返回。以 cn 为基保留元数据时，
	// 同 id 的 wb 条目会「继承」cn 的倍率。这个数字**可能**可用（wb 与 cn 同域同
	// 模型命名空间，见 buildRegionModelSet 的说明），但它是从别的区域的目录借来的，
	// 不能当作该区域上游的权威值。
	//
	// 因此：保留该值以免用户完全没有参考，但记录 CreditsFromElsewhere 让前端如实
	// 标注「倍率来自其它区域」，缺失的区域用户能看出「这里上游没给」。
	regionHasCredits := make(map[string]bool, len(regionOrder))
	for _, region := range regionOrder {
		for _, m := range byRegion[region] {
			if m.CreditsParsed || m.CreditsLabel != "" {
				regionHasCredits[region] = true
				break
			}
		}
	}
	for i, region := range regionOrder {
		for _, m := range byRegion[region] {
			if i > 0 {
				if idx, ok := index[m.ID]; ok {
					// 同一 id 在多个区域都可能出现：IDRegions 只在第一次出现时登记，
					// 重复出现（如办公版补上来的条目）不再重复追加，否则前端「仅该
					// 区域提供」之类的判定会看到重复的区域名。
					if !containsRegion(merged[idx].IDRegions, region) {
						merged[idx].IDRegions = append(merged[idx].IDRegions, region)
					}
					// 同一 id 在不同区域可能带**不同**的思考能力 / 促销 / 套餐门槛：
					// 促销与套餐门槛目前只有国际版下发，合并时若按「国内版打底、
					// 其它区域只记区域名」处理，这些信息就永远不可见；思考能力丢掉
					// 则请求侧不归一 reasoning_effort，上游会回 11150。
					// 故按区域原样保留（见 mergeRegionMeta）。
					mergeRegionMeta(&merged[idx], region, m)
					continue
				}
			}
			add(m, region)
		}
	}
	// 合并完成后统一判定「借来的倍率」：看该模型的**全部**所属区域里，
	// 是否有任一区域在目录中实际下发了倍率。全都缺、但值却存在，才是借来的。
	//
	// 判定是**区域级**的（该区域目录里只要有任一模型带倍率即视为该区域有下发），
	// 不是条目级：否则同一区域里「有倍率的模型」与「没倍率的模型」会得到
	// 不一致的结论。逐 tab 的「借自其它区域」由前端按当前区域判断。
	//
	// 为什么不在合并循环里逐区域标：wb 位于 regionOrder 中间，它的「缺倍率」若直接
	// 置位，会被后续 intl 的「有倍率」覆盖成不确定状态；必须先攒齐区域信息再判。
	for i := range merged {
		m := &merged[i]
		if !m.CreditsParsed {
			continue
		}
		provided := false
		for _, region := range m.IDRegions {
			if regionHasCredits[region] {
				provided = true
				break
			}
		}
		if !provided {
			m.CreditsFromElsewhere = true
		}
	}
	return merged
}

// mergeRegionMeta 把同 id 的另一个区域条目并入合并视图的按区域元数据。
//
// 只写 RegionMeta，**不改顶层字段**：顶层字段代表的是「合并基座（首个区域）
// 自己的值」，把它换成别的区域的值会让国内版 tab 显示国际版的促销（两个区域
// 的计费口径不一定一致，属于误导）。各区域的值按区域保留，前端按当前 tab 取用。
func mergeRegionMeta(dst *ModelInfo, region string, m ModelInfo) {
	if dst.RegionMeta == nil {
		dst.RegionMeta = map[string]RegionModelMeta{}
	}
	dst.RegionMeta[region] = RegionModelMeta{
		Thinking:      m.Thinking,
		Promotion:     m.Promotion,
		Tier:          m.Tier,
		CreditsParsed: m.CreditsParsed,
	}
}

// buildRegionModelSet 由「区域→目录」构建「区域→模型 id 集合」，供选号过滤。
//
// 办公版（wb）与国内版（cn）同域同模型 id 命名空间（wb 目录是 cn 的子集且二者后端
// 一致），故 wb 的可用集合扩为 cn ∪ wb——否则 cn 目录里存在、wb 目录未列出的模型
// （如 deepseek-v4.1-flash）会把办公版账号排除在选择之外。
func buildRegionModelSet(byRegion map[string][]ModelInfo) map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(byRegion))
	for region, models := range byRegion {
		set := make(map[string]bool, len(models))
		for _, m := range models {
			set[m.ID] = true
		}
		out[normalizeRegion(region)] = set
	}
	if wb, ok := out[regionWB]; ok {
		for id := range out[regionCN] {
			wb[id] = true
		}
	}
	return out
}

// accountServesModel 报告账号所属区域是否提供该模型（选号过滤的唯一新增条件）。
//   - model 为空（未指定）→ 放行；
//   - 该区域目录尚未就绪 → 保守放行，避免目录未拉到就让整池不可用；
//   - 其余按区域模型集合判定。
func (s *Service) accountServesModel(acc Account, model string) bool {
	if model == "" {
		return true
	}
	s.modelMu.Lock()
	set := s.regionModelSet[normalizeRegion(acc.Region)]
	known := len(set) > 0
	ok := set[model]
	s.modelMu.Unlock()
	if !known {
		return true
	}
	return ok
}

// modelIDsOf 取出目录里的原始（未加前缀）模型 ID。
func modelIDsOf(models []ModelInfo) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.ID)
	}
	return out
}

// writeLinkedEndpointModels 只更新已接入网关端点的 models 列（不动映射/禁用）。
// 未接入时静默跳过。
func (s *Service) writeLinkedEndpointModels(ctx context.Context, names []string) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	payload, _ := json.Marshal(names)
	_, _ = db.ExecContext(ctx, `
		UPDATE modelhub_endpoints SET models = ?, last_checked = ? WHERE id = ?`,
		string(payload), time.Now().UTC().Format(time.RFC3339), linkedEndpointID)
}

func normalizeEnabledModels(names []string) []string {
	return modelwhitelist.Normalize(names)
}

// initModelWhitelist 在首次拿到目录后按「当前目录 - 旧停用名单」初始化白名单并持久化。
func (s *Service) initModelWhitelist(ctx context.Context, models []ModelInfo) {
	st := s.Settings()
	if st.EnabledModels != nil || len(models) == 0 {
		return
	}
	disabled := s.disabledSet()
	enabled := make([]string, 0, len(models))
	for _, m := range models {
		id := s.prefixModel(m.ID)
		if !disabled[id] {
			enabled = append(enabled, id)
		}
	}
	st.EnabledModels = normalizeEnabledModels(enabled)
	_ = s.SaveSettings(ctx, st)
}

// ensureModelWhitelist 用缓存目录补齐尚未初始化的白名单（不回源，避免设置/开关
// 路径触发网络请求）。缓存为空时保持 nil 哨兵，等首次目录到达后再初始化。
func (s *Service) ensureModelWhitelist(ctx context.Context) {
	if s.Settings().EnabledModels != nil {
		return
	}
	s.initModelWhitelist(ctx, s.modelsInternal())
}

// effectiveEnabledSet 返回当前生效的白名单集合（对外带前缀名）。
// EnabledModels 为 nil 时按旧黑名单语义计算（缓存目录 - 停用模型）。
func (s *Service) effectiveEnabledSet(st Settings) map[string]bool {
	out := map[string]bool{}
	if st.EnabledModels != nil {
		for _, name := range normalizeEnabledModels(st.EnabledModels) {
			out[name] = true
		}
		return out
	}
	disabled := s.disabledSet()
	for _, m := range s.modelsInternal() {
		id := s.prefixModel(m.ID)
		if !disabled[id] {
			out[id] = true
		}
	}
	return out
}

// isModelEnabledName 判断对外模型名是否启用。存量未初始化白名单时保持旧黑名单
// 语义（只拦明确停用的模型）；白名单已初始化后不在白名单内一律拒绝。
func (s *Service) isModelEnabledName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	st := s.Settings()
	if st.EnabledModels == nil {
		return !s.disabledSet()[name]
	}
	return s.effectiveEnabledSet(st)[name]
}

// allModelIDs 返回对外（带前缀）的模型 ID 列表。
func (s *Service) allModelIDs(ctx context.Context) []string {
	models := s.catalog(ctx)
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, s.prefixModel(m.ID))
	}
	return out
}

// disabledSet 返回被停用模型（对外名）的集合。
func (s *Service) disabledSet() map[string]bool {
	out := map[string]bool{}
	for _, d := range s.Settings().DisabledModels {
		out[d] = true
	}
	return out
}

// regionRoutableSnapshot 返回「区域 → 可调用模型 id 集合」的快照。
//
// 与 regionModelSet 的区别：后者是选号用的权威集合（后端扩展过 cn ∪ wb），
// 这里给面板展示用，语义相同但需要加锁拷贝，避免与并发刷新竞争。
func (s *Service) regionRoutableSnapshot() map[string]map[string]bool {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	out := make(map[string]map[string]bool, len(regionOrder))
	for _, region := range regionOrder {
		src := s.regionModelSet[region]
		dst := make(map[string]bool, len(src))
		for id, ok := range src {
			dst[id] = ok
		}
		out[region] = dst
	}
	return out
}

// handleModels 返回模型目录（带对外前缀）与逐项启停状态。
func (s *Service) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
		return
	}
	models := s.catalog(r.Context())
	enabledSet := s.effectiveEnabledSet(s.Settings())
	// 区域可用集合：回答「这个模型能被哪个区域的账号调用」，而不只是「目录里列出」。
	// 两者不同：办公版（wb）目录不列 deepseek-v4.1-flash，但办公版账号实测可以
	// 调用它（wb 与 cn 同域同模型命名空间，见 buildRegionModelSet 的扩展）。
	routable := s.regionRoutableSnapshot()
	// 模型维度的限流汇总：账号表回答「谁被限流」，这里回答「这个模型还能不能用」。
	// 键用**未加前缀**的上游模型名 —— 那正是限流簿与转发层的命名空间
	// （转发前会剥掉插件前缀再发给上游）。
	limitStats := s.modelLimitStats(s.Settings().Accounts)
	out := make([]map[string]interface{}, 0, len(models))
	for _, m := range models {
		id := s.prefixModel(m.ID)
		// RoutableRegions 是该 id 实际可被调用到的区域（含目录未列出但可路由的）。
		routableRegions := make([]string, 0, len(regionOrder))
		for _, region := range regionOrder {
			if routable[region][m.ID] {
				routableRegions = append(routableRegions, region)
			}
		}
		entry := map[string]interface{}{
			"id":                   id,
			"displayName":          m.DisplayName,
			"contextLength":        m.ContextLength,
			"maxOutputTokens":      m.MaxOutputTokens,
			"maxAllowedSize":       m.MaxAllowedSize,
			"supportsImages":       m.SupportsImages,
			"supportsReasoning":    m.SupportsReasoning,
			"supportsToolCall":     m.SupportsToolCall,
			"onlyReasoning":        m.OnlyReasoning,
			"vendor":               m.Vendor,
			"description":          m.Description,
			"creditsLabel":         m.CreditsLabel,
			"creditsParsed":        m.CreditsParsed,
			"creditsMultiplier":    m.CreditsMultiplier,
			"creditsFromElsewhere": m.CreditsFromElsewhere,
			"regions":              m.Regions,
			"idRegions":            m.IDRegions,
			"routableRegions":      routableRegions,
			"internationalOnly":    m.InternationalOnly,
			"enabled":              enabledSet[id],
			// 能力与运营情报：思考档位、默认模型、限时促销、套餐门槛、多模态禁用。
			"thinking":           m.Thinking,
			"isDefault":          m.IsDefault,
			"promotion":          m.Promotion,
			"tier":               m.Tier,
			"disabledMultimodal": m.DisabledMultimodal,
			// 按区域保留的差异化元数据（思考能力 / 促销 / 套餐门槛）：上游这些字段
			// 是按区域目录下发的，合并视图按 id 去重后必须按区域取，否则国际版的
			// 促销会被错标到国内版，或因基座缺失而整条丢失。
			"regionMeta": m.RegionMeta,
		}
		if st, ok := limitStats[m.ID]; ok {
			entry["limit"] = st
		}
		// 逐区域计费档位：回答「这个模型在每个区域是不是免费」——
		// 模型列表按区域分 tab 展示，前端据此给模型打「免费」标注，
		// 并与「免费模型优先」选号策略的判定同源（regionModelBillingTier）。
		billing := make(map[string]string, len(regionOrder))
		now := time.Now()
		s.modelMu.Lock()
		rawByRegion := s.modelCacheByRegion
		s.modelMu.Unlock()
		for _, region := range regionOrder {
			if !routable[region][m.ID] {
				continue
			}
			switch regionModelBillingTier(rawByRegion, region, m.ID, now) {
			case billingFree:
				billing[region] = "free"
			case billingMetered:
				billing[region] = "metered"
			default:
				billing[region] = "unknown"
			}
		}
		entry["billingPriority"] = billing
		out = append(out, entry)
	}
	responseJSON(w, map[string]interface{}{
		"success": true,
		// upstreamReady=false 时列表为空是预期的（上游目录尚未接入）。
		"upstreamReady": upstreamImplemented,
		"models":        out,
	})
}

// handleToggleModel 切换单个模型启用/停用。modelID 为对外（带前缀）模型名。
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

// handleBatchToggleModels 批量启用/停用模型。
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
	disabled := map[string]bool{}
	for _, d := range st.DisabledModels {
		disabled[d] = true
	}
	if st.EnabledModels != nil {
		enabledSet := map[string]bool{}
		for _, name := range st.EnabledModels {
			enabledSet[name] = true
		}
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if enabled {
				enabledSet[id] = true
				delete(disabled, id)
			} else {
				delete(enabledSet, id)
				disabled[id] = true
			}
		}
		nextEnabled := make([]string, 0, len(enabledSet))
		for k := range enabledSet {
			nextEnabled = append(nextEnabled, k)
		}
		st.EnabledModels = normalizeEnabledModels(nextEnabled)
	} else {
		// 目录尚未到达：保持白名单未初始化，先记录旧黑名单，等目录到达再迁移。
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if enabled {
				delete(disabled, id)
			} else {
				disabled[id] = true
			}
		}
	}
	st.DisabledModels = st.DisabledModels[:0]
	for k := range disabled {
		st.DisabledModels = append(st.DisabledModels, k)
	}
	sort.Strings(st.DisabledModels)
	// SaveSettings 内部已把启用名单与停用名单同步到已接入端点，无需重复同步。
	return s.SaveSettings(ctx, st)
}

// refreshLinkedEndpointModels 把 model_mappings 的 key 从旧前缀迁移到新前缀，
// 保持与 models/disabled_models 的命名空间一致。未接入或不存在时静默跳过；
// 失败不影响设置保存。
//
// models 与 disabled_models 不在这里写：SaveSettings 在前缀变更后会调用
// syncLinkedEndpointModels 权威写入两列（启用项与停用项）。此处重复写会互相覆盖，
// 且会短暂把全量目录写回 models 列。
func (s *Service) refreshLinkedEndpointModels(ctx context.Context, oldPrefix string) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()

	newPrefix := s.modelPrefix()

	var mappingsRaw sql.NullString
	_ = db.QueryRowContext(ctx, `
		SELECT model_mappings FROM modelhub_endpoints WHERE id = ?`,
		linkedEndpointID).Scan(&mappingsRaw)

	mappings := map[string]string{}
	if mappingsRaw.Valid && mappingsRaw.String != "" {
		_ = json.Unmarshal([]byte(mappingsRaw.String), &mappings)
	}
	migratedMappings := make(map[string]string, len(mappings))
	for real, alias := range mappings {
		migratedMappings[remapNamespace(real, newPrefix, oldPrefix, newPrefix)] = alias
	}
	mappingsJSON, _ := json.Marshal(migratedMappings)

	_, _ = db.ExecContext(ctx, `
		UPDATE modelhub_endpoints SET model_mappings = ? WHERE id = ?`,
		string(mappingsJSON), linkedEndpointID)
}

// modelIDsFromCache 返回缓存里的原始（未加前缀）模型 ID。
func (s *Service) modelIDsFromCache() []string {
	models := s.modelsInternal()
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.ID)
	}
	return out
}
