package antigravity

import (
	"context"
	"reflect"
	"testing"

	engineag "github.com/iwvw/api-monitor/backend-go/internal/antigravity/engine/pkg/antigravity"
)

func TestModelWhitelistMigrationAndNewModelsStayDisabled(t *testing.T) {
	s := newTestAntigravityService(t)
	ctx := context.Background()
	if err := s.SaveSettings(ctx, Settings{
		Enabled:        true,
		ModelPrefix:    "agy-",
		DisabledModels: []string{"b"},
		ModelAliases:   map[string]string{},
		Accounts:       []Account{},
	}); err != nil {
		t.Fatal(err)
	}
	s.initModelWhitelist(ctx, map[string]engineag.ModelInfo{
		"a": {}, "b": {},
	})
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("initialized enabledModels = %v, want [a]", got)
	}
	models := map[string]engineag.ModelInfo{"a": {}, "b": {}, "c": {}}
	s.initModelWhitelist(ctx, models)
	enabled := effectiveEnabledFromCatalog(s.Settings(), models)
	if !enabled["a"] || enabled["b"] || enabled["c"] {
		t.Fatalf("enabled set = %v, want only a", enabled)
	}

	// 重新启用 b、启用新模型 c，白名单正常更新。
	if err := s.toggleEnabledModels(ctx, []string{"b", "c"}, true); err != nil {
		t.Fatal(err)
	}
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("enabledModels after toggle = %v", got)
	}
}
