package antigravity

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/accountpick"
	engineag "github.com/iwvw/api-monitor/backend-go/internal/antigravity/engine/pkg/antigravity"
	"github.com/iwvw/api-monitor/backend-go/internal/applog"
	"github.com/iwvw/api-monitor/backend-go/internal/config"
	"github.com/iwvw/api-monitor/backend-go/internal/database"
	"github.com/iwvw/api-monitor/backend-go/internal/secure"
)

// Account 是一个 Google 账号（Claude 订阅）的 OAuth 凭证。
type Account struct {
	// Name 是账号显示名（可选）。
	Name string `json:"name"`
	// OAuth 凭证。
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    int64  `json:"expiresAt"`
	Email        string `json:"email"`
	ProjectID    string `json:"projectId"`
	PlanType     string `json:"planType"`
	// Disabled 由用户手动停用。
	Disabled bool `json:"disabled"`
	// LastError 是最近一次刷新/调用失败原因，供前端排障；成功时清空。
	LastError string `json:"lastError,omitempty"`
}

// Settings 是 Antigravity 插件持久化配置（单行 JSON）。
type Settings struct {
	// Enabled 总开关。
	Enabled bool `json:"enabled"`
	// Accounts 是已授权的 Google 账号列表。
	Accounts []Account `json:"accounts"`
	// ProxyPoolID 引用独立代理池插件（/api/proxypool）的池；空 = 直连。
	ProxyPoolID string `json:"proxyPoolId"`
	// DisabledModels 是旧黑名单字段，保留兼容；启停判定以 EnabledModels 为准。
	DisabledModels []string `json:"disabledModels"`
	// EnabledModels 是模型启用白名单（上游模型 ID，不含前缀/别名）。nil 表示尚未
	// 初始化，首次拿到目录时生成并持久化；空数组表示全部停用。
	EnabledModels []string `json:"enabledModels"`
	// ModelAliases 模型别名映射：key=上游模型 ID，value=对外别名。
	// 外部客户端只看到/调用别名，转发时反查回上游 ID。
	ModelAliases map[string]string `json:"modelAliases,omitempty"`
	// ModelPrefix 对外模型名统一前缀（如 "agy-"）：模型列表暴露的名字带此前缀，
	// 请求转发前先剥掉前缀再走别名/原生 ID 解析。为空表示不加前缀。
	ModelPrefix string `json:"modelPrefix,omitempty"`
	// QuotaMonitorEnabled 配额刷新自动化检测：后台轮询各账号配额窗口的剩余比例，
	// 比例回升（窗口被重置/刷新）时触发通知。
	QuotaMonitorEnabled bool `json:"quotaMonitorEnabled"`
	// AccountStrategy 是多账号选号策略：
	//   first        —— 固定用列表首个可用账号（主备，默认，行为最可预期）
	//   round-robin  —— 依次轮询，请求均匀分摊
	//   least-used   —— 选剩余额度最多的账号，按实际额度拉平消耗
	AccountStrategy string `json:"accountStrategy"`
}

// 选号策略取值。
const (
	strategyFirst      = "first"
	strategyRoundRobin = "round-robin"
	strategyLeastUsed  = "least-used"
)

// normalizeStrategy 归一化策略值，未知值回落到默认的 first。
func normalizeStrategy(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case strategyRoundRobin:
		return strategyRoundRobin
	case strategyLeastUsed:
		return strategyLeastUsed
	default:
		return strategyFirst
	}
}

func defaultSettings() Settings {
	return Settings{
		Enabled:         false,
		Accounts:        []Account{},
		DisabledModels:  []string{},
		ModelAliases:    map[string]string{},
		AccountStrategy: strategyFirst,
	}
}

// modelPrefix 返回归一化的对外模型前缀（去空白；空串表示不加前缀）。
func (s *Service) modelPrefix() string {
	return strings.TrimSpace(s.Settings().ModelPrefix)
}

// prefixModel 把内部模型 ID 加上对外前缀，空前缀时原样返回。
// 用于模型列表暴露（linkCreate 写入网关端点 models、/v1/models 响应）。
func (s *Service) prefixModel(id string) string {
	p := s.modelPrefix()
	if p == "" {
		return id
	}
	return p + id
}

// stripModelPrefix 剥掉请求模型名上的本插件前缀（不命中或空前缀时原样返回）。
// 用于 OpenAI/Anthropic 兼容转发入口，把对外模型名还原为内部模型 ID 再进别名反查。
func (s *Service) stripModelPrefix(id string) string {
	p := s.modelPrefix()
	if p == "" {
		return id
	}
	return strings.TrimPrefix(id, p)
}

// prefixModelNames 批量对模型清单加前缀（跳过禁用模型由调用方处理）。
func (s *Service) prefixModelNames(ids []string) []string {
	p := s.modelPrefix()
	if p == "" {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, p+id)
	}
	return out
}

// remapPrefixedName 把模型名从旧前缀命名空间迁移到新前缀命名空间：
// 先剥掉旧前缀，再套上新前缀。用于前缀变更时同步 model_mappings 的 key
// 与 disabled_models 里的模型名，保持与 models 列表同一命名空间。
func remapPrefixedName(name, oldPrefix, newPrefix string) string {
	if oldPrefix != "" {
		name = strings.TrimPrefix(name, oldPrefix)
	}
	if newPrefix != "" {
		name = newPrefix + name
	}
	return name
}

// Notifier 是 antigravity 向外部通知系统上报事件的最小接口。
// 各模块自行声明同构接口避免包级循环依赖，由 server 注入实现。
type Notifier interface {
	Trigger(ctx context.Context, sourceModule, eventType string, eventData map[string]interface{}) error
}

// Service 是 Antigravity 插件后端：OAuth 授权、多账号 token 管理、Claude→Gemini 转发。
type Service struct {
	cfg   config.Config
	store *database.Store

	mu       sync.RWMutex
	settings Settings

	// rr 是 round-robin 策略的轮询游标（按原始列表下标锚定）。
	rr accountpick.Cursor

	// 账号失败冷却：email → 冷却截止时刻。上游返回可重试错误（429/5xx/网络）
	// 后被写入，选号时跳过。纯内存态：重启即清空。
	cooldownMu    sync.Mutex
	cooldownUntil map[string]time.Time

	// quotaSnap 是「账号 email → 剩余额度」的选号权重快照，供 least-used 策略使用。
	// 由配额查询与后台刷新共同维护，读路径不查库。
	quotaSnap *accountpick.Snapshot

	// externalPool 是独立代理池选择器（server 注入）。
	externalPool ProxyPoolSelector

	// notifier 是外部通知系统注入（server 注入）。
	notifier Notifier

	// quotaMonitorOnce 保证配额监控后台循环只启动一次。
	quotaMonitorOnce sync.Once
	// autoRefreshOnce 保证 token 自动续期循环只启动一次。
	autoRefreshOnce sync.Once
	// quotaPrevMu 保护 quotaPrev；quotaPrev 记录 邮箱+窗口 → 上次剩余比例快照。
	quotaPrevMu sync.Mutex
	quotaPrev   map[string]float64

	// callMu 保护调用计数持久化状态：callCounts 是自上次落盘以来的未落盘增量，
	// callBase 是已落盘累计基线（进程启动时从 DB 恢复）。
	callMu        sync.Mutex
	callCounts    map[string]int64
	callBase      map[string]int64
	callFlushOnce sync.Once

	// 实际用量：内存增量按「站点时区日期 × 账号 × 模型」累加，定期落盘。
	usageMu      sync.Mutex
	usagePending map[usageKey]*usageDelta

	// 站点时区缓存（避免每个请求都开库读设置）。
	locMu      sync.Mutex
	locCache   *time.Location
	locCacheAt time.Time

	// modelVariantMu 保护 modelVariants：基础模型名 → 可选思考档位后缀（从高到低）。
	// 由 fetchExposedModels 在拉取模型目录（并集）时刷新；请求路由时把对外暴露的
	// 基础名解析回具体上游变体 ID。
	modelVariantMu sync.RWMutex
	modelVariants  map[string][]string
}

// SetNotifier 注入外部通知系统。
func (s *Service) SetNotifier(n Notifier) {
	s.notifier = n
}

// ProxyPoolSelector 复用独立代理池插件选择能力（server 注入）。
type ProxyPoolSelector interface {
	SelectProxy(ctx context.Context, poolID, sessionKey string) (string, error)
}

// SetProxyPoolSelector 注入独立代理池选择器。
func (s *Service) SetProxyPoolSelector(sel ProxyPoolSelector) {
	s.externalPool = sel
}

// New 构造服务并加载持久化设置。
func New(cfg config.Config) *Service {
	s := &Service{
		cfg:           cfg,
		store:         database.New(cfg),
		callCounts:    map[string]int64{},
		callBase:      map[string]int64{},
		usagePending:  map[usageKey]*usageDelta{},
		cooldownUntil: map[string]time.Time{},
		quotaSnap:     accountpick.NewSnapshot(),
		modelVariants: map[string][]string{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if db, err := s.open(ctx); err == nil {
		s.loadSettings(ctx, db)
		db.Close()
	}
	return s
}

func (s *Service) open(ctx context.Context) (*sql.DB, error) {
	db, err := s.store.Open(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS antigravity_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		data TEXT NOT NULL
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("antigravity ensure schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS antigravity_call_stats (
		email TEXT PRIMARY KEY,
		count INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("antigravity ensure call stats schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS antigravity_usage_daily (
		day TEXT NOT NULL,
		email TEXT NOT NULL,
		model TEXT NOT NULL,
		requests INTEGER NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (day, email, model)
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("antigravity ensure usage schema: %w", err)
	}
	return db, nil
}

func (s *Service) loadSettings(ctx context.Context, db *sql.DB) {
	row := db.QueryRowContext(ctx, `SELECT data FROM antigravity_settings WHERE id = 1`)
	var raw string
	if err := row.Scan(&raw); err != nil {
		cfg := defaultSettings()
		s.mu.Lock()
		s.settings = cfg
		s.mu.Unlock()
		data, _ := secure.EncryptJSON(cfg)
		_, _ = db.ExecContext(ctx, `INSERT INTO antigravity_settings (id, data) VALUES (1, ?)`, data)
		return
	}
	var cfg Settings
	if secure.IsEncrypted(raw) {
		if err := secure.DecryptJSON(raw, &cfg); err != nil {
			cfg = defaultSettings()
		}
	} else {
		// 兼容存量明文行（升级前以明文 JSON 存储）：解密失败路径由 EncryptJSON 归位明文时覆盖。
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			cfg = defaultSettings()
		}
		// 存量明文迁移为加密存储（尽力而为，失败不影响读取）。
		if enc, err := secure.EncryptJSON(cfg); err == nil {
			_, _ = db.ExecContext(ctx, `UPDATE antigravity_settings SET data = ? WHERE id = 1`, enc)
		}
	}
	if cfg.Accounts == nil {
		cfg.Accounts = []Account{}
	}
	if cfg.DisabledModels == nil {
		cfg.DisabledModels = []string{}
	}
	if cfg.EnabledModels != nil {
		cfg.EnabledModels = normalizeEnabledModels(cfg.EnabledModels)
	}
	if cfg.ModelAliases == nil {
		cfg.ModelAliases = map[string]string{}
	}
	cfg.AccountStrategy = normalizeStrategy(cfg.AccountStrategy)
	s.mu.Lock()
	s.settings = cfg
	s.mu.Unlock()
	s.loadCallStats(db)
	if cfg.Enabled {
		go s.syncEndpointModels()
	}
}

// Settings 返回当前设置的只读副本。
func (s *Service) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.settings
	out.Accounts = append([]Account(nil), s.settings.Accounts...)
	out.DisabledModels = append([]string(nil), s.settings.DisabledModels...)
	if s.settings.EnabledModels != nil {
		out.EnabledModels = append([]string{}, s.settings.EnabledModels...)
	}
	out.ModelAliases = make(map[string]string, len(s.settings.ModelAliases))
	for k, v := range s.settings.ModelAliases {
		out.ModelAliases[k] = v
	}
	return out
}

// resolveUpstreamModel 把外部客户端请求的模型名反查回上游 ID。
//
// 顺序：① 剥掉插件前缀；② 命中 ModelAliases（value == requested）直接返回上游 ID；
// ③ 若是被折叠的「基础模型名」，按请求的思考档位解析回具体上游变体
// （如 gemini-4-hydrogen + effort=low → gemini-4-hydrogen-low，缺省 high）；
// ④ 都不命中则原样返回（未配别名或本来就是上游 ID）。
func (s *Service) resolveUpstreamModel(requested, level string) string {
	requested = strings.TrimSpace(s.stripModelPrefix(requested))
	if requested == "" {
		return requested
	}
	for upstreamID, alias := range s.Settings().ModelAliases {
		if strings.TrimSpace(alias) != "" && alias == requested {
			return upstreamID
		}
	}
	if upstream := s.resolveThinkingVariant(requested, level); upstream != "" {
		return upstream
	}
	return requested
}

// requestThinkingLevel 从 Claude 请求里取出请求方指定的思考档位（effort 优先，
// 与引擎 buildGenerationConfig 的口径一致）。
func requestThinkingLevel(req *engineag.ClaudeRequest) string {
	if req == nil {
		return ""
	}
	if req.OutputConfig != nil && strings.TrimSpace(req.OutputConfig.Effort) != "" {
		return req.OutputConfig.Effort
	}
	if req.Thinking != nil && strings.TrimSpace(req.Thinking.Level) != "" {
		return req.Thinking.Level
	}
	return ""
}

// normalizeThinkingLevel 把请求里的档位名归一化到上游后缀档位之一；未指定返回空串。
func normalizeThinkingLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "xhigh", "x-high":
		return "xhigh"
	case "high":
		return "high"
	case "medium":
		return "medium"
	case "low", "minimal":
		return "low"
	}
	return ""
}

// resolveThinkingVariant 把被折叠的基础模型名解析回具体上游变体 ID。
// 不是折叠底座时返回空串；档位未指定或该档位不存在时回落到默认档位（优先 high）。
func (s *Service) resolveThinkingVariant(base, level string) string {
	s.modelVariantMu.RLock()
	levels := s.modelVariants[strings.ToLower(strings.TrimSpace(base))]
	s.modelVariantMu.RUnlock()
	if len(levels) == 0 {
		return ""
	}
	if want := normalizeThinkingLevel(level); want != "" {
		for _, l := range levels {
			if l == want {
				return base + "-" + want
			}
		}
	}
	for _, l := range levels {
		if l == "high" {
			return base + "-high"
		}
	}
	return base + "-" + levels[0]
}

// variantLevelsFor 返回某基础模型名的可选档位（只读）。
func (s *Service) variantLevelsFor(base string) []string {
	s.modelVariantMu.RLock()
	levels := s.modelVariants[strings.ToLower(strings.TrimSpace(base))]
	s.modelVariantMu.RUnlock()
	return append([]string(nil), levels...)
}

// setModelVariants 刷新「基础模型名 → 可选档位」缓存（拉取模型目录时调用）。
func (s *Service) setModelVariants(variants map[string][]string) {
	if variants == nil {
		variants = map[string][]string{}
	}
	s.modelVariantMu.Lock()
	s.modelVariants = variants
	s.modelVariantMu.Unlock()
}

// aliasForUpstream 返回上游模型 ID 配置的对外别名；未配置返回空串。
func (s *Service) aliasForUpstream(upstreamID string) string {
	alias := s.Settings().ModelAliases[upstreamID]
	return strings.TrimSpace(alias)
}

// SaveSettings 校验并持久化设置。
func (s *Service) SaveSettings(ctx context.Context, next Settings) error {
	if next.Accounts == nil {
		next.Accounts = []Account{}
	}
	if next.DisabledModels == nil {
		next.DisabledModels = []string{}
	}
	if next.ModelAliases == nil {
		next.ModelAliases = map[string]string{}
	}
	currentEnabled := s.Settings().EnabledModels
	if next.EnabledModels == nil && currentEnabled != nil {
		next.EnabledModels = append([]string{}, currentEnabled...)
	}
	if next.EnabledModels != nil {
		next.EnabledModels = normalizeEnabledModels(next.EnabledModels)
	}
	next.AccountStrategy = normalizeStrategy(next.AccountStrategy)
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	enc, err := secure.EncryptJSON(next)
	if err != nil {
		return fmt.Errorf("antigravity settings encrypt: %w", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO antigravity_settings (id, data) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data`, enc); err != nil {
		return err
	}
	s.mu.Lock()
	oldPrefix := s.settings.ModelPrefix
	s.settings = next
	s.mu.Unlock()
	if next.ModelPrefix != oldPrefix {
		// 前缀变更后同步已链接网关端点的模型名单、映射与启用状态。
		s.refreshLinkedEndpointModels(ctx, oldPrefix)
	} else {
		s.syncLinkedEndpointStored(ctx)
	}
	return nil
}

// refreshLinkedEndpointModels 把「前缀 + 引擎模型」后的模型名单写回已链接的网关端点，
// 并把 model_mappings 的 key 与 disabled_models 里的模型名从旧前缀迁移到新前缀，
// 保持三列命名空间一致。未链接/不存在时静默跳过；失败不影响设置保存。
func (s *Service) refreshLinkedEndpointModels(ctx context.Context, oldPrefix string) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	s.ensureEndpointEnabledColumn(ctx, db)

	newPrefix := s.modelPrefix()
	// 只有上游拉取成功才用「新前缀 + 最新模型」覆盖模型名单；拉取失败（端点不稳定）
	// 时保留库中已有模型并把旧前缀迁移到新前缀，避免一次瞬时故障把真实模型列表
	// 覆盖成硬编码兜底（defaultModelNames）或空列表。
	rawNames := s.fetchModelNamesNoFallback(ctx)

	// 读取当前模型映射与模型列表，做前缀迁移（别名 value 不受前缀影响，保留不动）。
	var modelsRaw, mappingsRaw sql.NullString
	_ = db.QueryRowContext(ctx, `
		SELECT models, model_mappings FROM modelhub_endpoints WHERE id = ?`,
		linkedEndpointID).Scan(&modelsRaw, &mappingsRaw)

	if len(rawNames) == 0 && modelsRaw.Valid && modelsRaw.String != "" && modelsRaw.String != "[]" {
		var existing []string
		if json.Unmarshal([]byte(modelsRaw.String), &existing) == nil && len(existing) > 0 {
			rawNames = make([]string, 0, len(existing))
			for _, name := range existing {
				migrated := remapPrefixedName(name, oldPrefix, newPrefix)
				// 迁移到新前缀后再剥掉前缀，得到稳定的上游原始 ID 集合。
				rawNames = append(rawNames, strings.TrimPrefix(migrated, newPrefix))
			}
		}
	}

	st := s.Settings()
	allModels := s.prefixModelNames(rawNames)
	enabledRaw := enabledRawIDs(st, rawNames)
	enabledModels := s.prefixModelNames(enabledRaw)
	disabledModels := subtractModelNames(allModels, enabledModels)
	modelsJSON, _ := json.Marshal(allModels)
	enabledJSON, _ := json.Marshal(enabledModels)
	disabledJSON, _ := json.Marshal(disabledModels)

	mappings := map[string]string{}
	if mappingsRaw.Valid && mappingsRaw.String != "" {
		_ = json.Unmarshal([]byte(mappingsRaw.String), &mappings)
	}
	migratedMappings := make(map[string]string, len(mappings))
	for real, alias := range mappings {
		migratedMappings[remapPrefixedName(real, oldPrefix, newPrefix)] = alias
	}
	mappingsJSON, _ := json.Marshal(migratedMappings)

	_, _ = db.ExecContext(ctx, `
		UPDATE modelhub_endpoints SET models = ?, enabled_models = ?, disabled_models = ?, model_mappings = ?, last_checked = ? WHERE id = ?`,
		string(modelsJSON), string(enabledJSON), string(disabledJSON), string(mappingsJSON),
		time.Now().UTC().Format(time.RFC3339), linkedEndpointID)
}

// syncLinkedEndpointStored 不访问上游，仅按当前设置与端点已存的模型目录刷新
// enabled_models / disabled_models（模型开关变更时用）。
func (s *Service) syncLinkedEndpointStored(ctx context.Context) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	s.ensureEndpointEnabledColumn(ctx, db)

	var modelsRaw sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT models FROM modelhub_endpoints WHERE id = ?`, linkedEndpointID).Scan(&modelsRaw); err != nil {
		return
	}
	allModels := []string{}
	if modelsRaw.Valid && modelsRaw.String != "" {
		_ = json.Unmarshal([]byte(modelsRaw.String), &allModels)
	}
	st := s.Settings()
	prefix := strings.TrimSpace(st.ModelPrefix)
	rawNames := make([]string, 0, len(allModels))
	for _, name := range allModels {
		if prefix != "" {
			name = strings.TrimPrefix(name, prefix)
		}
		rawNames = append(rawNames, name)
	}
	enabledRaw := enabledRawIDs(st, rawNames)
	enabledModels := s.prefixModelNames(enabledRaw)
	disabledModels := subtractModelNames(allModels, enabledModels)
	enabledJSON, _ := json.Marshal(enabledModels)
	disabledJSON, _ := json.Marshal(disabledModels)
	_, _ = db.ExecContext(ctx, `
		UPDATE modelhub_endpoints SET enabled_models = ?, disabled_models = ?, last_checked = ? WHERE id = ?`,
		string(enabledJSON), string(disabledJSON), time.Now().UTC().Format(time.RFC3339), linkedEndpointID)
}

// externalSelector 返回注入的独立代理池选择器。
func (s *Service) externalSelector() ProxyPoolSelector {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.externalPool
}

// resolveProxy 从设置解析出口代理；空表示直连。
func (s *Service) resolveProxy(ctx context.Context) (string, error) {
	st := s.Settings()
	if st.ProxyPoolID == "" {
		return "", nil
	}
	sel := s.externalSelector()
	if sel == nil {
		return "", fmt.Errorf("代理池已配置但未初始化选择器")
	}
	p, err := sel.SelectProxy(ctx, st.ProxyPoolID, "")
	if err != nil {
		applog.Warn(ctx, "antigravity", "proxy pool select failed, refusing direct fallback", "pool", st.ProxyPoolID, "error", err.Error())
		return "", fmt.Errorf("代理池无可用出口: %w", err)
	}
	if strings.TrimSpace(p) == "" {
		applog.Warn(ctx, "antigravity", "proxy pool returned empty exit, refusing direct fallback", "pool", st.ProxyPoolID)
		return "", fmt.Errorf("代理池无可用出口")
	}
	return p, nil
}

// incrementCall 记录一次账号被选中处理推理请求（计入未落盘增量，定期合并落库）。
func (s *Service) incrementCall(email string) {
	if email == "" {
		return
	}
	s.callMu.Lock()
	defer s.callMu.Unlock()
	if s.callCounts == nil {
		s.callCounts = map[string]int64{}
	}
	s.callCounts[email]++
}

// callCount 返回账号持久化的累计调用次数 = 已落盘基线 + 未落盘增量。
func (s *Service) callCount(email string) int64 {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	return s.callBase[email] + s.callCounts[email]
}

// loadCallStats 从 DB 恢复已落盘的调用累计基线。
func (s *Service) loadCallStats(db *sql.DB) {
	rows, err := db.Query(`SELECT email, count FROM antigravity_call_stats`)
	if err != nil {
		return
	}
	defer rows.Close()
	base := map[string]int64{}
	for rows.Next() {
		var email string
		var c int64
		if rows.Scan(&email, &c) == nil {
			base[email] = c
		}
	}
	s.callMu.Lock()
	s.callBase = base
	s.callMu.Unlock()
}

// flushCallStats 把未落盘增量合并进 DB，并同步进内存基线。
// 逐条 UPSERT 累加，避免先读后写在并发下丢增量。
func (s *Service) flushCallStats(ctx context.Context) {
	s.callMu.Lock()
	if len(s.callCounts) == 0 {
		s.callMu.Unlock()
		return
	}
	pend := s.callCounts
	s.callCounts = map[string]int64{}
	s.callMu.Unlock()

	db, err := s.open(ctx)
	if err != nil {
		// 落库失败时把增量放回，等待下轮重试，避免计数丢失。
		s.callMu.Lock()
		for k, v := range pend {
			s.callCounts[k] += v
		}
		s.callMu.Unlock()
		return
	}
	defer db.Close()
	for email, delta := range pend {
		_, _ = db.ExecContext(ctx, `
			INSERT INTO antigravity_call_stats (email, count) VALUES (?, ?)
			ON CONFLICT(email) DO UPDATE SET count = count + excluded.count`, email, delta)
	}
	s.callMu.Lock()
	for k, v := range pend {
		s.callBase[k] += v
	}
	s.callMu.Unlock()
}

// callStatsFlushInterval 是调用次数定期落盘的周期。
const callStatsFlushInterval = time.Minute

// StartCallStatsFlush 启动调用次数定期落盘；ctx 取消时做最后一次落盘后退出。
func (s *Service) StartCallStatsFlush(ctx context.Context) {
	s.callFlushOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(callStatsFlushInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					s.flushCallStats(context.Background())
					s.flushUsage(context.Background())
				case <-ctx.Done():
					s.flushCallStats(context.Background())
					s.flushUsage(context.Background())
					return
				}
			}
		}()
	})
}

// forwardBaseURL 返回转发端点。
//
// 旧实现按 planType 在 prod / daily 之间切换，但上游（CLIProxyAPI）已确认消费级
// 凭据统一落在 daily，且曾经「按套餐切端点」会让同一账号在不同端点上拿到互相
// 不兼容的模型授权。现在固定用 ForwardBaseURLs 的首项（daily），prod 仅作为
// 引擎内部的降级候选，不在转发路径上做每次请求的二选一。
func forwardBaseURL(_ *Account) string {
	urls := engineag.ForwardBaseURLs()
	if len(urls) == 0 {
		return engineag.BaseURL
	}
	return urls[0]
}

// ensureFreshToken 返回有效 access_token；过期则用 refresh_token 刷新并落库。
// 刷新失败时把原因写回账号的 LastError（供前端展示），成功时清空。
func (s *Service) ensureFreshToken(ctx context.Context, acc *Account) (string, error) {
	if strings.TrimSpace(acc.AccessToken) != "" && acc.ExpiresAt > time.Now().Unix()+int64(tokenExpiringWindow.Seconds()) {
		return acc.AccessToken, nil
	}
	if strings.TrimSpace(acc.RefreshToken) == "" {
		return "", fmt.Errorf("账号 %s token 已过期且无 refresh_token", acc.Email)
	}
	agClient, err := engineag.NewClient("")
	if err != nil {
		return "", err
	}
	tok, err := agClient.RefreshToken(ctx, acc.RefreshToken)
	if err != nil {
		// 刷新失败：持久化原因，让前端状态列能显示「需重新授权」而非绿色「可用」。
		// 只写 LastError，不动凭据字段，避免把并发刷新出的新 token 回退成旧值。
		_ = s.persistAccount(ctx, acc.Email, &credentialUpdate{LastError: err.Error()})
		return "", fmt.Errorf("刷新 token 失败: %w", err)
	}
	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return "", fmt.Errorf("刷新 token 返回空")
	}
	newExpires := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	if tok.ExpiresIn <= 0 {
		newExpires = time.Now().Add(50 * time.Minute).Unix()
	}
	acc.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		acc.RefreshToken = tok.RefreshToken
	}
	acc.ExpiresAt = newExpires
	acc.LastError = ""
	if err := s.persistAccount(ctx, acc.Email, &credentialUpdate{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAt:    newExpires,
		LastError:    "",
	}); err != nil {
		// 落库失败不阻断本次请求。
		return tok.AccessToken, nil
	}
	return tok.AccessToken, nil
}

// hasAuthorizedAccounts 是否至少有一个可用账号。
func (s *Service) hasAuthorizedAccounts() bool {
	return s.pickAccount() != nil
}

// accountCount 返回已授权账号数量。
func (s *Service) accountCount() int {
	return len(s.Settings().Accounts)
}

// ForwardClaude 转发单次 Claude Messages 请求到 Antigravity 上游。
// stream=true 时 writes 直接输出 SSE；否则收集完整响应返回。
// 失败时按选号策略换号重试（最多 maxAccountAttempts 个账号）。
func (s *Service) ForwardClaude(ctx context.Context, w http.ResponseWriter, body []byte, stream bool) error {
	st := s.Settings()
	if !st.Enabled {
		return fmt.Errorf("插件未启用")
	}
	var claudeReq engineag.ClaudeRequest
	if err := json.Unmarshal(body, &claudeReq); err != nil {
		return fmt.Errorf("请求体解析失败: %w", err)
	}
	if strings.TrimSpace(claudeReq.Model) == "" {
		return fmt.Errorf("缺少 model")
	}
	originalModel := claudeReq.Model
	mappedModel := s.resolveUpstreamModel(claudeReq.Model, requestThinkingLevel(&claudeReq))

	proxyURI, err := s.resolveProxy(ctx)
	if err != nil {
		return err
	}
	agClient, err := engineag.NewClient(proxyURI)
	if err != nil {
		return fmt.Errorf("构造客户端失败: %w", err)
	}

	tried := make(map[string]bool, maxAccountAttempts)
	var lastErr error
	for attempt := 0; attempt < maxAccountAttempts; attempt++ {
		acc, ok := s.pickForRelay(tried)
		if !ok {
			break
		}
		tried[acc.Email] = true
		res := s.attemptClaudeForward(ctx, w, agClient, &acc, &claudeReq, originalModel, mappedModel, stream)
		if res.wrote {
			return res.err
		}
		if res.err == nil {
			s.clearCooldown(acc.Email)
			return nil
		}
		lastErr = res.err
		if !res.retryable {
			return res.err
		}
		s.markCooldown(acc.Email, res.err.Error())
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("尚无可用账号，请先完成 Google 账号授权")
}

// attemptClaudeForward 用指定账号执行一次 Claude Messages 转发；失败且尚未写出
// 任何字节时返回 retryable 供上层换号。
func (s *Service) attemptClaudeForward(ctx context.Context, w http.ResponseWriter, agClient *engineag.Client, acc *Account, claudeReq *engineag.ClaudeRequest, originalModel, mappedModel string, stream bool) attemptResult {
	s.incrementCall(acc.Email)
	opts := engineag.DefaultTransformOptions()
	opts.EnableIdentityPatch = true
	geminiBody, err := engineag.TransformClaudeToGeminiWithOptions(claudeReq, acc.ProjectID, mappedModel, opts)
	if err != nil {
		return attemptResult{err: fmt.Errorf("请求转换失败: %w", err)}
	}

	action := "generateContent"
	if stream {
		action = "streamGenerateContent"
	}
	freshToken, err := s.ensureFreshToken(ctx, acc)
	if err != nil {
		return attemptResult{retryable: true, err: fmt.Errorf("获取访问凭证失败: %w", err)}
	}
	req, err := engineag.NewAPIRequestWithURL(ctx, forwardBaseURL(acc), action, freshToken, geminiBody)
	if err != nil {
		return attemptResult{err: fmt.Errorf("构造上游请求失败: %w", err)}
	}

	resp, err := agClient.Do(req)
	if err != nil {
		return attemptResult{retryable: true, err: fmt.Errorf("上游请求失败: %w", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		ue := classifyUpstream(resp.StatusCode, string(b))
		return attemptResult{retryable: ue.retryable, err: ue}
	}

	if !stream {
		full, err := io.ReadAll(resp.Body)
		if err != nil {
			return attemptResult{err: fmt.Errorf("读取上游响应失败: %w", err)}
		}
		claudeOut, usage, err := engineag.TransformGeminiToClaude(full, originalModel)
		if err != nil {
			return attemptResult{err: fmt.Errorf("响应转换失败: %w", err)}
		}
		if usage != nil {
			s.recordUsage(acc.Email, mappedModel, int64(usage.InputTokens), int64(usage.OutputTokens), int64(usage.CacheReadInputTokens))
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(claudeOut); err != nil {
			return attemptResult{wrote: true, err: err}
		}
		return attemptResult{}
	}

	// 必须带 X-Accel-Buffering: no —— 否则 openresty 会缓冲 SSE，
	// 长时间无字节后按 read timeout 给客户端返回 504（见 stream_writer.go）。
	setStreamHeaders(w)
	// 统一用 sseStreamWriter 写回：加写锁、延长写超时、周期性发 ping 保活。
	sw := newSSEStreamWriter(w)
	stopPing := sw.startPing(ctx)
	defer stopPing()
	processor := engineag.NewStreamingProcessor(originalModel)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	inTok, outTok := 0, 0
	// 上下文缓存同样要累计：Claude 口径的 input_tokens 不含 cache_read，
	// 此前这里也丢弃了 cache 字段，导致走 Anthropic 直通路径的请求缓存恒为 0。
	// 注：cache_creation（写入量）在这条路径上不落库，故不单独累计。
	cacheReadTok := 0
	wrote := false
	for scanner.Scan() {
		line := scanner.Text()
		event := processor.ProcessLine(line)
		if len(event) > 0 {
			wrote = true
			// 从 Claude SSE 事件里累计 token 用量（message_start 的 input_tokens /
			// message_delta 的 output_tokens / cache_* 字段），流结束后记账。
			if u, ok := extractClaudeStreamUsage(event); ok {
				if u.InputTokens > 0 {
					inTok = u.InputTokens
				}
				if u.OutputTokens > 0 {
					outTok = u.OutputTokens
				}
				if u.CacheReadTokens > 0 {
					cacheReadTok = u.CacheReadTokens
				}
			}
			sw.write(event)
		}
	}
	// 收尾：上游流正常结束或中途被截断时，补发缺失的结束事件（message_delta/message_stop）。
	// Finish 内部对 messageStartSent/messageStopSent 有守卫，正常结束不会产生重复事件。
	if tail, _ := processor.Finish(); len(tail) > 0 {
		sw.write(tail)
	}
	if inTok > 0 || outTok > 0 || cacheReadTok > 0 {
		// 与 OpenAI 兼容路径同口径：记账的 prompt 要包含缓存命中部分，
		// 否则「缓存命中率」会 >100% 被 clamp 成 100%（详见 compat.go 流式路径注释）。
		s.recordUsage(acc.Email, mappedModel, int64(inTok+cacheReadTok), int64(outTok), int64(cacheReadTok))
	}
	if err := scanner.Err(); err != nil {
		if wrote {
			return attemptResult{wrote: true}
		}
		return attemptResult{retryable: true, err: fmt.Errorf("读取上游响应流失败: %w", err)}
	}
	return attemptResult{wrote: wrote}
}

// FetchModels 用指定账号从上游拉取模型列表（已按命名空间过滤）。
//
// 注意：这里**不折叠**思考档位变体，折叠发生在并集之后（fetchExposedModels），
// 因为折叠只需要对外一份，而档位→具体变体的映射要对全部账号取并集后再算。
func (s *Service) FetchModels(ctx context.Context, email string) (map[string]engineag.ModelInfo, error) {
	acc := s.findAccount(email)
	if acc == nil {
		return nil, fmt.Errorf("账号不存在或未授权")
	}
	freshToken, err := s.ensureFreshToken(ctx, acc)
	if err != nil {
		return nil, err
	}
	proxyURI, err := s.resolveProxy(ctx)
	if err != nil {
		return nil, err
	}
	agClient, err := engineag.NewClient(proxyURI)
	if err != nil {
		return nil, err
	}
	models, _, err := agClient.FetchAvailableModels(ctx, freshToken, acc.ProjectID, 8*1024*1024)
	if err != nil {
		return nil, err
	}
	return engineag.FilterExposedModels(models.Models), nil
}

// QuotaView 是账号配额摘要的归一化展示结构。
type QuotaView struct {
	Email    string                     `json:"email"`
	PlanType string                     `json:"planType"`
	Credits  []engineag.AvailableCredit `json:"credits,omitempty"`
	Groups   []engineag.UserQuotaGroup  `json:"groups,omitempty"`
	Raw      map[string]any             `json:"-"`
}

// FetchQuota 拉取指定账号的配额摘要：AI Credits 余额 + bucket 窗口。
func (s *Service) FetchQuota(ctx context.Context, email string) (*QuotaView, error) {
	acc := s.findAccount(email)
	if acc == nil {
		return nil, fmt.Errorf("账号不存在或未授权")
	}
	freshToken, err := s.ensureFreshToken(ctx, acc)
	if err != nil {
		return nil, err
	}
	proxyURI, err := s.resolveProxy(ctx)
	if err != nil {
		return nil, err
	}
	agClient, err := engineag.NewClient(proxyURI)
	if err != nil {
		return nil, err
	}
	view := &QuotaView{Email: acc.Email, PlanType: acc.PlanType}
	loadResp, _, err := agClient.LoadCodeAssist(ctx, freshToken)
	if err == nil && loadResp != nil && loadResp.PaidTier != nil {
		view.Credits = loadResp.GetAvailableCredits()
	} else if err != nil {
		applog.Warn(nil, "antigravity", "拉取 AI Credits 失败", "email", acc.Email, "error", err.Error())
	}
	summary, raw, err := agClient.FetchUserQuotaSummary(ctx, freshToken, acc.ProjectID)
	if err == nil && summary != nil {
		view.Groups = summary.Groups
		view.Raw = raw
	} else if err != nil {
		applog.Warn(nil, "antigravity", "拉取配额窗口失败", "email", acc.Email, "error", err.Error())
	}
	if view.Credits == nil && len(view.Groups) == 0 {
		return nil, fmt.Errorf("上游未返回配额信息")
	}
	// 顺带更新选号额度快照，让 least-used 策略及时感知余额。
	s.recordQuotaSnapshot(view)
	return view, nil
}

// findAccount 按 email 查找账号。
func (s *Service) findAccount(email string) *Account {
	if email == "" {
		return s.pickAccount()
	}
	st := s.Settings()
	for i := range st.Accounts {
		if strings.EqualFold(st.Accounts[i].Email, email) {
			return &st.Accounts[i]
		}
	}
	return nil
}

// tokenExpiringWindow 是「即将过期」的判定窗口：剩余寿命低于它即视为需要提前续期。
// 取值参考上游 access_token 约 1 小时的寿命，留足一次后台刷新周期（5 分钟）的余量。
const tokenExpiringWindow = 30 * time.Minute

// tokenState 依据过期时刻给出 token 状态。
func tokenState(a Account) string {
	if strings.TrimSpace(a.AccessToken) == "" {
		return "unknown"
	}
	if a.ExpiresAt <= 0 {
		return "unknown"
	}
	left := time.Until(time.Unix(a.ExpiresAt, 0))
	if left <= 0 {
		return "expired"
	}
	if left < tokenExpiringWindow {
		return "expiring"
	}
	return "valid"
}

// accountAvailable 表示账号当前是否可用于转发。
// 无凭据、被停用或 access token 已过期都视为不可用；
// ExpiresAt 缺失（tokenState = unknown）仍视为可用，避免误伤缺少过期时刻的旧凭据。
func accountAvailable(a Account) bool {
	if a.Disabled || strings.TrimSpace(a.AccessToken) == "" {
		return false
	}
	return tokenState(a) != "expired"
}

// persistAccount 按 email 合并写回账号的「凭据与错误」字段。
//
// 只覆盖刷新流程自己拥有的字段（AccessToken/RefreshToken/ExpiresAt/LastError），
// 其余字段（Name/PlanType/ProjectID/Disabled）以库内当前值为准 —— 调用方传入的
// acc 往往来自快照，整份回写会把用户刚做的停用/改名操作回退掉。
// 并发安全：读-改-写在同一次持锁内完成，避免两个并发刷新互相覆盖。
func (s *Service) persistAccount(ctx context.Context, email string, tok *credentialUpdate) error {
	s.mu.Lock()
	found := false
	for i := range s.settings.Accounts {
		if strings.EqualFold(s.settings.Accounts[i].Email, email) {
			if tok.AccessToken != "" {
				s.settings.Accounts[i].AccessToken = tok.AccessToken
			}
			if tok.RefreshToken != "" {
				s.settings.Accounts[i].RefreshToken = tok.RefreshToken
			}
			if tok.ExpiresAt > 0 {
				s.settings.Accounts[i].ExpiresAt = tok.ExpiresAt
			}
			s.settings.Accounts[i].LastError = tok.LastError
			found = true
			break
		}
	}
	if !found {
		s.mu.Unlock()
		return fmt.Errorf("账号 %s 不存在", email)
	}
	snapshot := s.settings
	s.mu.Unlock()
	return s.SaveSettings(ctx, snapshot)
}

// credentialUpdate 描述一次 token 刷新的落库结果。
type credentialUpdate struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
	LastError    string
}

// autoRefreshInterval 是后台 token 刷新周期。
const autoRefreshInterval = 5 * time.Minute

// StartAutoRefresh 启动 access token 自动续期。
// 只处理「未停用、有 refresh token、已过期或即将过期」的账号；
// 单个账号失败不阻断其它账号，失败原因写回 LastError 供前端排障。
func (s *Service) StartAutoRefresh(ctx context.Context) {
	s.autoRefreshOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(autoRefreshInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					s.RefreshStaleAccounts(ctx)
					// 选号额度快照：仅在 least-used 策略下刷新，其余策略零开销。
					s.refreshQuotaSnapshots(ctx)
				case <-ctx.Done():
					return
				}
			}
		}()
	})
}

// RefreshStaleAccounts 刷新所有需要续期的账号。
// 失败原因由 ensureFreshToken 内部写回 LastError，这里不重复落库。
func (s *Service) RefreshStaleAccounts(ctx context.Context) {
	for _, a := range s.Settings().Accounts {
		if a.Disabled || strings.TrimSpace(a.RefreshToken) == "" {
			continue
		}
		if tokenState(a) == "valid" {
			continue
		}
		acc := a
		_, _ = s.ensureFreshToken(ctx, &acc)
	}
}

// quotaMonitorInterval 是配额刷新检测的轮询周期。
const quotaMonitorInterval = 15 * time.Minute

// quotaMonitorCycleTimeout 是单轮检测的整体预算，超时即中止不阻塞下一轮。
const quotaMonitorCycleTimeout = 60 * time.Second

// StartVersionDiscovery 启动 Antigravity 客户端版本发现。
//
// 官方 Hub 每次发版都会更新 UA 里的 version 与 changelist，写死版本号会随时间
// 被上游判为旧客户端（2.23.0 以下的客户端拿不到新模型）。这里把刷新交给引擎，
// 装饰器只负责在进程生命周期内启动一次。
func (s *Service) StartVersionDiscovery(ctx context.Context) {
	engineag.StartVersionUpdater(ctx)
}

// StartQuotaMonitor 后台周期性检测各账号配额窗口是否在消耗/刷新。
// 开关（QuotaMonitorEnabled）关闭时静默跳过；进程结束（ctx 取消）时退出。
func (s *Service) StartQuotaMonitor(ctx context.Context) {
	s.quotaMonitorOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(quotaMonitorInterval)
			defer ticker.Stop()
			s.quotaMonitorOnceNow(ctx)
			for {
				select {
				case <-ticker.C:
					s.quotaMonitorOnceNow(ctx)
				case <-ctx.Done():
					return
				}
			}
		}()
	})
}

// quotaMonitorOnceNow 执行一轮配额检测：拉取各账号 bucket 剩余比例，
// 跨轮次对比；剩余比例上升（窗口已刷新/重置）时触发通知。
// 比例下降（消耗中）与持平（冻结）不通知；新出现的窗口 key 只入基线，避免误报。
func (s *Service) quotaMonitorOnceNow(ctx context.Context) {
	if s.notifier == nil {
		return
	}
	st := s.Settings()
	if !st.QuotaMonitorEnabled {
		return
	}

	cycleCtx, cancel := context.WithTimeout(ctx, quotaMonitorCycleTimeout)
	defer cancel()

	// 首轮之前只建基线不通知，避免冷启动误报。
	s.quotaPrevMu.Lock()
	if s.quotaPrev == nil {
		s.quotaPrev = map[string]float64{}
	}
	prev := s.quotaPrev
	firstRound := len(prev) == 0
	s.quotaPrevMu.Unlock()

	now := map[string]float64{}
	eligible := 0
	failed := 0
	for _, acc := range st.Accounts {
		if acc.Disabled || strings.TrimSpace(acc.AccessToken) == "" || strings.TrimSpace(acc.ProjectID) == "" {
			continue
		}
		eligible++
		view, err := s.FetchQuota(cycleCtx, acc.Email)
		if err != nil || view == nil {
			failed++
			continue
		}
		for _, g := range view.Groups {
			for _, b := range g.Buckets {
				if b.RemainingFraction == nil {
					continue
				}
				key := acc.Email + "\x00" + b.Window + "\x00" + b.DisplayName
				now[key] = *b.RemainingFraction
			}
		}
	}
	if failed > 0 {
		applog.Warn(nil, "antigravity", "本轮配额检测存在拉取失败账号", "failed", failed, "total", eligible)
	}

	if firstRound || len(now) == 0 {
		s.quotaPrevMu.Lock()
		for k, v := range now {
			s.quotaPrev[k] = v
		}
		s.quotaPrevMu.Unlock()
		return
	}

	changed := map[string]float64{}
	s.quotaPrevMu.Lock()
	for k, cur := range now {
		last, ok := s.quotaPrev[k]
		if !ok {
			continue
		}
		// 值上升 = 窗口已刷新；值不变 = 冻结（额度未用时间浪费）；下降 = 消耗中。
		if cur-last > 0.0001 {
			changed[k] = cur
		}
	}
	s.quotaPrev = now
	s.quotaPrevMu.Unlock()

	for k, cur := range changed {
		parts := strings.Split(k, "\x00")
		if len(parts) != 3 {
			continue
		}
		email, window, displayName := parts[0], parts[1], parts[2]
		label := displayName
		if label == "" {
			label = window
		}
		if label == "" {
			label = "配额窗口"
		}
		s.notifier.Trigger(ctx, "antigravity", "quota_window_refreshed", map[string]interface{}{
			"email":             email,
			"window":            window,
			"displayName":       displayName,
			"remainingFraction": cur,
		})
		applog.Info(nil, "antigravity", "配额窗口已刷新", "email", email, "window", label, "remaining_fraction", cur)
	}
}

// syncEndpointModels 在插件启动后异步同步模型列表到网关端点表（models 完整目录与
// enabled_models 白名单）。
func (s *Service) syncEndpointModels() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	modelsMap := s.fetchExposedModels(ctx)
	if len(modelsMap) == 0 {
		return
	}
	rawNames := make([]string, 0, len(modelsMap))
	for id := range modelsMap {
		rawNames = append(rawNames, id)
	}
	sort.Strings(rawNames)
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	s.ensureEndpointEnabledColumn(ctx, db)
	st := s.Settings()
	allModels := s.prefixModelNames(rawNames)
	enabledModels := s.prefixModelNames(enabledRawIDs(st, rawNames))
	disabledModels := subtractModelNames(allModels, enabledModels)
	modelsJSON, _ := json.Marshal(allModels)
	enabledJSON, _ := json.Marshal(enabledModels)
	disabledJSON, _ := json.Marshal(disabledModels)
	_, _ = db.ExecContext(ctx, `
		UPDATE modelhub_endpoints SET models = ?, enabled_models = ?, disabled_models = ?, last_checked = ? WHERE id = ?`,
		string(modelsJSON), string(enabledJSON), string(disabledJSON),
		time.Now().UTC().Format(time.RFC3339), linkedEndpointID)
}
