package modelhub

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/applog"
	"github.com/iwvw/api-monitor/backend-go/internal/response"
)

type gatewayKeyUsageKey struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	MaskedKey       string  `json:"maskedKey"`
	Enabled         bool    `json:"enabled"`
	CreatedAt       string  `json:"createdAt"`
	LastUsed        *string `json:"lastUsed"`
	ExpiresAt       *string `json:"expiresAt"`
	RequestCount    int64   `json:"requestCount"`
	MaxTokensQuota  int64   `json:"maxTokensQuota"`
	TotalTokensUsed int64   `json:"totalTokensUsed"`
}

type gatewayKeyUsageCost struct {
	Currency string  `json:"currency"`
	Amount   float64 `json:"amount"`
}

type gatewayKeyUsageSummary struct {
	FirstHour        *string               `json:"firstHour"`
	LastHour         *string               `json:"lastHour"`
	Requests         int64                 `json:"requests"`
	Errors           int64                 `json:"errors"`
	PromptTokens     int64                 `json:"promptTokens"`
	CompletionTokens int64                 `json:"completionTokens"`
	CachedTokens     int64                 `json:"cachedTokens"`
	TotalTokens      int64                 `json:"totalTokens"`
	ErrorRate        float64               `json:"errorRate"`
	CachedRatio      float64               `json:"cachedRatio"`
	AvgLatencyMs     float64               `json:"avgLatencyMs"`
	AvgTtfbMs        float64               `json:"avgTtfbMs"`
	Costs            []gatewayKeyUsageCost `json:"costs"`
}

type gatewayKeyUsageMonth struct {
	Month            string `json:"month"`
	Requests         int64  `json:"requests"`
	Errors           int64  `json:"errors"`
	PromptTokens     int64  `json:"promptTokens"`
	CompletionTokens int64  `json:"completionTokens"`
	CachedTokens     int64  `json:"cachedTokens"`
	TotalTokens      int64  `json:"totalTokens"`
}

type gatewayKeyUsageModel struct {
	Model            string `json:"model"`
	Requests         int64  `json:"requests"`
	Errors           int64  `json:"errors"`
	PromptTokens     int64  `json:"promptTokens"`
	CompletionTokens int64  `json:"completionTokens"`
	CachedTokens     int64  `json:"cachedTokens"`
	TotalTokens      int64  `json:"totalTokens"`
}

type gatewayKeyUsageEndpoint struct {
	EndpointID       string `json:"endpointId"`
	EndpointName     string `json:"endpointName"`
	Requests         int64  `json:"requests"`
	Errors           int64  `json:"errors"`
	PromptTokens     int64  `json:"promptTokens"`
	CompletionTokens int64  `json:"completionTokens"`
	CachedTokens     int64  `json:"cachedTokens"`
	TotalTokens      int64  `json:"totalTokens"`
}

type gatewayKeyUsageResponse struct {
	Key       gatewayKeyUsageKey        `json:"key"`
	Summary   gatewayKeyUsageSummary    `json:"summary"`
	Months    []gatewayKeyUsageMonth    `json:"months"`
	Models    []gatewayKeyUsageModel    `json:"models"`
	Endpoints []gatewayKeyUsageEndpoint `json:"endpoints"`
}

func gatewayKeyUsageHour(raw sql.NullString) *string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", raw.String, time.UTC)
	if err != nil {
		value := raw.String
		return &value
	}
	value := parsed.Format(time.RFC3339)
	return &value
}

func (s *Service) getGatewayKeyUsage(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer db.Close()

	result, err := loadGatewayKeyUsage(ctx, db, id)
	if errors.Is(err, errGatewayKeyNotFound) {
		response.JSON(w, http.StatusNotFound, map[string]string{"error": errGatewayKeyNotFound.Error()})
		return
	}
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	response.JSON(w, http.StatusOK, result)
}

func loadGatewayKeyUsage(ctx context.Context, db *sql.DB, id string) (*gatewayKeyUsageResponse, error) {
	var result gatewayKeyUsageResponse
	var enabledInt int
	var keyPrefix, keySuffix string
	var lastUsed, expiresAt sql.NullString
	err := db.QueryRowContext(ctx, `
		SELECT id, name, COALESCE(key_prefix, ''), COALESCE(key_suffix, ''), COALESCE(enabled, 1), COALESCE(created_at, ''),
			last_used, expires_at, COALESCE(request_count, 0), COALESCE(max_tokens_quota, 0), COALESCE(total_tokens_used, 0)
		FROM modelhub_gateway_keys
		WHERE id = ?
		LIMIT 1`, id).Scan(
		&result.Key.ID,
		&result.Key.Name,
		&keyPrefix,
		&keySuffix,
		&enabledInt,
		&result.Key.CreatedAt,
		&lastUsed,
		&expiresAt,
		&result.Key.RequestCount,
		&result.Key.MaxTokensQuota,
		&result.Key.TotalTokensUsed,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errGatewayKeyNotFound
	}
	if err != nil {
		return nil, err
	}

	// 不读取 key_cipher / key_hash，只返回掩码和累计计数器。
	result.Key.MaskedKey = maskGatewayKey(keyPrefix, keySuffix)
	result.Key.Enabled = enabledInt == 1
	if lastUsed.Valid {
		result.Key.LastUsed = &lastUsed.String
	}
	if expiresAt.Valid {
		result.Key.ExpiresAt = &expiresAt.String
	}

	var firstHour, lastHour sql.NullString
	err = db.QueryRowContext(ctx, `
		SELECT MIN(hour), MAX(hour),
			COALESCE(SUM(requests), 0),
			COALESCE(SUM(errors), 0),
			COALESCE(SUM(prompt_tokens), 0),
			COALESCE(SUM(completion_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(CAST(SUM(latency_sum) AS REAL) / NULLIF(SUM(requests), 0), 0.0),
			COALESCE(CAST(SUM(ttfb_sum) AS REAL) / NULLIF(SUM(ttfb_count), 0), 0.0)
		FROM modelhub_gateway_stats_hourly
		WHERE gateway_key_id = ? AND route != 'models'
	`, id).Scan(
		&firstHour,
		&lastHour,
		&result.Summary.Requests,
		&result.Summary.Errors,
		&result.Summary.PromptTokens,
		&result.Summary.CompletionTokens,
		&result.Summary.CachedTokens,
		&result.Summary.TotalTokens,
		&result.Summary.AvgLatencyMs,
		&result.Summary.AvgTtfbMs,
	)
	if err != nil {
		return nil, err
	}
	result.Summary.FirstHour = gatewayKeyUsageHour(firstHour)
	result.Summary.LastHour = gatewayKeyUsageHour(lastHour)
	if result.Summary.Requests > 0 {
		result.Summary.ErrorRate = float64(result.Summary.Errors) / float64(result.Summary.Requests)
	}
	if result.Summary.PromptTokens > 0 {
		result.Summary.CachedRatio = float64(result.Summary.CachedTokens) / float64(result.Summary.PromptTokens)
	}
	result.Summary.Costs = []gatewayKeyUsageCost{}
	costRows, err := db.QueryContext(ctx, `
		SELECT COALESCE(cost_currency, ''), COALESCE(SUM(cost), 0)
		FROM modelhub_gateway_stats_hourly
		WHERE gateway_key_id = ? AND route != 'models' AND cost > 0
		GROUP BY COALESCE(cost_currency, '')
		ORDER BY SUM(cost) DESC
	`, id)
	if err != nil {
		return nil, err
	}
	for costRows.Next() {
		var cost gatewayKeyUsageCost
		if scanErr := costRows.Scan(&cost.Currency, &cost.Amount); scanErr != nil {
			costRows.Close()
			return nil, scanErr
		}
		result.Summary.Costs = append(result.Summary.Costs, cost)
	}
	if err := costRows.Err(); err != nil {
		costRows.Close()
		return nil, err
	}
	costRows.Close()

	loc := settingsLocationFromDB(ctx, db)
	offsetModifier, _ := sqliteStrftimeOffset(loc)
	result.Months = []gatewayKeyUsageMonth{}
	monthRows, err := db.QueryContext(ctx, `
		SELECT strftime('%Y-%m', hour, ?) AS month,
			COALESCE(SUM(requests), 0),
			COALESCE(SUM(errors), 0),
			COALESCE(SUM(prompt_tokens), 0),
			COALESCE(SUM(completion_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(SUM(total_tokens), 0)
		FROM modelhub_gateway_stats_hourly
		WHERE gateway_key_id = ? AND route != 'models'
		GROUP BY month
		ORDER BY month ASC
	`, offsetModifier, id)
	if err != nil {
		return nil, err
	}
	for monthRows.Next() {
		var item gatewayKeyUsageMonth
		if scanErr := monthRows.Scan(&item.Month, &item.Requests, &item.Errors, &item.PromptTokens, &item.CompletionTokens, &item.CachedTokens, &item.TotalTokens); scanErr != nil {
			monthRows.Close()
			return nil, scanErr
		}
		result.Months = append(result.Months, item)
	}
	if err := monthRows.Err(); err != nil {
		monthRows.Close()
		return nil, err
	}
	monthRows.Close()

	result.Models = []gatewayKeyUsageModel{}
	modelRows, err := db.QueryContext(ctx, `
		SELECT model,
			COALESCE(SUM(requests), 0),
			COALESCE(SUM(errors), 0),
			COALESCE(SUM(prompt_tokens), 0),
			COALESCE(SUM(completion_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(SUM(total_tokens), 0)
		FROM modelhub_gateway_stats_hourly
		WHERE gateway_key_id = ? AND route != 'models'
		GROUP BY model
		ORDER BY SUM(total_tokens) DESC, SUM(requests) DESC
	`, id)
	if err != nil {
		return nil, err
	}
	for modelRows.Next() {
		var item gatewayKeyUsageModel
		if scanErr := modelRows.Scan(&item.Model, &item.Requests, &item.Errors, &item.PromptTokens, &item.CompletionTokens, &item.CachedTokens, &item.TotalTokens); scanErr != nil {
			modelRows.Close()
			return nil, scanErr
		}
		result.Models = append(result.Models, item)
	}
	if err := modelRows.Err(); err != nil {
		modelRows.Close()
		return nil, err
	}
	modelRows.Close()

	result.Endpoints = []gatewayKeyUsageEndpoint{}
	endpointRows, err := db.QueryContext(ctx, `
		SELECT COALESCE(g.endpoint_id, ''),
			CASE WHEN g.endpoint_id = '' THEN '无可用端点' ELSE COALESCE(e.name, a.name, g.endpoint_id) END,
			COALESCE(SUM(g.requests), 0),
			COALESCE(SUM(g.errors), 0),
			COALESCE(SUM(g.prompt_tokens), 0),
			COALESCE(SUM(g.completion_tokens), 0),
			COALESCE(SUM(g.cached_tokens), 0),
			COALESCE(SUM(g.total_tokens), 0)
		FROM modelhub_gateway_stats_hourly g
		LEFT JOIN modelhub_endpoints e ON g.endpoint_id = e.id
		LEFT JOIN modelhub_endpoint_name_archive a ON g.endpoint_id = a.endpoint_id
		WHERE g.gateway_key_id = ? AND g.route != 'models'
		GROUP BY g.endpoint_id
		ORDER BY SUM(g.requests) DESC, SUM(g.total_tokens) DESC
	`, id)
	if err != nil {
		return nil, err
	}
	for endpointRows.Next() {
		var item gatewayKeyUsageEndpoint
		if scanErr := endpointRows.Scan(&item.EndpointID, &item.EndpointName, &item.Requests, &item.Errors, &item.PromptTokens, &item.CompletionTokens, &item.CachedTokens, &item.TotalTokens); scanErr != nil {
			endpointRows.Close()
			return nil, scanErr
		}
		result.Endpoints = append(result.Endpoints, item)
	}
	if err := endpointRows.Err(); err != nil {
		endpointRows.Close()
		return nil, err
	}
	endpointRows.Close()

	return &result, nil
}

type gatewayKeyUsageExportKey struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MaskedKey string `json:"maskedKey"`
}

type gatewayKeyUsageRequest struct {
	ID               int64   `json:"id"`
	Timestamp        string  `json:"timestamp"`
	Route            string  `json:"route"`
	Model            string  `json:"model"`
	RealModel        string  `json:"realModel"`
	EndpointID       string  `json:"endpointId"`
	EndpointName     string  `json:"endpointName"`
	StatusCode       int     `json:"statusCode"`
	LatencyMs        int64   `json:"latencyMs"`
	TtfbMs           int64   `json:"ttfbMs"`
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
	CachedTokens     int64   `json:"cachedTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	Stream           bool    `json:"stream"`
	ViaProxy         bool    `json:"viaProxy"`
	ErrorKind        string  `json:"errorKind"`
	ErrorMessage     string  `json:"errorMessage"`
	Cost             float64 `json:"cost"`
	CostCurrency     string  `json:"costCurrency"`
}

func gatewayUsageCSVCell(value string) string {
	if value == "" {
		return value
	}
	// 防止表格软件把上游返回的错误文本当成公式执行。
	if strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}

type gatewayKeyUsageCoverage struct {
	TotalRequests      int64   `json:"totalRequests"`
	DetailRequests     int64   `json:"detailRequests"`
	MissingRequests    int64   `json:"missingRequests"`
	DetailFirstRequest *string `json:"detailFirstRequest"`
	DetailLastRequest  *string `json:"detailLastRequest"`
}

// exportGatewayKeyUsage 按逐请求粒度流式导出 Key 的调用日志。
// 默认导出 CSV；数据量大时不能先全量读进内存，所以直接按行写出。
// 明细日志可被手动清空，因此同时附带聚合汇总和覆盖统计，避免把残缺明细当全量。
func (s *Service) exportGatewayKeyUsage(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "json" {
		response.JSON(w, http.StatusBadRequest, map[string]string{"error": "format 仅支持 csv 或 json"})
		return
	}

	db, err := s.open(ctx)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer db.Close()

	usage, err := loadGatewayKeyUsage(ctx, db, id)
	if errors.Is(err, errGatewayKeyNotFound) {
		response.JSON(w, http.StatusNotFound, map[string]string{"error": errGatewayKeyNotFound.Error()})
		return
	}
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	exportKey := gatewayKeyUsageExportKey{
		ID:        usage.Key.ID,
		Name:      usage.Key.Name,
		MaskedKey: usage.Key.MaskedKey,
	}

	var detailCount int64
	var detailFirst, detailLast sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*),
			MIN(strftime('%Y-%m-%dT%H:%M:%SZ', timestamp)),
			MAX(strftime('%Y-%m-%dT%H:%M:%SZ', timestamp))
		FROM modelhub_gateway_analytics
		WHERE gateway_key_id = ? AND route != 'models'
	`, id).Scan(&detailCount, &detailFirst, &detailLast); err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	coverage := gatewayKeyUsageCoverage{
		TotalRequests:  usage.Summary.Requests,
		DetailRequests: detailCount,
	}
	if detailFirst.Valid {
		coverage.DetailFirstRequest = &detailFirst.String
	}
	if detailLast.Valid {
		coverage.DetailLastRequest = &detailLast.String
	}
	if coverage.TotalRequests > coverage.DetailRequests {
		coverage.MissingRequests = coverage.TotalRequests - coverage.DetailRequests
	}

	rows, err := db.QueryContext(ctx, `
		SELECT g.id,
			COALESCE(strftime('%Y-%m-%dT%H:%M:%SZ', g.timestamp), ''),
			COALESCE(g.route, ''),
			COALESCE(g.model, ''),
			COALESCE(g.real_model, ''),
			COALESCE(g.endpoint_id, ''),
			CASE WHEN COALESCE(g.endpoint_id, '') = '' THEN '无可用端点'
				ELSE COALESCE(e.name, a.name, g.endpoint_id) END,
			g.status_code,
			g.latency_ms,
			COALESCE(g.ttfb_ms, 0),
			COALESCE(g.prompt_tokens, 0),
			COALESCE(g.completion_tokens, 0),
			COALESCE(g.cached_tokens, 0),
			COALESCE(g.total_tokens, 0),
			COALESCE(g.stream, 0),
			COALESCE(g.via_proxy, 0),
			COALESCE(g.error_kind, ''),
			COALESCE(g.error_message, ''),
			COALESCE(g.cost, 0),
			COALESCE(g.cost_currency, '')
		FROM modelhub_gateway_analytics g
		LEFT JOIN modelhub_endpoints e ON g.endpoint_id = e.id
		LEFT JOIN modelhub_endpoint_name_archive a ON g.endpoint_id = a.endpoint_id
		WHERE g.gateway_key_id = ? AND g.route != 'models'
		ORDER BY g.timestamp ASC, g.id ASC
	`, id)
	if err != nil {
		response.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	next := func() (gatewayKeyUsageRequest, int, int, error) {
		var item gatewayKeyUsageRequest
		var streamInt, proxyInt int
		err := rows.Scan(
			&item.ID,
			&item.Timestamp,
			&item.Route,
			&item.Model,
			&item.RealModel,
			&item.EndpointID,
			&item.EndpointName,
			&item.StatusCode,
			&item.LatencyMs,
			&item.TtfbMs,
			&item.PromptTokens,
			&item.CompletionTokens,
			&item.CachedTokens,
			&item.TotalTokens,
			&streamInt,
			&proxyInt,
			&item.ErrorKind,
			&item.ErrorMessage,
			&item.Cost,
			&item.CostCurrency,
		)
		item.Stream = streamInt == 1
		item.ViaProxy = proxyInt == 1
		return item, streamInt, proxyInt, err
	}

	if format == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="gateway-key-usage-requests.json"`)
		w.WriteHeader(http.StatusOK)
		bw := bufio.NewWriter(w)
		defer bw.Flush()
		var streamErr error
		writePart := func(prefix string, value interface{}) {
			if streamErr != nil {
				return
			}
			if _, err := bw.WriteString(prefix); err != nil {
				streamErr = err
				return
			}
			data, err := json.Marshal(value)
			if err != nil {
				streamErr = err
				return
			}
			if _, err := bw.Write(data); err != nil {
				streamErr = err
			}
		}
		writePart(`{"key":`, exportKey)
		writePart(`,"coverage":`, coverage)
		writePart(`,"summary":`, usage.Summary)
		writePart(`,"months":`, usage.Months)
		writePart(`,"models":`, usage.Models)
		writePart(`,"endpoints":`, usage.Endpoints)
		if streamErr == nil {
			if _, err := bw.WriteString(`,"requests":[`); err != nil {
				streamErr = err
			}
		}
		first := true
		for streamErr == nil && rows.Next() {
			item, _, _, scanErr := next()
			if scanErr != nil {
				streamErr = scanErr
				break
			}
			body, marshalErr := json.Marshal(item)
			if marshalErr != nil {
				streamErr = marshalErr
				break
			}
			if !first {
				if err := bw.WriteByte(','); err != nil {
					streamErr = err
					break
				}
			}
			first = false
			if _, err := bw.Write(body); err != nil {
				streamErr = err
				break
			}
		}
		if streamErr == nil {
			streamErr = rows.Err()
		}
		if streamErr != nil {
			applog.Warn(ctx, "modelhub", "gateway key usage json export interrupted", "key_id", id, "error", streamErr.Error())
			errorJSON, _ := json.Marshal(streamErr.Error())
			_, _ = bw.WriteString(`],"exportError":`)
			_, _ = bw.Write(errorJSON)
			_, _ = bw.WriteString(`}`)
			return
		}
		_, _ = bw.WriteString(`]}`)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="gateway-key-usage-requests.csv"`)
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	_, _ = bw.Write([]byte{0xEF, 0xBB, 0xBF})
	cw := csv.NewWriter(bw)
	cw.UseCRLF = true
	header := []string{
		"记录类型", "名称", "时间", "路由", "模型", "真实模型", "端点ID", "端点名称", "状态码",
		"请求数", "失败数", "输入词元", "输出词元", "缓存词元", "总词元",
		"费用金额", "费用币种", "耗时(ms)", "首字节(ms)", "流式", "代理", "错误类型", "错误信息",
	}
	if err := cw.Write(header); err != nil {
		applog.Warn(ctx, "modelhub", "gateway key usage csv export write failed", "key_id", id, "error", err.Error())
		return
	}
	emptyRow := func(recordType, name string) []string {
		row := make([]string, len(header))
		row[0] = gatewayUsageCSVCell(recordType)
		row[1] = gatewayUsageCSVCell(name)
		return row
	}
	writeMeta := func(name string, column int, value string) {
		row := emptyRow("元数据", name)
		row[column] = gatewayUsageCSVCell(value)
		_ = cw.Write(row)
	}
	writeStats := func(recordType, name string, requests, errCount, prompt, completion, cached, total int64) {
		row := emptyRow(recordType, name)
		row[9] = strconv.FormatInt(requests, 10)
		row[10] = strconv.FormatInt(errCount, 10)
		row[11] = strconv.FormatInt(prompt, 10)
		row[12] = strconv.FormatInt(completion, 10)
		row[13] = strconv.FormatInt(cached, 10)
		row[14] = strconv.FormatInt(total, 10)
		_ = cw.Write(row)
	}

	writeMeta("聚合请求数", 9, strconv.FormatInt(coverage.TotalRequests, 10))
	writeMeta("明细请求数", 9, strconv.FormatInt(coverage.DetailRequests, 10))
	writeMeta("缺失请求数", 9, strconv.FormatInt(coverage.MissingRequests, 10))
	firstDetail, lastDetail := "", ""
	if coverage.DetailFirstRequest != nil {
		firstDetail = *coverage.DetailFirstRequest
	}
	if coverage.DetailLastRequest != nil {
		lastDetail = *coverage.DetailLastRequest
	}
	writeMeta("明细起始时间", 2, firstDetail)
	writeMeta("明细结束时间", 2, lastDetail)

	summary := usage.Summary
	writeStats("汇总", usage.Key.Name, summary.Requests, summary.Errors, summary.PromptTokens, summary.CompletionTokens, summary.CachedTokens, summary.TotalTokens)
	for _, item := range usage.Months {
		writeStats("月度", item.Month, item.Requests, item.Errors, item.PromptTokens, item.CompletionTokens, item.CachedTokens, item.TotalTokens)
	}
	for _, item := range usage.Models {
		writeStats("模型", item.Model, item.Requests, item.Errors, item.PromptTokens, item.CompletionTokens, item.CachedTokens, item.TotalTokens)
	}
	for _, item := range usage.Endpoints {
		name := item.EndpointName
		if name == "" {
			name = item.EndpointID
		}
		writeStats("端点", name, item.Requests, item.Errors, item.PromptTokens, item.CompletionTokens, item.CachedTokens, item.TotalTokens)
	}
	for _, item := range summary.Costs {
		currency := item.Currency
		if currency == "" {
			currency = "未指定币种"
		}
		row := emptyRow("费用", currency)
		row[15] = strconv.FormatFloat(item.Amount, 'f', -1, 64)
		row[16] = gatewayUsageCSVCell(item.Currency)
		_ = cw.Write(row)
	}

	writeErrorRow := func(exportErr error) {
		applog.Warn(ctx, "modelhub", "gateway key usage csv export interrupted", "key_id", id, "error", exportErr.Error())
		row := emptyRow("导出错误", exportErr.Error())
		_ = cw.Write(row)
	}
	for rows.Next() {
		item, streamInt, proxyInt, scanErr := next()
		if scanErr != nil {
			writeErrorRow(scanErr)
			cw.Flush()
			return
		}
		row := emptyRow("请求", strconv.FormatInt(item.ID, 10))
		row[2] = item.Timestamp
		row[3] = gatewayUsageCSVCell(item.Route)
		row[4] = gatewayUsageCSVCell(item.Model)
		row[5] = gatewayUsageCSVCell(item.RealModel)
		row[6] = gatewayUsageCSVCell(item.EndpointID)
		row[7] = gatewayUsageCSVCell(item.EndpointName)
		row[8] = strconv.Itoa(item.StatusCode)
		row[9] = "1"
		if item.StatusCode >= 400 {
			row[10] = "1"
		} else {
			row[10] = "0"
		}
		row[11] = strconv.FormatInt(item.PromptTokens, 10)
		row[12] = strconv.FormatInt(item.CompletionTokens, 10)
		row[13] = strconv.FormatInt(item.CachedTokens, 10)
		row[14] = strconv.FormatInt(item.TotalTokens, 10)
		row[15] = strconv.FormatFloat(item.Cost, 'f', -1, 64)
		row[16] = gatewayUsageCSVCell(item.CostCurrency)
		row[17] = strconv.FormatInt(item.LatencyMs, 10)
		row[18] = strconv.FormatInt(item.TtfbMs, 10)
		row[19] = strconv.Itoa(streamInt)
		row[20] = strconv.Itoa(proxyInt)
		row[21] = gatewayUsageCSVCell(item.ErrorKind)
		row[22] = gatewayUsageCSVCell(item.ErrorMessage)
		if err := cw.Write(row); err != nil {
			applog.Warn(ctx, "modelhub", "gateway key usage csv export write failed", "key_id", id, "error", err.Error())
			cw.Flush()
			return
		}
	}
	if err := rows.Err(); err != nil {
		writeErrorRow(err)
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		applog.Warn(ctx, "modelhub", "gateway key usage csv export write failed", "key_id", id, "error", err.Error())
	}
}
