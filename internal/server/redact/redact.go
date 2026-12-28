package redact

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// RedactedPlaceholder is the canonical inline replacement for scrubbed secrets.
	RedactedPlaceholder = "[REDACTED]"
	// RedactedPrivateKeyPlaceholder replaces scrubbed PEM private key blocks.
	RedactedPrivateKeyPlaceholder = "[REDACTED_PRIVATE_KEY]"
)

var (
	// 1. Multi-line or inline PEM private key blocks (complete and truncated/unclosed).
	rePEMPrivateKey         = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMPrivateKeyUnclosed = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:\r?\n(?:Proc-Type:[^\r\n]*|DEK-Info:[^\r\n]*|[A-Za-z0-9+/= \t]{16,}))*`)

	// 2. URI userinfo credentials (e.g. postgres://user:pass@host, redis://:pass@host,
	//    jdbc:postgresql://user:pass@host) and Oracle JDBC thin/oci user/pass@host.
	reURICredential  = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]{1,20}://)([^/\s:@"'` + "`" + `<>]*):([^\s@/"'` + "`" + `<>]+)@`)
	reJDBCOracleCred = regexp.MustCompile(`(?i)\b(jdbc:oracle:(?:thin|oci|oci8):)([^/\s@"'` + "`" + `<>:]+)/([^\s@"'` + "`" + `<>]+)@`)

	// 3. HTTP Authorization headers (Bearer / Basic) and standalone Bearer / Basic credentials.
	//    Brackets/quotes/delimiters are excluded from token classes so redaction is idempotent
	//    and preserves surrounding JSON/log structure.
	reAuthHeader      = regexp.MustCompile(`(?i)((?:proxy-)?authorization[ \t]*[:=][ \t]*["']?(?:Bearer|Basic)[ \t]+)([^\s"'` + "`" + `,;()\[\]{}]+)`)
	reBearerToken     = regexp.MustCompile(`(?i)\b(Bearer)[ \t]+([^\s"'` + "`" + `,;()\[\]{}]+)`)
	reStandaloneBasic = regexp.MustCompile(`(?i)\b(Basic)[ \t]+([A-Za-z0-9+/=_-]{4,})`)

	// 4. JWT tokens (header.payload.signature starting with eyJ...).
	reJWT = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`)

	// 5. Common cloud / platform API keys and tokens.
	reAnthropicKey = regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{6,}`)
	reOpenAIKey    = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{6,}`)
	reGoogleAPIKey = regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{12,}`)
	reGitHubPAT    = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{10,}`)
	reGitHubFine   = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{10,}`)
	reGitLabPAT    = regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{10,}`)
	reAWSAccessKey = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	reSlackToken   = regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}`)

	// 6. APIS AES-256-GCM ciphertext prefix (v1:<base64>).
	reCiphertextV1 = regexp.MustCompile(`\bv1:[A-Za-z0-9+/=_-]{6,}`)

	// 7. Sensitive key-value pairs in logfmt, env, INI, query strings, YAML, and JSON.
	//    Matches keys ending in password/passwd/pwd/secret/token/api_key/etc.
	//    Unquoted values stop before brackets/delimiters so [REDACTED] is never re-matched.
	reKVSecret = regexp.MustCompile(
		`(?i)((?:["']?(?:[a-z0-9_-]*[_-])?(?:password|passwd|pwd|secret|api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|id[_-]?token|session[_-]?token|api[_-]?token|bearer[_-]?token|service[_-]?token|csrf[_-]?token|private[_-]?key|secret[_-]?key|signing[_-]?key|encryption[_-]?key|master[_-]?key|token)["']?)[ \t]*[:=][ \t]*)(?:"([^"\r\n]+)"|'([^'\r\n]+)'|([^\s"',;&(){}\[\]<>]+))`,
	)
)

// RedactText scrubs credentials and private keys from input, returning the redacted
// text and the total number of redactions performed. Calling RedactText a second time
// on its own output is strictly idempotent and returns count == 0.
func RedactText(input string) (string, int) {
	if input == "" {
		return "", 0
	}

	out := input
	total := 0

	// 1. PEM private key blocks (fast-pathed when marker absent).
	if strings.Contains(out, "PRIVATE KEY-----") {
		var n int
		out, n = replaceAllCounting(out, rePEMPrivateKey, RedactedPrivateKeyPlaceholder)
		total += n
		if strings.Contains(out, "PRIVATE KEY-----") {
			out, n = replaceAllCounting(out, rePEMPrivateKeyUnclosed, RedactedPrivateKeyPlaceholder)
			total += n
		}
	}

	// 2. URI / JDBC credentials.
	if strings.Contains(out, "://") {
		var n int
		out, n = replaceURICredentials(out)
		total += n
	}
	if strings.Contains(out, "jdbc:oracle:") || strings.Contains(out, "JDBC:ORACLE:") || strings.Contains(strings.ToLower(out), "jdbc:oracle:") {
		var n int
		out, n = replaceJDBCOracleCredentials(out)
		total += n
	}

	// 3. HTTP Authorization (Bearer / Basic) and standalone Bearer / Basic.
	var n int
	out, n = replaceAuthHeaders(out)
	total += n
	out, n = replaceBearerTokens(out)
	total += n
	out, n = replaceStandaloneBasic(out)
	total += n

	// 4. JWT tokens.
	if strings.Contains(out, "eyJ") {
		out, n = replaceAllCounting(out, reJWT, RedactedPlaceholder)
		total += n
	}

	// 5. Common API keys (order matters: sk-ant- before sk-).
	out, n = replaceAllCounting(out, reAnthropicKey, RedactedPlaceholder)
	total += n
	out, n = replaceAllCounting(out, reOpenAIKey, RedactedPlaceholder)
	total += n
	out, n = replaceAllCounting(out, reGoogleAPIKey, RedactedPlaceholder)
	total += n
	out, n = replaceAllCounting(out, reGitHubPAT, RedactedPlaceholder)
	total += n
	out, n = replaceAllCounting(out, reGitHubFine, RedactedPlaceholder)
	total += n
	out, n = replaceAllCounting(out, reGitLabPAT, RedactedPlaceholder)
	total += n
	out, n = replaceAllCounting(out, reAWSAccessKey, RedactedPlaceholder)
	total += n
	out, n = replaceAllCounting(out, reSlackToken, RedactedPlaceholder)
	total += n

	// 6. APIS v1: ciphertext.
	if strings.Contains(out, "v1:") {
		out, n = replaceAllCounting(out, reCiphertextV1, RedactedPlaceholder)
		total += n
	}

	// 7. Sensitive key-value pairs.
	out, n = replaceKVSecrets(out)
	total += n

	return out, total
}

// RedactSecrets scrubs credentials from input and returns only the redacted string.
func RedactSecrets(input string) string {
	out, _ := RedactText(input)
	return out
}

func isAlreadyRedacted(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return true
	}
	if len(trimmed) >= 2 &&
		((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') ||
			(trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "[REDACTED") && strings.HasSuffix(trimmed, "]") {
		return true
	}
	return false
}

func isNonSecretLiteral(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "true", "false", "null", "nil", "none", "undefined":
		return true
	default:
		return false
	}
}

func replaceAllCounting(s string, re *regexp.Regexp, repl string) (string, int) {
	locs := re.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, loc := range locs {
		b.WriteString(s[last:loc[0]])
		b.WriteString(repl)
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String(), len(locs)
}

func replaceURICredentials(s string) (string, int) {
	locs := reURICredential.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, loc := range locs {
		pass := s[loc[6]:loc[7]]
		if isAlreadyRedacted(pass) {
			continue
		}
		b.WriteString(s[last:loc[6]])
		b.WriteString(RedactedPlaceholder)
		last = loc[7]
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func replaceJDBCOracleCredentials(s string) (string, int) {
	locs := reJDBCOracleCred.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, loc := range locs {
		pass := s[loc[6]:loc[7]]
		if isAlreadyRedacted(pass) {
			continue
		}
		b.WriteString(s[last:loc[6]])
		b.WriteString(RedactedPlaceholder)
		last = loc[7]
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func replaceAuthHeaders(s string) (string, int) {
	locs := reAuthHeader.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, loc := range locs {
		token := s[loc[4]:loc[5]]
		if isAlreadyRedacted(token) {
			continue
		}
		b.WriteString(s[last:loc[4]])
		b.WriteString(RedactedPlaceholder)
		last = loc[5]
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func replaceBearerTokens(s string) (string, int) {
	locs := reBearerToken.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, loc := range locs {
		token := s[loc[4]:loc[5]]
		if isAlreadyRedacted(token) {
			continue
		}
		b.WriteString(s[last:loc[4]])
		b.WriteString(RedactedPlaceholder)
		last = loc[5]
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func replaceStandaloneBasic(s string) (string, int) {
	locs := reStandaloneBasic.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, loc := range locs {
		token := s[loc[4]:loc[5]]
		if isAlreadyRedacted(token) || !looksLikeBasicAuthBase64(token) {
			continue
		}
		b.WriteString(s[last:loc[4]])
		b.WriteString(RedactedPlaceholder)
		last = loc[5]
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

// looksLikeBasicAuthBase64 checks whether token decodes as base64 to a printable
// "user:pass" (or ":pass") credential string, avoiding false positives on English
// prose such as "Basic authentication failed".
func looksLikeBasicAuthBase64(token string) bool {
	if len(token) < 4 {
		return false
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		decoded, err := enc.DecodeString(token)
		if err != nil || len(decoded) < 2 {
			continue
		}
		if !utf8.Valid(decoded) {
			continue
		}
		text := string(decoded)
		colonIdx := strings.IndexByte(text, ':')
		if colonIdx < 0 || colonIdx == len(text)-1 {
			continue
		}
		printable := true
		for _, r := range text {
			if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
				printable = false
				break
			}
		}
		if printable {
			return true
		}
	}
	return false
}

func replaceKVSecrets(s string) (string, int) {
	locs := reKVSecret.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, loc := range locs {
		matchStart := loc[0]
		// Reject filesystem path segments such as "/var/run/.../token: permission denied"
		// or "C:\app\secret: not found".
		if matchStart > 0 {
			prev := s[matchStart-1]
			if prev == '/' || prev == '\\' {
				continue
			}
			// Reject mid-word matches when key does not start with a quote.
			first := s[matchStart]
			if first != '"' && first != '\'' && isIdentByte(prev) {
				continue
			}
		}

		// Determine which value capture group matched: 2=double-quoted, 3=single-quoted, 4=unquoted.
		valStart, valEnd := -1, -1
		switch {
		case loc[4] >= 0:
			valStart, valEnd = loc[4], loc[5]
		case loc[6] >= 0:
			valStart, valEnd = loc[6], loc[7]
		case loc[8] >= 0:
			valStart, valEnd = loc[8], loc[9]
		default:
			continue
		}

		val := s[valStart:valEnd]
		if isAlreadyRedacted(val) || isNonSecretLiteral(val) {
			continue
		}

		b.WriteString(s[last:valStart])
		b.WriteString(RedactedPlaceholder)
		last = valEnd
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func isIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '_'
}
