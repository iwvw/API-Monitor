package modelhub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBackfillEndpointEnabledModelsMigratesLegacyRows(t *testing.T) {
	service := newOpenAIService(t)
	ctx := context.Background()
	db, err := service.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.ExecContext(ctx, `
		INSERT INTO modelhub_endpoints (id, name, base_url, api_key, enabled, models, disabled_models, enabled_models, created_at)
		VALUES ('legacy_models', 'Legacy', 'http://legacy.invalid/v1', 'k', 1, '["a","b"]', '["b"]', NULL, '2026-01-01T00:00:00Z'),
		       ('legacy_empty', 'Legacy Empty', 'http://legacy.invalid/v1', 'k', 1, '[]', '[]', NULL, '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := backfillEndpointEnabledModels(ctx, db); err != nil {
		t.Fatal(err)
	}

	var enabledRaw string
	if err := db.QueryRowContext(ctx, `SELECT enabled_models FROM modelhub_endpoints WHERE id = 'legacy_models'`).Scan(&enabledRaw); err != nil {
		t.Fatal(err)
	}
	var enabled []string
	if err := json.Unmarshal([]byte(enabledRaw), &enabled); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(enabled, []string{"a"}) {
		t.Fatalf("migrated enabled = %v, want [a]", enabled)
	}
	var emptyRaw *string
	if err := db.QueryRowContext(ctx, `SELECT enabled_models FROM modelhub_endpoints WHERE id = 'legacy_empty'`).Scan(&emptyRaw); err != nil {
		t.Fatal(err)
	}
	if emptyRaw != nil {
		t.Fatalf("empty catalog row should stay NULL until first refresh, got %q", *emptyRaw)
	}
}

func TestEndpointWhitelistRefreshKeepsWhitelistAndToggleBatch(t *testing.T) {
	var modelIDs atomic.Value
	modelIDs.Store(`["a","b"]`)
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			list := modelIDs.Load().(string)
			items := []string{}
			for _, id := range []string{"a", "b", "c"} {
				if strings.Contains(list, `"`+id+`"`) {
					items = append(items, fmt.Sprintf(`{"id":%q,"object":"model"}`, id))
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[` + strings.Join(items, ",") + `]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer mockUpstream.Close()

	service := newOpenAIService(t)
	createPayload := fmt.Sprintf(`{"name":"Whitelist Mock","baseUrl":%q,"apiKey":"test-api-key"}`, mockUpstream.URL)
	wCreate := httptest.NewRecorder()
	rCreate, _ := http.NewRequest("POST", "/api/modelhub/endpoints", strings.NewReader(createPayload))
	service.ServeHTTP(wCreate, rCreate)
	if wCreate.Code != http.StatusOK {
		t.Fatalf("create status = %d body=%s", wCreate.Code, wCreate.Body.String())
	}
	var created struct {
		Endpoint Endpoint `json:"endpoint"`
	}
	mustDecode(t, wCreate.Body.String(), &created)
	id := created.Endpoint.ID
	if !reflect.DeepEqual(created.Endpoint.EnabledModels, []string{"a", "b"}) {
		t.Fatalf("first catalog should enable all models, got %v", created.Endpoint.EnabledModels)
	}

	// 上游新增 c 后刷新：models 更新为完整目录，白名单保持 [a,b]，c 默认停用。
	modelIDs.Store(`["a","b","c"]`)
	if _, err := service.refreshAllModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	var rawEnabled, rawDisabled, rawModels string
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRowContext(context.Background(),
		`SELECT enabled_models, disabled_models, models FROM modelhub_endpoints WHERE id = ?`, id).
		Scan(&rawEnabled, &rawDisabled, &rawModels); err != nil {
		t.Fatal(err)
	}
	var enabled, disabled, models []string
	_ = json.Unmarshal([]byte(rawEnabled), &enabled)
	_ = json.Unmarshal([]byte(rawDisabled), &disabled)
	_ = json.Unmarshal([]byte(rawModels), &models)
	if !reflect.DeepEqual(models, []string{"a", "b", "c"}) {
		t.Fatalf("models = %v", models)
	}
	if !reflect.DeepEqual(enabled, []string{"a", "b"}) {
		t.Fatalf("enabled after refresh = %v, want [a b]", enabled)
	}
	if !reflect.DeepEqual(disabled, []string{"c"}) {
		t.Fatalf("disabled after refresh = %v, want [c]", disabled)
	}

	// 批量停用 b、启用 c：白名单只变化受影响的项。
	wBatch := httptest.NewRecorder()
	rBatch, _ := http.NewRequest("POST", "/api/modelhub/endpoints/"+id+"/models/toggle-batch",
		strings.NewReader(`{"models":["b"],"enabled":false}`))
	service.ServeHTTP(wBatch, rBatch)
	if wBatch.Code != http.StatusOK {
		t.Fatalf("batch disable status = %d body=%s", wBatch.Code, wBatch.Body.String())
	}
	wBatch = httptest.NewRecorder()
	rBatch, _ = http.NewRequest("POST", "/api/modelhub/endpoints/"+id+"/models/toggle-batch",
		strings.NewReader(`{"models":["c"],"enabled":true}`))
	service.ServeHTTP(wBatch, rBatch)
	if err := db.QueryRowContext(context.Background(),
		`SELECT enabled_models, disabled_models FROM modelhub_endpoints WHERE id = ?`, id).
		Scan(&rawEnabled, &rawDisabled); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(rawEnabled), &enabled)
	_ = json.Unmarshal([]byte(rawDisabled), &disabled)
	if !reflect.DeepEqual(enabled, []string{"a", "c"}) || !reflect.DeepEqual(disabled, []string{"b"}) {
		t.Fatalf("after batch toggle enabled=%v disabled=%v", enabled, disabled)
	}
}

func TestImportExportPreservesEnabledWhitelist(t *testing.T) {
	source := newOpenAIService(t)
	ctx := context.Background()
	db, err := source.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO modelhub_endpoints (id, name, base_url, api_key, enabled, models, enabled_models, disabled_models, created_at)
		VALUES ('whitelist_export', 'Export', 'http://export.invalid/v1', 'k', 1, '["x","y"]', '["x"]', '["y"]', '2026-01-01T00:00:00Z')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	wExport := httptest.NewRecorder()
	rExport, _ := http.NewRequest("GET", "/api/modelhub/export", nil)
	source.ServeHTTP(wExport, rExport)
	if wExport.Code != http.StatusOK {
		t.Fatalf("export status = %d body=%s", wExport.Code, wExport.Body.String())
	}
	var exported struct {
		Endpoints []Endpoint `json:"endpoints"`
	}
	mustDecode(t, wExport.Body.String(), &exported)
	if len(exported.Endpoints) != 1 || !reflect.DeepEqual(exported.Endpoints[0].EnabledModels, []string{"x"}) {
		t.Fatalf("exported enabledModels = %#v", exported.Endpoints)
	}

	target := newOpenAIService(t)
	impBody, _ := json.Marshal(map[string]interface{}{"endpoints": exported.Endpoints, "overwrite": true})
	rImport, _ := http.NewRequest("POST", "/api/modelhub/import", bytes.NewReader(impBody))
	wImport := httptest.NewRecorder()
	target.ServeHTTP(wImport, rImport)
	if wImport.Code != http.StatusOK {
		t.Fatalf("import status = %d body=%s", wImport.Code, wImport.Body.String())
	}
	db2, err := target.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var rawEnabled, rawDisabled string
	if err := db2.QueryRowContext(ctx,
		`SELECT enabled_models, disabled_models FROM modelhub_endpoints WHERE id = 'whitelist_export'`).
		Scan(&rawEnabled, &rawDisabled); err != nil {
		t.Fatal(err)
	}
	var enabled, disabled []string
	_ = json.Unmarshal([]byte(rawEnabled), &enabled)
	_ = json.Unmarshal([]byte(rawDisabled), &disabled)
	if !reflect.DeepEqual(enabled, []string{"x"}) || !reflect.DeepEqual(disabled, []string{"y"}) {
		t.Fatalf("imported enabled=%v disabled=%v", enabled, disabled)
	}
}

func TestAddModelsFirstTimeEnablesThenNewModelsStayDisabled(t *testing.T) {
	service := newOpenAIService(t)
	createPayload := `{"name":"Manual","baseUrl":"http://manual.invalid/v1","apiKey":"k","skipVerify":true}`
	wCreate := httptest.NewRecorder()
	rCreate, _ := http.NewRequest("POST", "/api/modelhub/endpoints", strings.NewReader(createPayload))
	service.ServeHTTP(wCreate, rCreate)
	if wCreate.Code != http.StatusOK {
		t.Fatalf("create status = %d body=%s", wCreate.Code, wCreate.Body.String())
	}
	var created struct {
		Endpoint Endpoint `json:"endpoint"`
	}
	mustDecode(t, wCreate.Body.String(), &created)
	id := created.Endpoint.ID

	postAdd := func(models string) map[string]interface{} {
		t.Helper()
		w := httptest.NewRecorder()
		r, _ := http.NewRequest("POST", "/api/modelhub/endpoints/"+id+"/models/add",
			strings.NewReader(`{"models":`+models+`}`))
		service.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("add models status = %d body=%s", w.Code, w.Body.String())
		}
		var payload map[string]interface{}
		mustDecode(t, w.Body.String(), &payload)
		return payload
	}

	first := postAdd(`["a","b"]`)
	if got := toStrings(first["enabledModels"]); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("first add should enable all models, got %v", got)
	}

	second := postAdd(`["c"]`)
	if got := toStrings(second["enabledModels"]); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("subsequent add should keep whitelist unchanged, got %v", got)
	}
	if got := toStrings(second["disabledModels"]); !reflect.DeepEqual(got, []string{"c"}) {
		t.Fatalf("new model should be listed disabled, got %v", got)
	}
}

func TestRefreshTemporarilyMissingModelKeepsWhitelistEntry(t *testing.T) {
	var current atomic.Value
	current.Store(`["a","b"]`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			list := current.Load().(string)
			items := []string{}
			for _, id := range []string{"a", "b"} {
				if strings.Contains(list, `"`+id+`"`) {
					items = append(items, fmt.Sprintf(`{"id":%q,"object":"model"}`, id))
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[` + strings.Join(items, ",") + `]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	service := newOpenAIService(t)
	createPayload := fmt.Sprintf(`{"name":"Momentary","baseUrl":%q,"apiKey":"k"}`, upstream.URL)
	wCreate := httptest.NewRecorder()
	rCreate, _ := http.NewRequest("POST", "/api/modelhub/endpoints", strings.NewReader(createPayload))
	service.ServeHTTP(wCreate, rCreate)
	if wCreate.Code != http.StatusOK {
		t.Fatalf("create status = %d body=%s", wCreate.Code, wCreate.Body.String())
	}
	var created struct {
		Endpoint Endpoint `json:"endpoint"`
	}
	mustDecode(t, wCreate.Body.String(), &created)
	id := created.Endpoint.ID

	// 上游临时漏掉 b：models 收敛为 [a]，但白名单保留 b。
	current.Store(`["a"]`)
	if _, err := service.refreshAllModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var enabledRaw, modelsRaw string
	if err := db.QueryRowContext(context.Background(),
		`SELECT enabled_models, models FROM modelhub_endpoints WHERE id = ?`, id).Scan(&enabledRaw, &modelsRaw); err != nil {
		t.Fatal(err)
	}
	var enabled, models []string
	_ = json.Unmarshal([]byte(enabledRaw), &enabled)
	_ = json.Unmarshal([]byte(modelsRaw), &models)
	if !reflect.DeepEqual(enabled, []string{"a", "b"}) {
		t.Fatalf("whitelist should retain missing model, got %v", enabled)
	}
	if !reflect.DeepEqual(models, []string{"a"}) {
		t.Fatalf("models should reflect current catalog, got %v", models)
	}

	// b 重新出现后按原状态直接启用，无需用户重新操作。
	current.Store(`["a","b"]`)
	if _, err := service.refreshAllModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(context.Background(),
		`SELECT enabled_models FROM modelhub_endpoints WHERE id = ?`, id).Scan(&enabledRaw); err != nil {
		t.Fatal(err)
	}
	enabled = nil
	_ = json.Unmarshal([]byte(enabledRaw), &enabled)
	if !reflect.DeepEqual(enabled, []string{"a", "b"}) {
		t.Fatalf("reappeared model should stay enabled, got %v", enabled)
	}
}

func toStrings(v interface{}) []string {
	raw, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
