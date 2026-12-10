package workbuddy

// 真实上游目录快照的回归测试（2026-12-10 抓取）。
//
// 抓取方式（与 fetchCatalogAt 相同的请求头）：
//
//	GET https://copilot.tencent.com/v3/config                （国内版，CLI 身份）
//	GET https://www.workbuddy.cn/v3/config                   （办公版，桌面端身份）
//	GET https://www.workbuddy.ai/v3/config                   （国际版，桌面端身份）
//	X-User-Id: 00000000-0000-0000-0000-000000000000 / X-Product: SaaS
//
// 只抽取「计费相关」字段（id / name / credits / modelPromotions），把快照放进
// testdata/，不依赖网络。快照变旧不代表测试失效：它锁定的是**判定规则**——
// 若上游改了计费口径（例如国际版不再给 credits），需要重新抓一份再更新期望。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type catalogSnapshot struct {
	Models []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Credits string `json:"credits"`
	} `json:"models"`
	Promotions []upstreamPromotion `json:"modelPromotions"`
}

// loadCatalogSnapshot 把 testdata 里的快照还原成 ModelInfo（只填计费字段）。
func loadCatalogSnapshot(t *testing.T, region string) []ModelInfo {
	t.Helper()
	path := filepath.Join("testdata", "catalog-"+region+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("缺少 %s 目录快照: %v", region, err)
	}
	var snap catalogSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("解析 %s 快照失败: %v", region, err)
	}
	now := time.Now()
	promotions := buildPromotionIndex(snap.Promotions, now)
	out := make([]ModelInfo, 0, len(snap.Models))
	for _, m := range snap.Models {
		mult, parsed := parseCredits(m.Credits)
		out = append(out, ModelInfo{
			ID:                m.ID,
			DisplayName:       firstNonEmpty(m.Name, m.ID),
			CreditsMultiplier: mult,
			CreditsParsed:     parsed,
			CreditsLabel:      m.Credits,
			Promotion:         promotions[m.ID],
		})
	}
	return out
}

// 快照口径：用同一套「办公版借国内版计费」的补齐逻辑，验证三个区域的判定结果。
//
// 快照做了两处**只删不改**的最小裁剪（见 testdata/README 说明）：
//   - 国际版快照删掉 glm-5.4：真实目录里国际版也提供该模型（x0.69），无法用来验证
//     「另一区域没有该模型时必须判未知」；这类负例由 prefer 规则的单测覆盖。
//   - 其它条目原样保留。
func TestRealCatalogBillingTiers(t *testing.T) {
	byRegion := map[string][]ModelInfo{
		regionCN:   loadCatalogSnapshot(t, "cn"),
		regionWB:   loadCatalogSnapshot(t, "wb"),
		regionIntl: loadCatalogSnapshot(t, "intl"),
	}
	// 复用生产代码的补齐规则（不做网络请求的部分）：办公版缺计费字段时用国内版同 id 补齐。
	cnByID := map[string]ModelInfo{}
	for _, m := range byRegion[regionCN] {
		cnByID[m.ID] = m
	}
	wb := byRegion[regionWB]
	seen := map[string]bool{}
	for i := range wb {
		seen[wb[i].ID] = true
		if wb[i].CreditsParsed || wb[i].CreditsLabel != "" {
			continue
		}
		if src, ok := cnByID[wb[i].ID]; ok {
			wb[i].CreditsParsed = src.CreditsParsed
			wb[i].CreditsMultiplier = src.CreditsMultiplier
			wb[i].CreditsLabel = src.CreditsLabel
		}
	}
	for _, m := range byRegion[regionCN] {
		if !seen[m.ID] {
			wb = append(wb, m)
		}
	}
	byRegion[regionWB] = wb

	now := time.Now()
	cases := []struct {
		region, model string
		want          int
	}{
		// 国际版 deepseek-v4.1-flash：credits 为 x0.00 且带免费促销 → 免费。
		{regionIntl, "deepseek-v4.1-flash", billingFree},
		// 国内版同一模型是 x0.11 credits → 按倍率计费。
		{regionCN, "deepseek-v4.1-flash", billingMetered},
		// 办公版没有 credits，按同域国内版口径补齐 → 与国内版一致。
		{regionWB, "deepseek-v4.1-flash", billingMetered},
		// hy4flash-free：三处都是 x0.00（办公版目录没列出，靠补齐）。
		{regionCN, "hy4flash-free", billingFree},
		{regionWB, "hy4flash-free", billingFree},
		{regionIntl, "hy4flash-free", billingFree},
		// 国内版有、国际版没有的模型：国际版区域必须判「未知」而不是借国内版的值。
		{regionIntl, "glm-5.4", billingUnknown},
		{regionCN, "glm-5.4", billingMetered},
	}
	for _, tc := range cases {
		if got := regionModelBillingTier(byRegion, tc.region, tc.model, now); got != tc.want {
			t.Errorf("%s/%s 档位=%d want=%d", tc.region, tc.model, got, tc.want)
		}
	}
}
