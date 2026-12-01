package modelhub

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/iwvw/api-monitor/backend-go/internal/response"
)

// captureUpstreamErrBody 从上游错误响应体中提取一段用于透传的根因文本：
// 优先取 JSON 错误体里的 error.message（或上游信封的 msg），否则回退原始正文。
// 结果按 relayErrorBodyLimit 截断，避免把上游大 body 写进日志与错误文案。
func captureUpstreamErrBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	return truncateForLog(strings.TrimSpace(upstreamErrorMessage(body)), relayErrorBodyLimit)
}

// aggregatedUnavailableMessage 在「全部候选端点失败」时组装错误文案：
// 基础文案之外，附加最后一次失败捕获到的上游真实原因，避免只报网关合成的
// 「所有端点均返回 HTTP N」而把根因（业务码/安全策略原文等）吞掉。
func aggregatedUnavailableMessage(base, detail string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return base
	}
	return base + "；上游返回：" + detail
}

// isRateLimitResponse 判断上游响应是否命中限流（429/439 或正文含限流关键词）。
// 注意：503/529 是上游过载/停机信号，不属于客户端限流，不应计入「连续 429 冻结
// 代理」的累计（否则瞬时过载会把一个健康代理冻结 30 分钟）；正文关键词仍能覆盖
// 携带过载语义的 503 响应。
//
// 正文关键词分支仅在以下情形生效，避免把「200 成功回复正文恰好提到限流词」
// （如模型回答"如何处理 rate limit"）误判为限流（吞成功回复 + 误冻结出口）：
//   - 状态码 >= 400：错误响应正文，关键词可信；
//   - 任意状态码但正文解析为 JSON 且含非空顶层 "error" 成员：覆盖部分上游
//     「200 + 错误体」的设计，纯文本 200 正文含关键词不再命中。
func isRateLimitResponse(resp *http.Response, body []byte) bool {
	switch resp.StatusCode {
	case http.StatusTooManyRequests, 439:
		return true
	}
	if resp.StatusCode < http.StatusBadRequest && !jsonBodyHasTopLevelError(body) {
		return false
	}
	if len(body) > 0 {
		lower := strings.ToLower(string(body))
		for _, keyword := range []string{"rate limit", "rate_limit", "too many requests", "overloaded", "throttled"} {
			if strings.Contains(lower, keyword) {
				return true
			}
		}
	}
	return false
}

// jsonBodyHasTopLevelError 判断正文是否为 JSON 且携带非空的顶层 "error" 成员。
// 解析失败（纯文本/空正文）或 error 缺失/为 null 时返回 false。
func jsonBodyHasTopLevelError(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false
	}
	raw, ok := parsed["error"]
	if !ok {
		return false
	}
	return string(bytes.TrimSpace(raw)) != "null"
}

// describeTransportFailure 把底层传输错误（EOF / connection reset / do 请求失败等）
// 转成面向排障的一句话：明确写出「连接被对端重置/提前关闭」，而不是让调用方把它
// 误读成上游返回了某个 HTTP 状态码。空错误返回空串。
func describeTransportFailure(err error) error {
	if err == nil {
		return nil
	}
	if strings.TrimSpace(err.Error()) == "" {
		return nil
	}
	// %w 保留原始错误链：调用方仍可用 errors.Is/As 判断（如 context.Canceled）。
	return fmt.Errorf("上游连接被对端重置或提前关闭，未返回 HTTP 响应：%w", err)
}

// transportFailureDetail 组装「未拿到 HTTP 响应」时的失败详情：优先透传上游错误体
// 片段，没有则用底层传输错误原文（截断），保证客户端至少能看到连接层根因。
func transportFailureDetail(res *relayLoopResult, upstreamDetail string) string {
	if d := strings.TrimSpace(upstreamDetail); d != "" {
		return d
	}
	if res == nil || res.lastErr == nil {
		return ""
	}
	return truncateForLog(strings.TrimSpace(res.lastErr.Error()), relayErrorBodyLimit)
}

// unavailableStatusCode 在所有候选端点均失败后，根据各端点失败码聚合决定返回给客户端的
// 状态码：全一致（如全部 429）→ 透传该码；不一致或存在「未拿到 HTTP 响应」的候选 → 503。
// 供调用方在自己写响应时使用。
func unavailableStatusCode(model string, failCodes []int, anyNoResponse bool) int {
	if len(failCodes) > 0 && !anyNoResponse {
		first := failCodes[0]
		allSame := true
		for _, c := range failCodes[1:] {
			if c != first {
				allSame = false
				break
			}
		}
		if allSame && first >= 400 && first < 600 {
			return first
		}
	}
	return http.StatusServiceUnavailable
}

// writeRelayUnavailable 在所有候选端点均失败后，聚合各端点失败状态码决定返回给客户端的错误：
//   - 所有端点失败码一致（如全部 429）→ 透传该码，并说明网关无可用渠道。
//   - 失败码不一致或不在 4xx/5xx 内 → 返回 503 网关无可用渠道。
//
// detail 为最后一次失败捕获到的上游真实原因（可为空），会附加在文案里，
// 使调用方直接看到根因而非只有网关合成文案。
//
// 这类「所有渠道耗尽」属于网关自身状态，不额外写入调用日志（各尝试已在 relayLoop 内记录）。
func writeRelayUnavailable(w http.ResponseWriter, model string, failCodes []int, detail string) {
	writeRelayUnavailableWithCause(w, model, failCodes, detail, false)
}

// writeRelayUnavailableWithCause 与 writeRelayUnavailable 相同，额外接受
// anyNoResponse：所有候选里只要有一条是「一次 HTTP 响应都没拿到」（连接被重置/
// 对端直接掐断连接，见 relayLoopResult.noResponse），就不能声称「所有端点均返回
// HTTP N」——那个 N（通常是 relayLoop 兜底的 502）是网关合成的，会误导排查
// （实测：下游入口限制请求体大小时会直接 destroy socket，真正原因一个字都看不到）。
func writeRelayUnavailableWithCause(w http.ResponseWriter, model string, failCodes []int, detail string, anyNoResponse bool) {
	if len(failCodes) > 0 && !anyNoResponse {
		first := failCodes[0]
		allSame := true
		for _, c := range failCodes[1:] {
			if c != first {
				allSame = false
				break
			}
		}
		if allSame && first >= 400 && first < 600 {
			msg := aggregatedUnavailableMessage(fmt.Sprintf("网关无可用渠道（模型 %s）：所有端点均返回 HTTP %d", model, first), detail)
			response.JSON(w, first, map[string]interface{}{
				"error": map[string]string{"message": msg, "type": "service_unavailable"},
			})
			return
		}
	}
	msg := aggregatedUnavailableMessage(fmt.Sprintf("网关无可用渠道（模型 %s）", model), detail)
	if anyNoResponse {
		msg = aggregatedUnavailableMessage(fmt.Sprintf(
			"网关无可用渠道（模型 %s）：上游未返回 HTTP 响应（连接被对端重置或提前关闭）", model), detail)
	}
	response.JSON(w, http.StatusServiceUnavailable, map[string]interface{}{
		"error": map[string]string{
			"message": msg,
			"type":    "service_unavailable",
		},
	})
}

// isRetryableUpstreamResponse 判断上游响应是否值得切换到下一个代理重试：
// 限流（429/439/503/529 或限流关键词）与常见 5xx 服务器错误（500/502/504/599）。
// 501/505 等表示请求本身语义问题，重试无意义，不纳入。
func isRetryableUpstreamResponse(resp *http.Response, body []byte) bool {
	if isRateLimitResponse(resp, body) {
		return true
	}
	switch resp.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout,
		http.StatusServiceUnavailable, 529, 599:
		return true
	}
	return false
}

// cleanHeaders 过滤掉空名称的条目，其余原样保留。
func cleanHeaders(headers []HeaderItem) []HeaderItem {
	out := make([]HeaderItem, 0, len(headers))
	for _, h := range headers {
		name := strings.TrimSpace(h.Name)
		if name == "" {
			continue
		}
		out = append(out, HeaderItem{Name: name, Value: h.Value})
	}
	return out
}

// isModelDisabled 判断给定模型是否在端点禁用的模型列表中。
func isModelDisabled(disabled []string, model string) bool {
	for _, m := range disabled {
		if m == model {
			return true
		}
	}
	return false
}

// decodeEndpointHeaders 从数据库的 headers JSON 列还原自定义请求头。
func decodeEndpointHeaders(raw sql.NullString) []HeaderItem {
	headers := []HeaderItem{}
	if raw.Valid && raw.String != "" {
		_ = json.Unmarshal([]byte(raw.String), &headers)
	}
	return cleanHeaders(headers)
}

// decodeProxyPool 从数据库读取端点代理池（JSON 字符串数组）。
func decodeProxyPool(raw sql.NullString) []string {
	pool := []string{}
	if raw.Valid && raw.String != "" {
		_ = json.Unmarshal([]byte(raw.String), &pool)
	}
	return cleanProxyPool(pool)
}

// applyCustomHeaders 把端点配置的自定义请求头写入待发请求。
// 网关自身的鉴权（Authorization 等）在调用方设置，自定义头允许覆盖非鉴权头。
func applyCustomHeaders(req *http.Request, headers []HeaderItem) {
	for _, h := range headers {
		name := strings.TrimSpace(h.Name)
		if name == "" {
			continue
		}
		req.Header.Set(name, h.Value)
	}
}
