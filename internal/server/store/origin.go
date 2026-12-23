package store

import (
	"net"
	"net/url"
	"strings"
	"time"
)

// ProviderOAuthMutation specifies how an atomic provider config update handles
// persisted OAuth credential columns in the same SQLite transaction.
type ProviderOAuthMutation string

const (
	// ProviderOAuthKeep preserves existing OAuth columns untouched.
	ProviderOAuthKeep ProviderOAuthMutation = "keep"
	// ProviderOAuthClear clears OAuth columns and increments oauth_version.
	ProviderOAuthClear ProviderOAuthMutation = "clear"
	// ProviderOAuthReplace writes new OAuth columns and increments oauth_version.
	ProviderOAuthReplace ProviderOAuthMutation = "replace"
)

// ProviderConfigUpdateParams describes an atomic transactional update to an
// LLMProvider row, combining config columns, optional base_url write, optional
// api_key_encrypted + api_key_bound_origin write, CAS guards, and optional OAuth
// credential clear/replace in one SQLite transaction.
type ProviderConfigUpdateParams struct {
	Provider                *LLMProvider
	UpdateBaseURL           bool
	UpdateAPIKey            bool
	ExpectedBaseURL         string
	ExpectedAPIKeyEncrypted *string
	ExpectedOAuthVersion    *int64
	OAuthMutation           ProviderOAuthMutation
	OAuthTokensEncrypted    string
	OAuthAccountID          string
	OAuthExpiresAt          *time.Time
}

// NormalizeBaseURLOrigin returns a canonical "scheme://host:port" origin string
// (with lowercased scheme/host, trimmed trailing DNS dot, and explicit default
// port 80/443), or "" if raw is not a valid http(s) URL with a non-empty host.
func NormalizeBaseURLOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.ToLower(strings.TrimRight(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// IsSameOriginBaseURL reports whether two http(s) base URLs share the exact
// same canonical origin (scheme, normalized hostname, effective port).
func IsSameOriginBaseURL(rawA, rawB string) bool {
	origA := NormalizeBaseURLOrigin(rawA)
	origB := NormalizeBaseURLOrigin(rawB)
	return origA != "" && origA == origB
}
