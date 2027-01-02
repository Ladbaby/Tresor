package oauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"tresor/internal/config"
	"tresor/internal/proxy"
	"tresor/internal/store"
)

// newTestStoreAndManager opens a temp store and a manager wired to it.
func newTestStoreAndManager(t *testing.T) (*store.Store, *Manager) {
	t.Helper()
	s, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	m := NewManager(s, proxy.ModeNone)
	return s, m
}

func mustDownstream(t *testing.T, s *store.Store) *store.Downstream {
	t.Helper()
	ds := &store.Downstream{Name: "ChatGPT", BaseURL: "https://chatgpt.com/backend-api/codex", ApiFormats: []string{"openai"}}
	if err := s.CreateDownstream(ds); err != nil {
		t.Fatalf("create downstream: %v", err)
	}
	return ds
}

// authCodeAuth builds an oauth auth_code auth config pointing at tokenURL.
func authCodeAuth(tokenURL string) *config.DownstreamAuthCfg {
	return &config.DownstreamAuthCfg{
		Type:             "oauth",
		Flow:             FlowAuthCode,
		AuthorizationURL: "https://a.test/auth",
		TokenURL:         tokenURL,
	}
}

// bindOAuth persists an oauth auth config on the downstream so the manager
// (which reads auth from the store) can resolve the provider.
func bindOAuth(t *testing.T, s *store.Store, ds *store.Downstream, auth *config.DownstreamAuthCfg) {
	t.Helper()
	if err := s.SetDownstreamAuth(ds.ID, auth); err != nil {
		t.Fatalf("set oauth auth: %v", err)
	}
}

// TestResolveValidToken_ReturnsStoredToken verifies a valid stored token is
// returned without hitting the network.
func TestResolveValidToken_ReturnsStoredToken(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	bindOAuth(t, s, ds, authCodeAuth("https://t.test/token"))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "tok-1",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	tok, extra, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if tok != "tok-1" {
		t.Fatalf("token: %q", tok)
	}
	if len(extra) != 0 {
		t.Fatalf("unexpected extra headers: %v", extra)
	}
}

// TestResolveValidToken_NotYetExpiredIsNotRefreshed pins the pi-style lazy
// refresh behavior: with the default 0 skew, a token that is still valid
// (even expiring in the near future) must be returned as-is, without any
// refresh round-trip. Only at/after actual expiry does a refresh fire.
func TestResolveValidToken_NotYetExpiredIsNotRefreshed(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var calls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "should-not-be-used", "refresh_token": "rt", "expires_in": 3600,
		})
	}))
	defer ts.Close()

	bindOAuth(t, s, ds, authCodeAuth(ts.URL))
	// Valid token expiring in a few minutes: still well inside the lifetime.
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "current-valid-tok",
		RefreshToken: "old-rt",
		ExpiresAt:    time.Now().Add(5 * time.Minute).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	tok, _, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if tok != "current-valid-tok" {
		t.Fatalf("token = %q, want the still-valid stored token (no refresh)", tok)
	}
	if calls != 0 {
		t.Fatalf("expected 0 refresh calls for a valid token, got %d", calls)
	}
}

// TestStatus_HasToken verifies the status reports has_token for both a live
// token and a stale/needs-login token (so the UI can show Disconnect), and
// false when no token row exists.
func TestStatus_HasToken(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	bindOAuth(t, s, ds, authCodeAuth("https://t.test/token"))

	// No token yet.
	st, err := m.Status(ds.ID)
	if err != nil {
		t.Fatalf("status (no token): %v", err)
	}
	if st.HasToken {
		t.Fatalf("has_token should be false with no token, got %+v", st)
	}

	// Live token.
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "tok-1",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	st, _ = m.Status(ds.ID)
	if !st.Connected || !st.HasToken {
		t.Fatalf("live token should be connected+has_token, got %+v", st)
	}

	// Stale token that can't refresh → needs_login; still has a token row.
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "expired",
		RefreshToken: "old-rt",
		NeedsLogin:   true,
	}); err != nil {
		t.Fatal(err)
	}
	st, _ = m.Status(ds.ID)
	if !st.HasToken {
		t.Fatalf("stale token should still report has_token, got %+v", st)
	}
	if !st.NeedsLogin {
		t.Fatalf("stale token should report needs_login, got %+v", st)
	}
}

// TestResolveValidToken_NotConnected returns ErrNotConnected when no token
// row exists.
func TestResolveValidToken_NotConnected(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	bindOAuth(t, s, ds, authCodeAuth("https://t.test/token"))

	if _, _, err := m.ResolveValidToken(ds.ID); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}
}

// TestResolveValidToken_RefreshesExpiredToken exercises the refresh path: an
// expired token with a refresh_token triggers a grant_type=refresh_token call
// and the new access token is persisted and returned.
func TestResolveValidToken_RefreshesExpiredToken(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var gotForm string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		gotForm = r.PostForm.Encode()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "refreshed-tok",
			"refresh_token": "refreshed-rt",
			"expires_in":    3600,
		})
	}))
	defer ts.Close()

	bindOAuth(t, s, ds, authCodeAuth(ts.URL))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "expired",
		RefreshToken: "old-rt",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	tok, _, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if tok != "refreshed-tok" {
		t.Fatalf("token: %q", tok)
	}
	if !strings.Contains(gotForm, "grant_type=refresh_token") || !strings.Contains(gotForm, "refresh_token=old-rt") {
		t.Fatalf("refresh form: %q", gotForm)
	}
	// New token persisted
	got, _ := s.GetOAuthToken(ds.ID)
	if got.AccessToken != "refreshed-tok" || got.RefreshToken != "refreshed-rt" {
		t.Fatalf("persisted: %+v", got)
	}
	if got.NeedsLogin {
		t.Fatal("needs_login should be false after successful refresh")
	}
}

// TestResolveValidToken_RefreshFailureMarksNeedsLogin verifies a failed
// refresh sets needs_login and subsequent resolves return ErrNotConnected
// without further network calls.
func TestResolveValidToken_RefreshFailureMarksNeedsLogin(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var calls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer ts.Close()

	bindOAuth(t, s, ds, authCodeAuth(ts.URL))
	_ = s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "expired",
		RefreshToken: "old-rt",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
	})

	if _, _, err := m.ResolveValidToken(ds.ID); err == nil {
		t.Fatal("expected refresh failure error")
	}
	got, _ := s.GetOAuthToken(ds.ID)
	if !got.NeedsLogin {
		t.Fatal("needs_login not set after refresh failure")
	}
	// Second call should short-circuit with ErrNotConnected (no new HTTP call).
	before := calls
	if _, _, err := m.ResolveValidToken(ds.ID); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}
	if calls != before {
		t.Fatalf("unexpected extra token endpoint calls: %d -> %d", before, calls)
	}
}

// TestResolveValidToken_TransientFailureKeepsCredential verifies the recovery
// behavior: a transient refresh failure (here a 5xx from the token endpoint,
// which is not a definitive auth rejection) must NOT mark the downstream as
// needing login and must leave the credential intact, so the next request
// retries the refresh automatically.
func TestResolveValidToken_TransientFailureKeepsCredential(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"error":"upstream connect error"}`))
	}))
	defer ts.Close()

	bindOAuth(t, s, ds, authCodeAuth(ts.URL))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "expired",
		RefreshToken: "old-rt",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := m.ResolveValidToken(ds.ID); err == nil {
		t.Fatal("expected an error for a failing refresh")
	} else if !errors.Is(err, ErrTransientRefresh) {
		t.Fatalf("expected ErrTransientRefresh, got %v", err)
	}
	got, _ := s.GetOAuthToken(ds.ID)
	if got.NeedsLogin {
		t.Fatal("needs_login must NOT be set on a transient refresh failure")
	}
	if got.RefreshToken != "old-rt" {
		t.Fatalf("credential must be preserved, got refresh_token %q", got.RefreshToken)
	}
	// A subsequent call must not short-circuit with ErrNotConnected — it should
	// retry the refresh (the token endpoint would be hit again).
	if _, _, err := m.ResolveValidToken(ds.ID); err == nil || errors.Is(err, ErrNotConnected) {
		t.Fatalf("second call should retry (not ErrNotConnected), got %v", err)
	}
}

// TestIsDefinitiveRefreshError covers the classifier: definitive auth rejections
// are recognized by their error text, while transient network/server errors are
// not.
func TestIsDefinitiveRefreshError(t *testing.T) {
	definitive := []string{
		"token endpoint returned 400 Bad Request: {\"error\":\"invalid_grant\"}",
		"refresh failed: invalid_refresh_token",
		"access_denied by server",
	}
	for _, msg := range definitive {
		if !isDefinitiveRefreshError(errors.New(msg)) {
			t.Errorf("expected definitive: %q", msg)
		}
	}
	transient := []string{
		"token request: Post \"https://auth.openai.com/oauth/token\": dial tcp: i/o timeout",
		"token request: context deadline exceeded",
		"token endpoint returned 502 Bad Gateway: upstream connect error",
		"token endpoint returned 503 Service Unavailable",
		"",
	}
	for _, msg := range transient {
		if isDefinitiveRefreshError(errors.New(msg)) {
			t.Errorf("expected transient (not definitive): %q", msg)
		}
	}
	if isDefinitiveRefreshError(nil) {
		t.Error("nil error must not be definitive")
	}
}

// TestResolveValidToken_ConcurrentRefresh ensures concurrent resolves for the
// same downstream produce a single refresh call (per-downstream lock +
// double-check).
func TestResolveValidToken_ConcurrentRefresh(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var calls int32
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		time.Sleep(50 * time.Millisecond) // widen the race window
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "tok",
			"refresh_token": "rt",
			"expires_in":    3600,
		})
	}))
	defer ts.Close()

	bindOAuth(t, s, ds, authCodeAuth(ts.URL))
	_ = s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "expired",
		RefreshToken: "old-rt",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
	})

	const n = 10
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := m.ResolveValidToken(ds.ID); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent resolve error: %v", err)
	}
	mu.Lock()
	c := calls
	mu.Unlock()
	if c != 1 {
		t.Fatalf("expected exactly 1 refresh call, got %d", c)
	}
}

// TestHandleCallback_CompletesLogin walks the auth_code flow end-to-end:
// StartLogin returns an authorize URL with a PKCE challenge, the callback
// exchanges the code and persists the token.
func TestHandleCallback_CompletesLogin(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	m.SetCallbackBase("127.0.0.1:11510")

	var gotCodeVerifier string
	var gotRedirectURI string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		gotCodeVerifier = r.PostForm.Get("code_verifier")
		gotRedirectURI = r.PostForm.Get("redirect_uri")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "final-tok",
			"refresh_token": "final-rt",
			"expires_in":    3600,
		})
	}))
	defer ts.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:             "oauth",
		Flow:             FlowAuthCode,
		AuthorizationURL: "https://a.test/auth",
		TokenURL:         ts.URL,
		ClientID:         "cid",
	})

	info, err := m.StartLogin(ds.ID)
	if err != nil {
		t.Fatalf("start login: %v", err)
	}
	if !strings.Contains(info.AuthorizeURL, "code_challenge_method=S256") || !strings.Contains(info.AuthorizeURL, "response_type=code") {
		t.Fatalf("authorize url: %q", info.AuthorizeURL)
	}
	if info.RedirectURI != "http://127.0.0.1:11510/api/oauth/callback" {
		t.Fatalf("redirect uri: %q", info.RedirectURI)
	}

	// Downstream switched to oauth mode immediately.
	gotDs, _ := s.GetDownstream(ds.ID)
	if !gotDs.IsOAuth() {
		t.Fatalf("downstream auth: %+v", gotDs)
	}

	// Simulate the provider redirecting back with the code + state.
	state := extractParam(t, info.AuthorizeURL, "state")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/oauth/callback?code=the-code&state="+state, nil)
	m.HandleCallback(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("callback status: %d body=%s", rec.Code, rec.Body.String())
	}
	if gotCodeVerifier == "" {
		t.Fatal("code_verifier not sent to token endpoint")
	}
	if gotRedirectURI != "http://127.0.0.1:11510/api/oauth/callback" {
		t.Fatalf("token exchange redirect_uri: %q", gotRedirectURI)
	}
	tok, err := s.GetOAuthToken(ds.ID)
	if err != nil || tok == nil {
		t.Fatalf("token not stored: %v", err)
	}
	if tok.AccessToken != "final-tok" {
		t.Fatalf("stored token: %q", tok.AccessToken)
	}

	// Bad state must be rejected.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/api/oauth/callback?code=x&state=wrong", nil)
	m.HandleCallback(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("bad state should 400, got %d", rec2.Code)
	}
}

// TestDisconnect reverts a downstream to api_key mode and drops its token.
func TestDisconnect(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	bindOAuth(t, s, ds, authCodeAuth("https://t.test/token"))
	_ = s.SaveOAuthToken(&store.OAuthToken{DownstreamID: ds.ID, Provider: "p", Flow: FlowAuthCode, AccessToken: "a"})

	if err := m.Disconnect(ds.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetDownstream(ds.ID)
	if got.IsOAuth() {
		t.Fatalf("auth after disconnect: %+v", got)
	}
	tok, _ := s.GetOAuthToken(ds.ID)
	if tok != nil {
		t.Fatalf("token should be gone: %+v", tok)
	}
}

// TestNormalize_Validation covers required-field and discovery handling.
func TestNormalize_Validation(t *testing.T) {
	// Missing flow
	if _, err := Normalize(config.DownstreamAuthCfg{Type: "oauth"}, http.DefaultClient); err == nil {
		t.Fatal("expected error for missing flow")
	}
	// auth_code missing URLs
	if _, err := Normalize(config.DownstreamAuthCfg{Type: "oauth", Flow: FlowAuthCode}, http.DefaultClient); err == nil {
		t.Fatal("expected error for missing auth_code URLs")
	}
	// non-https URL
	if _, err := Normalize(config.DownstreamAuthCfg{Type: "oauth", Flow: FlowAuthCode, AuthorizationURL: "http://a", TokenURL: "https://b"}, http.DefaultClient); err == nil {
		t.Fatal("expected error for non-https authorization_url")
	}
	// device missing fields
	if _, err := Normalize(config.DownstreamAuthCfg{Type: "oauth", Flow: FlowDevice}, http.DefaultClient); err == nil {
		t.Fatal("expected error for missing device URLs")
	}
	// discovery fills endpoints
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"authorization_endpoint": "https://disc.test/auth",
			"token_endpoint":         "https://disc.test/token",
		})
	}))
	defer ts.Close()
	p, err := Normalize(config.DownstreamAuthCfg{Type: "oauth", Flow: FlowAuthCode, DiscoveryURL: ts.URL}, http.DefaultClient)
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if p.AuthorizationURL != "https://disc.test/auth" || p.TokenURL != "https://disc.test/token" {
		t.Fatalf("discovered: %+v", p)
	}
}

// TestJWTExp extracts exp from a real JWT payload.
func TestJWTExp(t *testing.T) {
	// header.payload.sig — payload is base64url of {"exp": 1234567890}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1234567890}`))
	token := "aaaa." + payload + ".cccc"
	if got := jwtExp(token); got != 1234567890 {
		t.Fatalf("exp: %d", got)
	}
	if got := jwtExp("not-a-jwt"); got != 0 {
		t.Fatalf("non-jwt should be 0, got %d", got)
	}
}

// TestDeviceFlow_PollToCompletion exercises the device flow: StartLogin
// returns a user code, the poller detects authorization and stores the token.
func TestDeviceFlow_PollToCompletion(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	mu := sync.Mutex{}
	pollCount := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pollCount++
		isPoll := pollCount >= 2
		mu.Unlock()
		if !isPoll {
			// First call is the device-auth request
			json.NewEncoder(w).Encode(map[string]interface{}{
				"device_auth_id": "da-1",
				"user_code":      "ABCD-EFGH",
				"interval":       1,
			})
			return
		}
		// Poll: first poll = pending, second = authorized
		mu.Lock()
		p := pollCount
		mu.Unlock()
		if p == 2 {
			json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "device-tok", "expires_in": 3600})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:            "oauth",
		Flow:            FlowDevice,
		DeviceAuthURL:   server.URL + "/auth",
		DeviceTokenURL:  server.URL + "/poll",
		DeviceVerifyURL: "https://auth.openai.com/codex/device",
	})

	info, err := m.StartLogin(ds.ID)
	if err != nil {
		t.Fatalf("start device login: %v", err)
	}
	if info.UserCode != "ABCD-EFGH" || info.VerificationURL != "https://auth.openai.com/codex/device" {
		t.Fatalf("login info: %+v", info)
	}

	// Wait for the poller to complete the login.
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := m.Status(ds.ID)
		if st.Connected {
			break
		}
		if st.Status == "failed" {
			t.Fatalf("login failed: %s", st.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for device login")
		}
		time.Sleep(100 * time.Millisecond)
	}
	tok, err := s.GetOAuthToken(ds.ID)
	if err != nil || tok == nil || tok.AccessToken != "device-tok" {
		t.Fatalf("device token: %+v err=%v", tok, err)
	}
}

// TestDeviceFlow_StringIntervalRegression locks in the fix for a provider
// (ChatGPT) that returns device-auth "interval" as a quoted string rather
// than a JSON number, which a plain int field rejected with
// "cannot unmarshal string into ... type int".
func TestDeviceFlow_StringIntervalRegression(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	mu := sync.Mutex{}
	pollCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pollCount++
		isPoll := pollCount >= 2
		mu.Unlock()
		if !isPoll {
			// ChatGPT returns interval/expires_in as quoted strings.
			json.NewEncoder(w).Encode(map[string]interface{}{
				"device_auth_id": "da-1",
				"user_code":      "ABCD-EFGH",
				"interval":       "1",
				"expires_in":     "600",
			})
			return
		}
		mu.Lock()
		p := pollCount
		mu.Unlock()
		if p == 2 {
			json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
			return
		}
		// expires_in as a string too.
		json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "device-tok", "expires_in": "3600"})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:            "oauth",
		Flow:            FlowDevice,
		DeviceAuthURL:   server.URL + "/auth",
		DeviceTokenURL:  server.URL + "/poll",
		DeviceVerifyURL: "https://auth.openai.com/codex/device",
	})

	if _, err := m.StartLogin(ds.ID); err != nil {
		t.Fatalf("start device login (string interval): %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := m.Status(ds.ID)
		if st.Connected {
			break
		}
		if st.Status == "failed" {
			t.Fatalf("login failed: %s", st.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for device login")
		}
		time.Sleep(100 * time.Millisecond)
	}
	tok, err := s.GetOAuthToken(ds.ID)
	if err != nil || tok == nil || tok.AccessToken != "device-tok" {
		t.Fatalf("device token: %+v err=%v", tok, err)
	}
}

// TestDeviceFlow_MissingTokenURLRegression guards the real-world case where a
// ChatGPT device flow is configured without token_url: the poll returns an
// authorization code, but the code exchange has no endpoint to hit. Instead of
// failing with a cryptic `Post "": unsupported protocol scheme ""`, the login
// must report a clear, actionable message.
func TestDeviceFlow_MissingTokenURLRegression(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	mu := sync.Mutex{}
	pollCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pollCount++
		isPoll := pollCount >= 2
		mu.Unlock()
		if !isPoll {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"device_auth_id": "da-1",
				"user_code":      "ABCD-EFGH",
				"interval":       "1",
			})
			return
		}
		// Authorization granted: ChatGPT returns a code to exchange.
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authorization_code": "authz-code",
			"code_verifier":      "verifier",
		})
	}))
	defer server.Close()

	// No TokenURL set — the exchange has nowhere to go.
	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:            "oauth",
		Flow:            FlowDevice,
		ClientID:        "app_test",
		DeviceAuthURL:   server.URL + "/auth",
		DeviceTokenURL:  server.URL + "/poll",
		DeviceVerifyURL: "https://auth.openai.com/codex/device",
	})

	if _, err := m.StartLogin(ds.ID); err != nil {
		t.Fatalf("start device login: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := m.Status(ds.ID)
		if st.Status == "failed" {
			if !strings.Contains(st.Error, "token_url") {
				t.Fatalf("expected a token_url error, got %q", st.Error)
			}
			if strings.Contains(st.Error, "unsupported protocol scheme") {
				t.Fatalf("error leaked the cryptic scheme error: %q", st.Error)
			}
			return
		}
		if st.Connected {
			t.Fatal("login should have failed, not succeeded")
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for device login to fail")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestDeviceFlow_OpenAIPendingShapeRegression mirrors the real OpenAI/Codex
// device flow as implemented by the known-good reference client: early polls
// return HTTP 403 with a namespaced object error
// ({"error":{"code":"deviceauth_authorization_pending"}}), which must be
// treated as pending (not terminal), then an authorized poll returns an
// authorization_code + code_verifier that is exchanged at the token endpoint.
// Before the reference alignment, the namespaced code was unrecognized and
// would fail the login.
func TestDeviceFlow_OpenAIPendingShapeRegression(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	mu := sync.Mutex{}
	pollCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth":
			// device-auth request
			json.NewEncoder(w).Encode(map[string]interface{}{
				"device_auth_id": "da-1",
				"user_code":      "ABCD-EFGH",
				"interval":       "1",
			})
		case "/poll":
			mu.Lock()
			pollCount++
			n := pollCount
			mu.Unlock()
			if n <= 2 {
				// OpenAI signals "not authorized yet" with a 403 and a
				// namespaced object error — must keep polling.
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]string{
						"code":        "deviceauth_authorization_pending",
						"description": "authorization pending",
					},
				})
				return
			}
			// Authorized: ChatGPT returns an authorization code to exchange.
			json.NewEncoder(w).Encode(map[string]interface{}{
				"authorization_code": "authz-code",
				"code_verifier":      "poll-verifier",
			})
		case "/token":
			// authorization-code exchange
			r.ParseForm()
			if got := r.PostForm.Get("grant_type"); got != "authorization_code" {
				t.Errorf("token grant_type = %q, want authorization_code", got)
			}
			if got := r.PostForm.Get("code"); got != "authz-code" {
				t.Errorf("token code = %q, want authz-code", got)
			}
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token":  "final-device-tok",
				"refresh_token": "rt-1",
				"expires_in":    3600,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:            "oauth",
		Flow:            FlowDevice,
		ClientID:        "app_test",
		TokenURL:        server.URL + "/token",
		DeviceAuthURL:   server.URL + "/auth",
		DeviceTokenURL:  server.URL + "/poll",
		DeviceVerifyURL: "https://auth.openai.com/codex/device",
	})

	if _, err := m.StartLogin(ds.ID); err != nil {
		t.Fatalf("start device login: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := m.Status(ds.ID)
		if st.Connected {
			break
		}
		if st.Status == "failed" {
			t.Fatalf("login failed (deviceauth_authorization_pending should be pending): %s", st.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for device login")
		}
		time.Sleep(100 * time.Millisecond)
	}
	tok, err := s.GetOAuthToken(ds.ID)
	if err != nil || tok == nil || tok.AccessToken != "final-device-tok" {
		t.Fatalf("device token: %+v err=%v", tok, err)
	}
}

// TestDeviceFlow_ObjectErrorRegression locks in the fix for a provider
// (ChatGPT) that nests the device-poll "error" as an object
// (e.g. {"error":{"code":"authorization_pending",...}}) rather than a plain
// RFC 8628 string. Previously the object-shaped error broke the whole response
// unmarshal, the poller treated it as terminal, and the login popup closed with
// "cannot unmarshal object into ... type string".
func TestDeviceFlow_ObjectErrorRegression(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	mu := sync.Mutex{}
	pollCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pollCount++
		isPoll := pollCount >= 2
		p := pollCount
		mu.Unlock()
		if !isPoll {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"device_auth_id": "da-1",
				"user_code":      "ABCD-EFGH",
				"interval":       1,
			})
			return
		}
		if p == 2 {
			// Object-shaped "pending" error — must not kill the login.
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]string{
					"code":        "authorization_pending",
					"description": "still waiting for user",
				},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "device-tok", "expires_in": 3600})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:            "oauth",
		Flow:            FlowDevice,
		DeviceAuthURL:   server.URL + "/auth",
		DeviceTokenURL:  server.URL + "/poll",
		DeviceVerifyURL: "https://auth.openai.com/codex/device",
	})

	if _, err := m.StartLogin(ds.ID); err != nil {
		t.Fatalf("start device login (object error): %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := m.Status(ds.ID)
		if st.Connected {
			break
		}
		if st.Status == "failed" {
			t.Fatalf("login failed (object error should not be terminal): %s", st.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for device login")
		}
		time.Sleep(100 * time.Millisecond)
	}
	tok, err := s.GetOAuthToken(ds.ID)
	if err != nil || tok == nil || tok.AccessToken != "device-tok" {
		t.Fatalf("device token: %+v err=%v", tok, err)
	}
}

// TestFlexErrorUnmarshal covers the flexError decoder directly for both the
// string and object forms, including null.
func TestFlexErrorUnmarshal(t *testing.T) {
	cases := []struct {
		name string
		in   string
		code string
		msg  string
	}{
		{"plain string", `"authorization_pending"`, "authorization_pending", ""},
		{"object code+description", `{"code":"authorization_pending","description":"wait"}`, "authorization_pending", "wait"},
		{"object type only", `{"type":"slow_down"}`, "slow_down", ""},
		{"object error+error_description", `{"error":"slow_down","error_description":"wait"}`, "slow_down", "wait"},
		{"object message", `{"code":"expired_token","message":"gone"}`, "expired_token", "gone"},
		{"object unknown fields ignored", `{"weird":[]}`, "", ""},
		{"null", `null`, "", ""},
		{"empty object", `{}`, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fe flexError
			if err := json.Unmarshal([]byte(tc.in), &fe); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.in, err)
			}
			if fe.Code != tc.code {
				t.Fatalf("code = %q, want %q", fe.Code, tc.code)
			}
			if fe.Message != tc.msg {
				t.Fatalf("message = %q, want %q", fe.Message, tc.msg)
			}
		})
	}

	// Unrecognized non-object, non-string, non-null shapes must be a hard
	// error (fail fast) rather than silently swallowed into an empty code
	// that would poll until timeout.
	for _, in := range []string{`true`, `42`, `[1,2]`} {
		var fe flexError
		if err := json.Unmarshal([]byte(in), &fe); err == nil {
			t.Fatalf("unmarshal %s: expected error for unrecognized shape, got none (code=%q)", in, fe.Code)
		}
	}
}

// TestFlexIntUnmarshal covers the flexInt decoder for number, numeric-string,
// and non-numeric-string inputs.
func TestFlexIntUnmarshal(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"bare number", `5`, 5},
		{"numeric string", `"7"`, 7},
		{"padded numeric string", `" 3 "`, 3},
		{"zero", `0`, 0},
		{"null is a no-op, stays zero", `null`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var f flexInt
			if err := json.Unmarshal([]byte(tc.in), &f); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.in, err)
			}
			if int(f) != tc.want {
				t.Fatalf("value = %d, want %d", int(f), tc.want)
			}
		})
	}

	// Non-numeric string and non-number must error.
	for _, in := range []string{`"abc"`, `true`} {
		var f flexInt
		if err := json.Unmarshal([]byte(in), &f); err == nil {
			t.Fatalf("unmarshal %s: expected error, got none", in)
		}
	}
}

// extractParam pulls a query parameter out of a URL string.
func extractParam(t *testing.T, rawURL, key string) string {
	t.Helper()
	if i := strings.Index(rawURL, "?"); i >= 0 {
		rawURL = rawURL[i+1:]
	}
	for _, kv := range strings.Split(rawURL, "&") {
		if kv == "" {
			continue
		}
		parts := strings.SplitN(kv, "=", 2)
		if len(parts) == 2 && parts[0] == key {
			return parts[1]
		}
	}
	t.Fatalf("param %q not found in %q", key, rawURL)
	return ""
}

func base64urlEncode(_ *testing.T, b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// keep fmt import used
var _ = fmt.Sprintf

// makeChatGPTJWT builds a (unsigned) JWT whose payload carries the
// namespaced chatgpt_account_id claim the Codex backend expects, so tests
// can exercise the account-id / originator header injection without a real
// token.
func makeChatGPTJWT(t *testing.T, accountID string, exp time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	var payload map[string]interface{} = map[string]interface{}{
		"exp": exp.Unix(),
		"https://api.openai.com/auth": map[string]interface{}{
			"chatgpt_account_id": accountID,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal jwt payload: %v", err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return header + "." + body + "."
}

// TestResolveValidToken_ChatGPTHeadersAfterRefresh verifies the fix for a
// stale-headers bug: the ChatGPT identity headers must be derived from the
// FINAL (post-refresh) access token, not the pre-refresh one. Here the stored
// token has no chatgpt claim and is expired; the refresh response is a ChatGPT
// token carrying an account claim, so the resolved headers must reflect it.
func TestResolveValidToken_ChatGPTHeadersAfterRefresh(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	// The refreshed token carries the ChatGPT account claim.
	newTok := makeChatGPTJWT(t, "acct-new", time.Now().Add(time.Hour))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  newTok,
			"refresh_token": "refreshed-rt",
			"expires_in":    3600,
		})
	}))
	defer ts.Close()

	cfg := authCodeAuth(ts.URL)
	cfg.ExtraHeaders = chatGPTDeclaredHeaders()
	bindOAuth(t, s, ds, cfg)
	// Stored token: expired and plain (no chatgpt claim).
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "expired-plain",
		RefreshToken: "old-rt",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	tok, extra, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if tok != newTok {
		t.Fatalf("token not the refreshed one")
	}
	// Headers must come from the refreshed token's claim, not the stale one.
	if got := extra["chatgpt-account-id"]; got != "acct-new" {
		t.Fatalf("chatgpt-account-id = %q, want acct-new (derived from refreshed token)", got)
	}
	if got := extra["originator"]; got != "pi" {
		t.Fatalf("originator = %q, want pi", got)
	}
}

// TestResolveValidToken_GrokHeaders verifies xAI credentials do not implicitly
// identify themselves as the Grok CLI. Only operator-configured extras apply.
func TestResolveValidToken_GrokHeaders(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:             "oauth",
		Flow:             FlowAuthCode,
		AuthorizationURL: "https://a.test/auth",
		TokenURL:         "https://t.test/token",
		Scopes:           "openid profile email offline_access grok-cli:access api:access",
	})

	// A plain (non-ChatGPT) token — Grok is detected by scopes, not a claim.
	tok := makeChatGPTJWT(t, "", time.Now().Add(time.Hour))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  tok,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	_, extra, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, ok := extra["x-grok-client-identifier"]; ok {
		t.Fatalf("x-grok-client-identifier must not be injected: %v", extra)
	}
	if _, ok := extra["User-Agent"]; ok {
		t.Fatalf("User-Agent must not be injected for xAI credentials: %v", extra)
	}
	// Grok tokens have no chatgpt claim, so no chatgpt-account-id header.
	if _, ok := extra["chatgpt-account-id"]; ok {
		t.Fatal("chatgpt-account-id should not be set for a Grok token")
	}
}

// TestResolveValidToken_GrokHeadersOperatorOverride verifies explicit operator
// extras are preserved without requiring or overriding an injected identity.
func TestResolveValidToken_GrokHeadersOperatorOverride(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:             "oauth",
		Flow:             FlowAuthCode,
		AuthorizationURL: "https://a.test/auth",
		TokenURL:         "https://t.test/token",
		Scopes:           "grok-cli:access",
		ExtraHeaders:     map[string]config.HeaderValue{"x-grok-client-identifier": {Literal: "mytool"}},
	})

	tok := makeChatGPTJWT(t, "", time.Now().Add(time.Hour))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  tok,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	_, extra, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := extra["x-grok-client-identifier"]; got != "mytool" {
		t.Fatalf("x-grok-client-identifier = %q, want operator override mytool", got)
	}
}

// TestResolveValidToken_ChatGPTHeaders verifies that when the access token is
// a ChatGPT/Codex token, the chatgpt-account-id, originator and User-Agent
// headers are injected (matching the pi reference client).
func TestResolveValidToken_ChatGPTHeaders(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	cfg := authCodeAuth("https://t.test/token")
	cfg.ExtraHeaders = chatGPTDeclaredHeaders()
	bindOAuth(t, s, ds, cfg)

	tok := makeChatGPTJWT(t, "acct-123", time.Now().Add(time.Hour))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  tok,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	_, extra, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := extra["chatgpt-account-id"]; got != "acct-123" {
		t.Fatalf("chatgpt-account-id = %q, want acct-123", got)
	}
	if got := extra["originator"]; got != "pi" {
		t.Fatalf("originator = %q, want pi", got)
	}
	if got := extra["User-Agent"]; !strings.HasPrefix(got, "pi (") {
		t.Fatalf("User-Agent = %q, want prefix 'pi ('", got)
	}
}

// TestResolveValidToken_ChatGPTHeadersOperatorOverride verifies operator
// extra_headers take precedence over the injected identity.
func TestResolveValidToken_ChatGPTHeadersOperatorOverride(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:             "oauth",
		Flow:             FlowAuthCode,
		AuthorizationURL: "https://a.test/auth",
		TokenURL:         "https://t.test/token",
		ExtraHeaders:     mmm(chatGPTDeclaredHeaders(), "originator", config.HeaderValue{Literal: "mytool"}),
	})

	tok := makeChatGPTJWT(t, "acct-999", time.Now().Add(time.Hour))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  tok,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	_, extra, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := extra["originator"]; got != "mytool" {
		t.Fatalf("originator = %q, want operator override mytool", got)
	}
	// account id is still injected (no operator value for it)
	if got := extra["chatgpt-account-id"]; got != "acct-999" {
		t.Fatalf("chatgpt-account-id = %q, want acct-999", got)
	}
}

// TestResolveValidToken_NonChatGPTNoHeaders verifies a non-ChatGPT token
// (no chatgpt_account_id claim) does not get the Codex headers.
func TestResolveValidToken_NonChatGPTNoHeaders(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)
	// Declared like a Codex provider: the claim-derived header must vanish when
	// the token carries no such claim. originator/User-Agent are not declared
	// here precisely so the assertion stays "no headers at all".
	cfg := authCodeAuth("https://t.test/token")
	cfg.ExtraHeaders = map[string]config.HeaderValue{
		"chatgpt-account-id": {FromClaim: "chatgpt_account_id"},
	}
	bindOAuth(t, s, ds, cfg)

	// A plain JWT with only an exp claim — no chatgpt claim.
	tok := makeChatGPTJWT(t, "", time.Now().Add(time.Hour))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  tok,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	_, extra, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(extra) != 0 {
		t.Fatalf("unexpected extra headers for non-chatgpt token: %v", extra)
	}
}

// chatGPTDeclaredHeaders is what a ChatGPT/Codex provider declares today. It
// replaces the identity headers the OAuth manager used to inject implicitly, and
// is exactly what the startup migration writes into an existing config.
func chatGPTDeclaredHeaders() map[string]config.HeaderValue {
	return map[string]config.HeaderValue{
		"chatgpt-account-id": {FromClaim: "chatgpt_account_id"},
		"originator":         {Literal: "pi"},
		"User-Agent":         {Template: "pi ({os} {os_release}; {arch})"},
	}
}

// mmm copies a header map and applies overrides, for tests that start from the
// standard declaration.
func mmm(base map[string]config.HeaderValue, kv ...any) map[string]config.HeaderValue {
	out := make(map[string]config.HeaderValue, len(base))
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1].(config.HeaderValue)
	}
	return out
}

// TestDeviceFlow_FormEncoded locks in RFC 8628 form encoding for providers
// whose device endpoints reject JSON (xAI returns 415 for a JSON body). Both
// the device-authorization request and the poll must arrive form-encoded, and
// the token response may carry a refresh token that is stored.
func TestDeviceFlow_FormEncoded(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var mu sync.Mutex
	polls := 0
	seenAuth := ""
	seenPoll := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			t.Errorf("content-type = %q, want form", ct)
		}
		if r.URL.Path == "/auth" {
			seenAuth = r.PostForm.Encode()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"device_code":      "dev-code",
				"user_code":        "ABCD-EFGH",
				"verification_uri": "https://accounts.example/device",
				"expires_in":       1800,
				"interval":         1,
			})
			return
		}
		mu.Lock()
		polls++
		p := polls
		mu.Unlock()
		seenPoll = r.PostForm.Encode()
		w.Header().Set("Content-Type", "application/json")
		if p == 1 {
			json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "form-tok",
			"refresh_token": "form-rt",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:                "oauth",
		Flow:                FlowDevice,
		DeviceAuthURL:       server.URL + "/auth",
		DeviceTokenURL:      server.URL + "/poll",
		DeviceVerifyURL:     "https://auth.openai.com/codex/device",
		DeviceRequestFormat: config.DeviceRequestFormatForm,
		ClientID:            "client-1",
		Scopes:              "openid grok-cli:access",
	})

	info, err := m.StartLogin(ds.ID)
	if err != nil {
		t.Fatalf("start device login: %v", err)
	}
	if info.UserCode != "ABCD-EFGH" || info.VerificationURL != "https://accounts.example/device" {
		t.Fatalf("login info: %+v", info)
	}
	if !strings.Contains(seenAuth, "client_id=client-1") || !strings.Contains(seenAuth, "scope=openid") {
		t.Fatalf("device auth body did not carry client fields: %q", seenAuth)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := m.Status(ds.ID)
		if st.Connected {
			break
		}
		if st.Status == "failed" {
			t.Fatalf("login failed: %s", st.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for form device login")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(seenPoll, "grant_type=urn") || !strings.Contains(seenPoll, "device_code=dev-code") || !strings.Contains(seenPoll, "client_id=client-1") {
		t.Fatalf("poll body missing RFC 8628 fields: %q", seenPoll)
	}
	tok, err := s.GetOAuthToken(ds.ID)
	if err != nil || tok == nil || tok.AccessToken != "form-tok" || tok.RefreshToken != "form-rt" {
		t.Fatalf("device token: %+v err=%v", tok, err)
	}
}

// TestDeviceFlow_JSONIsDefault guards ChatGPT's custom JSON device flow from
// the form support: an unspecified device_request_format must still send JSON.
func TestDeviceFlow_JSONIsDefault(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var seen string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Content-Type")
		if r.URL.Path == "/auth" {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"device_auth_id": "da-1",
				"user_code":      "ABCD-EFGH",
				"interval":       1,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "tok", "expires_in": 3600})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:            "oauth",
		Flow:            FlowDevice,
		DeviceAuthURL:   server.URL + "/auth",
		DeviceTokenURL:  server.URL + "/poll",
		DeviceVerifyURL: "https://auth.example/device",
	})
	if _, err := m.StartLogin(ds.ID); err != nil {
		t.Fatalf("start device login: %v", err)
	}
	if seen != "application/json" {
		t.Fatalf("default device content-type = %q, want application/json", seen)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := m.Status(ds.ID)
		if st.Connected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestResolveHeaderValues_ClientSpelling pins the rendered values a recipe
// relies on for a reference client's User-Agent.
func TestResolveHeaderValues_ClientSpelling(t *testing.T) {
	got, err := ResolveHeaderValues(map[string]config.HeaderValue{
		"User-Agent": {Template: "grok-shell/1.0.41 ({client_os}; {client_arch})"},
	}, "", nil)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	ua := got["User-Agent"]
	if !strings.HasPrefix(ua, "grok-shell/1.0.41 (") || !strings.Contains(ua, "; ") {
		t.Fatalf("User-Agent not rendered: %q", ua)
	}
	if strings.Contains(ua, "{") {
		t.Fatalf("unresolved variable: %q", ua)
	}
}

// TestRefreshDeviceFlowUsesDeviceTokenURL locks in that a device-flow provider
// refreshes at its device_token_url. Before, refresh always posted to token_url,
// which a pure RFC 8628 provider never sets — so a login that worked would fail
// at the first expiry with "unsupported protocol scheme".
func TestRefreshDeviceFlowUsesDeviceTokenURL(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var gotPath string
	var form url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(body))
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "fresh-tok",
			"refresh_token": "rt-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, &config.DownstreamAuthCfg{
		Type:            "oauth",
		Flow:            FlowDevice,
		ClientID:        "client-1",
		DeviceAuthURL:   server.URL + "/device/code",
		DeviceTokenURL:  server.URL + "/token",
		DeviceVerifyURL: "https://example.com/activate",
	})
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowDevice,
		AccessToken:  "expired-tok",
		RefreshToken: "rt-1",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	tok, _, err := m.ResolveValidToken(ds.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if gotPath != "/token" {
		t.Fatalf("refresh posted to %q, want /token", gotPath)
	}
	if form.Get("grant_type") != "refresh_token" || form.Get("client_id") != "client-1" || form.Get("refresh_token") != "rt-1" {
		t.Fatalf("unexpected refresh form: %v", form)
	}
	if tok != "fresh-tok" {
		t.Fatalf("token = %q", tok)
	}
}

// TestRenewTokenForcesRefreshEvenWhenNotExpired verifies the forced renewal a
// 401 is answered with: the token's expiry says nothing about whether the
// provider still accepts it, so RenewToken must refresh a token that looks
// valid. A second caller must reuse the renewal instead of burning another
// refresh token.
func TestRenewTokenForcesRefreshEvenWhenNotExpired(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var refreshes int
	mu := sync.Mutex{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		refreshes++
		n := refreshes
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  fmt.Sprintf("renewed-%d", n),
			"refresh_token": "rt-next",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, authCodeAuth(server.URL))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "looks-valid",
		RefreshToken: "rt-1",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	// Plain resolution keeps returning the stored token: it has not expired.
	if tok, _, err := m.ResolveValidToken(ds.ID); err != nil || tok != "looks-valid" {
		t.Fatalf("resolve before renewal = %q err=%v", tok, err)
	}

	tok, _, err := m.RenewToken(ds.ID)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if tok != "renewed-1" {
		t.Fatalf("renewed token = %q", tok)
	}

	// A separate, later forced renewal is a new request's answer to a new 401:
	// it refreshes again rather than reusing a token the provider may have
	// rejected in turn.
	if second, _, err := m.RenewToken(ds.ID); err != nil || second != "renewed-2" {
		t.Fatalf("second renew = %q err=%v", second, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshes != 2 {
		t.Fatalf("expected two refreshes, got %d", refreshes)
	}
}

// TestRenewTokenSingleFlight covers two concurrent requests that both saw the
// same 401: only the first spends the refresh, the other reuses the fresh
// token. Rotating refresh tokens make a double refresh actively harmful — the
// second would present a token the first already consumed.
func TestRenewTokenSingleFlight(t *testing.T) {
	s, m := newTestStoreAndManager(t)
	ds := mustDownstream(t, s)

	var mu sync.Mutex
	refreshes := 0
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		refreshes++
		n := refreshes
		mu.Unlock()
		if n == 1 {
			close(started)
			<-release
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "renewed",
			"refresh_token": "rt-next",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	bindOAuth(t, s, ds, authCodeAuth(server.URL))
	if err := s.SaveOAuthToken(&store.OAuthToken{
		DownstreamID: ds.ID,
		Provider:     "p",
		Flow:         FlowAuthCode,
		AccessToken:  "old",
		RefreshToken: "rt-1",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	type result struct {
		token string
		err   error
	}
	first := make(chan result, 1)
	go func() {
		tok, _, err := m.RenewToken(ds.ID)
		first <- result{tok, err}
	}()
	<-started

	second := make(chan result, 1)
	go func() {
		tok, _, err := m.RenewToken(ds.ID)
		second <- result{tok, err}
	}()
	// Give the second caller time to read the old token row and block on the
	// refresh lock before the first finishes.
	time.Sleep(100 * time.Millisecond)
	close(release)

	for _, ch := range []chan result{first, second} {
		r := <-ch
		if r.err != nil {
			t.Fatalf("renew: %v", r.err)
		}
		if r.token != "renewed" {
			t.Fatalf("token = %q, want renewed", r.token)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("expected one refresh for two concurrent renewals, got %d", refreshes)
	}
}
