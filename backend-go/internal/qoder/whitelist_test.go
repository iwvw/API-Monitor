package qoder

import (
	"context"
	"reflect"
	"testing"
)

func TestModelWhitelistMigrationAndNewModelsStayDisabled(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()
	s.storeRegionCatalog(regionCN, []ModelInfo{
		{ID: "DeepSeek-Flash", Key: "dfmodel"},
		{ID: "Qwen3.8-Flash"},
	})
	s.ensureModelWhitelist(ctx)
	// 已有账号目录下两个模型默认启用。
	if got := s.Settings().EnabledModels; len(got) != 2 {
		t.Fatalf("initialized enabledModels = %v, want 2 entries", got)
	}

	// 用旧短 key 别名停用模型：白名单必须移除官方名。
	if err := s.setModelsEnabled(ctx, []string{"dfmodel"}, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range s.Settings().EnabledModels {
		if id == "DeepSeek-Flash" {
			t.Fatalf("disabled alias still in whitelist: %v", s.Settings().EnabledModels)
		}
	}
	if s.isModelEnabled("DeepSeek-Flash") || s.isModelEnabled("dfmodel") {
		t.Fatal("disabled model should be rejected by alias and official name")
	}

	// 目录新增模型：不自动加入白名单。
	s.storeRegionCatalog(regionCN, []ModelInfo{
		{ID: "DeepSeek-Flash", Key: "dfmodel"},
		{ID: "Qwen3.8-Flash"},
		{ID: "Brand-New"},
	})
	s.ensureModelWhitelist(ctx)
	if s.isModelEnabled("Brand-New") {
		t.Fatalf("new model must stay disabled, whitelist=%v", s.Settings().EnabledModels)
	}
	if !reflect.DeepEqual(s.Settings().EnabledModels, []string{"Qwen3.8-Flash"}) {
		t.Fatalf("whitelist = %v", s.Settings().EnabledModels)
	}
}
