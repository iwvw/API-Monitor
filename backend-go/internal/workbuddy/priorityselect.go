package workbuddy

// 本文件实现「账号 × 模型」的计费优先级：同一个模型在不同区域的目录里可能
// 一个免费、一个按倍率扣积分（实测 deepseek-v4.1-flash 国际版 x0.00、国内版
// x0.11；Office 版整份目录不返回 credits），选号时应当先把请求交给免费的那一侧，
// 免费通道被限流/不可用后再退回按倍率计费的账号。
//
// 三件必须守住的事实（全部来自 2026-12 之前的一次目录实测与生产用量库，
// 改判定前请重新核实）：
//  1. 「免费」有三个来源，缺一不可：
//     - credits 倍率为 0（x0.00 credits，如国际版 deepseek-v4.1-flash）；
//     - 目录级 modelPromotions 的免费促销（factor 0，如 hy4flash-free）；
//     - credits 字段缺失（目录根本不返回倍率）—— 只能算**未知**，不能当成免费。
//  2. 未知区域的倍率不能借用别的区域的值：merged 视图里 wb 条目会继承 cn 的
//     CreditsMultiplier（见 mergeCatalogs），拿它当「办公版倍率」会把两个免费
//     模型判成按倍率计费，从而把请求从免费的国际版账号赶走。故本文件一律按
//     IDRegions / Regions 判定「该区域的目录是否真的声明过这个模型」。
//  3. 有模型的倍率是**型号级**的，按 id 对齐：deepseek-v4.1-flash（intl）与
//     deepseek-v4.1-flash-sg（别的 id）在目录里是两个条目、同一个型号，
//     促销也按型号名挂。按型号名归一后再比较，避免把同一型号的两代拆开。
//
// 判定结果是**纯函数 + 缓存**：路由目录 10 分钟刷新一次，期间选号每个请求都要
// 用到，不能每次扫全表。

import (
	"context"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/accountpick"
)

// billingTier 是「账号 × 模型」的计费档位，数值越小越优先。
//
// 只区分免费与收费两类：目录里没有任何「额度」字段能表达"这个账号还有多少免费
// 额度用完没有"，把收费档再细分（x0.03 与 x0.11 谁先）没有可靠依据，反而会和
// least-consumed 的拉平目标打架。等免费用量耗尽后上游会自己按倍率计费或限流，
// 届时 credit 会恢复到帐（usage.credit > 0），再由「未扣费」观测来纠偏。
const (
	// billingFree 表示该模型在该账号所属区域的目录里被明确标为免费。
	billingFree = 0
	// billingMetered 表示该模型按倍率扣积分（任何 > 0 的倍率，或缺省）。
	billingMetered = 1
	// billingUnknown 表示该区域的目录没有可靠计费信息（如办公版不返回 credits），
	// 或目录尚未加载。排在最后，避免和「确定按倍率计费」的账号争抢。
	billingUnknown = 2
)

// billingPriorityCacheTTL 是「型号 → 区域档位」缓存的存活时长。上游促销按天/按
// 小时切换档期，10 分钟与路由目录同频，足够及时。
const billingPriorityCacheTTL = 10 * time.Minute

// modelBillingKey 返回型号级的归一化 key：优先取显示名（上游对同一型号在
// 不同区域可能用不同 id，如 deepseek-v4.1-flash / deepseek-v4.1-flash-sg），
// 缺失时退回 id。归一规则与 mergeCatalogs 判定型号归属时一致。
func modelBillingKey(m ModelInfo) string {
	key := normalizeModelName(firstNonEmpty(m.DisplayName, m.ID))
	if key == "" {
		key = normalizeModelName(m.ID)
	}
	return key
}

// regionModelBillingTier 计算「某区域目录里某型号的计费档位」。
//
// models 是**各区域**的原始目录（region → 条目），必须传全部区域而不是某个
// 区域的切片：同一 id 在不同区域的目录条目字段完全相同（同一型号在不同区域用
// 不同 id 时也一样），用「分组键」拼接后无法再反推某条记录来自哪个区域。所以
// 判定顺序是「先按 id 定位记录 → 再取该记录在那个区域里的值」。
//
// 同一型号在该区域可能有多条（不同 id 共用同一个显示名）：取最优惠的一条——
// 该区域确实存在一个免费入口，就应该优先把请求交给这个区域的账号。
//
// 返回的 tier 取值见 billingFree / billingMetered / billingUnknown；对上层
// 「要不要优先」这个问题，直接看返回值 tier == billingFree 即可。
func regionModelBillingTier(byRegion map[string][]ModelInfo, region, model string, now time.Time) int {
	region = normalizeRegion(region)
	name := normalizeModelName(model)
	if name == "" {
		return billingUnknown
	}
	best := billingUnknown
	// 只扫该区域的**原始条目**；同 id 的其它区域条目不可借用（口径可能不同）。
	for _, m := range byRegion[region] {
		if !strings.EqualFold(m.ID, model) && modelBillingKey(m) != name {
			continue
		}
		// 促销按时间窗过滤：过期活动不再算免费（否则会持续白给）。
		if m.Promotion.Free() && promotionActiveAt(m.Promotion, now) {
			return billingFree
		}
		if m.CreditsParsed {
			if m.CreditsMultiplier <= 0 {
				best = billingFree
			} else if best > billingMetered {
				best = billingMetered
			}
			continue
		}
		// credits 字段缺失不是免费：保持 unknown，不能因为「同区域另有免费条目」
		// 或「上游没给数字」就把未知判成免费——那会把请求白送到按倍率计费的账号上。
	}
	return best
}

// promotionActiveAt 判断一条促销在当前时刻是否可视为生效。
// Promotion.ValidUntil 是上游原样下发的字符串；解析失败时按「仍在生效」处理
// （与 buildPromotionIndex 的取舍保持一致：宁可多认一次促销，也不要凭空取消）。
func promotionActiveAt(p *Promotion, now time.Time) bool {
	if p == nil {
		return false
	}
	until, ok := parseUpstreamTime(p.ValidUntil)
	if !ok {
		return true
	}
	return now.Before(until)
}

// modelPriorityCache 是「账号 ID × 上游模型名 → 档位」的快照。
// accountID 用账号 ID 而不是区域：同一区域的两个账号共享结论，按账号存是
// 因为选号循环就是按账号遍历的，键对齐能省掉一层间接。
type modelPriorityCache struct {
	at      time.Time
	entries map[string]int
}

// priorityCacheKey 组合「账号 × 模型」缓存键。账号 ID 与模型名都是受限字符集，
// 用 NUL 拼接不会产生歧义（与 modelLimitKey 同理）。
func priorityCacheKey(accountID, model string) string {
	return accountID + "\x00" + model
}

// modelPrioritySnapshot 返回当期缓存（未命中或过期时返回 nil）。
func (s *Service) modelPrioritySnapshot() *modelPriorityCache {
	s.modelPriorityMu.Lock()
	defer s.modelPriorityMu.Unlock()
	if s.modelPriority == nil || time.Since(s.modelPriority.at) > billingPriorityCacheTTL {
		return nil
	}
	return s.modelPriority
}

// modelPriorityTier 返回「该账号跑该模型时上游目录声明的计费档位」。
//
// 目录没就绪（尚未拉到任何区域目录）时一律返回 billingUnknown：这种情况下
// 选号不能凭猜测把请求往某一边赶，交给常用策略即可。
func (s *Service) modelPriorityTier(ctx context.Context, acc Account, model string) int {
	model = strings.TrimSpace(model)
	if model == "" {
		return billingUnknown
	}
	now := time.Now()
	if snap := s.modelPrioritySnapshot(); snap != nil {
		if tier, ok := snap.entries[priorityCacheKey(acc.ID, model)]; ok {
			return tier
		}
	}
	tier := s.computeModelPriorityTier(ctx, acc, model, now)

	s.modelPriorityMu.Lock()
	if s.modelPriority == nil || time.Since(s.modelPriority.at) > billingPriorityCacheTTL {
		s.modelPriority = &modelPriorityCache{at: now, entries: map[string]int{}}
	}
	// 缓存为空但目录同步期间读到了 billingUnknown：不要把它写死，
	// 等下次目录刷新后自然会算出真值（这里写进去只是省一次扫描）。
	s.modelPriority.entries[priorityCacheKey(acc.ID, model)] = tier
	s.modelPriorityMu.Unlock()
	return tier
}

// computeModelPriorityTier 直接用**各区域原始目录**计算档位：不能走合并视图，
// 合并后同 id 的条目只剩打底区域的值（见 regionModelBillingTier 的说明）。
func (s *Service) computeModelPriorityTier(ctx context.Context, acc Account, model string, now time.Time) int {
	region := normalizeRegion(acc.Region)
	s.modelMu.Lock()
	sets := s.modelCacheByRegion
	stale := len(sets) == 0
	s.modelMu.Unlock()
	if stale {
		if merged, fetched := s.refreshCatalogs(ctx); merged != nil {
			s.storeCatalogSnapshot(merged, fetched)
			s.initModelWhitelist(ctx, merged)
			sets = fetched
		}
	}
	if len(sets) == 0 {
		return billingUnknown
	}
	return regionModelBillingTier(sets, region, model, now)
}

// priorityOrderCandidates 从候选账号里挑出「该模型在该账号区域是免费」的那一
// 批（保持传入顺序）。上半区的候选为空时，调用方按原有策略在**全部**候选里选，
// 这就是「免费优先，免费不可用再退回原策略」的全部语义。
//
// 两个约束：
//   - 不做「取消免费」的决策：免费层全被本次请求的 tried 排除时，其余候选照常
//     兜底，绝不因为「想省钱」而让请求失败；
//   - 只读目录缓存，不打上游。
func (s *Service) priorityOrderCandidates(ctx context.Context, accounts []Account, cands []accountpick.Candidate, model string) (free []accountpick.Candidate) {
	if model == "" || len(cands) == 0 {
		return nil
	}
	out := make([]accountpick.Candidate, 0, len(cands))
	for _, c := range cands {
		if c.Index < 0 || c.Index >= len(accounts) {
			continue
		}
		if tier := s.modelPriorityTier(ctx, accounts[c.Index], model); tier == billingFree {
			out = append(out, c)
		}
	}
	return out
}
