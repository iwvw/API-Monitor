package modelhub

import (
	"context"
	"encoding/csv"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func seedGatewayKeyUsage(t *testing.T, service *Service) {
	t.Helper()
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS user_settings (id INTEGER PRIMARY KEY, time_zone TEXT);
		INSERT OR REPLACE INTO user_settings (id, time_zone) VALUES (1, 'Asia/Shanghai');
		INSERT INTO modelhub_endpoints (id, name, base_url, api_key, status, enabled)
		VALUES ('ep-live', '在线端点', 'https://example.com/v1', 'encrypted-placeholder', 'valid', 1);
		INSERT INTO modelhub_endpoint_name_archive (endpoint_id, name)
		VALUES ('ep-archived', '历史端点');
		INSERT INTO modelhub_gateway_keys
			(id, name, key_hash, key_cipher, key_prefix, key_suffix, enabled, created_at, last_used, request_count, max_tokens_quota, total_tokens_used)
		VALUES
			('key-opencc', 'opencc', 'hash-opencc', 'cipher-opencc', 'sk-am-amKK', 'dbyl', 1,
			 '2026-08-15T02:21:50Z', '2026-12-25T09:46:09Z', 3, 0, 1500);
		INSERT INTO modelhub_gateway_stats_hourly
			(hour, endpoint_id, gateway_key_id, model, route, requests, errors, latency_sum, ttfb_sum, ttfb_count,
			 prompt_tokens, completion_tokens, total_tokens, cached_tokens, cost, cost_currency)
		VALUES
			('2026-08-31 18:00:00', 'ep-live', 'key-opencc', 'model-a', 'chat.completions', 2, 1, 2000, 1000, 2,
			 300, 200, 500, 100, 0.25, 'CNY'),
			('2026-09-30 18:00:00', 'ep-archived', 'key-opencc', 'model-b', 'messages', 1, 0, 1000, 0, 0,
			 1000, 0, 1000, 500, 0.50, 'CNY'),
			('2026-09-30 18:00:00', 'ep-live', 'key-opencc', 'ignored-model', 'models', 99, 99, 99000, 99000, 99,
			 99999, 99999, 199998, 0, 99, 'CNY'),
			('2026-09-30 18:00:00', 'ep-live', 'other-key', 'other-model', 'chat.completions', 7, 0, 7000, 7000, 7,
			 700, 700, 1400, 0, 7, 'CNY')
	`); err != nil {
		t.Fatalf("seed gateway key usage: %v", err)
	}
}

func TestGetGatewayKeyUsageReturnsCumulativeBreakdown(t *testing.T) {
	service := newOpenAIService(t)
	seedGatewayKeyUsage(t, service)

	rec := httptest.NewRecorder()
	service.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/modelhub/keys/key-opencc/usage", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "apiKey") || strings.Contains(rec.Body.String(), "cipher-opencc") {
		t.Fatalf("usage response must not expose key secret: %s", rec.Body.String())
	}
	var usage gatewayKeyUsageResponse
	mustDecode(t, rec.Body.String(), &usage)

	if usage.Key.ID != "key-opencc" || usage.Key.Name != "opencc" || !usage.Key.Enabled {
		t.Fatalf("unexpected key metadata: %+v", usage.Key)
	}
	if usage.Key.MaskedKey != "sk-am-amKK...dbyl" || usage.Key.RequestCount != 3 || usage.Key.TotalTokensUsed != 1500 {
		t.Fatalf("unexpected key counters: %+v", usage.Key)
	}
	if usage.Key.LastUsed == nil || *usage.Key.LastUsed != "2026-12-25T09:46:09Z" {
		t.Fatalf("unexpected lastUsed: %+v", usage.Key.LastUsed)
	}

	summary := usage.Summary
	if summary.Requests != 3 || summary.Errors != 1 || summary.PromptTokens != 1300 || summary.CompletionTokens != 200 ||
		summary.CachedTokens != 600 || summary.TotalTokens != 1500 {
		t.Fatalf("unexpected summary totals: %+v", summary)
	}
	if math.Abs(summary.AvgLatencyMs-1000) > 0.001 || math.Abs(summary.AvgTtfbMs-500) > 0.001 {
		t.Fatalf("unexpected summary latency: %+v", summary)
	}
	if math.Abs(summary.ErrorRate-1.0/3.0) > 0.0001 || math.Abs(summary.CachedRatio-600.0/1300.0) > 0.0001 {
		t.Fatalf("unexpected summary ratios: %+v", summary)
	}
	if summary.FirstHour == nil || *summary.FirstHour != "2026-08-31T18:00:00Z" ||
		summary.LastHour == nil || *summary.LastHour != "2026-09-30T18:00:00Z" {
		t.Fatalf("unexpected usage range: first=%v last=%v", summary.FirstHour, summary.LastHour)
	}
	if len(summary.Costs) != 1 || summary.Costs[0].Currency != "CNY" || math.Abs(summary.Costs[0].Amount-0.75) > 0.0001 {
		t.Fatalf("unexpected costs: %+v", summary.Costs)
	}

	if len(usage.Months) != 2 {
		t.Fatalf("expected 2 months, got %+v", usage.Months)
	}
	if usage.Months[0].Month != "2026-09" || usage.Months[0].Requests != 2 || usage.Months[0].TotalTokens != 500 {
		t.Fatalf("month 2026-09 must use site timezone bucket: %+v", usage.Months[0])
	}
	if usage.Months[1].Month != "2026-10" || usage.Months[1].Requests != 1 || usage.Months[1].TotalTokens != 1000 {
		t.Fatalf("month 2026-10 must use site timezone bucket: %+v", usage.Months[1])
	}

	if len(usage.Models) != 2 {
		t.Fatalf("expected 2 models, got %+v", usage.Models)
	}
	if usage.Models[0].Model != "model-b" || usage.Models[0].TotalTokens != 1000 ||
		usage.Models[1].Model != "model-a" || usage.Models[1].Requests != 2 || usage.Models[1].Errors != 1 {
		t.Fatalf("unexpected model breakdown: %+v", usage.Models)
	}

	if len(usage.Endpoints) != 2 {
		t.Fatalf("expected 2 endpoints, got %+v", usage.Endpoints)
	}
	if usage.Endpoints[0].EndpointID != "ep-live" || usage.Endpoints[0].EndpointName != "在线端点" || usage.Endpoints[0].Requests != 2 {
		t.Fatalf("unexpected active endpoint breakdown: %+v", usage.Endpoints[0])
	}
	if usage.Endpoints[1].EndpointID != "ep-archived" || usage.Endpoints[1].EndpointName != "历史端点" || usage.Endpoints[1].TotalTokens != 1000 {
		t.Fatalf("deleted endpoint must keep archived name: %+v", usage.Endpoints[1])
	}
}

func TestGetGatewayKeyUsageNotFound(t *testing.T) {
	service := newOpenAIService(t)
	rec := httptest.NewRecorder()
	service.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/modelhub/keys/missing/usage", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("usage missing key status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestExportGatewayKeyUsageRequestsCSV(t *testing.T) {
	service := newOpenAIService(t)
	seedGatewayKeyUsage(t, service)
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO modelhub_gateway_analytics
			(endpoint_id, gateway_key_id, route, model, real_model, status_code, latency_ms, ttfb_ms,
			 prompt_tokens, completion_tokens, total_tokens, cached_tokens, stream, via_proxy,
			 timestamp, error_kind, error_message, cost, cost_currency)
		VALUES
			('ep-live', 'key-opencc', 'chat.completions', 'model-a', 'real-a', 200, 1200, 300,
			 100, 50, 150, 20, 1, 0, '2026-09-01 10:00:00', '', '', 0.25, 'CNY'),
			('ep-archived', 'key-opencc', 'messages', '=cmd', 'real-b', 500, 800, 0,
			 0, 0, 0, 0, 0, 1, '2026-09-01 11:00:00', 'upstream', '=bad', 0.5, 'CNY'),
			('ep-live', 'key-opencc', 'models', 'ignored-model', 'ignored', 200, 1, 0,
			 0, 0, 0, 0, 0, 0, '2026-09-01 12:00:00', '', '', 0, ''),
			('ep-live', 'other-key', 'chat.completions', 'other-model', 'other', 200, 1, 0,
			 0, 0, 0, 0, 0, 0, '2026-09-01 13:00:00', '', '', 0, '')
	`); err != nil {
		db.Close()
		t.Fatalf("seed analytics rows: %v", err)
	}
	db.Close()

	rec := httptest.NewRecorder()
	service.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/modelhub/keys/key-opencc/usage/export?format=csv", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("export csv status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("unexpected content type: %s", ct)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "\xef\xbb\xbf") {
		t.Fatalf("csv must start with UTF-8 BOM: %q", body[:min(len(body), 10)])
	}
	if strings.Contains(body, "cipher-opencc") || strings.Contains(body, "hash-opencc") {
		t.Fatalf("csv must not expose key secret: %s", body)
	}
	records, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xef\xbb\xbf"))).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(records) == 0 || strings.Join(records[0], ",") != "记录类型,名称,时间,路由,模型,真实模型,端点ID,端点名称,状态码,请求数,失败数,输入词元,输出词元,缓存词元,总词元,费用金额,费用币种,耗时(ms),首字节(ms),流式,代理,错误类型,错误信息" {
		t.Fatalf("unexpected header: %v", records[0])
	}
	find := func(recordType, name string) []string {
		for _, row := range records[1:] {
			if len(row) > 1 && row[0] == recordType && row[1] == name {
				return row
			}
		}
		return nil
	}
	metaChecks := []struct {
		name   string
		column int
		want   string
	}{
		{"聚合请求数", 9, "3"},
		{"明细请求数", 9, "2"},
		{"缺失请求数", 9, "1"},
		{"明细起始时间", 2, "2026-09-01T10:00:00Z"},
		{"明细结束时间", 2, "2026-09-01T11:00:00Z"},
	}
	for _, check := range metaChecks {
		row := find("元数据", check.name)
		if row == nil || row[check.column] != check.want {
			t.Fatalf("metadata %s = %v, want column %d = %s", check.name, row, check.column, check.want)
		}
	}
	summaryRow := find("汇总", "opencc")
	if summaryRow == nil || summaryRow[9] != "3" || summaryRow[10] != "1" || summaryRow[11] != "1300" ||
		summaryRow[12] != "200" || summaryRow[13] != "600" || summaryRow[14] != "1500" {
		t.Fatalf("unexpected summary row: %v", summaryRow)
	}
	costRow := find("费用", "CNY")
	if costRow == nil || costRow[15] != "0.75" || costRow[16] != "CNY" {
		t.Fatalf("unexpected cost row: %v", costRow)
	}
	var requestRows [][]string
	for _, row := range records[1:] {
		if row[0] == "请求" {
			requestRows = append(requestRows, row)
		}
	}
	if len(requestRows) != 2 {
		t.Fatalf("expected 2 request rows, got %d: %v", len(requestRows), requestRows)
	}
	first := requestRows[0]
	if first[2] != "2026-09-01T10:00:00Z" || first[3] != "chat.completions" || first[4] != "model-a" ||
		first[5] != "real-a" || first[6] != "ep-live" || first[7] != "在线端点" || first[8] != "200" ||
		first[9] != "1" || first[10] != "0" || first[11] != "100" || first[12] != "50" ||
		first[13] != "20" || first[14] != "150" || first[15] != "0.25" || first[16] != "CNY" ||
		first[17] != "1200" || first[18] != "300" || first[19] != "1" || first[20] != "0" {
		t.Fatalf("unexpected first request row: %v", first)
	}
	second := requestRows[1]
	if second[3] != "messages" || second[4] != "'=cmd" || second[7] != "历史端点" || second[8] != "500" ||
		second[10] != "1" || second[15] != "0.5" || second[20] != "1" || second[21] != "upstream" || second[22] != "'=bad" {
		t.Fatalf("formula guard or archived endpoint missing: %v", second)
	}
	if strings.Contains(body, "ignored-model") || strings.Contains(body, "other-model") {
		t.Fatalf("export must exclude /models route and other keys: %s", body)
	}
}

func TestExportGatewayKeyUsageRequestsJSON(t *testing.T) {
	service := newOpenAIService(t)
	seedGatewayKeyUsage(t, service)
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO modelhub_gateway_analytics
			(endpoint_id, gateway_key_id, route, model, real_model, status_code, latency_ms, ttfb_ms,
			 prompt_tokens, completion_tokens, total_tokens, cached_tokens, stream, via_proxy,
			 timestamp, error_kind, error_message, cost, cost_currency)
		VALUES
			('ep-live', 'key-opencc', 'chat.completions', 'model-a', 'real-a', 200, 1200, 300,
			 100, 50, 150, 20, 1, 0, '2026-09-01 10:00:00', '', '', 0.25, 'CNY'),
			('ep-archived', 'key-opencc', 'messages', 'model-b', 'real-b', 502, 800, 0,
			 1, 0, 1, 0, 0, 1, '2026-09-01 11:00:00', 'upstream', 'boom', 0.5, 'CNY')
	`); err != nil {
		db.Close()
		t.Fatalf("seed analytics rows: %v", err)
	}
	db.Close()

	rec := httptest.NewRecorder()
	service.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/modelhub/keys/key-opencc/usage/export?format=json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("export json status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "cipher-opencc") {
		t.Fatalf("json export must not expose key secret: %s", rec.Body.String())
	}
	var payload struct {
		Key       gatewayKeyUsageExportKey  `json:"key"`
		Coverage  gatewayKeyUsageCoverage   `json:"coverage"`
		Summary   gatewayKeyUsageSummary    `json:"summary"`
		Months    []gatewayKeyUsageMonth    `json:"months"`
		Models    []gatewayKeyUsageModel    `json:"models"`
		Endpoints []gatewayKeyUsageEndpoint `json:"endpoints"`
		Requests  []gatewayKeyUsageRequest  `json:"requests"`
	}
	mustDecode(t, rec.Body.String(), &payload)
	if payload.Key.ID != "key-opencc" || payload.Key.Name != "opencc" || payload.Key.MaskedKey != "sk-am-amKK...dbyl" {
		t.Fatalf("unexpected export key metadata: %+v", payload.Key)
	}
	if payload.Coverage.TotalRequests != 3 || payload.Coverage.DetailRequests != 2 || payload.Coverage.MissingRequests != 1 ||
		payload.Coverage.DetailFirstRequest == nil || *payload.Coverage.DetailFirstRequest != "2026-09-01T10:00:00Z" ||
		payload.Coverage.DetailLastRequest == nil || *payload.Coverage.DetailLastRequest != "2026-09-01T11:00:00Z" {
		t.Fatalf("unexpected coverage: %+v", payload.Coverage)
	}
	if payload.Summary.Requests != 3 || payload.Summary.Errors != 1 || payload.Summary.TotalTokens != 1500 ||
		len(payload.Months) != 2 || len(payload.Models) != 2 || len(payload.Endpoints) != 2 || len(payload.Summary.Costs) != 1 {
		t.Fatalf("unexpected aggregates: summary=%+v months=%v models=%v endpoints=%v", payload.Summary, payload.Months, payload.Models, payload.Endpoints)
	}
	if len(payload.Requests) != 2 {
		t.Fatalf("expected 2 requests, got %+v", payload.Requests)
	}
	first := payload.Requests[0]
	if first.Timestamp != "2026-09-01T10:00:00Z" || first.Route != "chat.completions" || first.Model != "model-a" ||
		first.RealModel != "real-a" || first.EndpointName != "在线端点" || !first.Stream || first.ViaProxy ||
		first.PromptTokens != 100 || first.CachedTokens != 20 || first.TotalTokens != 150 || first.Cost != 0.25 {
		t.Fatalf("unexpected first request: %+v", first)
	}
	second := payload.Requests[1]
	if second.EndpointName != "历史端点" || second.StatusCode != 502 || second.ErrorKind != "upstream" ||
		second.ErrorMessage != "boom" || second.Model != "model-b" {
		t.Fatalf("unexpected second request: %+v", second)
	}
}

func TestExportGatewayKeyUsageRequestsErrors(t *testing.T) {
	service := newOpenAIService(t)
	seedGatewayKeyUsage(t, service)

	rec := httptest.NewRecorder()
	service.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/modelhub/keys/missing/usage/export?format=csv", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing key export status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	service.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/modelhub/keys/key-opencc/usage/export?format=xml", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid format export status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestGetGatewayKeyUsageWithoutStats(t *testing.T) {
	service := newOpenAIService(t)
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO modelhub_gateway_keys
			(id, name, key_hash, key_prefix, key_suffix, enabled, created_at)
		VALUES ('key-empty', 'empty', 'hash-empty', 'sk-am-empty', 'tail', 0, '2026-12-01T00:00:00Z')
	`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	rec := httptest.NewRecorder()
	service.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/modelhub/keys/key-empty/usage", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage empty key status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var usage gatewayKeyUsageResponse
	mustDecode(t, rec.Body.String(), &usage)
	if usage.Key.Enabled || usage.Summary.Requests != 0 || usage.Summary.FirstHour != nil || usage.Summary.Costs == nil ||
		usage.Months == nil || usage.Models == nil || usage.Endpoints == nil {
		t.Fatalf("unexpected empty usage payload: %+v", usage)
	}
}
