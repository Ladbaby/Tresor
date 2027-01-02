package engine

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"tresor/internal/oauth"
)

// tokenRenewer is implemented by the OAuth manager (and by test doubles that
// want to exercise the renewal path). It is separate from TokenResolver so a
// resolver that cannot renew still works — the engine then reports the
// provider's 401 instead of pretending to recover.
type tokenRenewer interface {
	RenewToken(downstreamID string) (token string, extraHeaders map[string]string, err error)
}

// renewOAuthToken asks the token manager for a fresh access token after the
// provider rejected the current one. A manager that cannot force a renewal
// yields the generic transient error so the caller reports a 503 rather than
// replaying a rejected token.
func (e *Engine) renewOAuthToken(downstreamID string) (string, map[string]string, error) {
	tm := e.getTokenManager()
	if tm == nil {
		return "", nil, fmt.Errorf("%w: no oauth manager", oauth.ErrTransientRefresh)
	}
	renewer, ok := tm.(tokenRenewer)
	if !ok {
		return "", nil, fmt.Errorf("%w: token renewal is not supported by this manager", oauth.ErrTransientRefresh)
	}
	return renewer.RenewToken(downstreamID)
}

// drainUpstreamError reads a bounded amount of an error response body so the
// log and the client message can say what the provider objected to. The body
// is untrusted text; it is trimmed and length-capped here.
func drainUpstreamError(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil {
		return ""
	}
	said := strings.Join(strings.Fields(strings.ToValidUTF8(string(body), " ")), " ")
	if len(said) > 300 {
		said = said[:300] + "..."
	}
	return said
}

// renewFailureStatus maps a failed renewal to the status the client sees. A
// transient token-endpoint failure is worth retrying; a credential the provider
// refused outright needs a fresh sign-in.
func renewFailureStatus(err error) int {
	if errors.Is(err, oauth.ErrTransientRefresh) {
		return http.StatusServiceUnavailable
	}
	return http.StatusUnauthorized
}

// renewFailureMessage is the client-facing message for a failed renewal. It
// names what the provider said without inventing advice that does not apply.
func renewFailureMessage(err error, said string) string {
	if errors.Is(err, oauth.ErrTransientRefresh) {
		return "provider rejected the access token and token renewal is temporarily unavailable — please retry"
	}
	msg := "provider rejected the access token and it could not be renewed — reconnect the provider in the Tresor dashboard (Providers tab)"
	if said != "" {
		msg += ": " + said
	}
	return msg
}
