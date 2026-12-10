package common

import (
	"context"
	"os"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/timescale/tiger-cli/internal/api"
	"github.com/timescale/tiger-cli/internal/config"
)

// writeAppConfig writes the given keys as the config file in dir.
func writeAppConfig(t *testing.T, dir string, values map[string]any) {
	t.Helper()
	contents, err := yaml.Marshal(values)
	if err != nil {
		t.Fatalf("failed to marshal config values: %v", err)
	}
	if err := os.WriteFile(config.GetConfigFile(dir), contents, 0o600); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}
}

// TestAppLoadReflectsConfigChanges verifies repeated Loads converge on the
// config file's current contents: a change is picked up without the file's
// re-parse caching getting in the way.
func TestAppLoadReflectsConfigChanges(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("TIGER_CONFIG_DIR", configDir)
	writeAppConfig(t, configDir, map[string]any{"read_only": "off"})

	app := &App{}
	app.SetClientFactory(func(context.Context, *config.Config) (api.ClientWithResponsesInterface, string, error) {
		return nil, "", nil
	})

	cfg, _, _, err := app.Load(context.Background())
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if cfg.ReadOnly != config.ReadOnlyOff {
		t.Fatalf("ReadOnly = %q, want %q", cfg.ReadOnly, config.ReadOnlyOff)
	}

	writeAppConfig(t, configDir, map[string]any{"read_only": "all"})
	cfg, _, _, err = app.Load(context.Background())
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if cfg.ReadOnly != config.ReadOnlyAll {
		t.Errorf("ReadOnly after change = %q, want %q", cfg.ReadOnly, config.ReadOnlyAll)
	}
}

// TestAppLoadRebuildsClientOnCachedConfig verifies the client is rebuilt on
// every Load even when the config file hasn't changed, so credential changes
// (a login in another process) take effect.
func TestAppLoadRebuildsClientOnCachedConfig(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("TIGER_CONFIG_DIR", configDir)
	writeAppConfig(t, configDir, map[string]any{"read_only": "off"})

	var builds atomic.Int32
	app := &App{}
	app.SetClientFactory(func(context.Context, *config.Config) (api.ClientWithResponsesInterface, string, error) {
		builds.Add(1)
		return nil, "", nil
	})

	for i := 0; i < 3; i++ {
		if _, _, _, err := app.Load(context.Background()); err != nil {
			t.Fatalf("load %d: %v", i, err)
		}
	}
	if got := builds.Load(); got != 3 {
		t.Errorf("client factory called %d times over 3 loads, want 3", got)
	}
}

// TestAppLoadFailureKeepsLastGoodConfig verifies a failed Load neither
// replaces the last successfully loaded config nor clears the fingerprint:
// the broken file keeps erroring, and repairing it converges the next Load.
func TestAppLoadFailureKeepsLastGoodConfig(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("TIGER_CONFIG_DIR", configDir)
	writeAppConfig(t, configDir, map[string]any{"read_only": "all"})

	app := &App{}
	app.SetClientFactory(func(context.Context, *config.Config) (api.ClientWithResponsesInterface, string, error) {
		return nil, "", nil
	})

	if _, _, _, err := app.Load(context.Background()); err != nil {
		t.Fatalf("first load: %v", err)
	}

	// Break the config: an invalid read_only value fails config.Load.
	writeAppConfig(t, configDir, map[string]any{"read_only": "bogus"})
	if _, _, _, err := app.Load(context.Background()); err == nil {
		t.Fatal("expected an error loading a broken config")
	}
	if got := app.GetConfig().ReadOnly; got != config.ReadOnlyAll {
		t.Errorf("ReadOnly after failed load = %q, want last good %q", got, config.ReadOnlyAll)
	}

	// Repair it: the next Load converges on the new value.
	writeAppConfig(t, configDir, map[string]any{"read_only": "prod"})
	cfg, _, _, err := app.Load(context.Background())
	if err != nil {
		t.Fatalf("load after repair: %v", err)
	}
	if cfg.ReadOnly != config.ReadOnlyProd {
		t.Errorf("ReadOnly after repair = %q, want %q", cfg.ReadOnly, config.ReadOnlyProd)
	}
}
