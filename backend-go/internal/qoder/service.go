// Package qoder 实现模型网关「插件中心」的 Qoder 插件：把 Qoder（qoder.com）
// 封装成 OpenAI 兼容上游。管理面挂在 /api/qoder，中继面挂在 /api/qoder/v1
// （仅本机回环，供网关转发）。
//
// 协议来源：开源反代 qoder2api（jyao0708/qoder2api）记录的 Qoder 设备登录与
// 加密 SSE 协议：设备授权（nonce + PKCE）换取 securityOauthToken，随后把身份
// 信息 AES 加密 + RSA 包裹 + MD5 签名，POST 到 api3.qoder.sh 的
// agent_chat_generation 流式端点，响应为 {body: <openai chunk>} 信封。
//
// 目录结构、表命名、link 语义与同类插件（lobsterai/workbuddy）保持一致。
package qoder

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
	"github.com/iwvw/api-monitor/backend-go/internal/timeutil"
)

// internalKey 是插件内部固定调用密钥：仅在本机回环转发时注入，用户无需配置。
const internalKey = "sk-qoder-internal"

// providerName 是中继面模型列表里的 owned_by 标识。
const providerName = "qoder"

// upstreamImplemented 标记上游协议层已实现。
const upstreamImplemented = true

// Settings 是 Qoder 插件的持久化配置。
type Settings struct {
	// Enabled 总开关；关闭时上游调用与网关接入都拒绝服务。
	Enabled bool `json:"enabled"`
	// ModelPrefix 对外模型名统一前缀（如 "qoder-"）；空串表示不加前缀。
	ModelPrefix string `json:"modelPrefix,omitempty"`
	// ProxyPoolID 引用独立代理池插件的池；为空表示直连。
	ProxyPoolID string `json:"proxyPoolId,omitempty"`
	// DisabledModels 是旧黑名单字段，保留兼容；启停判定以 EnabledModels 为准。
	DisabledModels []string `json:"disabledModels"`
	// EnabledModels 是模型启用白名单（对外名，含前缀）。nil 表示存量/新装尚未初始化，
	// 首次拿到目录时按“当前目录 - DisabledModels”生成并持久化；空数组表示全部停用。
	EnabledModels []string `json:"enabledModels"`
	// AutoCheckin 每日自动签到（按 AutoCheckinTimes 执行，领取每日 100 Credits）。
	// 指针语义：nil 视为开启（缺省开启），显式 false 才关闭。
	AutoCheckin *bool `json:"autoCheckin,omitempty"`
	// AutoCheckinTimes 每日自动签到时刻（站点时区，HH:MM 列表）。
	// 留空表示默认 10:00；支持多时段（如 ["09:15","17:00"]）。
	AutoCheckinTimes []string `json:"autoCheckinTimes,omitempty"`
	// AutoRefreshToken 后台 token 续期开关；nil 视为开启（缺省开启），显式 false 才关闭。
	AutoRefreshToken *bool `json:"autoRefreshToken,omitempty"`
	// 签到防风控参数（热更新）。账号间强制间隔 + 随机抖动 + 按账号稳定错峰，
	// 避免多账号在同一秒批量签到（明显的自动化特征，会导致活动被服务端隐藏）。
	CheckinGapMS    int   `json:"checkinGapMs,omitempty"`
	CheckinJitterMS int   `json:"checkinJitterMs,omitempty"`
	CheckinStaggerS int   `json:"checkinStaggerSec,omitempty"`
	CheckinStagger  *bool `json:"checkinStagger,omitempty"`
	// CheckinFullDeviceHeaders 签到时是否携带完整机器头集合。
	// 缺省 true（国际版按真实设备身份下发活动，缺机器头拿不到 CLAIM_BENEFIT）；
	// 个别场景带全量头反而被判非官方客户端时可显式设 false 回退。
	CheckinFullDeviceHeaders *bool `json:"checkinFullDeviceHeaders,omitempty"`
	// AccountStrategy 是多账号选号策略：first（默认）/ round-robin。
	AccountStrategy string `json:"accountStrategy"`
	// Accounts 设备登录产生的账号凭据。含 token，仅服务端可见，
	// 下发前端前必须经 toAccountView() 脱敏。
	Accounts []Account `json:"accounts"`
}

func defaultSettings() Settings {
	enabled := true
	return Settings{
		Enabled:         false,
		DisabledModels:  []string{},
		AutoCheckin:     &enabled,
		AccountStrategy: accountpick.First,
		Accounts:        []Account{},
	}
}

// autoCheckinEnabled 判定自动签到是否开启（缺省视为开启）。
func (s *Settings) autoCheckinEnabled() bool {
	if s.AutoCheckin == nil {
		return true
	}
	return *s.AutoCheckin
}

// autoRefreshEnabled 判定后台 token 续期是否开启（缺省视为开启）。
func (s *Settings) autoRefreshEnabled() bool {
	if s.AutoRefreshToken == nil {
		return true
	}
	return *s.AutoRefreshToken
}

// checkinStaggerEnabled 判定签到错峰是否开启（缺省视为开启）。
func (s *Settings) checkinStaggerEnabled() bool {
	if s.CheckinStagger == nil {
		return true
	}
	return *s.CheckinStagger
}

// checkinFullDeviceHeaders 判定签到时是否带完整机器头集合（缺省 true）。
//
// 默认开启的理由：国际版活动按真实设备身份下发，实测缺 cosy-machinetoken /
// cosy-machinetype 时服务端不下发 CLAIM_BENEFIT（no_campaign）。做成可配是为了
// 某些活动场景带全量头反而被判非官方客户端时能回退（显式 false）。
func (s *Settings) checkinFullDeviceHeaders() bool {
	if s.CheckinFullDeviceHeaders == nil {
		return true
	}
	return *s.CheckinFullDeviceHeaders
}

// checkinGap 返回账号间强制间隔（默认 1s）。
func (s *Settings) checkinGap() time.Duration {
	if s.CheckinGapMS > 0 {
		return time.Duration(s.CheckinGapMS) * time.Millisecond
	}
	return time.Second
}

// checkinJitter 返回账号间隔的随机抖动上限（默认 500ms）。
func (s *Settings) checkinJitter() time.Duration {
	if s.CheckinJitterMS > 0 {
		return time.Duration(s.CheckinJitterMS) * time.Millisecond
	}
	return 500 * time.Millisecond
}

// checkinStaggerWindow 返回错峰窗口（默认 60s）。
func (s *Settings) checkinStaggerWindow() time.Duration {
	if s.CheckinStaggerS > 0 {
		return time.Duration(s.CheckinStaggerS) * time.Second
	}
	return 60 * time.Second
}

// checkinTimes 返回生效的自动签到时刻列表（规范化后的 HH:MM，升序去重）。
// 未配置或全部非法时退化为 ["10:00"]。
func (s *Settings) checkinTimes() []string {
	out := normalizeCheckinTimes(s.AutoCheckinTimes)
	if len(out) == 0 {
		return []string{"10:00"}
	}
	return out
}

// Service 是 Qoder 插件后端。
type Service struct {
	cfg   config.Config
	store *database.Store

	mu       sync.RWMutex
	settings Settings

	// accountsMu 串行化「读取整份设置 → 改账号列表 → 写回」的读改写序列。
	// 锁序固定为 accountsMu → mu，勿反向获取。
	accountsMu sync.Mutex

	// 进行中的设备登录会话，key 为 loginID。
	loginMu     sync.Mutex
	loginStates map[string]*loginState

	// 调用次数持久化：callBase 为已落盘累计基线，callPending 为尚未落盘的增量。
	callMu      sync.Mutex
	callBase    map[string]int64
	callPending map[string]int64
	callFlush   sync.Once

	// 账号失败冷却：accountID → 冷却截止时刻。纯内存态，重启即清空。
	cooldownMu    sync.Mutex
	cooldownUntil map[string]time.Time

	// 池级限流：当**所有可用账号**都因「每日次数用尽」失败时记录。
	//
	// 为什么要单独记：实测三个账号同时被限（code=110 Billing daily count exceeded），
	// 换号完全无用，但每次请求仍会依次试 3 个账号（每个 200~600ms），把一次失败
	// 放大成三倍延迟。记录池级状态后，冷却期内直接返回 429，不再空转。
	//
	// 注意与账号级冷却的区别：账号级是「这个号有问题」，池级是「整个池都不行」。
	// 任一账号成功即清除池级状态。
	poolLimitMu   sync.Mutex
	poolLimitTill time.Time
	// poolLimitMsg 是触发池级限流时的上游原始信息，用于前端展示。
	poolLimitMsg string

	// 实际用量：内存增量按「站点时区日期 × 账号 × 模型」累加，定期落盘。
	usagePending map[usageKey]*usageDelta
	usageMu      sync.Mutex

	// 站点时区缓存。
	locMu      sync.Mutex
	locCache   *time.Location
	locCacheAt time.Time

	// rr 是 round-robin 策略的轮询游标（按原始列表下标锚定）。
	rr accountpick.Cursor

	// modelMu 保护模型目录动态发现缓存：modelCacheByRegion 是「区域 → 目录快照」，
	// modelCacheAt 是各区域最近一次成功回源时刻，modelFetchFailAt 记录各区域最近一次
	// 失败时刻（用于回源失败退避）。目录由 catalog.go 的 ensureCatalog/StartModelRefresh
	// 负责刷新。
	modelMu            sync.Mutex
	modelCacheByRegion map[string][]ModelInfo
	modelCacheAt       map[string]time.Time
	modelFetchFailAt   map[string]time.Time

	// refreshMu / refreshRunning 保证面板触发的后台目录回源同一时刻只跑一次。
	refreshMu      sync.Mutex
	refreshRunning bool

	// 每日签到调度器（cron + 站点时区 watcher）。
	schedStart sync.Once
	schedMu    sync.Mutex
	scheduler  *cronRuntime
	// 当日已完成签到的时段（date + HH:MM），纯内存态。
	slotMu    sync.Mutex
	doneSlots map[doneSlot]bool
	// runningSlots 防止 cron 触发与每分钟补跑同时跑同一时段（重复领取）。
	runningSlots map[doneSlot]bool
	// slotFinished 记录「时段 → 已完成账号」，补跑时跳过已成功的账号。
	slotFinished map[doneSlot]map[string]bool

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
		cfg:                cfg,
		store:              database.New(cfg),
		loginStates:        map[string]*loginState{},
		callBase:           map[string]int64{},
		callPending:        map[string]int64{},
		cooldownUntil:      map[string]time.Time{},
		usagePending:       map[usageKey]*usageDelta{},
		modelCacheByRegion: map[string][]ModelInfo{},
		modelCacheAt:       map[string]time.Time{},
		modelFetchFailAt:   map[string]time.Time{},
		doneSlots:          map[doneSlot]bool{},
		runningSlots:       map[doneSlot]bool{},
		slotFinished:       map[doneSlot]map[string]bool{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if db, err := s.open(ctx); err == nil {
		s.loadSettings(ctx, db)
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
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS qoder_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		data TEXT NOT NULL
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("qoder ensure schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS qoder_call_stats (
		identifier TEXT PRIMARY KEY,
		count INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("qoder ensure call stats schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS qoder_usage_daily (
		day TEXT NOT NULL,
		account_id TEXT NOT NULL,
		model TEXT NOT NULL,
		requests INTEGER NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (day, account_id, model)
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("qoder ensure usage schema: %w", err)
	}
	if err := ensureCheckinHistorySchema(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("qoder ensure checkin history schema: %w", err)
	}
	return db, nil
}

func (s *Service) loadSettings(ctx context.Context, db *sql.DB) {
	row := db.QueryRowContext(ctx, `SELECT data FROM qoder_settings WHERE id = 1`)
	var raw string
	if err := row.Scan(&raw); err != nil {
		cfg := defaultSettings()
		s.mu.Lock()
		s.settings = cfg
		s.mu.Unlock()
		data, _ := json.Marshal(cfg)
		_, _ = db.ExecContext(ctx, `INSERT INTO qoder_settings (id, data) VALUES (1, ?)`, string(data))
		return
	}
	cfg := defaultSettings()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		cfg = defaultSettings()
	}
	if cfg.DisabledModels == nil {
		cfg.DisabledModels = []string{}
	}
	if cfg.Accounts == nil {
		cfg.Accounts = []Account{}
	}
	// 迁移：模型对外 id 由上游短 key 改为官方模型名后，旧停用名单里的短 key
	// 会与新目录对不上，导致用户已停用的模型「复活」。这里按官方名归一化。
	cfg.DisabledModels = migrateDisabledModels(cfg.DisabledModels, cfg.ModelPrefix)
	if cfg.EnabledModels != nil {
		cfg.EnabledModels = normalizeEnabledModels(cfg.EnabledModels)
	}
	cfg.AccountStrategy = normalizeStrategy(cfg.AccountStrategy)
	cfg.AutoCheckinTimes = normalizeCheckinTimes(cfg.AutoCheckinTimes)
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

// normalizeStrategy 归一化选号策略，未知值回落到 first。
func normalizeStrategy(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case accountpick.RoundRobin:
		return accountpick.RoundRobin
	default:
		return accountpick.First
	}
}

// SaveSettings 持久化设置。前缀变更时把停用名单归一化到新前缀命名空间，
// 并把停用名单权威地写回已接入网关端点的 disabled_models 列（网关按那一列拦请求）。
func (s *Service) SaveSettings(ctx context.Context, next Settings) error {
	if next.DisabledModels == nil {
		next.DisabledModels = []string{}
	}
	if next.Accounts == nil {
		next.Accounts = []Account{}
	}
	next.AccountStrategy = normalizeStrategy(next.AccountStrategy)
	next.AutoCheckinTimes = normalizeCheckinTimes(next.AutoCheckinTimes)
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
	// 先归一化前缀命名空间（旧名单可能挂在旧前缀下），再把旧的上游短 key 写法
	// 迁移为官方模型名（幂等）。顺序不能反：反了会因前缀不匹配跳过迁移。
	if next.ModelPrefix != oldPrefix {
		next.DisabledModels = remapNamespaceList(next.DisabledModels, next.ModelPrefix, next.ModelPrefix, oldPrefix)
		if next.EnabledModels != nil {
			next.EnabledModels = normalizeEnabledModels(remapNamespaceList(next.EnabledModels, next.ModelPrefix, next.ModelPrefix, oldPrefix))
		}
	}
	next.DisabledModels = migrateDisabledModels(next.DisabledModels, next.ModelPrefix)

	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	data, _ := json.Marshal(next)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO qoder_settings (id, data) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data`, string(data)); err != nil {
		return err
	}
	s.mu.Lock()
	s.settings = next
	s.mu.Unlock()

	// 无条件把当前启用模型名单与停用名单同步到已接入端点：模型目录会随账号
	// 区域变化（如只有国内版账号时是 14 个），仅在前缀变化时同步会让端点行
	// 长期停留在旧值。
	s.syncLinkedEndpointModels(ctx)
	return nil
}

// stripAnyPrefix 剥掉名字上命中的任一前缀（优先最长匹配）。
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

func remapNamespaceList(names []string, newPrefix string, prefixes ...string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, newPrefix+stripAnyPrefix(n, prefixes...))
	}
	return out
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

// upsertAccount 按账号 ID 新增或覆盖。整段读改写加 accountsMu。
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

// removeAccount 按账号 ID 删除。
func (s *Service) removeAccount(ctx context.Context, id string) error {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	st := s.Settings()
	out := make([]Account, 0, len(st.Accounts))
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

func (s *Service) modelPrefix() string {
	return strings.TrimSpace(s.Settings().ModelPrefix)
}

func (s *Service) prefixModel(id string) string {
	p := s.modelPrefix()
	if p == "" {
		return id
	}
	return p + id
}

func (s *Service) stripModelPrefix(id string) string {
	p := s.modelPrefix()
	if p == "" {
		return id
	}
	return strings.TrimPrefix(id, p)
}

// -----------------------------------------------------------------------------
// 调用计数
// -----------------------------------------------------------------------------

func (s *Service) loadCallStats(ctx context.Context, db *sql.DB) {
	rows, err := db.QueryContext(ctx, `SELECT identifier, count FROM qoder_call_stats`)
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

func (s *Service) callDisplay(identifier string) int64 {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	return s.callBase[identifier] + s.callPending[identifier]
}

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
		s.callMu.Lock()
		for k, v := range pend {
			s.callPending[k] += v
		}
		s.callMu.Unlock()
		return
	}
	defer db.Close()
	for id, delta := range pend {
		_, _ = db.ExecContext(ctx, `
			INSERT INTO qoder_call_stats (identifier, count) VALUES (?, ?)
			ON CONFLICT(identifier) DO UPDATE SET count = count + excluded.count`, id, delta)
	}
	s.callMu.Lock()
	for k, v := range pend {
		s.callBase[k] += v
	}
	s.callMu.Unlock()
}

// callStatsFlushInterval 是调用次数与用量定期落盘的周期。
const callStatsFlushInterval = time.Minute

// StartCallStatsFlush 启动调用次数与用量定期落盘；ctx 取消时做最后一次落盘后退出。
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

// ServeHTTP 是 Qoder 插件总入口：
//   - /api/qoder/*：插件管理接口（会话鉴权）
//   - /api/qoder/v1/*：OpenAI 兼容中继（仅本机回环）
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/api/qoder/settings":
		s.handleSettings(w, r)
	case path == "/api/qoder/status":
		s.handleStatus(w, r)
	case path == "/api/qoder/test":
		s.handleTest(w, r)
	case path == "/api/qoder/usage":
		s.handleUsage(w, r)
	case path == "/api/qoder/models":
		s.handleModels(w, r)
	case path == "/api/qoder/models/toggle":
		s.handleToggleModel(w, r, "")
	case path == "/api/qoder/models/toggle-batch":
		s.handleBatchToggleModels(w, r)
	case strings.HasPrefix(path, "/api/qoder/models/toggle/"):
		s.handleToggleModel(w, r, strings.TrimPrefix(path, "/api/qoder/models/toggle/"))
	case path == "/api/qoder/checkin":
		s.handleCheckinAll(w, r)
	case path == "/api/qoder/refresh":
		s.handleRefreshAll(w, r)
	case path == "/api/qoder/login/start":
		s.handleLoginStart(w, r)
	case path == "/api/qoder/login/poll":
		s.handleLoginPoll(w, r)
	case path == "/api/qoder/accounts":
		s.handleAccounts(w, r)
	case path == "/api/qoder/accounts/export":
		s.handleExportAccounts(w, r)
	case path == "/api/qoder/accounts/import":
		s.handleImportAccounts(w, r)
	case strings.HasPrefix(path, "/api/qoder/accounts/"):
		rest := strings.TrimPrefix(path, "/api/qoder/accounts/")
		switch {
		case strings.HasSuffix(rest, "/toggle"):
			s.handleToggleAccount(w, r, strings.TrimSuffix(rest, "/toggle"))
		case strings.HasSuffix(rest, "/test"):
			s.handleTestAccount(w, r, strings.TrimSuffix(rest, "/test"))
		case strings.HasSuffix(rest, "/checkin"):
			s.handleCheckinAccount(w, r, strings.TrimSuffix(rest, "/checkin"))
		case strings.HasSuffix(rest, "/quota"):
			s.handleAccountQuota(w, r, strings.TrimSuffix(rest, "/quota"))
		case strings.HasSuffix(rest, "/checkin-history"):
			s.handleAccountCheckinHistory(w, r, strings.TrimSuffix(rest, "/checkin-history"))
		case strings.HasSuffix(rest, "/refresh"):
			s.handleAccountRefresh(w, r, strings.TrimSuffix(rest, "/refresh"))
		case r.Method == http.MethodPut:
			s.handleUpdateAccount(w, r, rest)
		case r.Method == http.MethodDelete:
			s.handleDeleteAccount(w, r, rest)
		default:
			// 未匹配的子动作/方法必须明确报 404，不能落到删除分支：
			// 那样会返回「405 method not allowed」，把「路由不存在」误导成「方法不对」，
			// 例如旧版后端缺少 /refresh 时，前端只会看到一句无从下手的 405。
			responseJSON(w, http.StatusNotFound, map[string]interface{}{
				"success": false,
				"error":   "账号子接口不存在: " + rest + "（" + r.Method + "）",
			})
		}
	case path == "/api/qoder/link":
		s.handleLink(w, r)
	default:
		stripped := strings.TrimPrefix(path, "/api/qoder")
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
		responseJSON(w, map[string]interface{}{"success": true, "settings": s.publicSettings(r.Context())})
	case http.MethodPut, http.MethodPost:
		var body Settings
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			responseJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "请求体解析失败"})
			return
		}
		// Accounts 含 token 不下发，回传会抹掉凭据；DisabledModels 由专用启停接口持有。
		s.accountsMu.Lock()
		defer s.accountsMu.Unlock()
		current := s.Settings()
		body.Accounts = current.Accounts
		body.DisabledModels = current.DisabledModels
		body.EnabledModels = current.EnabledModels
		if err := s.SaveSettings(r.Context(), body); err != nil {
			responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		if !body.Enabled {
			s.unlinkIfDisabled(r.Context())
		}
		responseJSON(w, map[string]interface{}{"success": true, "settings": s.publicSettings(r.Context())})
	default:
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
	}
}

// publicSettings 返回可下发前端的设置（账号已脱敏）。
func (s *Service) publicSettings(ctx context.Context) map[string]interface{} {
	st := s.Settings()
	views := s.accountViews(ctx, st.Accounts)
	return map[string]interface{}{
		"enabled":                  st.Enabled,
		"modelPrefix":              st.ModelPrefix,
		"proxyPoolId":              st.ProxyPoolID,
		"disabledModels":           st.DisabledModels,
		"enabledModels":            st.EnabledModels,
		"autoCheckin":              st.autoCheckinEnabled(),
		"autoCheckinTimes":         st.checkinTimes(),
		"autoRefreshToken":         st.autoRefreshEnabled(),
		"checkinGapMs":             st.checkinGap().Milliseconds(),
		"checkinJitterMs":          st.checkinJitter().Milliseconds(),
		"checkinStaggerSec":        int(st.checkinStaggerWindow().Seconds()),
		"checkinStagger":           st.checkinStaggerEnabled(),
		"checkinFullDeviceHeaders": st.checkinFullDeviceHeaders(),
		"accountStrategy":          normalizeStrategy(st.AccountStrategy),
		"accounts":                 views,
	}
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := s.Settings()
	available, cooling := 0, 0
	now := time.Now()
	for _, a := range st.Accounts {
		if accountAvailable(a) {
			available++
		}
		if s.inCooldown(a.ID, now) {
			cooling++
		}
	}
	payload := map[string]interface{}{
		"enabled":        st.Enabled,
		"upstreamReady":  s.upstreamReady(),
		"accountCount":   len(st.Accounts),
		"availableCount": available,
		"coolingCount":   cooling,
		"modelCount":     len(s.catalog()),
		"linkBaseUrl":    s.linkBaseURL(),
	}
	// 池级限流状态：前端据此显示「账号池被上游限流」与推断的恢复时刻。
	// 注意标明 inferred=true —— 该时刻由上游每日重置规则推断，不是上游下发。
	if limited, until, msg := s.poolLimitStatus(now); limited {
		payload["poolLimited"] = true
		payload["poolLimitedUntil"] = until.In(cstZone).Format(time.RFC3339)
		payload["poolLimitedUntilLocal"] = until.In(cstZone).Format("2006-01-02 15:04")
		payload["poolLimitedInferred"] = true
		payload["poolLimitedMessage"] = msg
	}
	responseJSON(w, payload)
}

func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
		return
	}
	responseJSON(w, map[string]interface{}{"success": true, "modelCount": len(s.catalog())})
}

func (s *Service) upstreamReady() bool { return upstreamImplemented }

// -----------------------------------------------------------------------------
// 站点时区与小工具
// -----------------------------------------------------------------------------

const siteLocCacheTTL = 5 * time.Minute

func (s *Service) siteLocation(ctx context.Context) *time.Location {
	s.locMu.Lock()
	defer s.locMu.Unlock()
	if s.locCache != nil && time.Since(s.locCacheAt) < siteLocCacheTTL {
		return s.locCache
	}
	loc := timeutil.LocationFromName("")
	if db, err := s.open(ctx); err == nil {
		loc = timeutil.LocationFromSettings(ctx, db)
		db.Close()
	}
	s.locCache, s.locCacheAt = loc, time.Now()
	return loc
}

func responseJSON(w http.ResponseWriter, statusOrPayload interface{}, payload ...interface{}) {
	status := http.StatusOK
	var body interface{} = statusOrPayload
	if len(payload) > 0 {
		if st, ok := statusOrPayload.(int); ok {
			status = st
			body = payload[0]
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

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
	return "http://127.0.0.1:" + strconv.Itoa(port) + "/api/qoder/v1"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
