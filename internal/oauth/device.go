package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tresor/internal/config"
)

// errSlowDown signals that the device-token endpoint asked the client to
// slow its polling cadence (RFC 8628 "slow_down"). It is not a terminal
// error; pollDevice uses it to increase the poll interval.
var errSlowDown = errors.New("slow_down")

// slowDownError carries the interval the server asked for, when it named one.
type slowDownError struct{ interval int }

func (e *slowDownError) Error() string        { return "slow_down" }
func (e *slowDownError) Is(target error) bool { return target == errSlowDown }

// flexInt accepts a JSON value that may be either a number or a numeric
// string (e.g. "5"). Some providers — ChatGPT in particular — return numeric
// fields such as device-auth "interval" as strings, which a plain int field
// would reject with "cannot unmarshal string into ... type int".
type flexInt int

// UnmarshalJSON decodes either a bare number or a quoted numeric string.
func (f *flexInt) UnmarshalJSON(data []byte) error {
	var n int
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexInt(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("flexInt: %q is not a number", s)
		}
		*f = flexInt(n)
		return nil
	}
	return fmt.Errorf("flexInt: cannot parse %s", string(data))
}

// flexError accepts an "error" field that is either a plain string (RFC 8628
// form, e.g. "authorization_pending") or an object (some providers — ChatGPT
// in particular — nest it, e.g. {"code":"authorization_pending",
// "description":"..."}). Without this, an object-shaped error breaks the whole
// response unmarshal with "cannot unmarshal object into ... type string",
// which the poller treats as terminal and kills an otherwise-valid login.
type flexError struct {
	Code    string
	Message string
}

// UnmarshalJSON decodes a string, null, or an object carrying a code-ish
// field plus an optional message/description.
func (fe *flexError) UnmarshalJSON(data []byte) error {
	// Plain RFC 8628 string form.
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		fe.Code = s
		return nil
	}
	// Object form — grab whichever field names the provider uses.
	var obj struct {
		Code        string `json:"code"`
		Error       string `json:"error"`
		Type        string `json:"type"`
		Message     string `json:"message"`
		Description string `json:"description"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		// null (or absent) is the "no error" state — leave empty, keep
		// polling. Any other unrecognized shape (number, bool, array) is
		// malformed; surface it so the login fails fast with the raw body
		// rather than silently polling until the device-code deadline.
		if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
			fe.Code, fe.Message = "", ""
			return nil
		}
		return fmt.Errorf("flexError: unrecognized error value %s", string(data))
	}
	fe.Code = firstNonEmpty(obj.Code, obj.Error, obj.Type)
	fe.Message = firstNonEmpty(obj.Message, obj.Description, obj.ErrorDesc)
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// deviceRequestBody encodes a device-flow request in the provider's declared
// format. JSON is the default because OpenAI's device endpoints require it;
// "form" is RFC 8628's application/x-www-form-urlencoded body, which standard
// providers such as xAI require (they reject JSON with HTTP 415).
func deviceRequestBody(p *Provider, fields map[string]string) ([]byte, string) {
	if p.DeviceRequestFormat == config.DeviceRequestFormatForm {
		values := url.Values{}
		for k, v := range fields {
			if v != "" {
				values.Set(k, v)
			}
		}
		return []byte(values.Encode()), "application/x-www-form-urlencoded"
	}
	payload := map[string]interface{}{}
	for k, v := range fields {
		if v != "" {
			payload[k] = v
		}
	}
	body, _ := json.Marshal(payload)
	return body, "application/json"
}

// devicePollFields is the poll body in provider terms. RFC 8628's form grant
// carries grant_type, client_id and device_code; ChatGPT's JSON flow also
// carries the device_auth_id and user_code it issued.
func devicePollFields(p *Provider, pl *pendingLogin) map[string]string {
	fields := map[string]string{}
	if p.DeviceRequestFormat == config.DeviceRequestFormatForm {
		if p.ClientID != "" {
			fields["client_id"] = p.ClientID
		}
		if pl.DeviceCode != "" {
			fields["grant_type"] = "urn:ietf:params:oauth:grant-type:device_code"
			fields["device_code"] = pl.DeviceCode
		}
		return fields
	}
	if pl.DeviceAuthID != "" {
		fields["device_auth_id"] = pl.DeviceAuthID
	}
	if pl.DeviceCode != "" {
		fields["device_code"] = pl.DeviceCode
	}
	if pl.UserCode != "" {
		fields["user_code"] = pl.UserCode
	}
	return fields
}

// requestDeviceLogin requests a device code from the provider and starts a
// background poller. It populates pl with the user-facing code and polling
// state.
func (m *Manager) requestDeviceLogin(p *Provider, pl *pendingLogin) (*pendingLogin, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fields := map[string]string{}
	if p.ClientID != "" {
		fields["client_id"] = p.ClientID
	}
	if p.Scopes != "" {
		fields["scope"] = p.Scopes
	}
	body, contentType := deviceRequestBody(p, fields)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.DeviceAuthURL, bytes.NewReader(body))
	if err != nil {
		return pl, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	client := restrictedClient(m.httpClient(), p.validateEndpoint)
	resp, err := client.Do(req)
	if err != nil {
		return pl, fmt.Errorf("device auth request: %w", err)
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return pl, err
	}
	if resp.StatusCode != http.StatusOK {
		return pl, fmt.Errorf("device auth endpoint returned %s", resp.Status)
	}

	var dc struct {
		DeviceAuthID            string  `json:"device_auth_id"`
		UserCode                string  `json:"user_code"`
		Interval                flexInt `json:"interval"`
		ExpiresIn               flexInt `json:"expires_in"`
		DeviceCode              string  `json:"device_code"`
		VerificationURI         string  `json:"verification_uri"`
		VerificationURIComplete string  `json:"verification_uri_complete"`
	}
	if err := json.Unmarshal(rb, &dc); err != nil {
		return pl, fmt.Errorf("parse device auth response: %w", err)
	}
	if dc.UserCode == "" {
		return pl, fmt.Errorf("device auth response missing user_code")
	}
	pl.UserCode = dc.UserCode
	pl.DeviceCode = dc.DeviceCode
	pl.DeviceAuthID = dc.DeviceAuthID
	pl.DevicePollURL = p.DeviceTokenURL
	if dc.ExpiresIn > 0 {
		pl.ExpiresIn = time.Duration(dc.ExpiresIn) * time.Second
	}
	if v := firstNonEmpty(dc.VerificationURIComplete, dc.VerificationURI); v != "" {
		// A response-supplied verification page must pass the same endpoint
		// policy as the configured one before the UI may open it.
		if err := p.validateEndpoint(v, "verification_uri"); err == nil {
			pl.VerificationURL = v
		}
	}
	if dc.Interval < 1 {
		dc.Interval = 5
	}

	// Start the background poller
	pollCtx, pollCancel := context.WithCancel(context.Background())
	pl.pollCancel = pollCancel
	go m.pollDevice(p, pl, int(dc.Interval), pollCtx)
	return pl, nil
}

// pollDevice repeatedly posts to the device-token endpoint until the user
// authorizes (success), the code expires, or the context is cancelled.
// Per RFC 8628, the poll interval is doubled when the server responds
// with "slow_down", capped at 60 seconds.
func (m *Manager) pollDevice(p *Provider, pl *pendingLogin, interval int, ctx context.Context) {
	if interval < 1 {
		interval = int(deviceMinPollInterval.Seconds())
	}
	delay := time.Duration(interval) * time.Second
	// RFC 8628 gives the device code a lifetime in expires_in; a provider that
	// states a shorter one than our ceiling must not keep us polling past it.
	timeout := devicePollTimeout
	if pl.ExpiresIn > 0 && pl.ExpiresIn < timeout {
		timeout = pl.ExpiresIn
	}
	deadline := time.Now().Add(timeout)

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if time.Now().After(deadline) {
			m.failPending(pl, "device code login timed out — try again")
			return
		}
		if slow := m.pollOnce(p, pl); slow != nil {
			// Server requested a slower cadence. RFC 8628 lets it name the new
			// minimum interval; when it does not, double our own (capped at 60s).
			if slow.interval > 0 {
				delay = time.Duration(slow.interval) * time.Second
			} else {
				delay *= 2
			}
			if delay < time.Duration(interval)*time.Second {
				delay = time.Duration(interval) * time.Second
			}
			if delay > 60*time.Second {
				delay = 60 * time.Second
			}
		}
	}
}

// pollOnce performs a single device-token poll. On success it exchanges
// (ChatGPT-style) if an authorization code came back, then saves the token.
// Returns the slow_down request when the server asked for a slower cadence.
func (m *Manager) pollOnce(p *Provider, pl *pendingLogin) *slowDownError {
	tr, err, pendingCode := m.devicePoll(p, pl)
	if err != nil {
		if errors.Is(err, errSlowDown) {
			var slow *slowDownError
			if errors.As(err, &slow) {
				return slow
			}
			return &slowDownError{}
		}
		// Only terminal errors fail the login; "authorization_pending" is
		// the normal polling state.
		if isTerminalDeviceError(err) {
			m.failPending(pl, err.Error())
		}
		return nil
	}
	if tr == nil && !pendingCode {
		// Still waiting (authorization_pending) — keep polling.
		return nil
	}
	if pendingCode {
		// ChatGPT flow: the poll response carries an authorization_code and
		// code_verifier; exchange them at the token URL. The exchange endpoint
		// is distinct from the polling endpoint, so token_url must be set even
		// though the device flow's other endpoints are all device_* fields.
		if p.TokenURL == "" {
			m.failPending(pl, "device flow returned an authorization_code but no token_url is configured — add token_url to the downstream's auth block; it is the token-exchange endpoint, which is distinct from device_token_url")
			return nil
		}
		form := deviceExchangeForm(p, pl, tr)
		tr, err = m.postToken(p, form)
		if err != nil {
			m.failPending(pl, err.Error())
			return nil
		}
	}

	if p.RequireRefreshToken && tr.RefreshToken == "" {
		m.failPending(pl, "OAuth token response missing refresh_token")
		return nil
	}
	tok := m.buildTokenRow(pl.DownstreamID, p, tr)
	if err := m.store.SaveOAuthToken(tok); err != nil {
		m.failPending(pl, err.Error())
		return nil
	}
	pl.Status = "success"
	m.completePending(pl)
	return nil
}

// devicePoll posts to the device-token URL. Returns the parsed token
// response when the user has authorized; a deviceErr describing the state
// otherwise. pendingCode is true when a code exchange is still required.
func (m *Manager) devicePoll(p *Provider, pl *pendingLogin) (*tokenResponse, error, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fields := devicePollFields(p, pl)
	body, contentType := deviceRequestBody(p, fields)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pl.DevicePollURL, bytes.NewReader(body))
	if err != nil {
		return nil, err, false
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	client := restrictedClient(m.httpClient(), p.validateEndpoint)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err, false
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err, false
	}

	// Reference alignment: OpenAI signals "not authorized yet" with a 403 or
	// 404 on the device-token endpoint, without a meaningful body. Treat those
	// as pending — but only in the JSON flow, whose protocol has no error body
	// on those statuses. An RFC 8628 ("form") provider answers 403/404 with a
	// real error (or because the endpoint is wrong); polling it for the whole
	// device-code lifetime would hammer auth.x.ai with ~180 useless requests.
	if p.DeviceRequestFormat != config.DeviceRequestFormatForm &&
		(resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound) {
		return nil, nil, false
	}
	if resp.StatusCode != http.StatusOK && len(rb) == 0 {
		// A non-200 with no body is a refusal we cannot classify as pending;
		// report it rather than polling forever.
		return nil, fmt.Errorf("device token endpoint returned %s", resp.Status), false
	}

	var dr struct {
		Error             flexError `json:"error"`
		ErrorMessage      string    `json:"error_description"`
		AccessToken       string    `json:"access_token"`
		RefreshToken      string    `json:"refresh_token"`
		IDToken           string    `json:"id_token"`
		TokenType         string    `json:"token_type"`
		Scope             string    `json:"scope"`
		AuthorizationCode string    `json:"authorization_code"`
		CodeVerifier      string    `json:"code_verifier"`
		ExpiresIn         flexInt   `json:"expires_in"`
		Interval          flexInt   `json:"interval"`
	}
	if err := json.Unmarshal(rb, &dr); err != nil {
		return nil, fmt.Errorf("parse device poll response: %w", err), false
	}

	// errorText combines the flexible error code with any top-level or
	// nested description for the terminal error message.
	errCode := dr.Error.Code
	errText := firstNonEmpty(errCode, dr.ErrorMessage, dr.Error.Message)

	switch {
	case dr.AccessToken != "":
		tokenType := dr.TokenType
		if tokenType == "" {
			tokenType = "Bearer"
		}
		return &tokenResponse{
			AccessToken:  dr.AccessToken,
			RefreshToken: dr.RefreshToken,
			IDToken:      dr.IDToken,
			TokenType:    tokenType,
			Scope:        dr.Scope,
			ExpiresIn:    int64(dr.ExpiresIn),
		}, nil, false
	case dr.AuthorizationCode != "":
		// ChatGPT-style: exchange the authorization code afterwards
		pl.AuthorizedCode = dr.AuthorizationCode
		pl.PollVerifier = dr.CodeVerifier
		return &tokenResponse{}, nil, true
	// "authorization_pending" is the RFC 8628 code; OpenAI's device flow
	// uses the namespaced "deviceauth_authorization_pending". Both keep
	// polling — the reference client treats the namespaced one as pending.
	case errCode == "authorization_pending" || errCode == "deviceauth_authorization_pending":
		return nil, nil, false
	case errCode == "slow_down":
		// RFC 8628: signal pollDevice to increase the poll interval. A provider
		// that names the new minimum interval wins over the client's own.
		return nil, &slowDownError{interval: int(dr.Interval)}, false
	case errCode == "expired_token":
		return nil, fmt.Errorf("device code expired"), false
	default:
		if errCode != "" {
			return nil, fmt.Errorf("device poll error: %s", errText), false
		}
		return nil, nil, false
	}
}

// deviceExchangeForm builds the form to exchange a device-flow
// authorization code (ChatGPT quirk: it uses an authorization_code grant).
func deviceExchangeForm(p *Provider, pl *pendingLogin, tr *tokenResponse) url.Values {
	f := url.Values{}
	f.Set("grant_type", "authorization_code")
	f.Set("code", pl.AuthorizedCode)
	if p.ClientID != "" {
		f.Set("client_id", p.ClientID)
	}
	if verifier := pl.PollVerifier; verifier != "" {
		f.Set("code_verifier", verifier)
	} else if tr != nil && tr.CodeVerifier != "" {
		f.Set("code_verifier", tr.CodeVerifier)
	}
	if p.DeviceExchangeRedirect != "" {
		f.Set("redirect_uri", p.DeviceExchangeRedirect)
	}
	return f
}

// isTerminalDeviceError reports whether a device-poll error should abort the
// login rather than keep polling. Only the known non-terminal states
// (authorization_pending and OpenAI's namespaced
// deviceauth_authorization_pending, plus slow_down) keep polling; every other
// error is treated as terminal. In particular, a provider error code that is
// neither of those (e.g. access_denied, or any novel code) fails the login
// with the provider's message rather than silently polling until the
// device-code deadline — that is strictly better than the prior behavior, in
// which an object-shaped error broke parsing and killed the login with a
// confusing "cannot unmarshal" message.
func isTerminalDeviceError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	switch msg {
	case "authorization_pending", "deviceauth_authorization_pending", "slow_down":
		return false
	}
	return true
}
