package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestOAuthPolicyYAMLAndJSONRoundTrip(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	data := `downstreams:
  - id: fictional
    auth:
      type: oauth
      flow: auth_code
      request_nonce: true
      require_refresh_token: true
      default_token_lifetime_secs: 3600
      refresh_on_unknown_expiry: true
      allowed_endpoint_hosts: [fictional.invalid, '*.fictional.invalid']
      persist_discovered_endpoints: true
      refresh_skew_secs: 0
`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Downstreams[0].Auth
	encoded, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var got DownstreamAuthCfg
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if !got.RequestNonce || !got.RequireRefreshToken || !got.RefreshOnUnknownExpiry || !got.PersistDiscoveredEndpoints || got.DefaultTokenLifetimeSecs != 3600 || got.RefreshSkewSecs != 0 || len(got.AllowedEndpointHosts) != 2 {
		t.Fatalf("policy lost: %+v", got)
	}
}

func TestObsoleteGlobalIntegrationsRequireRuleConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, section string
		wantError     bool
	}{{"services", "integration_services:\n  old:\n    base_url: https://example.invalid\n", true}, {"grants", "integration_grants:\n  - plugin_id: old\n", true}, {"empty", "integration_services: {}\nintegration_grants: []\n", false}} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(file, []byte("bind_addr: 127.0.0.1:11510\ndb_path: ./test.db\n"+tc.section), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(file)
			if (err != nil) != tc.wantError {
				t.Fatalf("load error=%v", err)
			}
		})
	}
}

func TestPipelineConfigPreservedAndIDsNormalized(t *testing.T) {
	input := `[{"plugin_id":"p","config":{"token":"secret","nested":[1,true]},"failure_policy":"fail_closed"}]`
	var first, second []PipelineStep
	for _, steps := range []*[]PipelineStep{&first, &second} {
		if err := json.Unmarshal([]byte(input), steps); err != nil {
			t.Fatal(err)
		}
		if err := NormalizePipeline(steps); err != nil {
			t.Fatal(err)
		}
	}
	if first[0].ID == "" || first[0].ID == second[0].ID {
		t.Fatalf("bad generated IDs: %q %q", first[0].ID, second[0].ID)
	}
	id := first[0].ID
	encoded, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded []PipelineStep
	if err := json.Unmarshal(encoded, &reloaded); err != nil {
		t.Fatal(err)
	}
	if err := NormalizePipeline(&reloaded); err != nil {
		t.Fatal(err)
	}
	if reloaded[0].ID != id || reloaded[0].Config["token"] != "secret" {
		t.Fatalf("round trip changed: %#v", reloaded[0])
	}
}

func TestValidatePipelineRejectsDuplicateIDs(t *testing.T) {
	steps := []PipelineStep{{ID: "same", PluginID: "a"}, {ID: "same", PluginID: "b"}}
	if err := ValidatePipeline(steps); err == nil {
		t.Fatal("expected duplicate IDs rejected")
	}
}

func TestNormalizePipelineJSONPreservesConfig(t *testing.T) {
	got, err := NormalizePipelineJSON(`[{"id":"step-a","plugin_id":"p","config":{"secret":"value"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	if got != `[{"id":"step-a","plugin_id":"p","config":{"secret":"value"}}]` {
		t.Fatalf("got %s", got)
	}
}

func TestLoad_PipelineSettingsPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("rules:\n  - id: r\n    pipeline_config:\n      - plugin_id: p\n        config: {secret: token}\n        failure_policy: fail_closed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	step := cfg.Rules[0].PipelineConfig[0]
	if step.ID == "" || step.Config["secret"] != "token" || step.FailurePolicy != "fail_closed" {
		t.Fatalf("settings lost: %#v", step)
	}
}

func TestLoad_Defaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`bind_addr: ""`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BindAddr != "127.0.0.1:11510" || cfg.DBPath == "" {
		t.Fatalf("defaults not applied: %#v", cfg)
	}
}

// The cache-token display setting is tri-state in the YAML: absent means the
// default (count cache hits), and only an explicit false hides them. An
// existing config file that predates the setting must not silently turn the
// cache-hit tokens off.
func TestLoad_DashboardIncludeCacheTokens(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{"absent", "bind_addr: \"\"\n", true},
		{"explicit true", "dashboard_include_cache_tokens: true\n", true},
		{"explicit false", "dashboard_include_cache_tokens: false\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.DashboardCountsCacheTokens(); got != tc.want {
				t.Errorf("DashboardCountsCacheTokens() = %v, want %v", got, tc.want)
			}
			// The pointer must stay nil when the key was absent, so a config
			// write-back does not plant a value the user never chose.
			if tc.name == "absent" && cfg.DashboardIncludeCacheTokens != nil {
				t.Errorf("absent key parsed to %v, want nil", *cfg.DashboardIncludeCacheTokens)
			}
		})
	}
}

// An explicit false has to survive a YAML round-trip; omitempty on a *bool
// drops only nil, so the written file keeps the user's choice.
func TestDashboardIncludeCacheTokens_YAMLRoundTrip(t *testing.T) {
	value := false
	original := AppConfig{
		BindAddr:                    "127.0.0.1:11510",
		DashboardIncludeCacheTokens: &value,
	}
	data, err := yaml.Marshal(&original)
	if err != nil {
		t.Fatal(err)
	}
	var parsed AppConfig
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.DashboardCountsCacheTokens() {
		t.Errorf("round-trip lost the explicit false: %s", data)
	}
}

// Every path setting that documents tilde expansion must actually expand it.
// A field that is read verbatim silently creates a literal "~" directory in
// the process working directory.
func TestLoad_ExpandsTildeInEveryPathSetting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `db_path: "~/db/tresor.db"
socket_path: "~/run/tresor.sock"
icon_cache_dir: "~/cache/icons/"
plugin_cache_dir: "~/cache/plugins/"
provider_cache_dir: "~/cache/providers/"
`
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{
		"db_path":            cfg.DBPath,
		"socket_path":        cfg.SocketPath,
		"icon_cache_dir":     cfg.IconCacheDir,
		"plugin_cache_dir":   cfg.PluginCacheDir,
		"provider_cache_dir": cfg.ProviderCacheDir,
	} {
		if strings.HasPrefix(got, "~") {
			t.Errorf("%s was not expanded: %q", name, got)
		}
		if !strings.HasPrefix(got, home) {
			t.Errorf("%s = %q, want it under home %q", name, got, home)
		}
	}
	if want := filepath.Join(home, "cache", "providers"); cfg.ProviderCacheDir != want {
		t.Errorf("provider_cache_dir = %q, want %q", cfg.ProviderCacheDir, want)
	}
}

// A path that only looks like a tilde path must be left alone, and "~" by itself
// resolves to the home directory rather than being sliced into an empty path.
func TestExpandTilde_EdgeCases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cases := map[string]string{
		"~":             home,
		"~/a/b":         filepath.Join(home, "a", "b"),
		"~other/a":      "~other/a",
		"~x":            "~x",
		"relative/~dir": "relative/~dir",
		"/abs/~/path":   "/abs/~/path",
		"":              "",
	}
	for in, want := range cases {
		if got := expandTilde(in); got != want {
			t.Errorf("expandTilde(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestDeviceRequestFormatRoundTrip verifies the declarative device request
// encoding survives YAML and JSON, so a recipe can select RFC 8628 form bodies
// for providers whose device endpoints reject JSON.
func TestDeviceRequestFormatRoundTrip(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	data := `downstreams:
  - id: fictional
    auth:
      type: oauth
      flow: device
      device_auth_url: https://auth.example/device/code
      device_token_url: https://auth.example/token
      device_verify_url: https://accounts.example/device
      device_request_format: form
`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Downstreams[0].Auth
	if a.DeviceRequestFormat != DeviceRequestFormatForm {
		t.Fatalf("device_request_format = %q, want form", a.DeviceRequestFormat)
	}
	encoded, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var got DownstreamAuthCfg
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if got.DeviceRequestFormat != DeviceRequestFormatForm {
		t.Fatalf("round trip lost device_request_format: %+v", got)
	}
}

// TestHeaderTemplatesCarryClientSpelling checks the client_os/client_arch
// variables exist alongside Go's names, so a recipe's User-Agent can say
// "macos; aarch64" without hardcoding the host.
func TestHeaderTemplatesCarryClientSpelling(t *testing.T) {
	if err := ValidateHeaderValues(map[string]HeaderValue{
		"User-Agent": {Template: "grok-shell/1.0.41 ({client_os}; {client_arch})"},
	}); err != nil {
		t.Fatalf("client template rejected: %v", err)
	}
	if err := ValidateHeaderValues(map[string]HeaderValue{
		"User-Agent": {Template: "tool ({bogus})"},
	}); err == nil {
		t.Fatal("unknown template variable accepted")
	}
}
