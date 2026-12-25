// Package workbuddy 实现模型网关「插件中心」的 WorkBuddy 插件：把腾讯 CodeBuddy
// （copilot.tencent.com）封装成 OpenAI 兼容上游，管理面挂在 /api/workbuddy，
// 中继面挂在 /api/workbuddy/v1（仅本机回环，供网关转发）。
//
// 设计来源：CLIProxyAPI 的 c-shared 插件 workbuddy-cliproxy
// （https://github.com/LiuJiaCheng11/workbuddy-cliproxy，原始设计归属 Sliverkiss）。
// 本项目是内嵌 Go 进程架构，不加载 .so/.dll，故按其记录的上游协议事实原生实现。
// 上游协议细节集中在 upstream.go，其余文件只做本地编排。
//
// 目录结构、表命名、link/前缀语义与同类插件保持一致，便于统一维护与卸载。
package workbuddy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/accountpick"
	"github.com/iwvw/api-monitor/backend-go/internal/config"
	"github.com/iwvw/api-monitor/backend-go/internal/database"
)

// internalKey 是插件内部固定调用密钥：仅在本机回环转发时注入，用于通过
// /api/workbuddy/v1 的内部校验，用户无需为插件配置任何访问密钥。
const internalKey = "sk-workbuddy-internal"

// Settings 是 WorkBuddy 插件的持久化配置。
type Settings struct {
	// Enabled 总开关；关闭时上游调用与网关接入都拒绝服务。
	Enabled bool `json:"enabled"`
	// ModelPrefix 对外模型名统一前缀（如 "wb-"）：模型列表暴露的名字带此前缀，
	// 转发时剥掉前缀再交给上游；空串表示不加前缀。
	ModelPrefix string `json:"modelPrefix,omitempty"`
	// ProxyPoolID 引用独立代理池插件的池；为空表示直连。
	ProxyPoolID string `json:"proxyPoolId,omitempty"`
	// DisabledModels 是旧黑名单字段，保留兼容；启停判定以 EnabledModels 为准。
	DisabledModels []string `json:"disabledModels"`
	// EnabledModels 是模型启用白名单（对外名，含前缀）。nil 表示尚未初始化，
	// 首次拿到目录时生成并持久化；空数组表示全部停用。
	EnabledModels []string `json:"enabledModels"`
	// AutoCheckin 每日自动签到开关（站点时区 9 点与 21 点各一次，含连登管家）。
	// 指针语义：nil 视为开启（缺省开启），显式 false 才关闭——与 lobsterai 一致。
	AutoCheckin *bool `json:"autoCheckin,omitempty"`
	// AutoActivity 每日自动活跃上报开关（站点时区 10 点一次）。
	AutoActivity *bool `json:"autoActivity,omitempty"`
	// AccountStrategy 是多账号选号策略：
	//   least-consumed —— 站点时区「今天已消耗 credit 最少」（默认；按实际计费额度拉平）
	//   first          —— 固定用列表首个可用账号（主备，行为最可预期）
	//   round-robin    —— 依次轮询，请求均匀分摊
	//   priority       —— 上述任一策略 + 「账号 × 模型」计费优先级（免费模型优先走免费区域）
	AccountStrategy string `json:"accountStrategy"`
	// DisabledStrategies 是「不推荐 / 不想让人误选」的策略（取值为 normalizeStrategy
	// 的规范值，见 strategy* 常量）。只影响前端下拉能否**新选**，已保存的
	// AccountStrategy 不受影响（历史值照常生效），避免隐藏偏好顺手改掉现网配置。
	DisabledStrategies []string `json:"disabledStrategies,omitempty"`
	// CompressUpstream 控制「本插件 → 上游」的请求体是否 gzip 压缩。
	// 长上下文对话的请求体常达数百 KB ~ 数 MB，而这类文本（代码/日志/JSON）
	// 压缩比普遍在 10x 以上；上游会照常解压（已实测 gzip/deflate 行为，见
	// upstream_compress.go）。指针语义：nil 视为开启（缺省开启），
	// 显式 false 才关闭——上游若某天改校验口径可就地关掉，不必发版。
	CompressUpstream *bool `json:"compressUpstream,omitempty"`
	// Accounts 扫码登录产生的账号凭据。含 token，仅服务端可见，
	// 下发前端前必须经 toAccountView() 脱敏。
	Accounts []Account `json:"accounts"`
}

// 选号策略取值。默认 least-consumed：这是本插件唯一带真实计费语义的策略，
// 也是改造前的既有行为，保持为默认以免默认行为退化。
const (
	strategyLeastConsumed = "least-consumed"
	strategyFirst         = "first"
	strategyRoundRobin    = "round-robin"
	// strategyPriority 在「常用策略」的结果之上再加一层「账号 × 模型」计费优先级：
	// 同一模型若在某个区域的目录里是免费的（倍率 0 或免费促销），就把请求先交给
	// 该区域的账号，免费通道不可用时再退回普通策略。详见 priorityselect.go。
	strategyPriority = "priority"
)

// normalizeStrategy 归一化策略值，未知值回落到默认的 least-consumed。
func normalizeStrategy(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case strategyFirst:
		return strategyFirst
	case strategyRoundRobin:
		return strategyRoundRobin
	case strategyPriority:
		return strategyPriority
	default:
		return strategyLeastConsumed
	}
}

// allowedStrategies 返回当前「可以永久选用」的策略。
// DisabledStrategies 里的值只控制前端能否**新选**，历史已选中的值照常生效
// （见 normalizeStrategy），避免用户把偏好藏起来之后现有配置被迫回退到默认。
func (s *Settings) allowedStrategies() map[string]bool {
	disabled := map[string]bool{}
	for _, v := range s.DisabledStrategies {
		disabled[normalizeStrategy(v)] = true
	}
	out := map[string]bool{}
	for _, v := range []string{strategyLeastConsumed, strategyFirst, strategyRoundRobin, strategyPriority} {
		if !disabled[v] {
			out[v] = true
		}
	}
	return out
}

// strategyValues 是全部合法策略（固定顺序，供前端下拉使用）。
var strategyValues = []string{strategyLeastConsumed, strategyFirst, strategyRoundRobin, strategyPriority}

// normalizeStrategyList 把禁用策略名单归一成规范值并去重；空集返回 nil。
func normalizeStrategyList(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, v := range strategyValues {
		known[v] = true
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, v := range list {
		n := normalizeStrategy(v)
		// normalizeStrategy 会把未知值吞成默认策略，这里不能据此收录——
		// 只收一开始就是合法取值的项，避免"写错一个字=把默认策略禁用掉"。
		if !known[strings.ToLower(strings.TrimSpace(v))] || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func defaultSettings() Settings {
	enabled := true
	return Settings{
		Enabled:          false,
		DisabledModels:   []string{},
		AutoCheckin:      &enabled,
		AutoActivity:     &enabled,
		AccountStrategy:  strategyLeastConsumed,
		CompressUpstream: &enabled,
		Accounts:         []Account{},
	}
}

// autoCheckinEnabled 判定自动签到是否开启（缺省视为开启）。
func (s *Settings) autoCheckinEnabled() bool {
	if s.AutoCheckin == nil {
		return true
	}
	return *s.AutoCheckin
}

// autoActivityEnabled 判定自动活跃上报是否开启（缺省视为开启）。
func (s *Settings) autoActivityEnabled() bool {
	if s.AutoActivity == nil {
		return true
	}
	return *s.AutoActivity
}

// compressUpstreamEnabled 判定上游请求体压缩是否开启（缺省视为开启）。
func (s *Settings) compressUpstreamEnabled() bool {
	if s.CompressUpstream == nil {
		return true
	}
	return *s.CompressUpstream
}

// Service 是 WorkBuddy 插件后端。
type Service struct {
	cfg   config.Config
	store *database.Store

	mu       sync.RWMutex
	settings Settings

	// accountsMu 串行化「读取整份设置 → 改账号列表 → 写回」的读改写序列：
	// 登录回调、后台签到/刷新、手动签到与删除账号可能并发发生，
	// 不加锁会互相覆盖丢账号或丢刚刷新的 token。
	// 锁序固定为 accountsMu → mu，勿反向获取。
	accountsMu sync.Mutex

	// 模型目录缓存（每个区域各一份，来自各区域上游 /v3/config；目录与账号无关）。
	// modelCache 是**合并视图**（供对外模型列表），modelCacheByRegion 保存各区域原始目录，
	// regionModelSet 是「区域 → 该区域提供的模型 id 集合」，供选号时按区域过滤。
	modelMu            sync.Mutex
	modelCache         []ModelInfo
	modelCacheAt       time.Time
	modelCacheByRegion map[string][]ModelInfo
	regionModelSet     map[string]map[string]bool

	// 进行中的扫码登录会话，key 为上游 state。
	loginMu     sync.Mutex
	loginStates map[string]*loginState

	// 调用次数持久化：callBase 为已落盘累计基线，callPending 为尚未落盘的增量。
	callMu      sync.Mutex
	callBase    map[string]int64
	callPending map[string]int64
	callFlush   sync.Once

	// 最近一次上游 usage 的字段快照，用于诊断"上游到底上报了哪些计费/缓存字段"。
	usageMu           sync.Mutex
	usageKeys         []string
	usageSample       string
	usageReportsCache bool
	usageTypes        map[string]string
	usageAt           string
	emittedUsage      string
	emittedUsageAt    string

	// 实际用量与扣费：内存增量按「站点时区日期 × 账号 × 模型」累加，定期落盘。
	usagePending map[usageKey]*usageDelta
	creditSeen   bool

	// 选号权重：站点时区「今天」各账号已消耗的 credit。
	// 读路径只读内存（每个请求都要选号，不能查库）；写路径 = 后台 ticker 的快照刷新
	// + recordUsage 的即时累加。用 RWMutex：读多写少，读时不让 map 逃逸以避免竞态。
	creditDayMu   sync.RWMutex
	creditDay     string
	creditDayUsed map[string]float64
	creditDayAt   time.Time

	// 站点时区缓存（避免每个请求都开库读设置）。
	locMu      sync.Mutex
	locCache   *time.Location
	locCacheAt time.Time

	// 每日签到 / 活跃上报调度器（cron + 站点时区 watcher）。
	schedStart sync.Once
	schedMu    sync.Mutex
	scheduler  *cronRuntime

	// 模型级限流簿：modelLimitKey(accountID, model) → 恢复时刻与原文。
	// 纯内存态（重启即清空）；rateLimitSample 只留最近一次原文供诊断。
	modelLimitMu      sync.Mutex
	modelLimits       map[string]modelLimit
	rateLimitSample   string
	rateLimitSampleAt string

	// rr 是 round-robin 策略的轮询游标（按原始列表下标锚定）。
	rr accountpick.Cursor

	// 「账号 × 模型」计费优先级的判定缓存（见 priorityselect.go）。
	// 目录 10 分钟刷新一次，期间选号每个请求都要用，不能每次扫全表。
	modelPriorityMu sync.Mutex
	modelPriority   *modelPriorityCache

	// intlSessions 是国际版网页 session Cookie 的进程内缓存（按账号 ID）。
	// 只放内存、不落盘：Cookie 绑定账号身份，落盘会让备份/导出带上额外凭据。
	intlSessionMu sync.Mutex
	intlSessions  map[string]intlWebSession

	externalPool ProxyPoolSelector
}

// ProxyPoolSelector 复用独立代理池选择器（由 server 注入）。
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
		loginStates:   map[string]*loginState{},
		callBase:      map[string]int64{},
		callPending:   map[string]int64{},
		creditDayUsed: map[string]float64{},
		intlSessions:  map[string]intlWebSession{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if db, err := s.open(ctx); err == nil {
		s.loadSettings(ctx, db)
		s.loadModelLimits(ctx, db)
		db.Close()
	}
	return s
}

// open 打开 DB 并幂等确保本插件所需表存在。
func (s *Service) open(ctx context.Context) (*sql.DB, error) {
	db, err := s.store.Open(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS workbuddy_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		data TEXT NOT NULL
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("workbuddy ensure schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS workbuddy_call_stats (
		identifier TEXT PRIMARY KEY,
		count INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("workbuddy ensure call stats schema: %w", err)
	}
	// 实际用量与扣费：按「站点时区日期 × 账号 × 模型」聚合（行数 = 天数 × 账号数 × 模型数，有界）。
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS workbuddy_usage_daily (
		day TEXT NOT NULL,
		account_id TEXT NOT NULL,
		model TEXT NOT NULL,
		requests INTEGER NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		credit REAL NOT NULL DEFAULT 0,
		zero_credit_requests INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (day, account_id, model)
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("workbuddy ensure usage schema: %w", err)
	}
	// 存量库补列：zero_credit_requests 是后加的「上游报告了 credit=0 的请求数」，
	// 只为面板展示「免费调用」用。ALTER 重复执行会报 duplicate column，忽略即可。
	_, _ = db.ExecContext(ctx, `ALTER TABLE workbuddy_usage_daily
		ADD COLUMN zero_credit_requests INTEGER NOT NULL DEFAULT 0`)
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS workbuddy_diagnostics (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		data TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("workbuddy ensure diagnostics schema: %w", err)
	}
	if err := ensureModelLimitTable(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("workbuddy ensure model limit schema: %w", err)
	}
	return db, nil
}

func (s *Service) loadSettings(ctx context.Context, db *sql.DB) {
	row := db.QueryRowContext(ctx, `SELECT data FROM workbuddy_settings WHERE id = 1`)
	var raw string
	if err := row.Scan(&raw); err != nil {
		cfg := defaultSettings()
		s.mu.Lock()
		s.settings = cfg
		s.mu.Unlock()
		data, _ := json.Marshal(cfg)
		_, _ = db.ExecContext(ctx, `INSERT INTO workbuddy_settings (id, data) VALUES (1, ?)`, string(data))
		return
	}
	cfg := defaultSettings()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		cfg = defaultSettings()
	}
	if cfg.DisabledModels == nil {
		cfg.DisabledModels = []string{}
	}
	if cfg.EnabledModels != nil {
		cfg.EnabledModels = normalizeEnabledModels(cfg.EnabledModels)
	}
	if cfg.Accounts == nil {
		cfg.Accounts = []Account{}
	}
	cfg.AccountStrategy = normalizeStrategy(cfg.AccountStrategy)
	s.mu.Lock()
	s.settings = cfg
	s.mu.Unlock()
	s.loadCallStats(ctx, db)
}

// Settings 返回当前设置的只读副本（含凭据，仅限包内使用）。
func (s *Service) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.settings
	out.DisabledModels = append([]string(nil), s.settings.DisabledModels...)
	if s.settings.EnabledModels != nil {
		out.EnabledModels = append([]string{}, s.settings.EnabledModels...)
	}
	out.Accounts = append([]Account(nil), s.settings.Accounts...)
	return out
}

// SaveSettings 持久化设置。前缀变更时做两件事：
//  1. 把传入的停用模型名单归一化到新前缀命名空间（前端会把「旧前缀的名单」和新前缀
//     一起提交，因为它是整对象 PUT，不归一化就会留下旧命名空间的残留）；
//  2. 迁移已接入网关端点上的 model_mappings key 与 models 名单。
//
// 最后无论前缀是否变化，都把停用名单权威地写回端点 disabled_models ——
// 网关正是按那一列拦请求的，漏同步会让模型开关形同虚设。
func (s *Service) SaveSettings(ctx context.Context, next Settings) error {
	if next.DisabledModels == nil {
		next.DisabledModels = []string{}
	}
	if next.Accounts == nil {
		next.Accounts = []Account{}
	}
	next.AccountStrategy = normalizeStrategy(next.AccountStrategy)
	// 禁用策略名单按规范值去重；空集写成 nil 便于 JSON 里彻底省略。
	next.DisabledStrategies = normalizeStrategyList(next.DisabledStrategies)
	s.mu.RLock()
	oldPrefix := s.settings.ModelPrefix
	currentEnabled := s.settings.EnabledModels
	s.mu.RUnlock()
	if next.EnabledModels == nil && currentEnabled != nil {
		next.EnabledModels = append([]string{}, currentEnabled...)
	}
	if next.EnabledModels != nil {
		next.EnabledModels = normalizeEnabledModels(next.EnabledModels)
	}
	prefixChanged := next.ModelPrefix != oldPrefix
	if prefixChanged {
		// 同时试旧前缀与新前缀，兼容「提交旧命名空间名单」与「提交新命名空间名单」两种输入。
		prevPrefix := oldPrefix
		next.DisabledModels = remapNamespaceList(next.DisabledModels, next.ModelPrefix, prevPrefix, next.ModelPrefix)
		if next.EnabledModels != nil {
			next.EnabledModels = normalizeEnabledModels(remapNamespaceList(next.EnabledModels, next.ModelPrefix, prevPrefix, next.ModelPrefix))
		}
	}

	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	data, _ := json.Marshal(next)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workbuddy_settings (id, data) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data`, string(data)); err != nil {
		return err
	}
	s.mu.Lock()
	s.settings = next
	s.mu.Unlock()

	if prefixChanged {
		s.refreshLinkedEndpointModels(ctx, oldPrefix)
	}
	s.syncLinkedEndpointModels(ctx)
	return nil
}

// findAccount 按账号 ID 取副本。
func (s *Service) findAccount(id string) (Account, bool) {
	id = strings.TrimSpace(id)
	for _, a := range s.Settings().Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// upsertAccount 按账号 ID 新增或覆盖。
func (s *Service) upsertAccount(ctx context.Context, acc Account) error {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	st := s.Settings()
	replaced := false
	for i := range st.Accounts {
		if st.Accounts[i].ID == acc.ID {
			st.Accounts[i] = acc
			replaced = true
			break
		}
	}
	if !replaced {
		st.Accounts = append(st.Accounts, acc)
	}
	return s.SaveSettings(ctx, st)
}

// removeAccount 按账号 ID 删除。整段读改写加 accountsMu，避免并发覆盖。
func (s *Service) removeAccount(ctx context.Context, id string) error {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	st := s.Settings()
	out := st.Accounts[:0]
	for _, a := range st.Accounts {
		if a.ID != id {
			out = append(out, a)
		}
	}
	st.Accounts = out
	return s.SaveSettings(ctx, st)
}

// -----------------------------------------------------------------------------
// 模型前缀
// -----------------------------------------------------------------------------

// modelPrefix 返回归一化的对外模型前缀（空串表示不加前缀）。
func (s *Service) modelPrefix() string {
	return strings.TrimSpace(s.Settings().ModelPrefix)
}

// prefixModel 给内部模型 ID 套上对外前缀。
func (s *Service) prefixModel(id string) string {
	p := s.modelPrefix()
	if p == "" {
		return id
	}
	return p + id
}

// stripModelPrefix 剥掉请求模型名上的本插件前缀（不命中或空前缀时原样返回）。
func (s *Service) stripModelPrefix(id string) string {
	p := s.modelPrefix()
	if p == "" {
		return id
	}
	return strings.TrimPrefix(id, p)
}

// prefixModelNames 批量套前缀。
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

// remapPrefixedName 把模型名从旧前缀命名空间迁移到新前缀命名空间。
func remapPrefixedName(name, oldPrefix, newPrefix string) string {
	if oldPrefix != "" {
		name = strings.TrimPrefix(name, oldPrefix)
	}
	if newPrefix != "" {
		name = newPrefix + name
	}
	return name
}

// stripAnyPrefix 剥掉名字上命中的任一前缀（优先最长匹配）。
//
// 前缀变更时需要**双向**归一化：前端是整对象 PUT，会把「旧前缀的名单」和新前缀
// 一起提交；外部调用方也可能直接给新前缀的名字。只认旧前缀会在前一种情况留下旧
// 命名空间残留，只认新前缀又处理不了前一种情况；两者都试、按最长匹配优先，
// 才能保证两种输入都归一化到同一份裸模型名，且重复提交是幂等的。
func stripAnyPrefix(name string, prefixes ...string) string {
	sorted := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		if p != "" {
			sorted = append(sorted, p)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	for _, p := range sorted {
		if strings.HasPrefix(name, p) {
			return strings.TrimPrefix(name, p)
		}
	}
	return name
}

// remapNamespace 把名字归一化到 newPrefix 命名空间。
func remapNamespace(name, newPrefix string, prefixes ...string) string {
	return newPrefix + stripAnyPrefix(name, prefixes...)
}

// remapNamespaceList 批量 remapNamespace。
func remapNamespaceList(names []string, newPrefix string, prefixes ...string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, remapNamespace(n, newPrefix, prefixes...))
	}
	return out
}

// -----------------------------------------------------------------------------
// 调用计数
// -----------------------------------------------------------------------------

func (s *Service) loadCallStats(ctx context.Context, db *sql.DB) {
	rows, err := db.QueryContext(ctx, `SELECT identifier, count FROM workbuddy_call_stats`)
	if err != nil {
		return
	}
	defer rows.Close()
	base := map[string]int64{}
	for rows.Next() {
		var id string
		var c int64
		if rows.Scan(&id, &c) == nil {
			base[id] = c
		}
	}
	s.callMu.Lock()
	s.callBase = base
	s.callMu.Unlock()
}

// recordCall 把一次成功转发记入未落盘增量。
func (s *Service) recordCall(identifier string) {
	if identifier == "" {
		return
	}
	s.callMu.Lock()
	if s.callPending == nil {
		s.callPending = map[string]int64{}
	}
	s.callPending[identifier]++
	s.callMu.Unlock()
}

// callDisplay 返回账号累计调用次数 = 已落盘基线 + 未落盘增量。
func (s *Service) callDisplay(identifier string) int64 {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	return s.callBase[identifier] + s.callPending[identifier]
}

// flushCallStats 把未落盘增量合并进 DB，并同步进内存基线。
// 逐条 UPSERT 累加，避免先读后写在并发下丢增量。
func (s *Service) flushCallStats(ctx context.Context) {
	s.callMu.Lock()
	if len(s.callPending) == 0 {
		s.callMu.Unlock()
		return
	}
	pend := s.callPending
	s.callPending = map[string]int64{}
	s.callMu.Unlock()

	db, err := s.open(ctx)
	if err != nil {
		// 落库失败时把增量放回，等待下轮重试，避免计数丢失。
		s.callMu.Lock()
		for k, v := range pend {
			s.callPending[k] += v
		}
		s.callMu.Unlock()
		return
	}
	defer db.Close()
	var failed map[string]int64
	for id, delta := range pend {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO workbuddy_call_stats (identifier, count) VALUES (?, ?)
			ON CONFLICT(identifier) DO UPDATE SET count = count + excluded.count`, id, delta); err != nil {
			if failed == nil {
				failed = map[string]int64{}
			}
			failed[id] = delta
		}
	}
	s.callMu.Lock()
	for k, v := range pend {
		if _, bad := failed[k]; bad {
			continue
		}
		s.callBase[k] += v
	}
	for k, v := range failed {
		s.callPending[k] += v
	}
	s.callMu.Unlock()
}

// callStatsFlushInterval 是调用次数定期落盘的周期。
const callStatsFlushInterval = time.Minute

// StartCallStatsFlush 启动调用次数定期落盘；ctx 取消时做最后一次落盘后退出。
func (s *Service) StartCallStatsFlush(ctx context.Context) {
	s.callFlush.Do(func() {
		go func() {
			ticker := time.NewTicker(callStatsFlushInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					s.flushCallStats(context.Background())
					s.flushUsage(context.Background())
					s.refreshCreditDaySnapshot(context.Background())
					s.persistDiagnostics(context.Background())
				case <-ctx.Done():
					s.flushCallStats(context.Background())
					s.flushUsage(context.Background())
					return
				}
			}
		}()
	})
}

// -----------------------------------------------------------------------------
// HTTP 入口
// -----------------------------------------------------------------------------

// ServeHTTP 是 WorkBuddy 插件总入口：
//   - /api/workbuddy/*：插件管理接口（会话鉴权）
//   - /api/workbuddy/v1/*：OpenAI 兼容中继（仅本机回环）
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/api/workbuddy/settings":
		s.handleSettings(w, r)
	case path == "/api/workbuddy/status":
		s.handleStatus(w, r)
	case path == "/api/workbuddy/test":
		s.handleTest(w, r)
	case path == "/api/workbuddy/usage":
		s.handleUsage(w, r)
	case path == "/api/workbuddy/checkin":
		s.handleCheckinAll(w, r)
	case path == "/api/workbuddy/activity":
		s.handleActivityAll(w, r)
	case path == "/api/workbuddy/models":
		s.handleModels(w, r)
	case path == "/api/workbuddy/models/toggle":
		s.handleToggleModel(w, r, "")
	case path == "/api/workbuddy/models/toggle-batch":
		s.handleBatchToggleModels(w, r)
	case strings.HasPrefix(path, "/api/workbuddy/models/toggle/"):
		s.handleToggleModel(w, r, strings.TrimPrefix(path, "/api/workbuddy/models/toggle/"))
	case path == "/api/workbuddy/login/start":
		s.handleLoginStart(w, r)
	case path == "/api/workbuddy/login/poll":
		s.handleLoginPoll(w, r)
	case path == "/api/workbuddy/accounts/export":
		s.handleExportAccounts(w, r)
	case path == "/api/workbuddy/accounts/import":
		s.handleImportAccounts(w, r)
	case path == "/api/workbuddy/accounts":
		s.handleAccounts(w, r)
	case strings.HasPrefix(path, "/api/workbuddy/accounts/"):
		rest := strings.TrimPrefix(path, "/api/workbuddy/accounts/")
		switch {
		case strings.HasSuffix(rest, "/refresh"):
			s.handleRefreshAccount(w, r, strings.TrimSuffix(rest, "/refresh"))
		case strings.HasSuffix(rest, "/toggle"):
			s.handleToggleAccount(w, r, strings.TrimSuffix(rest, "/toggle"))
		case strings.HasSuffix(rest, "/checkin-toggle"):
			s.handleToggleAccountCheckin(w, r, strings.TrimSuffix(rest, "/checkin-toggle"))
		case strings.HasSuffix(rest, "/test"):
			s.handleTestAccount(w, r, strings.TrimSuffix(rest, "/test"))
		case strings.HasSuffix(rest, "/balance"):
			s.handleAccountBalance(w, r, strings.TrimSuffix(rest, "/balance"))
		case strings.HasSuffix(rest, "/checkin"):
			s.handleCheckinAccount(w, r, strings.TrimSuffix(rest, "/checkin"))
		case strings.HasSuffix(rest, "/activity"):
			s.handleActivityAccount(w, r, strings.TrimSuffix(rest, "/activity"))
		case strings.HasSuffix(rest, "/streak"):
			s.handleAccountStreak(w, r, strings.TrimSuffix(rest, "/streak"))
		case r.Method == http.MethodPut:
			s.handleUpdateAccount(w, r, rest)
		default:
			s.handleDeleteAccount(w, r, rest)
		}
	case path == "/api/workbuddy/link":
		s.handleLink(w, r)
	case path == "/api/workbuddy/v1/_diag":
		s.handleDiag(w, r)
	default:
		// 中继面：/api/workbuddy/v1/...
		stripped := strings.TrimPrefix(path, "/api/workbuddy")
		if stripped == path || !strings.HasPrefix(stripped, "/v1") {
			http.NotFound(w, r)
			return
		}
		s.serveRelay(w, r, stripped)
	}
}

func (s *Service) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		responseJSON(w, map[string]interface{}{"success": true, "settings": s.publicSettings()})
	case http.MethodPut, http.MethodPost:
		var body Settings
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			responseJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "请求体解析失败"})
			return
		}
		// 管理面不接受前端回传的两类字段，避免整对象 PUT 把它们盖回旧值：
		//   - Accounts：token 不下发前端，回传的必然是脱敏数据，写回会抹掉凭据；
		//   - DisabledModels：由专用接口（models/toggle、toggle-batch）持有。
		//     前端「保存设置」是整对象 PUT，禁用名单在本地可能还是切换前的快照，
		//     若接受回传值会把刚做的模型启停覆盖掉（现象：开关存不住）。
		s.accountsMu.Lock()
		defer s.accountsMu.Unlock()
		current := s.Settings()
		body.Accounts = current.Accounts
		body.DisabledModels = current.DisabledModels
		body.EnabledModels = current.EnabledModels
		// 旧前端不认识 compressUpstream，整对象 PUT 时该字段缺失（nil）。
		// nil 的语义是「缺省开启」，直接写回会把用户显式关闭的开关悄悄打开，
		// 故仅在请求里确实带了该字段时才覆盖。
		if body.CompressUpstream == nil {
			body.CompressUpstream = current.CompressUpstream
		}
		if err := s.SaveSettings(r.Context(), body); err != nil {
			responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		// 关闭插件时同步移除已接入的网关端点行，避免端点仍暴露在列表。
		if !body.Enabled {
			s.unlinkIfDisabled(r.Context())
		}
		responseJSON(w, map[string]interface{}{"success": true, "settings": s.publicSettings()})
	default:
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
	}
}

// publicSettings 返回可下发前端的设置（账号已脱敏）。
func (s *Service) publicSettings() map[string]interface{} {
	st := s.Settings()
	views := make([]AccountView, 0, len(st.Accounts))
	for _, a := range st.Accounts {
		views = append(views, s.toAccountView(a))
	}
	return map[string]interface{}{
		"enabled":          st.Enabled,
		"modelPrefix":      st.ModelPrefix,
		"proxyPoolId":      st.ProxyPoolID,
		"disabledModels":   st.DisabledModels,
		"enabledModels":    st.EnabledModels,
		"autoCheckin":      st.autoCheckinEnabled(),
		"autoActivity":     st.autoActivityEnabled(),
		"accountStrategy":  normalizeStrategy(st.AccountStrategy),
		"strategyOptions":  s.strategyOptions(),
		"compressUpstream": st.compressUpstreamEnabled(),
		"accounts":         views,
	}
}

// strategyOptions 返回前端策略下拉的完整选项。
//
// options 只含未被 DisabledStrategies 隐藏的项，removed 是被隐藏的项——
// 前端据此区分「从来没提供过」与「被有意隐藏」，后者不会出现在下拉里；
// 当前已选中的策略即便被隐藏也会单独保留在 options 里（标记 disabled），
// 否则下拉会因为值不在选项中而显示空白，看起来像配置丢了。
func (s *Service) strategyOptions() map[string]interface{} {
	st := s.Settings()
	allowed := st.allowedStrategies()
	current := normalizeStrategy(st.AccountStrategy)
	options := make([]map[string]interface{}, 0, len(strategyValues))
	removed := make([]string, 0)
	for _, v := range strategyValues {
		if allowed[v] {
			options = append(options, map[string]interface{}{"value": v, "label": strategyLabels[v]})
			continue
		}
		removed = append(removed, v)
		if v == current {
			options = append(options, map[string]interface{}{"value": v, "label": strategyLabels[v], "disabled": true})
		}
	}
	return map[string]interface{}{
		"options": options,
		"removed": removed,
		"default": strategyLeastConsumed,
	}
}

// strategyLabels 是各策略的中文名（与前端下拉文案保持一致）。
var strategyLabels = map[string]string{
	strategyLeastConsumed: "按今日消耗",
	strategyFirst:         "固定首个可用",
	strategyRoundRobin:    "轮询",
	strategyPriority:      "免费模型优先",
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := s.Settings()
	available := 0
	// 分区计数：前端展示「可用账号 N（国内 x / 办公 y / 国际 z）」。
	regionCounts := map[string]map[string]int{}
	for _, region := range regionOrder {
		regionCounts[region] = map[string]int{"total": 0, "available": 0}
	}
	for _, a := range st.Accounts {
		region := normalizeRegion(a.Region)
		if regionCounts[region] == nil {
			regionCounts[region] = map[string]int{"total": 0, "available": 0}
		}
		regionCounts[region]["total"]++
		if accountAvailable(a) {
			available++
			regionCounts[region]["available"]++
		}
	}
	// 用 catalog 而不是缓存快照：首次访问时顺带拉一次目录（有 10 分钟缓存，
	// 轮询不会持续打上游），让前端立刻能看到模型数。
	responseJSON(w, map[string]interface{}{
		"enabled":        st.Enabled,
		"upstreamReady":  s.upstreamReady(),
		"accountCount":   len(st.Accounts),
		"availableCount": available,
		"regionCounts":   regionCounts,
		"modelCount":     len(s.catalog(r.Context())),
		"linkBaseUrl":    s.linkBaseURL(),
		// 最近一次上游 usage 的字段快照：用来判断上游有没有上报缓存命中
		// （网关的缓存统计只认 usage.prompt_tokens_details.cached_tokens）。
		"upstreamUsage": s.upstreamUsageInfo(),
	})
}

func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	models, err := s.fetchCatalog(ctx, regionCN)
	if err != nil {
		responseJSON(w, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	responseJSON(w, map[string]interface{}{"success": true, "modelCount": len(models)})
}

// upstreamReady 报告上游协议层是否已实现（骨架阶段恒为 false）。
func (s *Service) upstreamReady() bool { return upstreamImplemented }

// -----------------------------------------------------------------------------
// 小工具
// -----------------------------------------------------------------------------

// responseJSON 是本包轻量 JSON 输出。
func responseJSON(w http.ResponseWriter, statusOrPayload interface{}, payload ...interface{}) {
	status := http.StatusOK
	var body interface{}
	switch v := statusOrPayload.(type) {
	case int:
		status = v
		if len(payload) > 0 {
			body = payload[0]
		}
	default:
		body = statusOrPayload
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if body == nil {
		body = map[string]interface{}{}
	}
	b, _ := json.Marshal(body)
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// writeOpenAIError 以 OpenAI 兼容错误体输出（供中继面使用）。
func writeOpenAIError(w http.ResponseWriter, status int, message, errType string) {
	if errType == "" {
		errType = "invalid_request_error"
	}
	responseJSON(w, status, map[string]interface{}{
		"error": map[string]string{"message": message, "type": errType},
	})
}

// linkBaseURL 构造本插件中继的 loopback 基址。
func (s *Service) linkBaseURL() string {
	port := s.cfg.Port
	if port <= 0 {
		port = 3000
	}
	return "http://127.0.0.1:" + strconv.Itoa(port) + "/api/workbuddy/v1"
}
