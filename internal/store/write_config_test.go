package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tresor/internal/config"

	"gopkg.in/yaml.v3"
)

func TestWriteConfig_AliasModeOptionOrderRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ds := &Downstream{ID: "ds", Name: "Provider", BaseURL: "https://example.test"}
	if err := s.CreateDownstream(ds); err != nil {
		t.Fatal(err)
	}
	for _, a := range []Alias{{ID: "a", InputModelID: "model/with-slash", DownstreamID: "ds", OutputModelID: "one"}, {ID: "b", InputModelID: "model/with-slash", DownstreamID: "ds", OutputModelID: "two"}} {
		if err := s.CreateAlias(&a); err != nil {
			t.Fatal(err)
		}
	}
	mode := "fallback"
	if err := s.UpdateAliasGroup("model/with-slash", &mode, []string{"b", "a"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.AppConfig{ConfigPath: path}
	if err := s.WriteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.upsertAliases(loaded.Aliases); err != nil {
		t.Fatal(err)
	}
	groups, err := s.ListGroups()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].RouteMode != "fallback" || len(groups[0].Options) != 2 || groups[0].Options[0].ID != "b" || groups[0].Options[1].ID != "a" {
		t.Fatalf("round trip lost mode/order: %#v", groups)
	}
}

func TestWriteConfig_EmptyPath_NoOp(t *testing.T) {
	s := newTestStore(t)

	cfg := &config.AppConfig{ConfigPath: ""}
	err := s.WriteConfig(cfg)
	if err != nil {
		t.Fatalf("expected nil for empty config path, got %v", err)
	}
}

func TestWriteConfig_RoundTrip(t *testing.T) {
	s := newTestStore(t)

	// Create a temp YAML file as the config path
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// Populate DB with known data
	ds := &Downstream{ID: "ds-test", Name: "Test Provider", BaseURL: "https://test.com", Auth: &config.DownstreamAuthCfg{Type: "api_key", APIKey: "sk-123"}}
	if err := s.CreateDownstream(ds); err != nil {
		t.Fatalf("create downstream: %v", err)
	}

	rule := &Rule{ID: "rule-test", Name: "Test Rule", PatternPath: "/v1/chat/completions", PatternModels: []string{"model-a", "model-b"}, MatchDownstreams: []string{"ds-test"}, PipelineConfig: `[{"plugin_id":"custom_header","failure_policy":"safe_passthrough","config":{"token":"secret"}}]`, IsEnabled: true}
	if err := s.CreateRule(rule); err != nil {
		t.Fatalf("create rule: %v", err)
	}

	alias := &Alias{InputModelID: "gpt-4o", DownstreamID: "ds-test", OutputModelID: "claude-sonnet", IsActive: true}
	if err := s.CreateAlias(alias); err != nil {
		t.Fatalf("create alias: %v", err)
	}

	// Write config
	cfg := &config.AppConfig{ConfigPath: configPath}
	if err := s.WriteConfig(cfg); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Read back and verify
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config file: %v", err)
	}

	var parsed config.AppConfig
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}

	if len(parsed.Downstreams) != 1 {
		t.Fatalf("expected 1 downstream, got %d", len(parsed.Downstreams))
	}
	if parsed.Downstreams[0].ID != "ds-test" {
		t.Fatalf("expected downstream id ds-test, got %q", parsed.Downstreams[0].ID)
	}
	if parsed.Downstreams[0].Auth == nil || parsed.Downstreams[0].Auth.APIKey != "sk-123" {
		t.Fatalf("expected api_key sk-123, got %+v", parsed.Downstreams[0].Auth)
	}

	if len(parsed.Rules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(parsed.Rules))
	}
	if parsed.Rules[0].ID != "rule-test" {
		t.Fatalf("expected rule id rule-test, got %q", parsed.Rules[0].ID)
	}
	if len(parsed.Rules[0].PatternModels) != 2 || parsed.Rules[0].PatternModels[0] != "model-a" {
		t.Fatalf("expected plural pattern models, got %#v", parsed.Rules[0].PatternModels)
	}
	if len(parsed.Rules[0].PipelineConfig) != 1 || parsed.Rules[0].PipelineConfig[0].PluginID != "custom_header" {
		t.Fatalf("pipeline step lost in YAML round-trip: %#v", parsed.Rules[0].PipelineConfig)
	}
	if strings.Contains(string(data), "failure_policy:") {
		t.Fatalf("obsolete failure policy written: %s", data)
	}
	step := parsed.Rules[0].PipelineConfig[0]
	if step.ID == "" || step.Config["token"] != "secret" {
		t.Fatalf("step identity/config lost: %#v", step)
	}
	if strings.Contains(string(data), "pattern_model:") {
		t.Fatalf("deprecated pattern_model was written:\n%s", data)
	}

	if len(parsed.Aliases) != 1 {
		t.Fatalf("expected 1 alias group, got %d", len(parsed.Aliases))
	}
	if parsed.Aliases[0].InputModelID != "gpt-4o" {
		t.Fatalf("expected input_model_id gpt-4o, got %q", parsed.Aliases[0].InputModelID)
	}
}

func TestWriteConfig_OverwritesOldData(t *testing.T) {
	s := newTestStore(t)

	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// First write with one downstream
	ds1 := &Downstream{ID: "ds-1", Name: "First", BaseURL: "https://first.com"}
	if err := s.CreateDownstream(ds1); err != nil {
		t.Fatalf("create downstream 1: %v", err)
	}

	cfg := &config.AppConfig{ConfigPath: configPath}
	if err := s.WriteConfig(cfg); err != nil {
		t.Fatalf("first write config: %v", err)
	}

	// Add a second downstream
	ds2 := &Downstream{ID: "ds-2", Name: "Second", BaseURL: "https://second.com"}
	if err := s.CreateDownstream(ds2); err != nil {
		t.Fatalf("create downstream 2: %v", err)
	}

	// Second write
	if err := s.WriteConfig(cfg); err != nil {
		t.Fatalf("second write config: %v", err)
	}

	// Verify file contains both downstreams
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config file: %v", err)
	}

	var parsed config.AppConfig
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}

	if len(parsed.Downstreams) != 2 {
		t.Fatalf("expected 2 downstreams after second write, got %d", len(parsed.Downstreams))
	}
}

func TestWriteConfig_AtomicWrite(t *testing.T) {
	s := newTestStore(t)

	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	tmpFile := filepath.Join(tmpDir, ".tresor-config.tmp")

	ds := &Downstream{ID: "ds-atomic", Name: "Atomic", BaseURL: "https://atomic.com"}
	if err := s.CreateDownstream(ds); err != nil {
		t.Fatalf("create downstream: %v", err)
	}

	cfg := &config.AppConfig{ConfigPath: configPath}
	if err := s.WriteConfig(cfg); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Verify tmp file was cleaned up
	if _, err := os.Stat(tmpFile); !os.IsNotExist(err) {
		t.Fatal("tmp file should not exist after successful write")
	}

	// Verify actual config file exists
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		t.Fatal("config file should exist after successful write")
	}
}

// The dashboard cache-token setting is a scalar on AppConfig, so it rides the
// same YAML write-back as the rest of the server settings. Both states must
// survive: an explicit false is the only way the user can turn it off, and
// dropping it would silently re-enable cache counting on the next restart.
func TestWriteConfig_DashboardIncludeCacheTokensRoundTrip(t *testing.T) {
	cases := []struct {
		name  string
		value *bool
	}{
		{"explicit false", boolPtr(false)},
		{"explicit true", boolPtr(true)},
		{"unset (default)", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			path := filepath.Join(t.TempDir(), "config.yaml")
			cfg := &config.AppConfig{
				BindAddr:                    "127.0.0.1:11510",
				ConfigPath:                  path,
				DashboardIncludeCacheTokens: tc.value,
			}
			if err := s.WriteConfig(cfg); err != nil {
				t.Fatalf("write config: %v", err)
			}
			loaded, err := config.Load(path)
			if err != nil {
				t.Fatalf("load config: %v", err)
			}
			want := tc.value == nil || *tc.value
			if got := loaded.DashboardCountsCacheTokens(); got != want {
				t.Errorf("DashboardCountsCacheTokens() = %v, want %v", got, want)
			}
			if tc.value == nil && loaded.DashboardIncludeCacheTokens != nil {
				t.Errorf("unset key round-tripped as %v, want nil", *loaded.DashboardIncludeCacheTokens)
			}
		})
	}
}
