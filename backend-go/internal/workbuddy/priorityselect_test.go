package workbuddy

// 免费优先选号（priorityselect.go）与策略可见性（DisabledStrategies）的单测。
//
// 这里刻意**不依赖真实上游目录**：用最小的 ModelInfo 夹具把三个最容易写错的
// 判定锁住——免费识别、未知 ≠ 免费、跨区域不借值。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/accountpick"
)

// seedRegionCatalog 直接注入某区域的原始目录快照（绕过网络）。
func seedRegionCatalog(s *Service, region string, models []ModelInfo) {
	s.modelMu.Lock()
	if s.modelCacheByRegion == nil {
		s.modelCacheByRegion = map[string][]ModelInfo{}
	}
	s.modelCacheByRegion[region] = models
	s.regionModelSet = buildRegionModelSet(s.modelCacheByRegion)
	s.modelCache = mergeCatalogs(s.modelCacheByRegion)
	s.modelCacheAt = time.Now()
	s.modelMu.Unlock()
	s.modelPriorityMu.Lock()
	s.modelPriority = nil
	s.modelPriorityMu.Unlock()
}

func freeNow() *Promotion { return &Promotion{ID: "promo", Factor: 0, Label: "Free now"} }

// 判定规则：倍率 0 = 免费；免费促销 = 免费；倍率 > 0 = 按倍率；缺 credits = 未知。
func TestRegionModelBillingTier(t *testing.T) {
	now := time.Now()
	models := []ModelInfo{
		{ID: "zero", DisplayName: "Zero", CreditsParsed: true, CreditsMultiplier: 0},
		{ID: "paid", DisplayName: "Paid", CreditsParsed: true, CreditsMultiplier: 0.11},
		{ID: "promo", DisplayName: "Promo", CreditsParsed: true, CreditsMultiplier: 0.5, Promotion: freeNow()},
		{ID: "nofield", DisplayName: "NoField"},
		// 同型号的另一代：按显示名归一后与 deepseek-v4.1-flash 同属于一个型号。
		{ID: "flash-sg", DisplayName: "Deepseek-V4.1-Flash", CreditsParsed: true, CreditsMultiplier: 0.11},
		{ID: "dsflash", DisplayName: "Deepseek-V4.1-Flash", CreditsParsed: true, CreditsMultiplier: 0},
	}
	cases := []struct {
		model string
		want  int
	}{
		{"zero", billingFree},
		{"paid", billingMetered},
		{"promo", billingFree},
		{"nofield", billingUnknown},
		{"", billingUnknown},
		{"missing", billingUnknown},
		// 按型号名归一：同型号里有一条免费，就认为该区域这个型号可免费调用。
		{"dsflash", billingFree},
	}
	byRegion := map[string][]ModelInfo{regionCN: models}
	for _, tc := range cases {
		if got := regionModelBillingTier(byRegion, regionCN, tc.model, now); got != tc.want {
			t.Errorf("%q 档位=%d want=%d", tc.model, got, tc.want)
		}
	}

	// 过期的免费促销不再算免费。
	expired := []ModelInfo{{
		ID: "old", DisplayName: "Old", CreditsParsed: true, CreditsMultiplier: 0.5,
		Promotion: &Promotion{ID: "old", Factor: 0, ValidUntil: "2020-01-01T00:00:00+08:00"},
	}}
	if got := regionModelBillingTier(map[string][]ModelInfo{regionCN: expired}, regionCN, "old", now); got != billingMetered {
		t.Errorf("过期促销应交回按倍率计费，得到 %d", got)
	}

	// credits 字段缺失不被同区域其它模型的免费条目污染，也不盖掉已知收费。
	mixed := []ModelInfo{
		{ID: "a", DisplayName: "A", CreditsParsed: true, CreditsMultiplier: 0},
		{ID: "b", DisplayName: "B"},
	}
	if got := regionModelBillingTier(map[string][]ModelInfo{regionCN: mixed}, regionCN, "b", now); got != billingUnknown {
		t.Errorf("缺 credits 应判未知，得到 %d", got)
	}
}

// 回归：同一 id 在两个区域的值不同时，本区域的判定只看本区域的原始条目。
// 合并视图里 intl 的 hy3（x0.00）会被打底区域 cn 的 x0.50 覆盖，若选号读合并视图，
// 国际版的免费账号就永远不会被优先选中。
func TestBillingTierReadsOwnRegionRawEntries(t *testing.T) {
	now := time.Now()
	byRegion := map[string][]ModelInfo{
		regionCN:   {{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0.5}},
		regionIntl: {{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0}},
	}
	if got := regionModelBillingTier(byRegion, regionCN, "hy3", now); got != billingMetered {
		t.Errorf("国内版应按 x0.50 判收费，得到 %d", got)
	}
	if got := regionModelBillingTier(byRegion, regionIntl, "hy3", now); got != billingFree {
		t.Errorf("国际版应按自身 x0.00 判免费，得到 %d", got)
	}
	// 合并视图本身确实会被打底区域覆盖 —— 这正是不能拿它做判定的原因。
	merged := mergeCatalogs(byRegion)
	if len(merged) != 1 || merged[0].CreditsMultiplier != 0.5 {
		t.Fatalf("合并视图应保留打底区域倍率（既有展示语义），得到 %+v", merged)
	}
}

// 候选分层：只在「明确免费」里挑；免费层为空时上层策略退回全部候选。
func TestPriorityOrderCandidatesSplitsFreeLayer(t *testing.T) {
	s := newTestService(t)
	seedRegionCatalog(s, regionCN, []ModelInfo{
		{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0.5},
	})
	seedRegionCatalog(s, regionIntl, []ModelInfo{
		{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0},
	})

	accounts := []Account{
		regionedAccount("cn-1", "t1", regionCN),
		regionedAccount("intl-1", "t2", regionIntl),
	}
	cands := []accountpick.Candidate{{ID: "cn-1", Index: 0}, {ID: "intl-1", Index: 1}}
	free := s.priorityOrderCandidates(context.Background(), accounts, cands, "hy3")
	if len(free) != 1 || free[0].ID != "intl-1" {
		t.Fatalf("免费层应只有国际版账号，得到 %v", free)
	}

	// 国际版账号被本次请求试过后，免费层为空 —— 上层必须退回全部候选，
	// 而不是因为「免费账号都试过了」直接失败。
	tried := map[string]bool{"intl-1": true}
	all := s.eligibleCandidates(accounts, "hy3", tried)
	if len(all) != 1 || all[0].ID != "cn-1" {
		t.Fatalf("候选应只剩国内版账号，得到 %v", all)
	}
	if free := s.priorityOrderCandidates(context.Background(), accounts, all, "hy3"); len(free) != 0 {
		t.Fatalf("免费层应为空，得到 %v", free)
	}

	// 没有任何区域声明该模型 → 未知，同样不进免费层。
	if free := s.priorityOrderCandidates(context.Background(), accounts, cands, "unknown-model"); len(free) != 0 {
		t.Fatalf("未知档位不应进免费层，得到 %v", free)
	}
}

// strategyPriority：先只在免费账号里选（免费层内按今日消耗拉平），免费层空了
// 再退回普通 least-consumed，绝不失败。
func TestPickByStrategyPriorityPrefersFreeAccounts(t *testing.T) {
	s := newTestService(t)
	seedRegionCatalog(s, regionCN, []ModelInfo{
		{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0.5},
	})
	seedRegionCatalog(s, regionIntl, []ModelInfo{
		{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0},
	})
	accounts := []Account{
		regionedAccount("cn-1", "t1", regionCN),
		regionedAccount("intl-1", "t2", regionIntl),
		regionedAccount("intl-2", "t3", regionIntl),
	}
	s.mu.Lock()
	s.settings = Settings{AccountStrategy: strategyPriority, Accounts: accounts}
	s.mu.Unlock()
	// 国内版账号今天消耗为 0、国际版账号各消耗 1：least-consumed 会先选国内版，
	// priority 必须先选国际版。
	s.creditDayUsed = map[string]float64{"cn-1": 0, "intl-1": 1, "intl-2": 2}

	acc, ok := s.pickByStrategy(context.Background(), "hy3", nil)
	if !ok || acc.ID != "intl-1" {
		t.Fatalf("priority 应优先选免费的 intl-1，得到 %v/%v", acc.ID, ok)
	}

	// 免费账号都试过之后，退回普通策略选国内版（按今日消耗最少）。
	acc, ok = s.pickByStrategy(context.Background(), "hy3", map[string]bool{"intl-1": true, "intl-2": true})
	if !ok || acc.ID != "cn-1" {
		t.Fatalf("免费层耗尽后应退回 cn-1，得到 %v/%v", acc.ID, ok)
	}

	// 同一模型没有任何免费入口时，priority 与 least-consumed 结果一致。
	seedRegionCatalog(s, regionCN, []ModelInfo{{ID: "glm", DisplayName: "GLM", CreditsParsed: true, CreditsMultiplier: 0.5}})
	seedRegionCatalog(s, regionIntl, []ModelInfo{{ID: "glm", DisplayName: "GLM", CreditsParsed: true, CreditsMultiplier: 0.2}})
	acc, ok = s.pickByStrategy(context.Background(), "glm", nil)
	if !ok || acc.ID != "cn-1" {
		t.Fatalf("无免费入口时应按今日消耗选 cn-1，得到 %v/%v", acc.ID, ok)
	}
}

// 其它策略不受 priority 影响：first 在免费账号不在首位时仍取首位（回归保护）。
func TestPriorityDoesNotLeakIntoOtherStrategies(t *testing.T) {
	s := newTestService(t)
	seedRegionCatalog(s, regionCN, []ModelInfo{{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0.5}})
	seedRegionCatalog(s, regionIntl, []ModelInfo{{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0}})
	accounts := []Account{
		regionedAccount("cn-1", "t1", regionCN),
		regionedAccount("intl-1", "t2", regionIntl),
	}
	s.mu.Lock()
	s.settings = Settings{AccountStrategy: strategyFirst, Accounts: accounts}
	s.mu.Unlock()
	acc, ok := s.pickByStrategy(context.Background(), "hy3", nil)
	if !ok || acc.ID != "cn-1" {
		t.Fatalf("first 策略不应被免费优先改写，得到 %v/%v", acc.ID, ok)
	}
}

// 禁用策略只影响「下拉能否新选」：已保存的值照常生效，下拉里保留它并标 disabled。
func TestStrategyOptionsRespectDisabledList(t *testing.T) {
	s := newTestService(t)
	s.mu.Lock()
	s.settings = Settings{AccountStrategy: strategyRoundRobin, DisabledStrategies: []string{strategyRoundRobin, strategyFirst, "not-a-strategy"}}
	s.mu.Unlock()

	opts := s.strategyOptions()
	list, _ := opts["options"].([]map[string]interface{})
	values := map[string]map[string]interface{}{}
	for _, o := range list {
		values[o["value"].(string)] = o
	}
	if _, ok := values[strategyFirst]; ok {
		t.Error("被禁用且未选中的策略不应出现在下拉里")
	}
	rr, ok := values[strategyRoundRobin]
	if !ok || rr["disabled"] != true {
		t.Errorf("当前选中的策略即便被禁用也要保留并标 disabled: %+v", rr)
	}
	removed, _ := opts["removed"].([]string)
	if len(removed) != 3 {
		t.Errorf("removed 应含未被选中的三个合法策略（未知值被丢弃），得到 %v", removed)
	}
}

// 策略归一化 + 禁用名单落库前后一致。
func TestSaveSettingsNormalizesDisabledStrategies(t *testing.T) {
	s := newTestService(t)
	if err := s.SaveSettings(context.Background(), Settings{
		Enabled:            true,
		DisabledStrategies: []string{"FIRST", "first", "bogus"},
	}); err != nil {
		t.Fatal(err)
	}
	st := s.Settings()
	if len(st.DisabledStrategies) != 1 || st.DisabledStrategies[0] != strategyFirst {
		t.Fatalf("禁用名单应归一为 [first]，得到 %v", st.DisabledStrategies)
	}
	if st.AccountStrategy != strategyLeastConsumed {
		t.Fatalf("空策略应归一为默认 least-consumed，得到 %s", st.AccountStrategy)
	}
}

// 面板接口：设置里带策略选项，模型列表带逐区域计费档位。
func TestSettingsAndModelsExposePriorityInfo(t *testing.T) {
	s := newTestService(t)
	seedRegionCatalog(s, regionCN, []ModelInfo{
		{ID: "hy3", DisplayName: "Hy3", CreditsParsed: true, CreditsMultiplier: 0.5},
		{ID: "hy4flash-free", DisplayName: "Hy4 flash", CreditsParsed: true, CreditsMultiplier: 0},
	})

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/workbuddy/settings", nil))
	var settingsPayload struct {
		Success   bool `json:"success"`
		Settings  map[string]any
		Settings2 struct {
			StrategyOptions map[string]any `json:"strategyOptions"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &settingsPayload); err != nil {
		t.Fatal(err)
	}
	if settingsPayload.Settings2.StrategyOptions == nil {
		t.Fatalf("settings 应带 strategyOptions: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/workbuddy/models", nil))
	var models struct {
		Models []struct {
			ID              string            `json:"id"`
			BillingPriority map[string]string `json:"billingPriority"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &models); err != nil {
		t.Fatal(err)
	}
	byID := map[string]string{}
	for _, m := range models.Models {
		byID[m.ID] = m.BillingPriority["cn"]
	}
	if byID["hy3"] != "metered" {
		t.Errorf("hy3 在国内版应标 metered，得到 %q", byID["hy3"])
	}
	if byID["hy4flash-free"] != "free" {
		t.Errorf("hy4flash-free 在国内版应标 free，得到 %q", byID["hy4flash-free"])
	}
}

// 用量记账：上游报告 credit=0 的请求要单独计数（与「没上报 credit」区分）。
func TestRecordUsageCountsZeroCredit(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()
	s.recordUsage(ctx, "u1", "hy3", map[string]any{"prompt_tokens": float64(10), "credit": float64(0)})
	s.recordUsage(ctx, "u1", "hy3", map[string]any{"prompt_tokens": float64(10), "credit": float64(0.03)})
	// 没上报 credit：既不计扣费，也不计入免费调用。
	s.recordUsage(ctx, "u1", "hy3", map[string]any{"prompt_tokens": float64(10)})

	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	for k, v := range s.usagePending {
		if k.accountID != "u1" || k.model != "hy3" {
			continue
		}
		if v.requests != 3 {
			t.Errorf("requests=%d want=3", v.requests)
		}
		if v.zeroCredit != 1 {
			t.Errorf("zeroCredit=%d want=1", v.zeroCredit)
		}
	}
}

// regionedAccount 造一个指定区域的可用账号。
func regionedAccount(id, token, region string) Account {
	a := validAccount(id, token)
	a.Region = region
	return a
}
