package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"tresor/internal/config"
	"tresor/internal/oauth"
)

// fakeTokenManager implements TokenResolver with a fixed token and optional
// extra headers, so we can assert the engine injects it into the Bearer
// header of forwarded requests.
type fakeTokenManager struct {
	token   string
	extra   map[string]string
	err     error
	calls   int
	callsMu sync.Mutex
}

func (f *fakeTokenManager) ResolveValidToken(downstreamID string) (string, map[string]string, error) {
	f.callsMu.Lock()
	f.calls++
	f.callsMu.Unlock()
	return f.token, f.extra, f.err
}

// TestEngine_OAuthTokenInjectedAsBearer verifies that when a downstream is
// configured with auth_method=oauth, the engine replaces the (empty) API key
// with the resolved OAuth token and forwards it as the Bearer credential.
func TestEngine_OAuthTokenInjectedAsBearer(t *testing.T) {
	s := newTestStore(t)

	var gotAuth string
	var gotXAPIKey string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotXAPIKey = r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "", "openai") // empty API key
	if err := s.SetDownstreamAuth("ds1", &config.DownstreamAuthCfg{Type: "oauth"}); err != nil {
		t.Fatalf("set auth: %v", err)
	}
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	fm := &fakeTokenManager{token: "OAUTH-TOKEN-XYZ", extra: map[string]string{"X-Forwarded-User": "u1"}}
	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})
	eng.SetTokenManager(fm)

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d (body=%q)", w.Code, w.Body.String())
	}
	if gotAuth != "Bearer OAUTH-TOKEN-XYZ" {
		t.Errorf("expected Bearer OAUTH-TOKEN-XYZ, got %q", gotAuth)
	}
	if gotXAPIKey != "" {
		t.Errorf("expected empty x-api-key, got %q", gotXAPIKey)
	}
}

func TestEngine_GenericForwardingDoesNotAddCodexFingerprint(t *testing.T) {
	s := newTestStore(t)
	const body = `{"model":"generic-model","stream":true,"input":[]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if string(got) != body {
			t.Errorf("generic body changed: %s", got)
		}
		for _, header := range []string{"OpenAI-Beta", "session-id", "x-client-request-id", "Content-Encoding", "chatgpt-account-id"} {
			if value := r.Header.Get(header); value != "" {
				t.Errorf("generic request leaked %s=%s", header, value)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer server.Close()
	addDownstream(t, s, "generic-ds", "generic-ds", server.URL, "test-key", "openai")
	addOutputModelIDs(t, s, "generic-ds", "generic-model")
	eng := New(s)
	defer eng.Stop()
	eng.SetRegistry(&mockRegistryImpl{})
	w := httptest.NewRecorder()
	eng.HandleProxy(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestEngine_OAuthPreparationErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		manager TokenResolver
		status  int
		message string
	}{
		{"missing manager", nil, 401, "no OAuth support"},
		{"transient refresh", &fakeTokenManager{err: fmt.Errorf("refresh: %w", oauth.ErrTransientRefresh)}, 503, "please retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			addDownstream(t, s, "oauth-ds", "oauth-ds", "http://127.0.0.1:1", "", "openai")
			if err := s.SetDownstreamAuth("oauth-ds", &config.DownstreamAuthCfg{Type: "oauth"}); err != nil {
				t.Fatal(err)
			}
			addOutputModelIDs(t, s, "oauth-ds", "oauth-model")
			eng := New(s)
			defer eng.Stop()
			eng.SetRegistry(&mockRegistryImpl{})
			eng.SetTokenManager(tc.manager)
			w := httptest.NewRecorder()
			eng.HandleProxy(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"oauth-model"}`)))
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.message) {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			entries := eng.GetLogger().RecentEntries(10)
			if len(entries) != 1 || entries[0].Status != tc.status {
				t.Fatalf("logs: %+v", entries)
			}
		})
	}
}

func TestEngine_OAuthNotConnectedReturns401(t *testing.T) {
	s := newTestStore(t)

	var attempts int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(200)
		io.WriteString(w, `{}`)
	}))
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "", "openai")
	if err := s.SetDownstreamAuth("ds1", &config.DownstreamAuthCfg{Type: "oauth"}); err != nil {
		t.Fatalf("set auth: %v", err)
	}
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	fm := &fakeTokenManager{err: errors.New("provider not connected")}
	eng := New(s)
	eng.SetRegistry(&mockRegistryImpl{})
	eng.SetTokenManager(fm)

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected status 401, got %d (body=%q)", w.Code, w.Body.String())
	}
	if attempts != 0 {
		t.Errorf("downstream must NOT be called when not connected, got %d calls", attempts)
	}
	if !strings.Contains(w.Body.String(), "not connected") {
		t.Errorf("expected 'not connected' in body, got %q", w.Body.String())
	}
}

// TestEngine_APIKeyDownstreamUnaffectedByTokenManager verifies that when no
// token manager is configured (the common case), api_key auth is unchanged.
func TestEngine_APIKeyDownstreamUnaffectedByTokenManager(t *testing.T) {
	s := newTestStore(t)

	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "sk-secret", "openai")
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	eng := New(s) // no token manager set
	eng.SetRegistry(&mockRegistryImpl{})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}
	if gotAuth != "Bearer sk-secret" {
		t.Errorf("expected Bearer sk-secret, got %q", gotAuth)
	}
}

// renewingTokenManager is a fakeTokenManager that also implements the renewal
// path the engine uses after a provider rejects the current token with a 401.
type renewingTokenManager struct {
	fakeTokenManager
	renewed      string
	renewedExtra map[string]string
	renewErr     error
	renews       int
	renewsMu     sync.Mutex
}

func (f *renewingTokenManager) RenewToken(downstreamID string) (string, map[string]string, error) {
	f.renewsMu.Lock()
	f.renews++
	f.renewsMu.Unlock()
	if f.renewErr != nil {
		return "", nil, f.renewErr
	}
	return f.renewed, f.renewedExtra, nil
}

// TestEngine_OAuthIgnoresClientAuthorizationHeader locks in the account-safety
// fix: a client that sends its own placeholder Bearer key (every OpenAI SDK
// does) must not shadow the downstream's OAuth token. With proxy auth disabled
// the client header used to be copied through, so the provider received
// "Bearer <client dummy>" alongside its own CLI identity headers.
func TestEngine_OAuthIgnoresClientAuthorizationHeader(t *testing.T) {
	s := newTestStore(t)

	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "", "openai")
	if err := s.SetDownstreamAuth("ds1", &config.DownstreamAuthCfg{Type: "oauth"}); err != nil {
		t.Fatalf("set auth: %v", err)
	}
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	eng := New(s)
	defer eng.Stop()
	eng.SetRegistry(&mockRegistryImpl{})
	eng.SetTokenManager(&fakeTokenManager{token: "OAUTH-TOKEN-XYZ"})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-client-placeholder")
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (body=%q)", w.Code, w.Body.String())
	}
	if gotAuth != "Bearer OAUTH-TOKEN-XYZ" {
		t.Fatalf("expected the OAuth token upstream, got %q", gotAuth)
	}
}

// TestEngine_OAuth401RenewsAndReplaysOnce verifies the reference clients'
// recovery: a 401 on a token that has not reached its recorded expiry is
// answered by renewing once and replaying the request, not by handing the
// client a 401 while every later request keeps resending the rejected token.
func TestEngine_OAuth401RenewsAndReplaysOnce(t *testing.T) {
	s := newTestStore(t)

	var mu sync.Mutex
	var auths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		n := len(auths)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"Invalid or expired credentials"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "", "openai")
	if err := s.SetDownstreamAuth("ds1", &config.DownstreamAuthCfg{Type: "oauth"}); err != nil {
		t.Fatalf("set auth: %v", err)
	}
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	fm := &renewingTokenManager{
		fakeTokenManager: fakeTokenManager{token: "OLD-TOKEN"},
		renewed:          "NEW-TOKEN",
	}
	eng := New(s)
	defer eng.Stop()
	eng.SetRegistry(&mockRegistryImpl{})
	eng.SetTokenManager(fm)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 after renewal, got %d (body=%q)", w.Code, w.Body.String())
	}
	if fm.renews != 1 {
		t.Fatalf("expected exactly one renewal, got %d", fm.renews)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auths) != 2 || auths[0] != "Bearer OLD-TOKEN" || auths[1] != "Bearer NEW-TOKEN" {
		t.Fatalf("expected the request replayed with the renewed token, got %v", auths)
	}
}

// TestEngine_OAuth401DoesNotRenewTwice verifies the single-renewal bound: a
// token the provider rejects again after a fresh refresh is a real auth
// problem, and looping would turn one rejection into many on the account.
func TestEngine_OAuth401DoesNotRenewTwice(t *testing.T) {
	s := newTestStore(t)

	var calls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"Invalid or expired credentials"}`)
	}))
	defer ts.Close()

	addDownstream(t, s, "ds1", "ds1", ts.URL, "", "openai")
	if err := s.SetDownstreamAuth("ds1", &config.DownstreamAuthCfg{Type: "oauth"}); err != nil {
		t.Fatalf("set auth: %v", err)
	}
	addOutputModelIDs(t, s, "ds1", "gpt-4o")

	fm := &renewingTokenManager{
		fakeTokenManager: fakeTokenManager{token: "OLD-TOKEN"},
		renewed:          "STILL-REJECTED",
	}
	eng := New(s)
	defer eng.Stop()
	eng.SetRegistry(&mockRegistryImpl{})
	eng.SetTokenManager(fm)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	eng.HandleProxy(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected the provider's 401 to surface, got %d", w.Code)
	}
	if fm.renews != 1 || calls != 2 {
		t.Fatalf("expected one renewal and two attempts, got renews=%d calls=%d", fm.renews, calls)
	}
}
