package netguard

import (
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/redact"
)

const (
	// DefaultMaxErrorBodyBytes limits error response body reads from upstream LLM APIs (64 KiB).
	DefaultMaxErrorBodyBytes int64 = 64 * 1024
	// DefaultMaxResponseBodyBytes limits non-streaming response body reads (4 MiB).
	DefaultMaxResponseBodyBytes int64 = 4 * 1024 * 1024
	// DefaultMaxErrorMessageBytes caps sanitized error messages surfaced to callers/logs (512 B).
	DefaultMaxErrorMessageBytes = 512
)

// RedactSecrets scrubs API keys, Bearer/Basic tokens, JWTs, PEM private keys,
// URI/JDBC credentials, sensitive key-value pairs, and APIS v1: ciphertext strings
// from input before logging or surfacing upstream error messages.
func RedactSecrets(input string) string {
	return redact.RedactSecrets(input)
}

// TruncateUTF8 truncates s to at most maxBytes without splitting multi-byte UTF-8 runes.
// If truncated and maxBytes > 3, it appends "..." while still staying within maxBytes.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}

	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}

	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// RedactAndTruncate redacts secrets first (so truncated boundary fragments never leak
// partial keys/tokens) and then safely truncates on UTF-8 rune boundaries to maxBytes.
// When maxBytes <= 0, DefaultMaxErrorMessageBytes (512) is used.
func RedactAndTruncate(input string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxErrorMessageBytes
	}
	redacted := RedactSecrets(input)
	return TruncateUTF8(redacted, maxBytes)
}

// SanitizeURL removes userinfo, query parameters, and fragments from rawURL for safe logging.
func SanitizeURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return RedactSecrets(trimmed)
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return RedactSecrets(u.String())
}

// ReadLimitedBody reads up to maxBytes from r and reports whether additional bytes were truncated.
func ReadLimitedBody(r io.Reader, maxBytes int64) ([]byte, bool, error) {
	if r == nil {
		return nil, false, nil
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxErrorBodyBytes
	}
	limited := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, false, fmt.Errorf("read limited body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}
