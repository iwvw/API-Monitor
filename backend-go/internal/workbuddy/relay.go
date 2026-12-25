package workbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/accountpick"
	"github.com/iwvw/api-monitor/backend-go/internal/applog"
)

// maxChatBodyBytes 是对话请求体的大小上限（16MB），超出视为异常请求。
const maxChatBodyBytes = 16 << 20

// serveRelay 处理 /api/workbuddy/v1/* 的中继请求。
// 网关把本插件当作一个 OpenAI 兼容上游端点，因此这里只说 OpenAI 协议。
// stripped 是剥掉 /api/workbuddy 前缀后的路径。
func (s *Service) serveRelay(w http.ResponseWriter, r *http.Request, stripped string) {
	if !s.Settings().Enabled {
		writeOpenAIError(w, http.StatusServiceUnavailable, "WorkBuddy 插件未启用", "service_unavailable")
		return
	}
	switch {
	case r.Method == http.MethodGet && (stripped == "/v1/models" || stripped == "/v1/models/"):
		s.serveRelayModels(w)
	case r.Method == http.MethodPost && stripped == "/v1/chat/completions":
		s.serveChatCompletions(w, r)
	default:
		writeOpenAIError(w, http.StatusNotFound, "未支持的中继路径: "+stripped, "invalid_request_error")
	}
}

// serveRelayModels 输出带前缀、且在白名单内的模型列表。
// 网关用它校验/刷新端点模型名单。
func (s *Service) serveRelayModels(w http.ResponseWriter) {
	models := s.catalog(context.Background())
	enabledSet := s.effectiveEnabledSet(s.Settings())
	out := make([]map[string]interface{}, 0, len(models))
	for _, m := range models {
		id := s.prefixModel(m.ID)
		if !enabledSet[id] {
			continue
		}
		out = append(out, map[string]interface{}{
			"id":       id,
			"object":   "model",
			"created":  0,
			"owned_by": providerName,
		})
	}
	responseJSON(w, map[string]interface{}{"object": "list", "data": out})
}

// thinkingForRegion 返回某模型在**指定区域**的思考能力（未加前缀的上游模型名）。
//
// 为什么要按区域取：上游的思考能力是**按区域目录**下发的，同一 id 在不同区域
// 可能声明不同的档位（实测国际版 hy3 给 ["low","high"]，只认一档的形态在别的
// 区域也存在）。合并视图按 id 去重，取到的可能是别的区域的声明——用它归一会
// 写出上游不认的档位（回 11150）。转发到哪个区域，就用哪个区域的声明。
//
// 该区域目录未就绪、或该区域没声明思考能力时返回 nil（此时不改写 body）。
func (s *Service) thinkingForRegion(model, region string) *ThinkingConfig {
	name := strings.TrimSpace(model)
	if name == "" {
		return nil
	}
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	// 先看该区域自己的目录条目（最权威）。
	for _, m := range s.modelCacheByRegion[normalizeRegion(region)] {
		if strings.EqualFold(m.ID, name) {
			return m.Thinking
		}
	}
	// 该区域没列出/没声明：退回合并视图，优先基座，再按 regionOrder 找任一区域
	// 声明过的能力（保证不会出现「拿不到能力就不归一」的情况）。
	for _, m := range s.modelCache {
		if !strings.EqualFold(s.prefixModel(m.ID), name) && !strings.EqualFold(m.ID, name) {
			continue
		}
		if m.Thinking != nil {
			return m.Thinking
		}
		for _, reg := range regionOrder {
			if rm, ok := m.RegionMeta[reg]; ok && rm.Thinking != nil {
				return rm.Thinking
			}
		}
		return nil
	}
	return nil
}

// catalogEntryFor 返回某模型的目录条目（未加或已加前缀均可）。
func (s *Service) catalogEntryFor(model string) (ModelInfo, bool) {
	name := strings.TrimSpace(s.stripModelPrefix(strings.TrimSpace(model)))
	if name == "" {
		return ModelInfo{}, false
	}
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	for _, m := range s.modelCache {
		if strings.EqualFold(m.ID, name) {
			return m, true
		}
	}
	return ModelInfo{}, false
}

// serveChatCompletions 转发一次对话请求。
func (s *Service) serveChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxChatBodyBytes))
	_ = r.Body.Close()
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "读取请求体失败: "+err.Error(), "invalid_request_error")
		return
	}
	if len(body) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "请求体为空", "invalid_request_error")
		return
	}

	// 停用模型先判、且不依赖是否有可用账号：这是最廉价也最准确的一道闸，
	// 也覆盖了直连 /api/workbuddy/v1（绕过网关）的情况。
	requested := s.clientsModelName(body)
	if requested != "" && !s.isModelEnabledName(requested) {
		writeOpenAIError(w, http.StatusNotFound,
			"模型 "+requested+" 未在 WorkBuddy 插件中启用", "model_not_found")
		return
	}

	model := s.stripModelPrefix(requested)
	if reason := s.checkContext(body, model); reason != "" {
		writeOpenAIError(w, http.StatusBadRequest, reason, "context_length_exceeded")
		return
	}
	// 上游拒绝非流式（业务码 11101）：发给上游的 body 一律强制 stream:true，
	// 非流式由本层把 SSE 聚合回整包。模型名先剥本插件前缀，
	// 否则思考档位判定（hy3/hy4 前缀）会被前缀干扰。
	//
	// 思考档位按**上游声明的能力**归一（见 thinking.go / normalizeThinking）：
	// 模型只接受某一档时落到该档，有档位列表时映射到不小于请求的最低可用档。
	//
	// 归一依赖「转发到哪个区域」——上游的思考能力是按区域目录分别声明的，
	// 而账号是在下面选出来的。因此 body 的改写放到选号之后按账号区域做。
	//
	// 失败换号重试：单次转发最多尝试 maxAccountAttempts 个账号。
	// 失败分两类，处置**不同**（见 ratelimit.go 开头）：
	//   - 瞬时故障（429/5xx/网络/流中断）→ 换下一个账号继续尝试（不做账号级冷却）；
	//   - 模型级限流（上游点名「<模型> 超出频率限制，<时刻> 重置」）→ 只封
	//     「该账号 × 该模型」，同一账号的其它模型照常可用，且冷却到上游给的真实时刻。
	// chatCompletions 保证错误发生在写出任何响应之前，因此重试不会破坏已下发的字节。
	var lastErr error
	// 本请求期间见过的「最晚恢复时刻」：用于最后把「还要等多久」告诉调用方。
	var lastLimitUntil time.Time
	// 本轮会话 id（X-Conversation-ID）：同一请求的换号重试沿用同一值，
	// 从「一轮 send」的角度贴近官方客户端（上游不拿它存历史，复用只为形态一致）。
	conversationID := newUUIDv7()
	// attempted 记录本轮是否真的打过上游：没打过（全被限流拦下）与「打完全部失败」
	// 是两种截然不同的情形，报错也该不同。
	attempted := false
	// tried 记录本次请求已尝试过的账号：保证换号不会反复命中同一个账号。
	tried := make(map[string]bool, maxAccountAttempts)
	for attempt := 0; attempt < maxAccountAttempts; attempt++ {
		acc, ok := s.pickAccount(r.Context(), model, tried)
		if !ok {
			break
		}
		tried[acc.ID] = true
		attempted = true
		payload := forceStreamBody(rewriteForUpstreamWithThinking(body, model, s.thinkingForRegion(model, acc.Region)))
		if err := s.chatCompletions(r.Context(), w, &chatRequest{
			Account:        acc,
			Body:           payload,
			Model:          model,
			Stream:         s.clientWantsStream(body),
			ConversationID: conversationID,
		}); err == nil {
			return
		} else {
			lastErr = err
			var ue *upstreamError
			if errors.As(err, &ue) && ue.retryable {
				if ue.rateLimit {
					s.markModelLimit(acc.ID, model, ue.rateLimitUntil, ue.msg)
					if ue.rateLimitUntil.After(lastLimitUntil) {
						lastLimitUntil = ue.rateLimitUntil
					}
					continue
				}
				// 瞬时故障（429/5xx/网络/流中断）：不记账号级冷却，直接换下一个账号。
				continue
			}
			break
		}
	}

	loc := s.siteLocation(r.Context())
	// 一个号都没打成：**不能**就此断定「所有账号都被该模型限流」——选号返回 false
	// 还有别的常见原因（全部停用/无凭据/选号出错）。若不加区分地
	// 报「该模型最早 N 天后恢复」，而那个 N 天其实来自一个已停用账号的历史记录，
	// 就把用户往错误方向带了。故这里要求**确有可用账号、且它们全部被该模型限流**
	// 才报 429，否则回落到下面的常规提示。
	//
	// 此时**不发上游请求**，直接把最早恢复时刻告诉调用方——这比 502 有用得多。
	if !attempted {
		applog.Warn(r.Context(), "workbuddy", "no usable account for relay",
			"model", model,
			"accounts", s.accountPoolDiagnosis(s.Settings().Accounts, model))
		if usable, until, ok := s.allUsableAccountsModelLimited(s.Settings().Accounts, model); ok {
			writeOpenAIError(w, http.StatusTooManyRequests, fmt.Sprintf(
				"模型 %s 在当前所有可用账号（%d 个）上均处于频率限制中，最早将于 %s 恢复可用",
				model, usable, until.In(loc).Format("2006-01-02 15:04:05")), "rate_limit_error")
			return
		}
	}
	if lastErr != nil {
		// 因限流而失败：回 429 并带上恢复时刻，而不是含糊的 502 —— 调用方据此决定
		// 「换模型」还是「等到几点」。这是用户真正需要的信息。
		if lastLimitUntil.After(time.Now()) {
			writeOpenAIError(w, http.StatusTooManyRequests, fmt.Sprintf("%s（该模型将于 %s 恢复可用）",
				lastErr.Error(), lastLimitUntil.In(loc).Format("2006-01-02 15:04:05")), "rate_limit_error")
			return
		}
		writeOpenAIError(w, http.StatusBadGateway, lastErr.Error(), "upstream_error")
		return
	}
	writeOpenAIError(w, http.StatusServiceUnavailable,
		"没有可用账号：请先扫码登录，或检查账号是否已停用/token 是否已失效", "service_unavailable")
}

// maxAccountAttempts 是单次转发最多尝试的账号数（首号 + 最多两次换号）。
// 账号再多也不无限重试，避免拖垮单请求延迟。
const maxAccountAttempts = 3

// pickAccount 选取本次转发的账号。
//
// 选号策略（Settings.AccountStrategy）：
//   - least-consumed（默认）：站点时区「今天已消耗 credit 最少」的可用账号
//     （消耗相同取列表序靠前者），按实际计费额度自然拉平各账号消耗；
//   - first：列表首个可用账号，其余作主备，行为最可预期；
//   - round-robin：从上次位置继续向后轮询，请求均匀分摊；
//   - priority：先按上面的默认策略（least-consumed）选，但**先只在
//     「该模型在该账号区域明确免费」的账号里选**，免费层没有可用账号时才退回
//     全部账号（见 priorityselect.go）。
//
// 所有策略都跳过本次请求已尝试过的账号、在该 model 上被限流的
// 账号，以及不提供该模型区域外的账号（区域过滤）。权重来自内存快照，选号本身不查库。
//
// 一个可用账号都没有时，再试着刷新「已过期但可刷新」的账号（对应设置页的
// 「扫码登录 + 自动刷新」语义）。
func (s *Service) pickAccount(ctx context.Context, model string, tried map[string]bool) (Account, bool) {
	if acc, ok := s.pickByStrategy(ctx, model, tried); ok {
		return acc, true
	}
	if acc, ok := s.refreshFirstStaleAccount(ctx, model, tried); ok {
		return acc, true
	}
	return Account{}, false
}

// pickByStrategy 按配置的策略从符合硬条件的候选里选号。
//
// 这里统一处理「免费优先」那层：只有 strategyPriority 会先取免费候选，
// 其余策略的免费候选就是全部候选，行为与改造前完全一致。
func (s *Service) pickByStrategy(ctx context.Context, model string, tried map[string]bool) (Account, bool) {
	accounts := s.Settings().Accounts
	cands := s.eligibleCandidates(accounts, model, tried)
	if len(cands) == 0 {
		return Account{}, false
	}
	return s.pickFromCandidates(ctx, accounts, cands, model)
}

// pickFromCandidates 在已筛过硬条件的候选里按策略选一个。
//
// 免费优先的实现：strategyPriority 时先算一层「免费档」候选；免费档非空就只在
// 它里面按常用策略选（least-consumed 拉平同档内消耗），免费档为空（全部不可用 /
// 被限流 / 本次已试过）就退回全部候选。绝不因「想让请求走免费」而失败。
func (s *Service) pickFromCandidates(ctx context.Context, accounts []Account, cands []accountpick.Candidate, model string) (Account, bool) {
	strategy := normalizeStrategy(s.Settings().AccountStrategy)
	if strategy == strategyPriority {
		if free := s.priorityOrderCandidates(ctx, accounts, cands, model); len(free) > 0 {
			// 免费档内部统一走 least-consumed：免费额度用完后 credit 会回涨，
			// 届时自动回到按消耗拉平，不会让同一个免费账号被无限薅。
			return s.pickLeastConsumedOf(accounts, free)
		}
		strategy = strategyLeastConsumed
	}
	switch strategy {
	case strategyFirst:
		return accounts[cands[0].Index], true
	case strategyRoundRobin:
		c, ok := s.rr.Pick(cands)
		if !ok {
			return Account{}, false
		}
		return accounts[c.Index], true
	default:
		return s.pickLeastConsumedOf(accounts, cands)
	}
}

// pickLeastConsumedOf 在给定候选里挑「今天已消耗最少」的（消耗取自权重快照）。
// 候选已经过硬条件筛选，这里只做权重比较，不再重复做可用性判定。
func (s *Service) pickLeastConsumedOf(accounts []Account, cands []accountpick.Candidate) (Account, bool) {
	if len(cands) == 0 {
		return Account{}, false
	}
	s.creditDayMu.RLock()
	defer s.creditDayMu.RUnlock()
	best := cands[0]
	bestUsed := s.creditDayUsed[accounts[best.Index].ID]
	for _, c := range cands[1:] {
		u := s.creditDayUsed[accounts[c.Index].ID]
		if u < bestUsed {
			best, bestUsed = c, u
		}
	}
	return accounts[best.Index], true
}

// eligibleCandidates 收集符合硬条件（可用、未尝试、未被该模型限流、
// 区域提供该模型）的候选，保持列表序并记录原始下标。
func (s *Service) eligibleCandidates(accounts []Account, model string, tried map[string]bool) []accountpick.Candidate {
	cands := make([]accountpick.Candidate, 0, len(accounts))
	for i, a := range accounts {
		if !accountAvailable(a) {
			continue
		}
		if tried != nil && tried[a.ID] {
			continue
		}
		if model != "" && s.inModelLimit(a.ID, model) {
			continue
		}
		if !s.accountServesModel(a, model) {
			continue
		}
		cands = append(cands, accountpick.Candidate{ID: a.ID, Index: i})
	}
	return cands
}

// refreshFirstStaleAccount 找出第一个「未停用、有 refresh token、token 已失效
// 且本次请求尚未尝试过」的账号，尝试刷新并把结果落库；刷新成功才算可用。
// 仅在「所有账号都不可用」时才走到这里，是兜底路径而非常规选号。
func (s *Service) refreshFirstStaleAccount(ctx context.Context, model string, tried map[string]bool) (Account, bool) {
	for _, a := range s.Settings().Accounts {
		// 转发停用但签到仍启用的账号也要刷新：其 token 必须保持有效才能签到。
		if (a.Disabled && !checkinEligible(a)) || a.RefreshToken == "" || tokenState(a) == "valid" {
			continue
		}
		if tried != nil && tried[a.ID] {
			continue
		}
		// 刷新 token 不影响模型级限流：该模型仍被限流的账号，刷了也用不了。
		if model != "" && s.inModelLimit(a.ID, model) {
			continue
		}
		// 区域过滤：刷新兜底也不能跨区（国际独有模型不去国内账号）。
		if !s.accountServesModel(a, model) {
			continue
		}
		acc := a
		if err := s.refreshAccessToken(ctx, &acc); err != nil {
			acc.LastError = err.Error()
			_ = s.upsertAccount(ctx, acc)
			continue
		}
		if err := s.upsertAccount(ctx, acc); err != nil {
			continue
		}
		return acc, accountAvailable(acc)
	}
	return Account{}, false
}

// autoRefreshInterval 是后台自动刷新的扫描周期。
const autoRefreshInterval = 5 * time.Minute

// StartAutoRefresh 启动 access token 自动刷新：定期把即将过期/已过期的账号
// 提前换成新 token，避免转发时才发现失效。ctx 取消时退出。
func (s *Service) StartAutoRefresh(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(autoRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.RefreshStaleAccounts(ctx)
			case <-ctx.Done():
				return
			}
		}
	}()
}

// RefreshStaleAccounts 刷新两类账号：
//  1. 临期/已过期（tokenState 非 valid）——保证转发与签到不中断；
//  2. 距上次刷新超过 keepAliveRefreshInterval 的——防止国内版 offline session
//     因长期 idle 被上游回收（详见 auth.go 的 keepAliveRefreshInterval 说明）。
//
// 「参与转发或参与签到、有 refresh token」是两类共同的前提。单个账号失败不影响
// 其它账号，失败原因写回 LastError 便于前端排障。
func (s *Service) RefreshStaleAccounts(ctx context.Context) {
	now := time.Now()
	for _, a := range s.Settings().Accounts {
		if (a.Disabled && !checkinEligible(a)) || a.RefreshToken == "" {
			continue
		}
		expiring := tokenState(a) != "valid"
		keepAlive := shouldKeepAlive(a, now)
		if !expiring && !keepAlive {
			continue
		}
		acc := a
		before := acc.AccessToken
		if err := s.refreshAccessToken(ctx, &acc); err != nil {
			acc.LastError = err.Error()
			_ = s.upsertAccount(ctx, acc)
			continue
		}
		if acc.AccessToken == before && acc.LastRefreshAt == a.LastRefreshAt {
			continue
		}
		_ = s.upsertAccount(ctx, acc)
	}
}

// clientsModelName 从请求体读出客户端模型名（仅顶层 model 字段），不去前缀。
func (s *Service) clientsModelName(body []byte) string {
	var payload map[string]interface{}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	m, _ := payload["model"].(string)
	return strings.TrimSpace(m)
}

// clientWantsStream 读取客户端原始请求里的 stream 意图。
// 必须在 forceStreamBody 之前调用（那之后 stream 恒为 true）。
func (s *Service) clientWantsStream(body []byte) bool {
	var payload map[string]interface{}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	v, _ := payload["stream"].(bool)
	return v
}
