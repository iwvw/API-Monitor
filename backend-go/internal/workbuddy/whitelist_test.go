package workbuddy

import (
	"context"
	"reflect"
	"testing"
)

func TestModelWhitelistMigrationAndNewModelsStayDisabled(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()
	if err := s.SaveSettings(ctx, Settings{
		Enabled:        true,
		ModelPrefix:    "wb-",
		DisabledModels: []string{"wb-b"},
		Accounts:       []Account{},
	}); err != nil {
		t.Fatal(err)
	}
	if s.Settings().EnabledModels != nil {
		t.Fatalf("legacy settings should start with nil whitelist")
	}

	s.initModelWhitelist(ctx, []ModelInfo{{ID: "a"}, {ID: "b"}})
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"wb-a"}) {
		t.Fatalf("initialized enabledModels = %v, want [wb-a]", got)
	}

	// 目录后续新增 c：白名单不再变化，c 默认停用。
	s.initModelWhitelist(ctx, []ModelInfo{{ID: "a"}, {ID: "b"}, {ID: "c"}})
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"wb-a"}) {
		t.Fatalf("whitelist changed after catalog expanded: %v", got)
	}
	if !s.isModelEnabledName("wb-a") {
		t.Fatal("wb-a should stay enabled")
	}
	if s.isModelEnabledName("wb-c") {
		t.Fatal("new model wb-c must default to disabled")
	}

	// 前缀变更时白名单同步迁移到新命名空间。
	st := s.Settings()
	st.ModelPrefix = "cb-"
	if err := s.SaveSettings(ctx, st); err != nil {
		t.Fatal(err)
	}
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"cb-a"}) {
		t.Fatalf("remapped enabledModels = %v, want [cb-a]", got)
	}
}
