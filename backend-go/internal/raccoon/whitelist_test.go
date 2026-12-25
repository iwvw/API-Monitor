package raccoon

import (
	"context"
	"reflect"
	"testing"

	"github.com/iwvw/api-monitor/backend-go/internal/config"
)

func TestModelWhitelistMigrationAndNewModelsStayDisabled(t *testing.T) {
	s := New(config.Config{DataDir: t.TempDir(), DBName: "test.db"})
	ctx := context.Background()
	s.storeCatalog([]ModelInfo{{ID: "sn-a"}, {ID: "sn-b"}})
	if err := s.SaveSettings(ctx, Settings{
		Enabled:        true,
		DisabledModels: []string{"sn-b"},
		Accounts:       []Account{},
	}); err != nil {
		t.Fatal(err)
	}
	s.ensureModelWhitelist(ctx)
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"sn-a"}) {
		t.Fatalf("initialized enabledModels = %v, want [sn-a]", got)
	}
	if s.isModelEnabled("sn-b") {
		t.Fatal("legacy disabled model must stay disabled")
	}

	s.storeCatalog([]ModelInfo{{ID: "sn-a"}, {ID: "sn-b"}, {ID: "sn-c"}})
	s.ensureModelWhitelist(ctx)
	if s.isModelEnabled("sn-c") {
		t.Fatal("new model sn-c must default to disabled")
	}
	if got := s.Settings().EnabledModels; !reflect.DeepEqual(got, []string{"sn-a"}) {
		t.Fatalf("whitelist changed after catalog expanded: %v", got)
	}

	if err := s.setModelsEnabled(ctx, []string{"sn-c"}, true); err != nil {
		t.Fatal(err)
	}
	if !s.isModelEnabled("sn-c") {
		t.Fatal("enabled model should be routable")
	}
}
