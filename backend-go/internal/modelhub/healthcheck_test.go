package modelhub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// clineGroupedModels 模拟 Cline recommended-models 的典型返回：顶层按分类分组，
// 每组是含 id/name 的对象数组（非标准 data/models 结构）。
const clineGroupedModels = `{
	"recommended":[{"id":"anthropic/claude-opus-5","name":"claude-opus-5"}],
	"free":[{"id":"deepseek/deepseek-v4-flash","name":"deepseek-v4-flash"}],
	"clinePass":[{"id":"cline-pass/kimi-k3","name":"cline-pass/kimi-k3"}]
}`

func TestCollectGroupedModels(t *testing.T) {
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(clineGroupedModels), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	models := []string{}
	pricing := PricingMap{}
	if n := collectGroupedModels(parsed, &models, &pricing, nil); n != 3 {
		t.Fatalf("collectGroupedModels count = %d; want 3", n)
	}
	if len(models) != 3 {
		t.Fatalf("models len = %d; want 3: %v", len(models), models)
	}
}

func TestListModelsWithPricingGroupedStructure(t *testing.T) {
	s := newOpenAIService(t)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(clineGroupedModels))
	}))
	defer mock.Close()

	models, pricing, _, err := s.listModelsWithPricing(context.Background(), mock.URL, "sk-test", auxEndpoint{id: "ep"}, "", "openai")
	if err != nil {
		t.Fatalf("listModelsWithPricing error: %v", err)
	}
	if len(models) != 3 {
		t.Fatalf("models len = %d; want 3: %v", len(models), models)
	}
	if pricing == nil {
		t.Fatal("pricing should be non-nil")
	}
}

func TestVerifyAPIKeyRawGroupedStructure(t *testing.T) {
	s := newOpenAIService(t)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(clineGroupedModels))
	}))
	defer mock.Close()

	ok, count, err := s.verifyAPIKeyRaw(context.Background(), mock.URL, "sk-test", auxEndpoint{id: "ep"}, "", "openai")
	if err != nil {
		t.Fatalf("verifyAPIKeyRaw error: %v", err)
	}
	if !ok {
		t.Fatal("verifyAPIKeyRaw ok = false; want true")
	}
	if count != 3 {
		t.Fatalf("verifyAPIKeyRaw count = %d; want 3", count)
	}
}

type failingProxyPoolSelector struct{}

func (failingProxyPoolSelector) SelectProxy(context.Context, string, string) (string, error) {
	return "", errors.New("boom")
}

func (failingProxyPoolSelector) ReportResult(context.Context, string, string, bool, bool, *time.Duration) error {
	return nil
}

func TestHealthCheckIgnoresInlinePoolWhenProxyDisabled(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer mock.Close()

	s := newOpenAIService(t)
	record := s.healthCheckSingleModel(context.Background(), healthCheckEndpoint{
		baseURL:      mock.URL + "/v1",
		apiKey:       "sk-test",
		pool:         []string{"http://127.0.0.1:1"},
		proxyEnabled: false,
		upstreamType: "openai",
	}, "m", 3*time.Second)
	if record.Status == "failed" {
		t.Fatalf("proxy disabled should bypass inline pool, got failed: %s", record.Error)
	}
}

func TestHealthCheckForceProxyWithEmptyPoolFails(t *testing.T) {
	s := newOpenAIService(t)
	record := s.healthCheckSingleModel(context.Background(), healthCheckEndpoint{
		baseURL:      "http://127.0.0.1:1/v1",
		apiKey:       "sk-test",
		proxyEnabled: true,
		forceProxy:   true,
		upstreamType: "openai",
	}, "m", time.Second)
	if record.Status != "failed" {
		t.Fatalf("force proxy with empty pool should fail, got %s", record.Status)
	}
	if !strings.Contains(record.Error, "强制走代理") {
		t.Fatalf("expected force-proxy error, got %q", record.Error)
	}
}

func TestHealthCheckReportsExternalPoolSelectionError(t *testing.T) {
	s := newOpenAIService(t)
	s.externalPool = failingProxyPoolSelector{}
	record := s.healthCheckSingleModel(context.Background(), healthCheckEndpoint{
		baseURL:      "http://127.0.0.1:1/v1",
		apiKey:       "sk-test",
		proxyPoolID:  "pool-1",
		upstreamType: "openai",
	}, "m", time.Second)
	if record.Status != "failed" {
		t.Fatalf("external pool selection error should fail, got %s", record.Status)
	}
	if !strings.Contains(record.Error, "独立代理池选择失败") {
		t.Fatalf("expected external pool error, got %q", record.Error)
	}
}

func TestListModelsIgnoresInlinePoolWhenProxyDisabled(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	defer mock.Close()

	s := newOpenAIService(t)
	models, _, _, err := s.listModelsWithPricing(context.Background(), mock.URL, "sk-test", auxEndpoint{
		id:           "ep",
		pool:         []string{"http://127.0.0.1:1"},
		proxyEnabled: false,
	}, "", "openai")
	if err != nil {
		t.Fatalf("proxy disabled should bypass inline pool, got error: %v", err)
	}
	if len(models) != 1 || models[0] != "m1" {
		t.Fatalf("models = %v; want [m1]", models)
	}
}

func TestVerifyAPIKeyForceProxyWithEmptyPoolFails(t *testing.T) {
	s := newOpenAIService(t)
	_, _, err := s.verifyAPIKeyRaw(context.Background(), "http://127.0.0.1:1", "sk-test", auxEndpoint{
		id:           "ep",
		proxyEnabled: true,
		forceProxy:   true,
	}, "", "openai")
	if err == nil || !strings.Contains(err.Error(), "强制走代理") {
		t.Fatalf("expected force-proxy error, got %v", err)
	}
}

// TestListModelsWithPricingExtractsMetadata 验证上游 /v1/models 条目里的能力元数据
// （context_length / max_output_tokens / supported_parameters / thinking）被透传解析，
// 供对外 /v1/models 暴露给其他 Agent/客户端。
func TestListModelsWithPricingExtractsMetadata(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gemini-4-hydrogen","context_length":1048576,"max_output_tokens":65536,"supported_parameters":["reasoning"],"thinking":{"supported":true,"mode":"levels","efforts":["low","medium","high","xhigh"]},"pricing":{"prompt":"0.1","completion":"0.2"}}]}`))
	}))
	defer mock.Close()

	s := newOpenAIService(t)
	models, pricing, metadata, err := s.listModelsWithPricing(context.Background(), mock.URL, "sk-test", auxEndpoint{id: "ep"}, "", "openai")
	if err != nil {
		t.Fatalf("listModelsWithPricing error: %v", err)
	}
	if len(models) != 1 || models[0] != "gemini-4-hydrogen" {
		t.Fatalf("models = %v", models)
	}
	if p, ok := pricing["gemini-4-hydrogen"]; !ok || p.Input != 0.1 {
		t.Fatalf("pricing = %+v", pricing)
	}
	md := metadata["gemini-4-hydrogen"]
	if md == nil {
		t.Fatal("metadata missing")
	}
	if md["context_length"] != float64(1048576) || md["max_output_tokens"] != float64(65536) {
		t.Errorf("metadata numbers = %+v", md)
	}
	if _, ok := md["thinking"]; !ok {
		t.Errorf("thinking metadata missing: %+v", md)
	}
	if _, ok := md["supported_parameters"]; !ok {
		t.Errorf("supported_parameters metadata missing: %+v", md)
	}
}

// TestGetModelsListIncludesMetadata 验证对外 /v1/models 条目会带上落库的模型能力元数据。
func TestGetModelsListIncludesMetadata(t *testing.T) {
	s := newOpenAIService(t)
	ctx := context.Background()
	db, err := s.open(ctx)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, `INSERT INTO modelhub_endpoints
		(id, name, base_url, api_key, models, model_metadata, enabled)
		VALUES ('ep1', 'Ep', 'http://x', 'k', '["gemini-4-hydrogen"]',
		'{"gemini-4-hydrogen":{"max_output_tokens":65536,"thinking":{"supported":true,"mode":"levels"}}}', 1)`); err != nil {
		t.Fatalf("insert endpoint: %v", err)
	}

	list, err := s.GetModelsList(ctx, true)
	if err != nil {
		t.Fatalf("GetModelsList: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("list = %+v", list)
	}
	entry := list[0]
	if entry["max_output_tokens"] != float64(65536) {
		t.Errorf("max_output_tokens = %v", entry["max_output_tokens"])
	}
	if _, ok := entry["thinking"]; !ok {
		t.Errorf("thinking metadata missing: %+v", entry)
	}
}
