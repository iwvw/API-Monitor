package cline

import (
	"context"
	"reflect"
	"testing"

	"github.com/iwvw/api-monitor/backend-go/internal/config"
)

func TestModelWhitelistMigrationAndNewModelsStayDisabled(t *testing.T) {
	s := New(config.Config{DataDir: t.TempDir(), DBName: "test.db"})
	ctx := context.Background()
	s.storeCatalog([]ModelInfo{{ID: "cline-free/a"}, {ID: "cline-free/b"}})
	if err := s.SaveSettings(ctx, Settings{
		Enabled:        true,
		DisabledModels: []string{"cline-free/b"},
		Accounts:       []Account{},
	}); err != nil {
		t.Fatal(err)
	}
	s.ensureModelWhitelist(ctx)
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"cline-free/a"}) {
		t.Fatalf("initialized enabledModels = %v, want [cline-free/a]", got)
	}
	if s.isModelEnabled("cline-free/b") {
		t.Fatal("legacy disabled model must stay disabled")
	}

	s.storeCatalog([]ModelInfo{{ID: "cline-free/a"}, {ID: "cline-free/b"}, {ID: "cline-free/c"}})
	s.ensureModelWhitelist(ctx)
	if s.isModelEnabled("cline-free/c") {
		t.Fatal("new model cline-free/c must default to disabled")
	}
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"cline-free/a"}) {
		t.Fatalf("whitelist changed after catalog expanded: %v", got)
	}

	if err := s.setModelsEnabled(ctx, []string{"cline-free/c"}, true); err != nil {
		t.Fatal(err)
	}
	if !s.isModelEnabled("cline-free/c") {
		t.Fatal("enabled model should be routable")
	}
}
