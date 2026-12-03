package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"tresor/internal/config"
	"tresor/internal/store"
)

// mockRegistryImpl supports creating test_headers, pass-through, and translation plugins.
type mockRegistryImpl struct{}

func (m *mockRegistryImpl) CreatePlugin(pluginID string, config map[string]interface{}) (interface{}, error) {
	switch pluginID {
	case "test_headers":
		return &mockNativeHeaders{Config: config}, nil
	case "test_priority_path":
		return &mockNativeHeaders{Config: map[string]interface{}{"headers": map[string]interface{}{"X-Priority": "path-only"}}}, nil
	case "test_priority_model":
		return &mockNativeHeaders{Config: map[string]interface{}{"headers": map[string]interface{}{"X-Priority": "model-specific"}}}, nil
	case "test_debug":
		return &mockNativeHeaders{Config: map[string]interface{}{"headers": map[string]interface{}{"X-Debug": "true"}}}, nil
	case "test_auth":
		return &mockNativeHeaders{Config: map[string]interface{}{"headers": map[string]interface{}{"x-api-key": "override-key"}}}, nil
	case "pass_through":
		return &mockPassThrough{}, nil
	case "openai2anthropic":
		return &mockOpenAI2Anthropic{}, nil
	case "anthropic2openai":
		return &mockAnthropic2OpenAI{}, nil
	case "responses2openai":
		return &mockResponses2OpenAI{}, nil
	case "responses2anthropic":
		return &mockResponses2Anthropic{}, nil
	case "openai2responses":
		return &mockOpenAI2Responses{}, nil
	case "anthropic2responses":
		return &mockAnthropic2Responses{}, nil
	case "openai2gemini":
		return &mockOpenAI2Gemini{}, nil
	case "anthropic2gemini":
		return &mockAnthropic2Gemini{}, nil
	case "gemini2openai":
		return &mockGemini2OpenAI{}, nil
	case "gemini2anthropic":
		return &mockGemini2Anthropic{}, nil
	case "gemini2responses":
		return &mockGemini2Responses{}, nil
	case "test_openai_to_anthropic":
		return &testOpenAIToAnthropic{}, nil
	default:
		return nil, fmt.Errorf("unknown plugin: %s", pluginID)
	}
}

func (m *mockRegistryImpl) ListPlugins() []PluginInfo {
	return nil
}

// mockNativeHeaders is a test-only native transformer for forwarding regressions.
// External JS plugins instead use validated patches and cannot override auth.
type mockNativeHeaders struct {
	Config map[string]interface{}
}

func (m *mockNativeHeaders) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	if headers, ok := m.Config["headers"].(map[string]interface{}); ok {
		for k, v := range headers {
			if vs, ok := v.(string); ok {
				req.Header.Set(k, vs)
			}
		}
	}
	return req, body, nil
}

// mockPassThrough does nothing to requests or responses.
type mockPassThrough struct{}

func (m *mockPassThrough) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	return req, body, nil
}

func (m *mockPassThrough) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

// mockOpenAI2Anthropic marks the request body as translated.
type mockOpenAI2Anthropic struct{}

func (m *mockOpenAI2Anthropic) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "openai2anthropic")
	return req, body, nil
}

func (m *mockOpenAI2Anthropic) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockOpenAI2Anthropic) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockAnthropic2OpenAI marks the request body as translated.
type mockAnthropic2OpenAI struct{}

func (m *mockAnthropic2OpenAI) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "anthropic2openai")
	return req, body, nil
}

func (m *mockAnthropic2OpenAI) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockAnthropic2OpenAI) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockResponses2OpenAI marks the request body as translated.
type mockResponses2OpenAI struct{}

func (m *mockResponses2OpenAI) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "responses2openai")
	return req, body, nil
}

func (m *mockResponses2OpenAI) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockResponses2OpenAI) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockResponses2Anthropic marks the request body as translated.
type mockResponses2Anthropic struct{}

func (m *mockResponses2Anthropic) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "responses2anthropic")
	return req, body, nil
}

func (m *mockResponses2Anthropic) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockResponses2Anthropic) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockOpenAI2Responses marks the request body as translated from OpenAI to Responses API.
type mockOpenAI2Responses struct{}

func (m *mockOpenAI2Responses) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "openai2responses")
	return req, body, nil
}

func (m *mockOpenAI2Responses) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockOpenAI2Responses) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockAnthropic2Responses marks the request body as translated from Anthropic to Responses API.
type mockAnthropic2Responses struct{}

func (m *mockAnthropic2Responses) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "anthropic2responses")
	return req, body, nil
}

func (m *mockAnthropic2Responses) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockAnthropic2Responses) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockOpenAI2Gemini marks the request as translated OpenAI→Gemini.
type mockOpenAI2Gemini struct{}

func (m *mockOpenAI2Gemini) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "openai2gemini")
	return req, body, nil
}

func (m *mockOpenAI2Gemini) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockOpenAI2Gemini) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockAnthropic2Gemini marks the request as translated Anthropic→Gemini.
type mockAnthropic2Gemini struct{}

func (m *mockAnthropic2Gemini) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "anthropic2gemini")
	return req, body, nil
}

func (m *mockAnthropic2Gemini) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockAnthropic2Gemini) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockGemini2OpenAI marks the request as translated Gemini→OpenAI.
type mockGemini2OpenAI struct{}

func (m *mockGemini2OpenAI) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "gemini2openai")
	return req, body, nil
}

func (m *mockGemini2OpenAI) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockGemini2OpenAI) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockGemini2Anthropic marks the request as translated Gemini→Anthropic.
type mockGemini2Anthropic struct{}

func (m *mockGemini2Anthropic) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "gemini2anthropic")
	return req, body, nil
}

func (m *mockGemini2Anthropic) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockGemini2Anthropic) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// mockGemini2Responses marks the request as translated Gemini→Responses API.
type mockGemini2Responses struct{}

func (m *mockGemini2Responses) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	req.Header.Set("X-Auto-Translated", "gemini2responses")
	return req, body, nil
}

func (m *mockGemini2Responses) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (m *mockGemini2Responses) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	return chunk, nil
}

// testOpenAIToAnthropic simulates a format translator whose terminal output is
// fully formed Anthropic SSE, including the stop reason Pi requires.
type testOpenAIToAnthropic struct{}

func (t *testOpenAIToAnthropic) TransformRequest(req *http.Request, body []byte, ctx *PipelineContext) (*http.Request, []byte, error) {
	return req, body, nil
}

func (t *testOpenAIToAnthropic) TransformResponse(resp *http.Response, body []byte, ctx *PipelineContext) ([]byte, error) {
	return body, nil
}

func (t *testOpenAIToAnthropic) TransformStreamChunk(chunk SSEChunk, ctx *PipelineContext) (SSEChunk, error) {
	if string(chunk.Data) != "[DONE]" {
		return chunk, nil
	}
	return SSEChunk{Data: []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")}, nil
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	f, err := os.CreateTemp("", "tresor-engine-test-*.db")
	if err != nil {
		t.Fatalf("create temp db: %v", err)
	}
	f.Close()
	s, err := store.Open(f.Name())
	if err != nil {
		os.Remove(f.Name())
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		s.Close()
		os.Remove(f.Name())
	})
	return s
}

// addDownstream creates a test downstream record.
func addDownstream(t *testing.T, s *store.Store, id, name, baseURL, apiKey string, apiFormats ...string) {
	t.Helper()
	formats := []string{}
	if len(apiFormats) > 0 {
		formats = apiFormats
	}
	if err := s.CreateDownstream(&store.Downstream{
		ID: id, Name: name, BaseURL: baseURL, Auth: &config.DownstreamAuthCfg{Type: "api_key", APIKey: apiKey}, ApiFormats: formats,
	}); err != nil {
		t.Fatalf("create downstream %s: %v", id, err)
	}
}

// addOutputModelIDs registers model IDs on a downstream so it can be resolved.
func addOutputModelIDs(t *testing.T, s *store.Store, downstreamID string, models ...string) {
	t.Helper()
	for _, m := range models {
		if err := s.AddOutputModelID(downstreamID, m); err != nil {
			t.Fatalf("add output model id %s for downstream %s: %v", m, downstreamID, err)
		}
	}
}

// addRule creates a test rule record. The downstream parameter populates
// match_downstreams (for filtering only — rules no longer override the target downstream).
func addRule(t *testing.T, s *store.Store, id, name, patternPath, patternModel, downstream, pipeline string, enabled bool) {
	t.Helper()
	md := []string{}
	if downstream != "" {
		md = []string{downstream}
	}
	models := []string{}
	if patternModel != "" {
		models = []string{patternModel}
	}
	if err := s.CreateRule(&store.Rule{
		ID: id, Name: name, PatternPath: patternPath, PatternModels: models,
		MatchDownstreams: md, PipelineConfig: pipeline, IsEnabled: enabled,
	}); err != nil {
		t.Fatalf("create rule %s: %v", id, err)
	}
}

// newTestDownstream returns a test HTTP server that records the request and
// returns a canned response.
func newTestDownstream(t *testing.T, status int, body string, checkHeaders func(t *testing.T, r *http.Request)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkHeaders != nil {
			checkHeaders(t, r)
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
}

func TestEngine_HandleProxy_UnknownModel_Returns404(t *testing.T) {
	s := newTestStore(t)
	ts := newTestDownstream(t, 200, `{}`, nil)
	defer ts.Close()
	addDownstream(t, s, "ds1", "ds1", ts.URL, "key-ds1")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Request with a model not registered on any downstream
	body := `{"model":"unknown-model","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown model, got %d", resp.StatusCode)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Contains(bytes.ToLower([]byte(string(respBody))), []byte("unknown")) {
		t.Fatalf("expected error mentioning unknown model, got: %s", string(respBody))
	}
}

func TestEngine_HandleProxy_WildcardMatch(t *testing.T) {
	s := newTestStore(t)

	var authHeader string
	ts := newTestDownstream(t, 200, `{"ok":true}`, func(t *testing.T, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
	})
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "key-ds1")
	addOutputModelIDs(t, s, "ds1", "claude-sonnet-4-20250514")
	addRule(t, s, "r1", "Wildcard", "*", "", "ds1", "[]", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"claude-sonnet-4-20250514","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if authHeader != "Bearer key-ds1" {
		t.Fatalf("expected Bearer key-ds1, got %q", authHeader)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if result["ok"] != true {
		t.Fatalf("expected ok=true, got %v", result)
	}
}

func TestEngine_HandleProxy_PathOnlyMatch(t *testing.T) {
	s := newTestStore(t)

	var authHeader string
	ts := newTestDownstream(t, 200, `{"ok":true}`, func(t *testing.T, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
	})
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "key-ds1")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")
	addRule(t, s, "r1", "PathOnly", "/v1/chat/completions", "", "ds1", "[]", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Request matching the path - model resolves via output_model_ids
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if authHeader != "Bearer key-ds1" {
		t.Fatalf("expected Bearer key-ds1, got %q", authHeader)
	}
}

func TestEngine_HandleProxy_ModelPriority(t *testing.T) {
	s := newTestStore(t)

	var headerReceived string
	ts := newTestDownstream(t, 200, `{"ok":true}`, func(t *testing.T, r *http.Request) {
		headerReceived = r.Header.Get("X-Priority")
	})
	defer ts.Close()

	// Single downstream - model resolves here
	addDownstream(t, s, "ds1", "DS1", ts.URL, "key-1")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	// Path-only rule (lower priority) - sets X-Priority: path-only
	addRule(t, s, "r1", "PathOnly", "/v1/chat/completions", "", "ds1", `[{"plugin_id":"test_priority_path"}]`, true)
	// Path+model rule (higher priority) - sets X-Priority: model-specific
	addRule(t, s, "r2", "ModelSpecific", "/v1/chat/completions", "gpt-4o", "ds1", `[{"plugin_id":"test_priority_model"}]`, true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Both rules match (same downstream filter). Pipelines are concatenated in priority order:
	// model-specific first, then path-only. Since path-only runs second, it overwrites the header.
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	// Path-only rule runs second, overwriting model-specific's header
	if headerReceived != "path-only" {
		t.Fatalf("expected X-Priority: path-only (both rules matched, path-only runs second), got %q", headerReceived)
	}
}

func TestEngine_HandleProxy_PipelineRuns(t *testing.T) {
	s := newTestStore(t)

	var headerReceived string
	ts := newTestDownstream(t, 200, `{"transformed":true}`, func(t *testing.T, r *http.Request) {
		headerReceived = r.Header.Get("X-Debug")
	})
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "key-ds1")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")
	addRule(t, s, "r1", "Debug", "*", "", "ds1",
		`[{"plugin_id":"test_debug"}]`, true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if headerReceived != "true" {
		t.Fatalf("expected X-Debug: true, got %q", headerReceived)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if result["transformed"] != true {
		t.Fatalf("expected transformed=true, got %v", result)
	}
}

func TestEngine_HandleProxy_AuthHeaderConflict(t *testing.T) {
	s := newTestStore(t)

	var apiKeyHeader, authHeader string
	ts := newTestDownstream(t, 200, `{"ok":true}`, func(t *testing.T, r *http.Request) {
		apiKeyHeader = r.Header.Get("x-api-key")
		authHeader = r.Header.Get("Authorization")
	})
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "default-key")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")
	// Pipeline sets x-api-key — engine should NOT add Bearer default-key
	addRule(t, s, "r1", "CustomAuth", "*", "", "ds1",
		`[{"plugin_id":"test_auth"}]`, true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	// The downstream should see the pipeline-set x-api-key, NOT the default Bearer token
	if apiKeyHeader != "override-key" {
		t.Fatalf("expected x-api-key: override-key, got %q", apiKeyHeader)
	}
	// The default Authorization header should NOT have been added
	if authHeader == "Bearer default-key" {
		t.Fatal("engine should NOT set Bearer default-key when x-api-key was already set")
	}
}

// Regression: when a downstream declares multiple api_formats
// (e.g. [openai, anthropic]), an OpenAI client request must be forwarded
// with Authorization: Bearer — not Anthropic-style x-api-key. Previously
// the engine checked ApiFormats (the full list) instead of the actual
// downstream format being used, so any list containing "anthropic"
// caused 401s on OpenAI requests. See the Minimax upstream at
// api.minimaxi.com which accepts both formats but rejects mismatched auth.
func TestEngine_HandleProxy_MultiFormatDownstream_OpenAIRequestUsesBearer(t *testing.T) {
	s := newTestStore(t)

	var apiKeyHeader, authHeader string
	ts := newTestDownstream(t, 200, `{"ok":true}`, func(t *testing.T, r *http.Request) {
		apiKeyHeader = r.Header.Get("x-api-key")
		authHeader = r.Header.Get("Authorization")
	})
	defer ts.Close()

	addDownstream(t, s, "multi", "multi", ts.URL, "default-key", "openai", "anthropic")
	addOutputModelIDs(t, s, "multi", "m1")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if authHeader != "Bearer default-key" {
		t.Fatalf("OpenAI request to multi-format downstream: expected Authorization: Bearer default-key, got %q", authHeader)
	}
	if apiKeyHeader != "" {
		t.Fatalf("OpenAI request to multi-format downstream: should NOT set x-api-key, got %q", apiKeyHeader)
	}
}

// Companion check: an Anthropic client request to the SAME multi-format
// downstream should still get x-api-key (and anthropic-version) — proving
// the auth style is chosen per-request format, not statically.
func TestEngine_HandleProxy_MultiFormatDownstream_AnthropicRequestUsesXAPIKey(t *testing.T) {
	s := newTestStore(t)

	var apiKeyHeader, authHeader, anthropicVersion string
	ts := newTestDownstream(t, 200, `{"ok":true}`, func(t *testing.T, r *http.Request) {
		apiKeyHeader = r.Header.Get("x-api-key")
		authHeader = r.Header.Get("Authorization")
		anthropicVersion = r.Header.Get("anthropic-version")
	})
	defer ts.Close()

	addDownstream(t, s, "multi", "multi", ts.URL, "default-key", "openai", "anthropic")
	addOutputModelIDs(t, s, "multi", "m1")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if apiKeyHeader != "default-key" {
		t.Fatalf("Anthropic request to multi-format downstream: expected x-api-key: default-key, got %q", apiKeyHeader)
	}
	if anthropicVersion == "" {
		t.Fatal("Anthropic request to multi-format downstream: expected anthropic-version header to be set")
	}
	if authHeader != "" {
		t.Fatalf("Anthropic request to multi-format downstream: should NOT set Authorization header, got %q", authHeader)
	}
}

// addAlias creates a test alias record.
func addAlias(t *testing.T, s *store.Store, inputModelID, downstreamID, outputModelID string, isActive bool) {
	t.Helper()
	if err := s.CreateAlias(&store.Alias{
		InputModelID: inputModelID, DownstreamID: downstreamID, OutputModelID: outputModelID, IsActive: isActive,
	}); err != nil {
		t.Fatalf("create alias %s->%s: %v", inputModelID, outputModelID, err)
	}
}

func TestEngine_HandleProxy_AliasOverridesDownstream(t *testing.T) {
	s := newTestStore(t)

	// Two downstream servers with different markers
	var ds1Auth string
	ds1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ds1Auth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"ds1"}`))
	}))
	defer ds1Server.Close()

	var ds2Auth string
	ds2Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ds2Auth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"ds2"}`))
	}))
	defer ds2Server.Close()

	// ds1 is the rule's downstream (key-ds1), ds2 will be the alias's downstream (key-ds2)
	addDownstream(t, s, "rule-ds", "RuleDS", ds1Server.URL, "key-ds1")
	addOutputModelIDs(t, s, "rule-ds", "gpt-4o")
	addDownstream(t, s, "alias-ds", "AliasDS", ds2Server.URL, "key-ds2")

	// Rule points to rule-ds
	addRule(t, s, "r1", "Chat", "/v1/chat/completions", "", "rule-ds", "[]", true)

	// Alias for gpt-4o redirects to alias-ds with output model claude-sonnet
	addAlias(t, s, "gpt-4o", "alias-ds", "claude-sonnet", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}

	// Should have been routed to ds2 (alias-ds), not ds1 (rule-ds)
	if string(respBody) != `{"from":"ds2"}` {
		t.Fatalf("expected response from ds2, got: %s", string(respBody))
	}
	// Auth should be the alias-ds key, not rule-ds key
	if ds2Auth != "Bearer key-ds2" {
		t.Fatalf("expected Bearer key-ds2 (alias downstream), got %q", ds2Auth)
	}
	if ds1Auth != "" {
		t.Fatal("ds1 should NOT have received the request when alias is active")
	}
}

func TestEngine_HandleProxy_AliasRewritesModel(t *testing.T) {
	s := newTestStore(t)

	var forwardedBody string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		forwardedBody = string(b)
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "ds1", "DS1", dsServer.URL, "key-ds1")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")
	addRule(t, s, "r1", "Chat", "/v1/chat/completions", "", "ds1", "[]", true)
	// Alias rewrites gpt-4o -> claude-3.5
	addAlias(t, s, "gpt-4o", "ds1", "claude-3.5", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// The downstream should receive the rewritten model name
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(forwardedBody), &payload); err != nil {
		t.Fatalf("unmarshal forwarded body: %v", err)
	}
	if payload["model"] != "claude-3.5" {
		t.Fatalf("expected model claude-3.5 in forwarded request, got %q", payload["model"])
	}
}

// TestEngine_HandleProxy_ExactDownstreamBeatsRegexAlias verifies that a model a
// downstream lists exactly wins over a broad (regex / catch-all) alias. This is
// the fix for: "after adding gpt-6-luna to a downstream AND a regex alias
// gpt-.*, a request for gpt-6-luna was routed by the regex alias instead of the
// exact downstream model". A non-regex alias is a deliberate per-name override
// and still wins — this test targets the regex/catch-all case only.
func TestEngine_HandleProxy_ExactDownstreamBeatsRegexAlias(t *testing.T) {
	s := newTestStore(t)

	var exactAuth, aliasAuth string
	exactServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exactAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"exact"}`))
	}))
	defer exactServer.Close()
	aliasServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aliasAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"alias"}`))
	}))
	defer aliasServer.Close()

	// exact-ds lists gpt-6-luna exactly.
	addDownstream(t, s, "exact-ds", "ExactDS", exactServer.URL, "key-exact")
	addOutputModelIDs(t, s, "exact-ds", "gpt-6-luna")
	// alias-ds backs a catch-all regex alias gpt-.*
	addDownstream(t, s, "alias-ds", "AliasDS", aliasServer.URL, "key-alias")

	// Active regex alias that would match gpt-6-luna.
	if err := s.CreateAlias(&store.Alias{
		InputModelID: "gpt-.*", DownstreamID: "alias-ds", OutputModelID: "some-gpt",
		IsRegex: true, IsActive: true,
	}); err != nil {
		t.Fatalf("create regex alias: %v", err)
	}

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	// The exact downstream must win over the catch-all regex alias.
	if string(respBody) != `{"from":"exact"}` {
		t.Fatalf("expected exact downstream to win, got: %s", string(respBody))
	}
	if exactAuth != "Bearer key-exact" {
		t.Fatalf("expected request routed to exact-ds (key-exact), got %q", exactAuth)
	}
	if aliasAuth != "" {
		t.Fatalf("regex-alias downstream must NOT receive the request, but got %q", aliasAuth)
	}
}

// TestEngine_HandleProxy_NonRegexAliasStillOverrides verifies the precedence fix
// is scoped to regex/catch-all aliases only: a non-regex (exact-name) alias is a
// deliberate per-name override and still wins over a downstream that lists the
// same model.
func TestEngine_HandleProxy_NonRegexAliasStillOverrides(t *testing.T) {
	s := newTestStore(t)

	var exactAuth, aliasAuth string
	exactServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exactAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"exact"}`))
	}))
	defer exactServer.Close()
	aliasServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aliasAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"alias"}`))
	}))
	defer aliasServer.Close()

	addDownstream(t, s, "exact-ds", "ExactDS", exactServer.URL, "key-exact")
	addOutputModelIDs(t, s, "exact-ds", "gpt-4o")
	addDownstream(t, s, "alias-ds", "AliasDS", aliasServer.URL, "key-alias")
	// Non-regex alias for the exact model gpt-4o.
	addAlias(t, s, "gpt-4o", "alias-ds", "claude-sonnet", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	// The non-regex alias is a deliberate override and must win.
	if string(respBody) != `{"from":"alias"}` {
		t.Fatalf("expected non-regex alias to win, got: %s", string(respBody))
	}
	if aliasAuth != "Bearer key-alias" {
		t.Fatalf("expected request routed to alias-ds (key-alias), got %q", aliasAuth)
	}
	if exactAuth != "" {
		t.Fatalf("exact downstream must NOT receive the request when a non-regex alias overrides, but got %q", exactAuth)
	}
}

func TestEngine_HandleProxy_NoAlias_UsesRuleDownstream(t *testing.T) {
	s := newTestStore(t)

	var authHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "ds1", "DS1", dsServer.URL, "key-ds1")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")
	addRule(t, s, "r1", "Chat", "/v1/chat/completions", "", "ds1", "[]", true)
	// No alias for gpt-4o — model resolves via output_model_ids, rule provides pipeline

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	// Should use the downstream resolved by output_model_ids (same as rule's downstream here)
	if authHeader != "Bearer key-ds1" {
		t.Fatalf("expected Bearer key-ds1, got %q", authHeader)
	}
}

// TestEngine_HandleProxy_AliasWithoutRule verifies that an alias alone is enough
// to forward a request — no rule is needed.
func TestEngine_HandleProxy_AliasWithoutRule(t *testing.T) {
	s := newTestStore(t)

	var authHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "ds1", "DS1", dsServer.URL, "key-ds1")
	// No rule — alias alone should be enough to forward
	addAlias(t, s, "gpt-4o", "ds1", "gpt-4o", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 (alias forwarding without rule), got %d", resp.StatusCode)
	}
	if authHeader != "Bearer key-ds1" {
		t.Fatalf("expected Bearer key-ds1, got %q", authHeader)
	}
}

// TestEngine_HandleProxy_DirectModelForwards verifies that a downstream's
// output_model_ids alone is enough to forward — no alias or rule needed.
func TestEngine_HandleProxy_DirectModelForwards(t *testing.T) {
	s := newTestStore(t)

	var authHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "ds1", "DS1", dsServer.URL, "key-ds1")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")
	// No alias, no rule — just downstream output_model_ids

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 (direct model forwarding), got %d", resp.StatusCode)
	}
	if authHeader != "Bearer key-ds1" {
		t.Fatalf("expected Bearer key-ds1, got %q", authHeader)
	}
}

// TestEngine_HandleProxy_FormatPathOverride verifies that when a downstream
// declares a per-format request path (format_paths), the outbound path is
// base_url + format_path regardless of the client's own path. This is how the
// ChatGPT Codex backend (Responses at /responses, not /v1/responses) is targeted.
func TestEngine_HandleProxy_FormatPathOverride(t *testing.T) {
	s := newTestStore(t)

	var gotPath string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	if err := s.CreateDownstream(&store.Downstream{
		ID:          "ds-resp",
		Name:        "Responses",
		BaseURL:     dsServer.URL,
		Auth:        &config.DownstreamAuthCfg{Type: "api_key", APIKey: "key-resp"},
		ApiFormats:  []string{"openai_responses"},
		FormatPaths: map[string]string{"openai_responses": "/responses"},
	}); err != nil {
		t.Fatalf("create downstream: %v", err)
	}
	addOutputModelIDs(t, s, "ds-resp", "gpt-5.5")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-5.5","input":"hi"}`
	// Client calls the standard responses path; the engine must rewrite to /responses.
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if code := w.Result().StatusCode; code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if gotPath != "/responses" {
		t.Fatalf("expected downstream path /responses, got %q", gotPath)
	}
}

// TestEngine_HandleProxy_NoFormatPathFallsBackToClientPath verifies that a
// downstream without a format_paths entry forwards the client's own path.
func TestEngine_HandleProxy_NoFormatPathFallsBackToClientPath(t *testing.T) {
	s := newTestStore(t)

	var gotPath string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "ds-plain", "Plain", dsServer.URL, "key-plain", "openai_responses")
	addOutputModelIDs(t, s, "ds-plain", "gpt-5.5")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-5.5","input":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if code := w.Result().StatusCode; code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if gotPath != "/v1/responses" {
		t.Fatalf("expected downstream path /v1/responses (client path), got %q", gotPath)
	}
}

// TestEngine_HandleProxy_FormatPathWithFormatURL verifies the combined Codex
// case: per-format base URL (format_urls) AND per-format path (format_paths)
// set on the same format. The outbound URL must be format_url + format_path.
func TestEngine_HandleProxy_FormatPathWithFormatURL(t *testing.T) {
	s := newTestStore(t)

	var gotURL string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.RequestURI()
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	if err := s.CreateDownstream(&store.Downstream{
		ID:          "ds-codex",
		Name:        "Codex",
		BaseURL:     "https://chatgpt.com/backend-api/codex",
		Auth:        &config.DownstreamAuthCfg{Type: "api_key", APIKey: "key-codex"},
		ApiFormats:  []string{"openai_responses"},
		FormatURLs:  map[string]string{"openai_responses": dsServer.URL},
		FormatPaths: map[string]string{"openai_responses": "/responses"},
	}); err != nil {
		t.Fatalf("create downstream: %v", err)
	}
	addOutputModelIDs(t, s, "ds-codex", "gpt-5.5")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-5.5","input":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if code := w.Result().StatusCode; code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if gotURL != "/responses" {
		t.Fatalf("expected downstream URL %s/responses, got %q", dsServer.URL, gotURL)
	}
}

// TestEngine_HandleProxy_EmptyModel_Returns400 verifies that requests without
// a model field are rejected with 400 Bad Request.
func TestEngine_HandleProxy_EmptyModel_Returns400(t *testing.T) {
	s := newTestStore(t)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Body with no model field
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing model, got %d", resp.StatusCode)
	}
}

// TestEngine_HandleProxy_RuleDoesNotOverrideDownstream verifies that rules
// no longer override the resolved downstream. The downstream is determined
// solely by aliases or output_model_ids. Rules only contribute pipelines.
func TestEngine_HandleProxy_RuleDoesNotOverrideDownstream(t *testing.T) {
	s := newTestStore(t)

	var ds1Hit, ds2Hit bool
	ds1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ds1Hit = true
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"ds1"}`))
	}))
	defer ds1Server.Close()

	ds2Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ds2Hit = true
		w.WriteHeader(200)
		w.Write([]byte(`{"from":"ds2"}`))
	}))
	defer ds2Server.Close()

	// ds1 owns the model "gpt-4o" in output_model_ids
	addDownstream(t, s, "model-ds", "ModelDS", ds1Server.URL, "key-1")
	addOutputModelIDs(t, s, "model-ds", "gpt-4o")

	// ds2 is the rule's match_downstream
	addDownstream(t, s, "rule-ds", "RuleDS", ds2Server.URL, "key-2")

	// Rule references rule-ds in match_downstreams, but model resolves to model-ds
	// Rules no longer override the downstream - they only contribute pipelines
	addRule(t, s, "r1", "NoOverride", "/v1/chat/completions", "", "rule-ds", "[]", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}

	// Model-resolved downstream (ds1) should be used, NOT the rule's downstream
	if !ds1Hit {
		t.Fatal("model-ds (ds1) should have been hit (output_model_ids resolution)")
	}
	if ds2Hit {
		t.Fatal("rule-ds (ds2) should NOT have been hit - rules no longer override downstreams")
	}
	if string(respBody) != `{"from":"ds1"}` {
		t.Fatalf("expected response from ds1, got: %s", string(respBody))
	}
}

// TestEngine_HandleProxy_AutoTranslate_OpenAI2Anthropic verifies that when an
// OpenAI-format request hits an Anthropic downstream, the engine auto-inserts
// the openai2anthropic translation plugin.
func TestEngine_HandleProxy_AutoTranslate_OpenAI2Anthropic(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// Anthropic downstream (api_formats: ["anthropic"])
	addDownstream(t, s, "anth-ds", "AnthDS", dsServer.URL, "key-1", "anthropic")
	addOutputModelIDs(t, s, "anth-ds", "claude-sonnet")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send OpenAI-format request to Anthropic downstream
	body := `{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "openai2anthropic" {
		t.Fatalf("expected X-Auto-Translated: openai2anthropic, got %q", translatedHeader)
	}
}

// TestEngine_HandleProxy_AutoTranslate_SameFormat verifies that when the input
// format is contained in the downstream's api_formats, no translation is applied.
func TestEngine_HandleProxy_AutoTranslate_SameFormat(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// OpenAI downstream (api_formats: ["openai"])
	addDownstream(t, s, "oa-ds", "OADS", dsServer.URL, "key-1", "openai")
	addOutputModelIDs(t, s, "oa-ds", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send OpenAI-format request to OpenAI downstream (same format)
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "" {
		t.Fatalf("expected no auto-translation for same format, got X-Auto-Translated: %q", translatedHeader)
	}
}

// TestEngine_HandleProxy_AutoTranslate_NoTag verifies that a downstream without
// api_formats does not trigger auto-translation.
func TestEngine_HandleProxy_AutoTranslate_NoTag(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// Downstream with no api_formats tag (empty array)
	addDownstream(t, s, "plain-ds", "PlainDS", dsServer.URL, "key-1")
	addOutputModelIDs(t, s, "plain-ds", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send OpenAI-format request to downstream with no format tag
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "" {
		t.Fatalf("expected no auto-translation when downstream has no format tag, got X-Auto-Translated: %q", translatedHeader)
	}
}

// TestEngine_HandleProxy_AutoTranslate_Anthropic2OpenAI verifies that when an
// Anthropic-format request hits an OpenAI downstream, the engine auto-inserts
// the anthropic2openai translation plugin.
func TestEngine_HandleProxy_AutoTranslate_Anthropic2OpenAI(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// OpenAI downstream (api_formats: ["openai"])
	addDownstream(t, s, "oa-ds", "OADS", dsServer.URL, "key-1", "openai")
	addOutputModelIDs(t, s, "oa-ds", "claude-sonnet")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send Anthropic-format request to OpenAI downstream
	body := `{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "anthropic2openai" {
		t.Fatalf("expected X-Auto-Translated: anthropic2openai, got %q", translatedHeader)
	}
}

func TestEngine_HandleProxy_AutoTranslate_DoesNotDuplicateExistingTranslator(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "oa-ds", "OADS", dsServer.URL, "key-1", "openai")
	addOutputModelIDs(t, s, "oa-ds", "claude-sonnet")
	addRule(t, s, "manual-a2o", "Manual A2O", "/v1/messages", "", "oa-ds",
		`[{"plugin_id":"anthropic2openai"}]`, true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if translatedHeader != "anthropic2openai" {
		t.Fatalf("expected one Anthropic2OpenAI transform, got header %q", translatedHeader)
	}
}

// TestEngine_HandleProxy_AutoTranslate_Responses2OpenAI verifies that a
// Responses API request hitting an OpenAI downstream auto-inserts responses2openai.
func TestEngine_HandleProxy_AutoTranslate_Responses2OpenAI(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// OpenAI downstream (api_formats: ["openai"])
	addDownstream(t, s, "oa-ds", "OADS", dsServer.URL, "key-1", "openai")
	addOutputModelIDs(t, s, "oa-ds", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send Responses API request to OpenAI downstream
	body := `{"model":"gpt-4o","input":[{"role":"user","content":"hi"}],"stream":false}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "responses2openai" {
		t.Fatalf("expected X-Auto-Translated: responses2openai, got %q", translatedHeader)
	}
}

// TestEngine_HandleProxy_AutoTranslate_Responses2Anthropic verifies that a
// Responses API request hitting an Anthropic downstream auto-inserts responses2anthropic.
func TestEngine_HandleProxy_AutoTranslate_Responses2Anthropic(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// Anthropic downstream (api_formats: ["anthropic"])
	addDownstream(t, s, "anth-ds", "AnthDS", dsServer.URL, "key-1", "anthropic")
	addOutputModelIDs(t, s, "anth-ds", "claude-sonnet")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send Responses API request to Anthropic downstream
	body := `{"model":"claude-sonnet","input":[{"role":"user","content":"hi"}],"stream":false}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "responses2anthropic" {
		t.Fatalf("expected X-Auto-Translated: responses2anthropic, got %q", translatedHeader)
	}
}

// TestEngine_HandleProxy_AutoTranslate_Responses_SameFormat verifies that a
// Responses API request hitting a Responses-capable downstream does NOT trigger translation.
func TestEngine_HandleProxy_AutoTranslate_Responses_SameFormat(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// Responses-capable downstream (api_formats: ["openai_responses"])
	addDownstream(t, s, "resp-ds", "RespDS", dsServer.URL, "key-1", "openai_responses")
	addOutputModelIDs(t, s, "resp-ds", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","input":[{"role":"user","content":"hi"}],"stream":false}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "" {
		t.Fatalf("expected no auto-translation for same format, got X-Auto-Translated: %q", translatedHeader)
	}
}

// ----- OpenAI2Responses auto-translation tests -----

func TestEngine_HandleProxy_AutoTranslate_OpenAI2Responses(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// Responses-capable downstream (api_formats: ["openai_responses"])
	addDownstream(t, s, "resp-ds", "RespDS", dsServer.URL, "key-1", "openai_responses")
	addOutputModelIDs(t, s, "resp-ds", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send OpenAI-format request to Responses-capable downstream
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "openai2responses" {
		t.Fatalf("expected X-Auto-Translated: openai2responses, got %q", translatedHeader)
	}
}

func TestEngine_HandleProxy_AutoTranslate_Anthropic2Responses(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// Responses-capable downstream (api_formats: ["openai_responses"])
	addDownstream(t, s, "resp-ds", "RespDS", dsServer.URL, "key-1", "openai_responses")
	addOutputModelIDs(t, s, "resp-ds", "claude-sonnet-4-20250514")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send Anthropic-format request to Responses-capable downstream
	body := `{"model":"claude-sonnet-4-20250514","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "anthropic2responses" {
		t.Fatalf("expected X-Auto-Translated: anthropic2responses, got %q", translatedHeader)
	}
}

// TestEngine_HandleProxy_AutoTranslate_OpenAI2Anthropic_WhenResponsesNotAvailable verifies
// that OpenAI requests fall back to openai2anthropic when the downstream does not support responses API.
func TestEngine_HandleProxy_AutoTranslate_OpenAI2Anthropic_WhenResponsesNotAvailable(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	// Anthropic-only downstream (api_formats: ["anthropic"])
	addDownstream(t, s, "anth-ds", "AnthDS", dsServer.URL, "key-1", "anthropic")
	addOutputModelIDs(t, s, "anth-ds", "claude-sonnet")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Send OpenAI-format request to Anthropic downstream (no responses API)
	body := `{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "openai2anthropic" {
		t.Fatalf("expected X-Auto-Translated: openai2anthropic, got %q", translatedHeader)
	}
}

// TestEngine_ForwardRequest_AcceptsIdentityEncoding verifies that the gateway
// asks the downstream for an uncompressed response. Without this, downstreams
// that default to Brotli (Content-Encoding: br) — which Go's stdlib cannot
// decode — would deliver garbled bytes to the streaming client. Cherry Studio
// was seeing this as empty responses from MiniMax-M2.5.
func TestEngine_ForwardRequest_AcceptsIdentityEncoding(t *testing.T) {
	s := newTestStore(t)

	var seenAcceptEncoding string
	var seenAuthHeader string
	ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAcceptEncoding = r.Header.Get("Accept-Encoding")
		seenAuthHeader = r.Header.Get("x-api-key")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer ds.Close()

	addDownstream(t, s, "ds1", "ds1", ds.URL, "key-ds1", "anthropic")
	addOutputModelIDs(t, s, "ds1", "claude-haiku")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"claude-haiku","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if seenAcceptEncoding != "identity" {
		t.Fatalf("expected Accept-Encoding: identity on forwarded request, got %q", seenAcceptEncoding)
	}
	if seenAuthHeader != "key-ds1" {
		t.Fatalf("expected x-api-key from downstream, got %q", seenAuthHeader)
	}
}

// TestEngine_NonStreaming_StripsContentEncodingFromClientResponse verifies that
// even if a downstream ignores Accept-Encoding: identity and replies with a
// compressed body, the gateway strips Content-Encoding from the client-facing
// response (we never decode compressed bytes — the body wouldn't match the
// advertised encoding). This prevents the client from trying to decode
// already-decoded bytes.
func TestEngine_NonStreaming_StripsContentEncodingFromClientResponse(t *testing.T) {
	s := newTestStore(t)

	ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer ds.Close()

	addDownstream(t, s, "ds1", "ds1", ds.URL, "sk-openai", "openai")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("expected Content-Encoding stripped from client response, got %q", got)
	}
}

// ---------------- Gemini tests ----------------

// TestEngine_HandleProxy_AutoTranslate_OpenAI2Gemini verifies that an OpenAI
// Chat Completion request to a Gemini downstream is auto-translated and the
// Gemini-specific x-goog-api-key header is injected.
func TestEngine_HandleProxy_AutoTranslate_OpenAI2Gemini(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader, googKey string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		googKey = r.Header.Get("x-goog-api-key")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "gem-ds", "GeminiDS", dsServer.URL, "gem-key", "gemini")
	addOutputModelIDs(t, s, "gem-ds", "gemini-2.5-pro")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "openai2gemini" {
		t.Fatalf("expected X-Auto-Translated: openai2gemini, got %q", translatedHeader)
	}
	if googKey != "gem-key" {
		t.Fatalf("expected x-goog-api-key gem-key, got %q", googKey)
	}
	// Note: the mock transformer doesn't rewrite the URL path; the real
	// OpenAI2Gemini plugin does, and is covered by plugins/gemini_test.go.
}

// TestEngine_HandleProxy_AutoTranslate_Anthropic2Gemini verifies the Anthropic→Gemini auto-translation.
func TestEngine_HandleProxy_AutoTranslate_Anthropic2Gemini(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader, googKey string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		googKey = r.Header.Get("x-goog-api-key")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "gem-ds", "GeminiDS", dsServer.URL, "gem-key", "gemini")
	addOutputModelIDs(t, s, "gem-ds", "gemini-2.5-pro")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gemini-2.5-pro","max_tokens":256,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if translatedHeader != "anthropic2gemini" {
		t.Fatalf("expected X-Auto-Translated: anthropic2gemini, got %q", translatedHeader)
	}
	if googKey != "gem-key" {
		t.Fatalf("expected x-goog-api-key gem-key, got %q", googKey)
	}
}

// TestEngine_HandleProxy_GeminiInput_AutoTranslate_Gemini2OpenAI verifies that
// a Gemini-format request (model in URL path, no body model) routed to an
// OpenAI downstream is auto-translated via gemini2openai.
func TestEngine_HandleProxy_GeminiInput_AutoTranslate_Gemini2OpenAI(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader, authHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		authHeader = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "oa-ds", "OpenAIDS", dsServer.URL, "sk-oai", "openai")
	addOutputModelIDs(t, s, "oa-ds", "gemini-2.5-pro")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Gemini request body has no "model" field — the model is in the URL path.
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d (body: %s)", resp.StatusCode, w.Body.String())
	}
	if translatedHeader != "gemini2openai" {
		t.Fatalf("expected X-Auto-Translated: gemini2openai, got %q", translatedHeader)
	}
	if !strings.HasPrefix(authHeader, "Bearer ") {
		t.Fatalf("expected Bearer auth, got %q", authHeader)
	}
	// Note: the mock transformer doesn't rewrite the URL path; the real
	// Gemini2OpenAI plugin does, and is covered by plugins/gemini_test.go.
}

// TestEngine_HandleProxy_GeminiInput_AutoTranslate_Gemini2Responses verifies
// that a Gemini-format request routed to a downstream with api_formats
// [openai_responses] is auto-translated via gemini2responses. This is the
// regression test for the case where Cherry Studio uses provider type
// "Gemini" against a Responses-API downstream.
func TestEngine_HandleProxy_GeminiInput_AutoTranslate_Gemini2Responses(t *testing.T) {
	s := newTestStore(t)

	var translatedHeader, authHeader string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translatedHeader = r.Header.Get("X-Auto-Translated")
		authHeader = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer dsServer.Close()

	addDownstream(t, s, "resp-ds", "ResponsesDS", dsServer.URL, "sk-resp", "openai_responses")
	addOutputModelIDs(t, s, "resp-ds", "gpt-5")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-5:generateContent", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d (body: %s)", resp.StatusCode, w.Body.String())
	}
	if translatedHeader != "gemini2responses" {
		t.Fatalf("expected X-Auto-Translated: gemini2responses, got %q", translatedHeader)
	}
	if !strings.HasPrefix(authHeader, "Bearer ") {
		t.Fatalf("expected Bearer auth, got %q", authHeader)
	}
}

// TestEngine_IsLLMPath_Gemini verifies that Gemini paths are recognized as
// LLM paths so the proxy does not 404 them.
func TestEngine_IsLLMPath_Gemini(t *testing.T) {
	paths := []string{
		"/v1beta/models",
		"/v1beta/models/gemini-2.5-pro",
		"/v1beta/models/gemini-2.5-pro:generateContent",
		"/v1beta/models/gemini-2.5-pro:streamGenerateContent",
		"/v1beta/models/gemini-2.5-pro:countTokens",
	}
	for _, p := range paths {
		if !isLLMPath(p) {
			t.Errorf("isLLMPath(%q) = false, want true", p)
		}
	}
}

// TestEngine_DetectInputFormat_Gemini verifies detectInputFormat returns
// "gemini" for Gemini action paths.
func TestEngine_DetectInputFormat_Gemini(t *testing.T) {
	if got := detectInputFormat("/v1beta/models"); got != "" {
		t.Errorf("detectInputFormat(/v1beta/models) = %q, want \"\"", got)
	}
	if got := detectInputFormat("/v1beta/models/gemini-2.5-pro:generateContent"); got != "gemini" {
		t.Errorf("detectInputFormat(...:generateContent) = %q, want \"gemini\"", got)
	}
	if got := detectInputFormat("/v1beta/models/gemini-2.5-pro:streamGenerateContent"); got != "gemini" {
		t.Errorf("detectInputFormat(...:streamGenerateContent) = %q, want \"gemini\"", got)
	}
	// Sanity: existing formats still detected.
	if got := detectInputFormat("/v1/chat/completions"); got != "openai" {
		t.Errorf("detectInputFormat(/v1/chat/completions) = %q, want \"openai\"", got)
	}
}

// TestEngine_GeminiModelFromPath verifies the URL-path model extractor.
func TestEngine_GeminiModelFromPath(t *testing.T) {
	tests := []struct {
		path, want string
	}{
		{"/v1beta/models/gemini-2.5-pro", "gemini-2.5-pro"},
		{"/v1beta/models/gemini-2.5-pro:generateContent", "gemini-2.5-pro"},
		{"/v1beta/models/gemini-2.5-pro:streamGenerateContent", "gemini-2.5-pro"},
		// Model names with colons must be preserved.
		{"/v1beta/models/qwen3.5:9b-mtp:instruct", "qwen3.5:9b-mtp:instruct"},
		{"/v1beta/models/qwen3.5:9b-mtp:instruct:streamGenerateContent", "qwen3.5:9b-mtp:instruct"},
		{"/v1beta/models/qwen3.5:9b-mtp:instruct:generateContent", "qwen3.5:9b-mtp:instruct"},
		// Trailing slashes get trimmed before action detection.
		{"/v1beta/models/qwen3.5:9b-mtp:instruct:streamGenerateContent/", "qwen3.5:9b-mtp:instruct"},
		{"/v1beta/models", ""},
		{"/v1/chat/completions", ""},
	}
	for _, tt := range tests {
		if got := geminiModelFromPath(tt.path); got != tt.want {
			t.Errorf("geminiModelFromPath(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

// TestEngine_HandleProxy_GeminiModelsListing verifies that GET /v1beta/models
// returns a Gemini-format model list aggregated from all downstreams and
// aliases, regardless of the downstream's configured api_formats (since the
// engine auto-translates Gemini->OpenAI/Anthropic). This is the endpoint
// Cherry Studio hits when configured with provider type "Gemini".
func TestEngine_HandleProxy_GeminiModelsListing(t *testing.T) {
	s := newTestStore(t)
	addDownstream(t, s, "ds-anthropic", "AnthropicDS", "http://example.invalid", "key-anthropic", "anthropic")
	addOutputModelIDs(t, s, "ds-anthropic", "claude-haiku-4-5")
	addDownstream(t, s, "ds-openai", "OpenAIDS", "http://example.invalid", "key-openai", "openai")
	addOutputModelIDs(t, s, "ds-openai", "gpt-4o", "gpt-4o-mini")
	// alias "claude-sonnet" -> ds-openai/gpt-4o
	addAlias(t, s, "claude-sonnet", "ds-openai", "gpt-4o", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	req := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("expected JSON content type, got %q", ct)
	}

	var payload struct {
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			Description                string   `json:"description"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	wantNames := map[string]bool{
		"models/claude-haiku-4-5": false,
		"models/gpt-4o":           false,
		"models/gpt-4o-mini":      false,
		"models/claude-sonnet":    false,
	}
	for _, m := range payload.Models {
		if _, ok := wantNames[m.Name]; ok {
			wantNames[m.Name] = true
		}
		if !strings.HasPrefix(m.Name, "models/") {
			t.Errorf("model name %q missing 'models/' prefix", m.Name)
		}
		if m.DisplayName == "" {
			t.Errorf("model %q missing displayName", m.Name)
		}
		if len(m.SupportedGenerationMethods) == 0 {
			t.Errorf("model %q missing supportedGenerationMethods", m.Name)
		}
	}
	for name, seen := range wantNames {
		if !seen {
			t.Errorf("expected model %q in listing, got %d models total", name, len(payload.Models))
		}
	}
}

// TestEngine_HandleProxy_GeminiModelsListing_PageSize verifies the pageSize
// query parameter caps the response.
func TestEngine_HandleProxy_GeminiModelsListing_PageSize(t *testing.T) {
	s := newTestStore(t)
	addDownstream(t, s, "ds-openai", "OpenAIDS", "http://example.invalid", "key", "openai")
	addOutputModelIDs(t, s, "ds-openai", "m1", "m2", "m3", "m4", "m5")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	req := httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=2", nil)
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	var payload struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.NewDecoder(w.Result().Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Models) != 2 {
		t.Errorf("expected 2 models with pageSize=2, got %d", len(payload.Models))
	}
}

// TestEngine_HandleProxy_OpenAIModelListing_HasNoNameField is a regression test
// for the OpenAI-compatible model listing advertising a `name` per entry. That
// field is not part of OpenAI's schema; OpenAI-compatible clients that also
// speak OpenRouter read `name` as a display name, so our provider name rendered
// once per model in their pickers. Provider attribution stays in `meta`.
func TestEngine_HandleProxy_OpenAIModelListing_HasNoNameField(t *testing.T) {
	s := newTestStore(t)
	addDownstream(t, s, "ds-openai", "OpenAI Provider", "http://example.invalid", "key", "openai")
	addOutputModelIDs(t, s, "ds-openai", "gpt-4o")

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	w := httptest.NewRecorder()
	eng.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(w.Result().Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Data) != 1 {
		t.Fatalf("expected 1 model, got %d", len(payload.Data))
	}
	entry := payload.Data[0]
	if _, ok := entry["name"]; ok {
		t.Errorf("OpenAI listing must not carry a per-model `name`: %v", entry)
	}
	if _, ok := entry["description"]; ok {
		t.Errorf("OpenAI listing must not carry a per-model `description`: %v", entry)
	}
	meta, _ := entry["meta"].(map[string]any)
	if meta == nil {
		t.Fatalf("expected meta attribution, got %v", entry)
	}
	if meta["provider"] != "OpenAI Provider" {
		t.Errorf("meta.provider = %v, want the provider name in meta", meta["provider"])
	}
	if meta["source"] != "downstream" {
		t.Errorf("meta.source = %v, want downstream", meta["source"])
	}
}

// TestEngine_HandleProxy_AnthropicModelListing covers the Anthropic Messages
// API model listing. Anthropic clients hit the same /v1/models URL as OpenAI
// clients, so the shape is chosen from the mandatory `anthropic-version`
// header. Before this, Anthropic-configured clients (e.g. Chatbox's
// "Claude API Compatible" provider) received the OpenAI shape, filtered on
// `data[].type == "model"`, and saw an empty list.
func TestEngine_HandleProxy_AnthropicModelListing(t *testing.T) {
	s := newTestStore(t)
	addDownstream(t, s, "ds-a", "Provider A", "http://example.invalid", "key", "openai")
	addOutputModelIDs(t, s, "ds-a", "gpt-4o", "claude-haiku-4-5")
	addDownstream(t, s, "ds-off", "Disabled", "http://example.invalid", "key", "openai")
	addOutputModelIDs(t, s, "ds-off", "hidden-model")
	off, err := s.GetDownstream("ds-off")
	if err != nil {
		t.Fatal(err)
	}
	off.IsEnabled = false
	if err := s.UpdateDownstream(off); err != nil {
		t.Fatal(err)
	}
	addAlias(t, s, "my-alias", "ds-a", "gpt-4o", true)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	newReq := func(query string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/v1/models"+query, nil)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("x-api-key", "client-key")
		return req
	}

	type anthropicEntry struct {
		Type        string `json:"type"`
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		CreatedAt   string `json:"created_at"`
	}
	type anthropicPage struct {
		Data    []anthropicEntry `json:"data"`
		HasMore bool             `json:"has_more"`
		FirstID *string          `json:"first_id"`
		LastID  *string          `json:"last_id"`
	}

	w := httptest.NewRecorder()
	eng.HandleProxy(w, newReq("?limit=990"))
	var page anthropicPage
	if err := json.NewDecoder(w.Result().Body).Decode(&page); err != nil {
		t.Fatalf("decode: %v", err)
	}

	ids := make(map[string]bool)
	for _, m := range page.Data {
		if m.Type != "model" {
			t.Errorf("entry %q type = %q, want model", m.ID, m.Type)
		}
		if m.DisplayName == "" {
			t.Errorf("entry %q missing display_name", m.ID)
		}
		if _, err := time.Parse(time.RFC3339, m.CreatedAt); err != nil {
			t.Errorf("entry %q created_at %q is not RFC 3339: %v", m.ID, m.CreatedAt, err)
		}
		ids[m.ID] = true
		// Anthropic clients show display_name, so it must not be a provider name
		// repeated once per model.
		if m.DisplayName == "Provider A" {
			t.Errorf("entry %q display_name is the provider name", m.ID)
		}
	}
	for _, want := range []string{"gpt-4o", "claude-haiku-4-5", "my-alias"} {
		if !ids[want] {
			t.Errorf("Anthropic listing missing %q", want)
		}
	}
	if ids["hidden-model"] {
		t.Error("Anthropic listing exposed a disabled provider's model")
	}
	if page.HasMore {
		t.Error("has_more should be false when everything fits in one page")
	}
	if page.FirstID == nil || page.LastID == nil {
		t.Fatal("first_id/last_id should be set for a non-empty page")
	}
	if *page.FirstID != page.Data[0].ID || *page.LastID != page.Data[len(page.Data)-1].ID {
		t.Errorf("cursor mismatch: first_id=%q last_id=%q", *page.FirstID, *page.LastID)
	}

	// Pagination: page 1 of 2 entries, then follow the after_id cursor.
	w = httptest.NewRecorder()
	eng.HandleProxy(w, newReq("?limit=2"))
	var first anthropicPage
	if err := json.NewDecoder(w.Result().Body).Decode(&first); err != nil {
		t.Fatalf("decode page 1: %v", err)
	}
	if len(first.Data) != 2 || !first.HasMore {
		t.Fatalf("page 1 = %d entries, has_more=%v; want 2 and true", len(first.Data), first.HasMore)
	}
	w = httptest.NewRecorder()
	eng.HandleProxy(w, newReq("?limit=2&after_id="+first.Data[len(first.Data)-1].ID))
	var second anthropicPage
	if err := json.NewDecoder(w.Result().Body).Decode(&second); err != nil {
		t.Fatalf("decode page 2: %v", err)
	}
	all := make(map[string]bool)
	for _, m := range first.Data {
		all[m.ID] = true
	}
	for _, m := range second.Data {
		if all[m.ID] {
			t.Errorf("model %q served on both pages", m.ID)
		}
		all[m.ID] = true
	}
	if len(all) != len(ids) {
		t.Errorf("paginated walk saw %d models, want %d", len(all), len(ids))
	}
}

// TestEngine_HandleProxy_AnthropicModelListing_StaleCursor verifies a cursor
// for a model that no longer exists resumes at the next ID instead of
// replaying the first page. Providers' model lists change between pages.
func TestEngine_HandleProxy_AnthropicModelListing_StaleCursor(t *testing.T) {
	s := newTestStore(t)
	addDownstream(t, s, "ds", "Prov", "http://example.invalid", "key", "openai")
	addOutputModelIDs(t, s, "ds", "aaa", "ccc")
	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	get := func(cursor string) []string {
		req := httptest.NewRequest(http.MethodGet, "/v1/models?after_id="+cursor, nil)
		req.Header.Set("anthropic-version", "2023-06-01")
		w := httptest.NewRecorder()
		eng.HandleProxy(w, req)
		var page struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(w.Result().Body).Decode(&page); err != nil {
			t.Fatalf("decode: %v", err)
		}
		ids := make([]string, 0, len(page.Data))
		for _, m := range page.Data {
			ids = append(ids, m.ID)
		}
		return ids
	}

	// "bbb" was deleted between pages; resume after it, i.e. at "ccc".
	if got := get("bbb"); len(got) != 1 || got[0] != "ccc" {
		t.Errorf("stale cursor bbb resumed at %v, want [ccc]", got)
	}
	// A cursor sorting past everything yields an empty final page.
	if got := get("zzz"); len(got) != 0 {
		t.Errorf("cursor past the end returned %v, want empty", got)
	}
}

// TestEngine_HandleProxy_ModelListingShapeByClientHeader pins the rule that the
// listing shape follows the Anthropic marker header, not the URL path, and that
// OpenAI callers keep the OpenAI shape.
func TestEngine_HandleProxy_ModelListingShapeByClientHeader(t *testing.T) {
	s := newTestStore(t)
	addDownstream(t, s, "ds", "Prov", "http://example.invalid", "key", "openai")
	addOutputModelIDs(t, s, "ds", "gpt-4o")
	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	for _, path := range []string{"/v1/models", "/models"} {
		w := httptest.NewRecorder()
		eng.HandleProxy(w, httptest.NewRequest(http.MethodGet, path, nil))
		var openAI struct {
			Object string           `json:"object"`
			Data   []map[string]any `json:"data"`
		}
		if err := json.NewDecoder(w.Result().Body).Decode(&openAI); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		if openAI.Object != "list" || len(openAI.Data) != 1 {
			t.Errorf("%s without anthropic-version should be OpenAI shape, got %+v", path, openAI)
		}
		if _, isAnthropic := openAI.Data[0]["display_name"]; isAnthropic {
			t.Errorf("%s without anthropic-version leaked Anthropic fields", path)
		}

		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("anthropic-version", "2023-06-01")
		w = httptest.NewRecorder()
		eng.HandleProxy(w, req)
		var anthropic struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.NewDecoder(w.Result().Body).Decode(&anthropic); err != nil {
			t.Fatalf("%s anthropic decode: %v", path, err)
		}
		if _, ok := anthropic.Data[0]["display_name"]; !ok {
			t.Errorf("%s with anthropic-version should be Anthropic shape, got %+v", path, anthropic.Data[0])
		}
	}
}

func TestEngine_HandleProxy_ModelListingsDedupCharacterization(t *testing.T) {
	s := newTestStore(t)
	addDownstream(t, s, "a-enabled", "EnabledA", "http://example.invalid", "key", "openai")
	addOutputModelIDs(t, s, "a-enabled", "shared", "models/prefixed", "output-only")
	addDownstream(t, s, "b-enabled", "EnabledB", "http://example.invalid", "key", "gemini")
	addOutputModelIDs(t, s, "b-enabled", "shared", "models/prefixed")
	if err := s.CreateDownstream(&store.Downstream{ID: "disabled", Name: "Disabled", BaseURL: "http://example.invalid", Auth: &config.DownstreamAuthCfg{Type: "api_key", APIKey: "key"}, ApiFormats: []string{"openai"}, OutputModelIDs: []string{"hidden-downstream", "hidden-shared"}, IsEnabled: false}); err != nil {
		t.Fatalf("create disabled downstream: %v", err)
	}
	disabled, err := s.GetDownstream("disabled")
	if err != nil {
		t.Fatal(err)
	}
	disabled.IsEnabled = false
	if err := s.UpdateDownstream(disabled); err != nil {
		t.Fatal(err)
	}
	addAlias(t, s, "alias-input", "a-enabled", "alias-output", false)
	if err := s.CreateAlias(&store.Alias{ID: "regex-option", InputModelID: "^catalog-.*$", DownstreamID: "a-enabled", OutputModelID: "catalog-model", IsRegex: true, AnnouncedNames: []string{"catalog-announced", "catalog-model"}}); err != nil {
		t.Fatalf("create regex alias: %v", err)
	}
	addAlias(t, s, "hidden-alias", "disabled", "hidden-output", false)

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})
	openAIReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	openAIRec := httptest.NewRecorder()
	eng.HandleProxy(openAIRec, openAIReq)
	var openAI struct {
		Data []struct {
			ID      string         `json:"id"`
			OwnedBy string         `json:"owned_by"`
			Meta    map[string]any `json:"meta"`
		} `json:"data"`
	}
	if err := json.NewDecoder(openAIRec.Result().Body).Decode(&openAI); err != nil {
		t.Fatalf("decode OpenAI listing: %v", err)
	}
	openAIByID := make(map[string]struct {
		OwnedBy string
		Source  any
	})
	for _, m := range openAI.Data {
		openAIByID[m.ID] = struct {
			OwnedBy string
			Source  any
		}{m.OwnedBy, m.Meta["source"]}
	}
	for _, id := range []string{"shared", "models/prefixed", "output-only", "alias-input", "alias-output", "catalog-announced", "catalog-model"} {
		if _, ok := openAIByID[id]; !ok {
			t.Errorf("OpenAI listing missing %q", id)
		}
	}
	for _, id := range []string{"hidden-downstream", "hidden-shared", "hidden-alias", "hidden-output", "^catalog-.*$"} {
		if _, ok := openAIByID[id]; ok {
			t.Errorf("OpenAI listing unexpectedly contains %q", id)
		}
	}
	if got := openAIByID["shared"].OwnedBy; got != "a-enabled" {
		t.Errorf("OpenAI shared attribution = %q, want first downstream a-enabled", got)
	}
	if got := openAIByID["shared"].Source; got != "downstream" {
		t.Errorf("OpenAI shared source = %v, want downstream", got)
	}
	if got := openAIByID["catalog-model"].Source; got != "alias" {
		t.Errorf("OpenAI announced/output collision source = %v, want alias", got)
	}

	geminiReq := httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=100", nil)
	geminiRec := httptest.NewRecorder()
	eng.HandleProxy(geminiRec, geminiReq)
	var gemini struct {
		Models []struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
			Description string `json:"description"`
		} `json:"models"`
	}
	if err := json.NewDecoder(geminiRec.Result().Body).Decode(&gemini); err != nil {
		t.Fatalf("decode Gemini listing: %v", err)
	}
	geminiByName := make(map[string]struct{ DisplayName, Description string })
	for _, m := range gemini.Models {
		geminiByName[m.Name] = struct{ DisplayName, Description string }{m.DisplayName, m.Description}
	}
	for _, id := range []string{"shared", "models/prefixed", "output-only", "alias-input", "catalog-announced", "catalog-model"} {
		name := id
		if !strings.HasPrefix(name, "models/") {
			name = "models/" + name
		}
		if _, ok := geminiByName[name]; !ok {
			t.Errorf("Gemini listing missing %q", name)
		}
	}
	for _, id := range []string{"hidden-downstream", "hidden-shared", "hidden-alias", "hidden-output", "alias-output", "^catalog-.*$"} {
		if _, ok := geminiByName["models/"+id]; ok {
			t.Errorf("Gemini listing unexpectedly contains %q", id)
		}
	}
	if got := geminiByName["models/shared"].Description; got != "via EnabledA" {
		t.Errorf("Gemini shared attribution = %q, want first downstream", got)
	}
	if got := geminiByName["models/prefixed"].DisplayName; got != "models/prefixed" {
		t.Errorf("prefixed Gemini displayName = %q", got)
	}
	if got := geminiByName["models/catalog-model"].Description; got != "via EnabledA (alias for catalog-model)" {
		t.Errorf("Gemini announced/output collision attribution = %q", got)
	}
}

// TestEngine_HandleProxy_FormatURL_SelectsByDownstreamFormat verifies that
// when a downstream has per-format URL overrides, the engine routes the
// request to the URL matching the format the downstream will receive
// (no auto-translation path) and falls back to BaseURL when no override
// is set for that format.
func TestEngine_HandleProxy_FormatURL_SelectsByDownstreamFormat(t *testing.T) {
	s := newTestStore(t)

	var openaiHit, anthropicHit bool
	openaiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openaiHit = true
		w.WriteHeader(200)
		w.Write([]byte(`{"id":"chatcmpl-openai"}`))
	}))
	defer openaiServer.Close()

	anthropicServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicHit = true
		w.WriteHeader(200)
		w.Write([]byte(`{"id":"msg-anthropic"}`))
	}))
	defer anthropicServer.Close()

	// DeepSeek-style: base URL serves OpenAI, format_urls overrides for Anthropic.
	// The downstream declares both formats so no auto-translation runs.
	if err := s.CreateDownstream(&store.Downstream{
		ID:         "deepseek",
		Name:       "DeepSeek",
		BaseURL:    openaiServer.URL,
		Auth:       &config.DownstreamAuthCfg{Type: "api_key", APIKey: "sk-test"},
		ApiFormats: []string{"openai", "anthropic"},
		FormatURLs: map[string]string{
			"anthropic": anthropicServer.URL,
		},
		OutputModelIDs: []string{"deepseek-chat"},
	}); err != nil {
		t.Fatalf("create downstream: %v", err)
	}

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// --- Test 1: OpenAI-format request → base URL ---
	openaiHit = false
	anthropicHit = false
	body := `{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)
	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("openai request: expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if !openaiHit {
		t.Fatal("OpenAI-format request should hit openaiServer (BaseURL)")
	}
	if anthropicHit {
		t.Fatal("OpenAI-format request should NOT hit anthropicServer")
	}

	// --- Test 2: Anthropic-format request → format_urls.anthropic ---
	openaiHit = false
	anthropicHit = false
	body = `{"model":"deepseek-chat","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w = httptest.NewRecorder()
	eng.HandleProxy(w, req)
	resp = w.Result()
	respBody, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anthropic request: expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if !anthropicHit {
		t.Fatal("Anthropic-format request should hit anthropicServer (format_urls.anthropic)")
	}
	if openaiHit {
		t.Fatal("Anthropic-format request should NOT hit openaiServer")
	}
}

// TestEngine_HandleProxy_FormatURL_FallsBackToBaseURL ensures that formats
// without a per-format override still use the downstream's BaseURL.
func TestEngine_HandleProxy_FormatURL_FallsBackToBaseURL(t *testing.T) {
	s := newTestStore(t)

	var openaiHit, anthropicHit bool
	openaiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openaiHit = true
		w.WriteHeader(200)
		w.Write([]byte(`{"id":"openai-only"}`))
	}))
	defer openaiServer.Close()

	anthropicServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicHit = true
		w.WriteHeader(200)
		w.Write([]byte(`{"id":"anthropic-only"}`))
	}))
	defer anthropicServer.Close()

	// BaseURL serves OpenAI; no FormatURLs set → both formats route to openaiServer.
	if err := s.CreateDownstream(&store.Downstream{
		ID:             "openai-only",
		Name:           "OpenAI",
		BaseURL:        openaiServer.URL,
		Auth:           &config.DownstreamAuthCfg{Type: "api_key", APIKey: "sk-test"},
		ApiFormats:     []string{"openai", "anthropic"},
		OutputModelIDs: []string{"oai-chat"},
	}); err != nil {
		t.Fatalf("create downstream: %v", err)
	}

	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})

	// Anthropic request to a downstream that supports both formats and has
	// no per-format override → falls back to BaseURL (openaiServer).
	openaiHit = false
	anthropicHit = false
	body := `{"model":"oai-chat","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)
	resp := w.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(respBody))
	}
	if !openaiHit {
		t.Fatal("Anthropic request to downstream without override should fall back to BaseURL")
	}
	if anthropicHit {
		t.Fatal("Anthropic request should NOT hit anthropicServer (no override for anthropic)")
	}
}
