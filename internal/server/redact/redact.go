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
	// 1. URI scheme and Oracle JDBC prefix anchors (parsed by authority-aware scanners).
	//    Note: PEM private key BEGIN/END markers are scanned by a zero-regex O(n) state machine.
	reURISchemeAnchor  = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]{1,20}://`)
	reJDBCOracleAnchor = regexp.MustCompile(`(?i)\bjdbc:oracle:(?:thin|oci|oci8):`)

	// 3. Telegram bot paths / raw bot tokens and Feishu webhook hook paths (unified with notify).
	reTelegramBotPath  = regexp.MustCompile(`/bot[0-9]+:[A-Za-z0-9_-]+`)
	reTelegramRawToken = regexp.MustCompile(`\b[0-9]{6,}:[A-Za-z0-9_-]{16,}\b`)
	reFeishuHookPath   = regexp.MustCompile(`(/open-apis/bot/v2/hook/)([^/\s"'?]+)`)

	// 4. HTTP Authorization headers (Bearer / Basic) and standalone Bearer / Basic credentials.
	//    Brackets/quotes/delimiters are excluded from token classes so redaction is idempotent
	//    and preserves surrounding JSON/log structure.
	reAuthHeader      = regexp.MustCompile(`(?i)((?:proxy-)?authorization[ \t]*[:=][ \t]*["']?(?:Bearer|Basic)[ \t]+)([^\s"'` + "`" + `,;()\[\]{}]+)`)
	reBearerToken     = regexp.MustCompile(`(?i)\b(Bearer)[ \t]+([^\s"'` + "`" + `,;()\[\]{}]+)`)
	reStandaloneBasic = regexp.MustCompile(`(?i)\b(Basic)[ \t]+([A-Za-z0-9+/=_-]{4,})`)

	// 5. JWT tokens (header.payload.signature starting with eyJ...).
	reJWT = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`)

	// 6. Common cloud / platform API keys and tokens.
	reAnthropicKey = regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{6,}`)
	reOpenAIKey    = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{6,}`)
	reGoogleAPIKey = regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{12,}`)
	reGitHubPAT    = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{10,}`)
	reGitHubFine   = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{10,}`)
	reGitLabPAT    = regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{10,}`)
	reAWSAccessKey = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	reSlackToken   = regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}`)

	// 7. APIS AES-256-GCM ciphertext prefix (v1:<base64>).
	reCiphertextV1 = regexp.MustCompile(`\bv1:[A-Za-z0-9+/=_-]{6,}`)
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
	var n int

	// 1. PEM private key state machine (handles complete, flattened, literal-\n, unclosed, short-wrapped, blank-line).
	if strings.Contains(out, "PRIVATE KEY-----") {
		out, n = replacePEMPrivateKeys(out)
		total += n
	}

	// 2. URI / JDBC credentials (uses last '@' in authority so passwords with '/', '@', '\'' are scrubbed intact).
	if strings.Contains(out, "://") {
		out, n = replaceURICredentials(out)
		total += n
	}
	if containsFoldASCII(out, "jdbc:oracle:") {
		out, n = replaceJDBCOracleCredentials(out)
		total += n
	}

	// 3. Telegram bot paths / raw tokens and Feishu webhook hook tokens.
	if strings.Contains(out, "/bot") {
		out, n = replaceAllCounting(out, reTelegramBotPath, "/bot"+RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "/open-apis/bot/v2/hook/") {
		out, n = replaceFeishuHookPaths(out)
		total += n
	}
	if strings.Contains(out, ":") {
		out, n = replaceAllCounting(out, reTelegramRawToken, RedactedPlaceholder)
		total += n
	}

	// 4. HTTP Authorization (Bearer / Basic) and standalone Bearer / Basic.
	if strings.ContainsAny(out, ":=") && containsFoldASCII(out, "authorization") {
		out, n = replaceAuthHeaders(out)
		total += n
	}
	if containsFoldASCII(out, "bearer") {
		out, n = replaceBearerTokens(out)
		total += n
	}
	if containsFoldASCII(out, "basic") {
		out, n = replaceStandaloneBasic(out)
		total += n
	}

	// 5. JWT tokens.
	if strings.Contains(out, "eyJ") {
		out, n = replaceAllCounting(out, reJWT, RedactedPlaceholder)
		total += n
	}

	// 6. Common API keys (order matters: sk-ant- before sk-).
	if strings.Contains(out, "sk-ant-") {
		out, n = replaceAllCounting(out, reAnthropicKey, RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "sk-") {
		out, n = replaceAllCounting(out, reOpenAIKey, RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "AIza") {
		out, n = replaceAllCounting(out, reGoogleAPIKey, RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "gh") {
		out, n = replaceAllCounting(out, reGitHubPAT, RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "github_pat_") {
		out, n = replaceAllCounting(out, reGitHubFine, RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "glpat-") {
		out, n = replaceAllCounting(out, reGitLabPAT, RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "AKIA") {
		out, n = replaceAllCounting(out, reAWSAccessKey, RedactedPlaceholder)
		total += n
	}
	if strings.Contains(out, "xox") {
		out, n = replaceAllCounting(out, reSlackToken, RedactedPlaceholder)
		total += n
	}

	// 7. APIS v1: ciphertext.
	if strings.Contains(out, "v1:") {
		out, n = replaceAllCounting(out, reCiphertextV1, RedactedPlaceholder)
		total += n
	}

	// 8. XML elements and attributes (<password>...</password>, <property name="password" value="..."/>).
	if strings.Contains(out, "<") {
		out, n = replaceXMLSecrets(out)
		total += n
	}

	// 9. Sensitive key-value pairs (env, logfmt, INI, query params, JSON escaped strings, YAML block scalars).
	if strings.ContainsAny(out, ":=") {
		out, n = replaceKVSecrets(out)
		total += n
	}

	return out, total
}

func containsFoldASCII(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	c0Lower := lowerNeedle[0]
	c0Upper := c0Lower
	if c0Lower >= 'a' && c0Lower <= 'z' {
		c0Upper = c0Lower - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != c0Lower && c != c0Upper {
			continue
		}
		if strings.EqualFold(s[i:i+n], lowerNeedle) {
			return true
		}
	}
	return false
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

func replaceFeishuHookPaths(s string) (string, int) {
	locs := reFeishuHookPath.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, loc := range locs {
		tok := s[loc[4]:loc[5]]
		if isAlreadyRedacted(tok) {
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

// ============================================================================
// 1. PEM Private Key State Machine (H-02)
// ============================================================================

func replacePEMPrivateKeys(s string) (string, int) {
	var b strings.Builder
	last := 0
	pos := 0
	count := 0

	for pos < len(s) {
		beginStart, headerEnd, ok := findNextPEMBegin(s, pos)
		if !ok {
			break
		}
		blockEnd := consumePEMPrivateKeyBlock(s, headerEnd)

		if count == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:beginStart])
		b.WriteString(RedactedPrivateKeyPlaceholder)
		last = blockEnd
		pos = blockEnd
		count++
	}

	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func matchPEMMarkerPrefix(s string, idx int, prefix string) (int, bool) {
	const (
		suffix      = "PRIVATE KEY-----"
		maxLabelLen = 64
	)
	if !strings.HasPrefix(s[idx:], prefix) {
		return 0, false
	}
	p := idx + len(prefix)
	limit := p + maxLabelLen
	if limit > len(s) {
		limit = len(s)
	}
	for p <= limit {
		if strings.HasPrefix(s[p:], suffix) {
			return p + len(suffix), true
		}
		if p == limit {
			return 0, false
		}
		c := s[p]
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ' ' {
			p++
			continue
		}
		return 0, false
	}
	return 0, false
}

func findNextPEMBegin(s string, pos int) (int, int, bool) {
	const prefix = "-----BEGIN "
	for pos < len(s) {
		rel := strings.Index(s[pos:], prefix)
		if rel < 0 {
			return 0, 0, false
		}
		start := pos + rel
		if end, ok := matchPEMMarkerPrefix(s, start, prefix); ok {
			return start, end, true
		}
		pos = start + len(prefix)
	}
	return 0, 0, false
}

// consumePEMPrivateKeyBlock advances from immediately after `-----BEGIN ... PRIVATE KEY-----`
// across flattened inline base64, literal `\n` / `\r\n` escaped blocks, and multi-line blocks
// (including Proc-Type/DEK-Info headers, short-wrapped lines, blank lines after header, and
// truncated/unclosed blocks), stopping right after a matching END marker or at the first
// non-private-key boundary.
func consumePEMPrivateKeyBlock(s string, headerEnd int) int {
	if headerEnd >= len(s) {
		return headerEnd
	}

	// Case A: Literal escaped newline (`\n` or `\r\n`) immediately after header.
	if hasLiteralNewlineAt(s, headerEnd) {
		return consumePEMLiteralNewlineBlock(s, headerEnd)
	}

	// Case B: Flattened on the same line (e.g. `-----BEGIN RSA PRIVATE KEY-----MIIE...`).
	cur := headerEnd
	// Allow optional horizontal spaces right after header if followed by base64 or END.
	wsEnd := cur
	for wsEnd < len(s) && (s[wsEnd] == ' ' || s[wsEnd] == '\t') {
		wsEnd++
	}
	if wsEnd < len(s) && s[wsEnd] != '\r' && s[wsEnd] != '\n' {
		if endOffset, ok := consumePEMInlineBody(s, wsEnd, wsEnd > headerEnd); ok {
			cur = endOffset
			// If inline body ended with an explicit END marker, we're done.
			if strings.HasSuffix(s[headerEnd:cur], "PRIVATE KEY-----") {
				return cur
			}
			// If followed by literal \n, continue consuming literal-newline segments.
			if hasLiteralNewlineAt(s, cur) {
				return consumePEMLiteralNewlineBlock(s, cur)
			}
			// If followed by real newline, continue consuming multi-line body.
			if cur < len(s) && (s[cur] == '\r' || s[cur] == '\n') {
				return consumePEMMultilineBlock(s, cur)
			}
			return cur
		}
		// Not base64 or END on this line (e.g., `-----BEGIN ...-----` followed by closing quote `"` or unrelated prose).
		return headerEnd
	}

	// Case C: Real newline after header -> multi-line PEM scanner.
	if wsEnd < len(s) && (s[wsEnd] == '\r' || s[wsEnd] == '\n') {
		return consumePEMMultilineBlock(s, wsEnd)
	}
	return headerEnd
}

// matchPEMEndPrefix matches `-----END [A-Z0-9 ]*PRIVATE KEY-----` strictly anchored
// at s[idx:], bounded to O(1) (at most 64 label bytes) so it never scans the remaining
// suffix of s (fixes R2-M-02 O(n^2) CPU DoS).
func matchPEMEndPrefix(s string, idx int) (int, bool) {
	return matchPEMMarkerPrefix(s, idx, "-----END ")
}

// findPEMEndInSlice locates the first `-----END [A-Z0-9 ]*PRIVATE KEY-----` within a
// single line or literal-newline segment in strictly linear O(len(slice)) time.
func findPEMEndInSlice(slice string) (int, int, bool) {
	pos := 0
	for pos < len(slice) {
		rel := strings.Index(slice[pos:], "-----END ")
		if rel < 0 {
			return 0, 0, false
		}
		start := pos + rel
		if end, ok := matchPEMEndPrefix(slice, start); ok {
			return start, end, true
		}
		pos = start + len("-----END ")
	}
	return 0, 0, false
}

func hasLiteralNewlineAt(s string, idx int) bool {
	if idx+1 < len(s) && s[idx] == '\\' && s[idx+1] == 'n' {
		return true
	}
	if idx+3 < len(s) && s[idx] == '\\' && s[idx+1] == 'r' && s[idx+2] == '\\' && s[idx+3] == 'n' {
		return true
	}
	return false
}

func skipLiteralNewlineAt(s string, idx int) int {
	if idx+3 < len(s) && s[idx] == '\\' && s[idx+1] == 'r' && s[idx+2] == '\\' && s[idx+3] == 'n' {
		return idx + 4
	}
	if idx+1 < len(s) && s[idx] == '\\' && s[idx+1] == 'n' {
		return idx + 2
	}
	return idx
}

func consumePEMInlineBody(s string, start int, afterWhitespace bool) (int, bool) {
	if start >= len(s) {
		return start, false
	}
	if endIdx, ok := matchPEMEndPrefix(s, start); ok {
		return endIdx, true
	}
	if !isBase64Byte(s[start]) {
		return start, false
	}
	if afterWhitespace && looksLikeNewKVOrProse(s, start) {
		return start, false
	}
	i := start
	for i < len(s) {
		if isBase64Byte(s[i]) {
			i++
			continue
		}
		// Check for inline `-----END ... PRIVATE KEY-----` right after base64.
		if s[i] == '-' {
			if endIdx, ok := matchPEMEndPrefix(s, i); ok {
				return endIdx, true
			}
		}
		// Allow single/multiple horizontal spaces if immediately followed by more base64 or END.
		if s[i] == ' ' || s[i] == '\t' {
			j := i
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			if j < len(s) {
				if endIdx, ok := matchPEMEndPrefix(s, j); ok {
					return endIdx, true
				}
				if isBase64Byte(s[j]) && !looksLikeNewKVOrProse(s, j) {
					i = j
					continue
				}
			}
		}
		break
	}
	if i == start {
		return start, false
	}
	// Avoid eating a short standalone non-base64 word if nothing PEM-like followed.
	chunk := s[start:i]
	if len(chunk) < 4 && !strings.Contains(chunk, "=") {
		return start, false
	}
	return i, true
}

func looksLikeNewKVOrProse(s string, idx int) bool {
	// If the token starting at idx is followed by `=` or `:` (like `host=db-01`), it's a new log field, not PEM base64.
	j := idx
	for j < len(s) && isIdentByte(s[j]) {
		j++
	}
	if j > idx && j < len(s) && (s[j] == ':' || (s[j] == '=' && j+1 < len(s) && s[j+1] != '=' && isIdentByte(s[j+1]))) {
		return true
	}
	return false
}

func consumePEMLiteralNewlineBlock(s string, start int) int {
	lastConsumed := start
	cur := start
	blankRun := 0

	for cur < len(s) && hasLiteralNewlineAt(s, cur) {
		segStart := skipLiteralNewlineAt(s, cur)
		// Find end of this literal-newline segment (stop at next literal \n, \r\n, real \r/\n, unescaped quote, or EOF).
		segEnd := segStart
		for segEnd < len(s) {
			if hasLiteralNewlineAt(s, segEnd) {
				break
			}
			c := s[segEnd]
			if c == '\r' || c == '\n' || c == '"' || c == '\'' {
				break
			}
			// Escaped quote `\"` inside JSON terminates the string payload.
			if c == '\\' && segEnd+1 < len(s) && (s[segEnd+1] == '"' || s[segEnd+1] == '\'') {
				break
			}
			segEnd++
		}

		seg := s[segStart:segEnd]
		trimmed := strings.Trim(seg, " \t")

		if endStart, endEnd, ok := findPEMEndInSlice(seg); ok {
			prefix := strings.Trim(seg[:endStart], " \t")
			if prefix == "" || isPEMBodyChunk(prefix) {
				return segStart + endEnd
			}
		}
		if strings.HasPrefix(trimmed, "-----BEGIN ") {
			break
		}
		if trimmed == "" {
			blankRun++
			if blankRun > 2 {
				break
			}
			cur = segEnd
			continue
		}
		if isPEMHeaderLine(trimmed) || isPEMBodyChunk(trimmed) {
			blankRun = 0
			lastConsumed = segEnd
			cur = segEnd
			continue
		}
		break
	}
	return lastConsumed
}

func consumePEMMultilineBlock(s string, start int) int {
	lastConsumed := start
	cur := start
	blankRun := 0

	for cur < len(s) {
		// Advance past one real newline (`\r\n` or `\n` or `\r`).
		nlEnd := cur
		if nlEnd < len(s) && s[nlEnd] == '\r' {
			nlEnd++
		}
		if nlEnd < len(s) && s[nlEnd] == '\n' {
			nlEnd++
		}
		if nlEnd == cur {
			break
		}

		lineStart := nlEnd
		lineEnd := lineStart
		for lineEnd < len(s) && s[lineEnd] != '\r' && s[lineEnd] != '\n' {
			lineEnd++
		}
		line := s[lineStart:lineEnd]
		trimmed := strings.Trim(line, " \t")

		if endStart, endEnd, ok := findPEMEndInSlice(line); ok {
			prefix := strings.Trim(line[:endStart], " \t")
			if prefix == "" || isPEMBodyChunk(prefix) {
				return lineStart + endEnd
			}
		}
		if strings.HasPrefix(trimmed, "-----BEGIN ") {
			break
		}
		if trimmed == "" {
			blankRun++
			if blankRun > 2 {
				break
			}
			cur = lineEnd
			continue
		}
		if isPEMHeaderLine(trimmed) || isPEMBodyChunk(trimmed) {
			blankRun = 0
			lastConsumed = lineEnd
			cur = lineEnd
			continue
		}
		break
	}
	return lastConsumed
}

func isPEMHeaderLine(trimmed string) bool {
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "proc-type:") || strings.HasPrefix(lower, "dek-info:")
}

// isPEMBodyChunk returns true for any non-empty line consisting strictly of Base64
// characters with optional trailing '=' padding (at most 2 '=' at the end).
// Unlike the previous uppercase/digit heuristic, this consumes short-wrapped
// all-lowercase Base64 lines (e.g. "abcd", "efgh") while still rejecting mid-token
// '=' log fields (like "key=val") and separator lines ("====") (fixes R2-H-02).
func isPEMBodyChunk(trimmed string) bool {
	if len(trimmed) == 0 {
		return false
	}
	eqCount := 0
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c == '=' {
			eqCount++
			if eqCount > 2 {
				return false
			}
			continue
		}
		if eqCount > 0 {
			return false
		}
		if !isBase64DataByte(c) {
			return false
		}
	}
	return eqCount < len(trimmed)
}

func isBase64DataByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '+' || c == '/'
}

func isBase64Byte(c byte) bool {
	return isBase64DataByte(c) || c == '='
}

// ============================================================================
// 2. URI & Oracle JDBC Authority-Aware Scanners (H-03)
// ============================================================================

func replaceURICredentials(s string) (string, int) {
	locs := reURISchemeAnchor.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}

	var b strings.Builder
	last := 0
	count := 0

	for _, loc := range locs {
		schemeStart := loc[0]
		afterScheme := loc[1]
		if schemeStart < last {
			continue
		}
		// Scheme must begin at a word/delimiter boundary (allows `jdbc:postgresql://`).
		if schemeStart > 0 {
			prev := s[schemeStart-1]
			if isIdentByte(prev) || prev == '-' || prev == '.' {
				continue
			}
		}

		scheme := strings.ToLower(s[schemeStart : afterScheme-3])
		isWebScheme := scheme == "http" || scheme == "https" || scheme == "ws" || scheme == "wss"

		// R2-M-01: Dispatch strictly by scheme semantics:
		//   - HTTP(S) / WS(S): follow RFC 3986 strictly — inspect ONLY the authority
		//     section between `//` and the first `/`, `?`, `#`, or delimiter so `@`
		//     inside path/query (e.g. `https://host:8443/api/users/alice@example.com`)
		//     never triggers userinfo redaction.
		//   - Database / middleware connection strings (postgres, mysql, redis, mongodb,
		//     amqp, jdbc:*, etc.): keep last-'@' splitting across unencoded '/', '@', '\''
		//     in passwords so H-03 remains 100% closed.
		searchEnd := afterScheme
		for searchEnd < len(s) {
			c := s[searchEnd]
			if c <= ' ' || c == '"' || c == '`' || c == '<' || c == '>' ||
				c == ',' || c == ';' || c == ')' || c == ']' || c == '}' ||
				c == '?' || c == '#' {
				break
			}
			if isWebScheme && (c == '/' || c == '\'') {
				break
			}
			searchEnd++
		}
		segment := s[afterScheme:searchEnd]
		if segment == "" {
			continue
		}

		// Find the LAST '@' in segment that is followed by a plausible host start.
		atRel := findLastAuthorityAt(segment)
		if atRel <= 0 {
			continue
		}
		userinfo := segment[:atRel]
		colonRel := strings.IndexByte(userinfo, ':')
		if colonRel < 0 {
			continue
		}
		user := userinfo[:colonRel]
		pass := userinfo[colonRel+1:]
		if pass == "" || isAlreadyRedacted(pass) {
			continue
		}
		if !isValidURIUser(user) {
			continue
		}

		passStart := afterScheme + colonRel + 1
		passEnd := afterScheme + atRel
		if count == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:passStart])
		b.WriteString(RedactedPlaceholder)
		last = passEnd
		count++
	}

	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func findLastAuthorityAt(segment string) int {
	for i := len(segment) - 1; i > 0; i-- {
		if segment[i] != '@' {
			continue
		}
		if i+1 >= len(segment) {
			continue
		}
		next := segment[i+1]
		if (next >= 'A' && next <= 'Z') ||
			(next >= 'a' && next <= 'z') ||
			(next >= '0' && next <= '9') ||
			next == '[' {
			return i
		}
	}
	return -1
}

func isValidURIUser(user string) bool {
	for i := 0; i < len(user); i++ {
		c := user[i]
		if c <= ' ' || c == '/' || c == '\\' || c == '"' || c == '\'' || c == '`' || c == '<' || c == '>' {
			return false
		}
	}
	return true
}

func replaceJDBCOracleCredentials(s string) (string, int) {
	locs := reJDBCOracleAnchor.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}

	var b strings.Builder
	last := 0
	count := 0

	for _, loc := range locs {
		prefixEnd := loc[1]
		if prefixEnd < last || prefixEnd >= len(s) || s[prefixEnd] == '@' {
			continue
		}

		// Scan forward to token boundary; Oracle host may start with `//` or `(DESCRIPTION=...)`.
		searchEnd := prefixEnd
		for searchEnd < len(s) {
			c := s[searchEnd]
			if c <= ' ' || c == '"' || c == '`' || c == '<' || c == '>' ||
				c == ',' || c == ';' || c == ']' || c == '}' || c == '?' || c == '#' {
				break
			}
			searchEnd++
		}
		segment := s[prefixEnd:searchEnd]
		// Find the LAST '@' followed by a host, `//`, or `(`.
		atRel := -1
		for i := len(segment) - 1; i > 0; i-- {
			if segment[i] != '@' || i+1 >= len(segment) {
				continue
			}
			next := segment[i+1]
			if (next >= 'A' && next <= 'Z') ||
				(next >= 'a' && next <= 'z') ||
				(next >= '0' && next <= '9') ||
				next == '[' || next == '/' || next == '(' {
				atRel = i
				break
			}
		}
		if atRel <= 0 {
			continue
		}

		cred := segment[:atRel]
		slashRel := strings.IndexByte(cred, '/')
		if slashRel <= 0 {
			continue
		}
		user := cred[:slashRel]
		pass := cred[slashRel+1:]
		if pass == "" || isAlreadyRedacted(pass) || !isValidURIUser(user) || strings.Contains(user, ":") {
			continue
		}

		passStart := prefixEnd + slashRel + 1
		passEnd := prefixEnd + atRel
		if count == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:passStart])
		b.WriteString(RedactedPlaceholder)
		last = passEnd
		count++
	}

	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

// ============================================================================
// 4. Auth Headers & Bearer / Basic
// ============================================================================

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

// ============================================================================
// 8. Sensitive Key Classifier (H-01)
// ============================================================================

// isSensitiveKey normalizes rawKey by removing '_', '-', '.', and whitespace,
// lowercasing, and checking for sensitive credential roots across camelCase,
// PascalCase, UPPER_SNAKE, env prefixes (PGPASSWORD), and infix forms
// (AWS_SECRET_ACCESS_KEY), while excluding non-secret operational metrics.
func isSensitiveKey(rawKey string) bool {
	trimmed := strings.TrimSpace(rawKey)
	if len(trimmed) >= 2 &&
		((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') ||
			(trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	if trimmed == "" || len(trimmed) > 64 {
		return false
	}

	// Check normalized full key (also strip XML namespace prefix if present).
	if idx := strings.LastIndexByte(trimmed, ':'); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	norm := normalizeKeyIdentifier(trimmed)
	if norm == "" {
		return false
	}
	if hasNonSecretSuffix(norm) {
		return false
	}

	sensitiveSuffixes := []string{
		"password",
		"passwd",
		"pwd",
		"passphrase",
		"secret",
		"token",
		"apikey",
		"privatekey",
		"secretkey",
		"accesskey",
		"signingkey",
		"encryptionkey",
		"masterkey",
		"authkey",
		"clientsecret",
		"webhooksecret",
		"sharedsecret",
		"passcode",
		"credential",
		"credentials",
	}
	for _, suf := range sensitiveSuffixes {
		if strings.HasSuffix(norm, suf) {
			return true
		}
	}

	// Support sensitive roots appearing in the middle (e.g. AWS_SECRET_ACCESS_KEY, DB_PASSWORD_V2).
	sensitiveInfixes := []string{
		"password",
		"passwd",
		"secret",
		"privatekey",
		"apikey",
		"accesskey",
	}
	for _, inf := range sensitiveInfixes {
		if strings.Contains(norm, inf) {
			return true
		}
	}
	return false
}

func isSensitiveQueryParamKey(rawKey string) bool {
	switch strings.ToLower(strings.TrimSpace(rawKey)) {
	case "signature", "sign", "sig", "key", "auth":
		return true
	default:
		return false
	}
}

func normalizeKeyIdentifier(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == '-' || c == '.' || c == ' ' || c == '\t' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hasNonSecretSuffix(norm string) bool {
	excludedSuffixes := []string{
		"tokens",
		"count",
		"counts",
		"length",
		"len",
		"size",
		"bytes",
		"ttl",
		"timeout",
		"limit",
		"enabled",
		"disabled",
		"required",
		"mode",
		"format",
		"version",
		"type",
		"kind",
		"index",
		"offset",
		"total",
		"used",
		"remaining",
		"rate",
		"latency",
		"duration",
		"expires",
		"expiresat",
		"expiry",
		"age",
		"policy",
		"scheme",
		"method",
		"path",
		"file",
		"dir",
		"name",
		"header",
	}
	for _, suf := range excludedSuffixes {
		if len(norm) > len(suf) && strings.HasSuffix(norm, suf) {
			return true
		}
	}
	return false
}

// ============================================================================
// 8b. XML Elements & Attributes Scanner (H-01, R3-H-01, R3-M-02, R4-H-01)
// ============================================================================

type spanEdit struct {
	start int
	end   int
}

type xmlAttr struct {
	name     string
	valStart int
	valEnd   int
	endPos   int
}

type xmlOpenTagResult struct {
	tagName       string
	nameEnd       int
	attrs         []xmlAttr
	selfClosing   bool
	tagEnd        int
	foundClose    bool
	unclosedStart int
}

type xmlScanCache struct {
	noDoubleQuoteFrom int
	noSingleQuoteFrom int
	noCommentClose    bool
	noCDATAClose      bool
	noPIClose         bool
	deadAttrPos       map[int]struct{}
}

func xmlLocalName(name string) string {
	if idx := strings.LastIndexByte(name, ':'); idx >= 0 {
		return name[idx+1:]
	}
	return name
}

func isSensitiveXMLName(name string) bool {
	if local := xmlLocalName(name); local != "" && isSensitiveKey(local) {
		return true
	}
	return isSensitiveKey(name)
}

func isXMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func lineEndFrom(s string, pos int) int {
	end := pos
	for end < len(s) && s[end] != '\r' && s[end] != '\n' {
		end++
	}
	return end
}

// replaceXMLSecrets performs a single forward O(n) stack-based scan over XML tags.
// Normal mode tracks open outer ancestor tags and redacts sensitive attributes,
// including all non-empty attributes on sensitive elements (whether self-closing or
// non-self-closing) and extra non-identifier attributes on sensitive <property>
// containers (R4-H-01). Unclosed sensitive open tags fail closed to line end / EOF.
// Once a non-self-closing sensitive element opens, sensitive consumption mode treats
// its entire body (including nested tags, CDATA, comments, and all nested attributes)
// as opaque and replaces it with [REDACTED] at its depth-matched closing tag, at an
// enclosing outer ancestor's closing tag, or fail-closed through EOF (R3-H-01, R3-M-02).
func replaceXMLSecrets(s string) (string, int) {
	lastGT := strings.LastIndexByte(s, '>')

	var edits []spanEdit
	cache := xmlScanCache{
		noDoubleQuoteFrom: -1,
		noSingleQuoteFrom: -1,
	}
	var ancestorStack []string
	ancestorCount := make(map[string]int)

	pushAncestor := func(lowerName string) {
		ancestorStack = append(ancestorStack, lowerName)
		ancestorCount[lowerName]++
	}
	popToAncestor := func(lowerName string) bool {
		if ancestorCount[lowerName] == 0 {
			return false
		}
		for len(ancestorStack) > 0 {
			top := ancestorStack[len(ancestorStack)-1]
			ancestorStack = ancestorStack[:len(ancestorStack)-1]
			if ancestorCount[top] <= 1 {
				delete(ancestorCount, top)
			} else {
				ancestorCount[top]--
			}
			if top == lowerName {
				break
			}
		}
		return true
	}

	inSensitive := false
	sensitiveTag := ""
	sensitiveDepth := 0
	sensitiveBodyStart := 0

	emitSensitiveBody := func(bodyEnd int) {
		if bodyEnd <= sensitiveBodyStart {
			return
		}
		raw := s[sensitiveBodyStart:bodyEnd]
		if !isAlreadyRedacted(raw) && !isNonSecretLiteral(raw) {
			edits = append(edits, spanEdit{start: sensitiveBodyStart, end: bodyEnd})
		}
	}

	i := 0
	for i < len(s) {
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			break
		}
		tagStart := i + lt
		if tagStart+1 >= len(s) {
			break
		}

		// CDATA section: <![CDATA[...]]>
		if strings.HasPrefix(s[tagStart:], "<![CDATA[") {
			if !cache.noCDATAClose {
				endRel := strings.Index(s[tagStart+len("<![CDATA["):], "]]>")
				if endRel >= 0 {
					i = tagStart + len("<![CDATA[") + endRel + len("]]>")
					continue
				}
				cache.noCDATAClose = true
			}
			if inSensitive {
				// Unclosed CDATA inside sensitive element: fail-closed through EOF.
				i = len(s)
				break
			}
			i = tagStart + len("<![CDATA[")
			continue
		}

		// XML comment: <!--...-->
		if strings.HasPrefix(s[tagStart:], "<!--") {
			if !cache.noCommentClose {
				endRel := strings.Index(s[tagStart+len("<!--"):], "-->")
				if endRel >= 0 {
					i = tagStart + len("<!--") + endRel + len("-->")
					continue
				}
				cache.noCommentClose = true
			}
			if inSensitive {
				// Unclosed comment inside sensitive element: fail-closed through EOF.
				i = len(s)
				break
			}
			i = tagStart + len("<!--")
			continue
		}

		// Processing instruction: <?...?>
		if s[tagStart+1] == '?' {
			if !cache.noPIClose {
				endRel := strings.Index(s[tagStart+2:], "?>")
				if endRel >= 0 {
					i = tagStart + 2 + endRel + 2
					continue
				}
				cache.noPIClose = true
			}
			if inSensitive {
				// Unclosed PI inside sensitive element: fail-closed through EOF.
				i = len(s)
				break
			}
			i = tagStart + 2
			continue
		}

		next := s[tagStart+1]

		// Closing tag: </name>
		if next == '/' {
			if tagStart > lastGT {
				if inSensitive {
					i = len(s)
					break
				}
				i = tagStart + 2
				continue
			}
			closeName, closeEnd, valid := parseXMLCloseTag(s, tagStart, len(s))
			if !valid {
				i = tagStart + 1
				continue
			}
			lowerClose := strings.ToLower(closeName)
			if inSensitive {
				if lowerClose == sensitiveTag {
					sensitiveDepth--
					if sensitiveDepth == 0 {
						emitSensitiveBody(tagStart)
						inSensitive = false
					}
					i = closeEnd
					continue
				}
				// Implicit fail-closed boundary when an open outer ancestor closes
				// before this sensitive element (e.g. <config>\n<password>\nSecret\n</config>).
				if popToAncestor(lowerClose) {
					emitSensitiveBody(tagStart)
					inSensitive = false
					i = closeEnd
					continue
				}
				// Unrelated or forged closing tag inside sensitive element: ignore and keep consuming.
				i = closeEnd
				continue
			}

			// Normal mode: pop matching ancestor if present.
			popToAncestor(lowerClose)
			i = closeEnd
			continue
		}

		// Non-tag '<' (e.g. comparison operator or <!DOCTYPE ...>).
		if !isXMLNameStart(next) {
			i = tagStart + 1
			continue
		}

		// Inside sensitive consumption mode with no remaining '>': fail-closed through EOF.
		if inSensitive && tagStart > lastGT {
			i = len(s)
			break
		}

		// Opening or self-closing tag: <name ...>
		res := parseXMLOpenTag(s, tagStart, len(s), &cache, !inSensitive)

		if inSensitive {
			if !res.foundClose {
				i = tagStart + 1
				continue
			}
			// Inside sensitive consumption mode: ignore nested tags/attributes completely
			// (the whole body will be replaced opaquely with [REDACTED]), only tracking
			// same-name nesting depth.
			if !res.selfClosing && strings.EqualFold(res.tagName, sensitiveTag) {
				sensitiveDepth++
			}
			i = res.tagEnd
			continue
		}

		isSensitiveTag := isSensitiveXMLName(res.tagName)
		propKeySensitive := false
		if !isSensitiveTag {
			for idx := range res.attrs {
				a := &res.attrs[idx]
				lowerLocal := strings.ToLower(xmlLocalName(a.name))
				if lowerLocal == "name" || lowerLocal == "key" {
					val := s[a.valStart:a.valEnd]
					if !res.foundClose && strings.ContainsAny(val, "\r\n") {
						continue
					}
					if isSensitiveKey(val) {
						propKeySensitive = true
						break
					}
				}
			}
		}

		if !res.foundClose {
			// Unclosed sensitive open tag (missing closing quote or missing '>'):
			// fail-closed to line end / EOF while remaining strictly idempotent and O(n).
			if isSensitiveTag || propKeySensitive {
				clamped := false
				for idx := range res.attrs {
					a := &res.attrs[idx]
					val := s[a.valStart:a.valEnd]
					brokenQuote := strings.ContainsAny(val, "\r\n") ||
						(a.endPos != a.valEnd && a.endPos < len(s) && !isXMLSpace(s[a.endPos]))
					if brokenQuote {
						lEnd := lineEndFrom(s, a.valStart)
						lowerLocal := strings.ToLower(xmlLocalName(a.name))
						isPropIDAttr := lowerLocal == "name" || lowerLocal == "key"
						if isSensitiveTag || isSensitiveXMLName(a.name) || (propKeySensitive && !isPropIDAttr) {
							if !isAlreadyRedacted(s[a.valStart:lEnd]) {
								edits = append(edits, spanEdit{start: a.valStart, end: lEnd})
							}
						}
						i = lEnd
						clamped = true
						break
					}
					if isSensitiveTag {
						if !isAlreadyRedacted(val) {
							edits = append(edits, spanEdit{start: a.valStart, end: a.valEnd})
						}
						continue
					}
					lowerLocal := strings.ToLower(xmlLocalName(a.name))
					isPropIDAttr := lowerLocal == "name" || lowerLocal == "key"
					if isSensitiveXMLName(a.name) || (propKeySensitive && !isPropIDAttr) {
						if !isAlreadyRedacted(val) && !isNonSecretLiteral(val) {
							edits = append(edits, spanEdit{start: a.valStart, end: a.valEnd})
						}
					}
				}
				if clamped {
					continue
				}
				if res.unclosedStart >= 0 {
					if res.unclosedStart < len(s) && s[res.unclosedStart] == '<' {
						i = res.unclosedStart
						continue
					}
					lEnd := lineEndFrom(s, res.unclosedStart)
					if !isAlreadyRedacted(s[res.unclosedStart:lEnd]) {
						edits = append(edits, spanEdit{start: res.unclosedStart, end: lEnd})
					}
					i = lEnd
					continue
				}
				if len(res.attrs) > 0 {
					lastAttr := res.attrs[len(res.attrs)-1]
					tail := lastAttr.endPos
					for tail < len(s) && (s[tail] == ' ' || s[tail] == '\t') {
						tail++
					}
					lEnd := lineEndFrom(s, lastAttr.endPos)
					if tail < lEnd && s[tail] != '<' && !isAlreadyRedacted(s[tail:lEnd]) {
						edits = append(edits, spanEdit{start: tail, end: lEnd})
					}
					if lEnd > tagStart {
						i = lEnd
						continue
					}
				}
			}
			i = tagStart + 1
			continue
		}

		// Normal mode (closed open/self-closing tag): evaluate attributes in any order/case.
		for idx := range res.attrs {
			a := &res.attrs[idx]
			val := s[a.valStart:a.valEnd]
			if isSensitiveTag {
				if !isAlreadyRedacted(val) {
					edits = append(edits, spanEdit{start: a.valStart, end: a.valEnd})
				}
				continue
			}
			lowerLocal := strings.ToLower(xmlLocalName(a.name))
			isPropIDAttr := lowerLocal == "name" || lowerLocal == "key"
			if isSensitiveXMLName(a.name) || (propKeySensitive && !isPropIDAttr) {
				if !isAlreadyRedacted(val) && !isNonSecretLiteral(val) {
					edits = append(edits, spanEdit{start: a.valStart, end: a.valEnd})
				}
			}
		}

		if !res.selfClosing {
			if isSensitiveTag || propKeySensitive {
				inSensitive = true
				sensitiveTag = strings.ToLower(res.tagName)
				sensitiveDepth = 1
				sensitiveBodyStart = res.tagEnd
			} else {
				pushAncestor(strings.ToLower(res.tagName))
			}
		}

		i = res.tagEnd
	}

	// EOF while still inside an unclosed sensitive element: fail-closed through EOF.
	if inSensitive {
		emitSensitiveBody(len(s))
	}

	if len(edits) == 0 {
		return s, 0
	}

	// Apply non-overlapping sorted edits.
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	count := 0
	for _, ed := range edits {
		if ed.start < last {
			continue
		}
		b.WriteString(s[last:ed.start])
		b.WriteString(RedactedPlaceholder)
		last = ed.end
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func parseXMLOpenTag(s string, tagStart, limit int, cache *xmlScanCache, collectAttrs bool) xmlOpenTagResult {
	nameStart := tagStart + 1
	nameEnd := nameStart
	for nameEnd < limit && isXMLNameByte(s[nameEnd]) {
		nameEnd++
	}
	if nameEnd == nameStart {
		return xmlOpenTagResult{unclosedStart: -1}
	}
	res := xmlOpenTagResult{
		tagName:       s[nameStart:nameEnd],
		nameEnd:       nameEnd,
		unclosedStart: -1,
	}

	p := nameEnd
	var visitedAttrStarts []int

	for p < limit {
		for p < limit && isXMLSpace(s[p]) {
			p++
		}
		if p >= limit {
			break
		}
		if s[p] == '>' {
			res.foundClose = true
			p++
			break
		}
		if s[p] == '/' && p+1 < limit && s[p+1] == '>' {
			res.selfClosing = true
			res.foundClose = true
			p += 2
			break
		}
		if !isXMLNameStart(s[p]) {
			res.unclosedStart = p
			break
		}
		if cache != nil && cache.deadAttrPos != nil {
			if _, dead := cache.deadAttrPos[p]; dead {
				res.unclosedStart = p
				break
			}
		}
		aNameStart := p
		if p-tagStart > 64 {
			visitedAttrStarts = append(visitedAttrStarts, aNameStart)
		}
		for p < limit && isXMLNameByte(s[p]) {
			p++
		}
		aName := s[aNameStart:p]
		for p < limit && isXMLSpace(s[p]) {
			p++
		}
		if p >= limit || s[p] != '=' {
			continue
		}
		p++ // skip '='
		for p < limit && isXMLSpace(s[p]) {
			p++
		}
		if p >= limit {
			break
		}
		if s[p] == '"' || s[p] == '\'' {
			quote := s[p]
			valStart := p + 1
			searchEnd := limit
			if cache != nil {
				if quote == '"' && cache.noDoubleQuoteFrom >= 0 {
					if valStart >= cache.noDoubleQuoteFrom {
						res.unclosedStart = valStart
						break
					}
					if cache.noDoubleQuoteFrom < searchEnd {
						searchEnd = cache.noDoubleQuoteFrom
					}
				}
				if quote == '\'' && cache.noSingleQuoteFrom >= 0 {
					if valStart >= cache.noSingleQuoteFrom {
						res.unclosedStart = valStart
						break
					}
					if cache.noSingleQuoteFrom < searchEnd {
						searchEnd = cache.noSingleQuoteFrom
					}
				}
			}
			rel := strings.IndexByte(s[valStart:searchEnd], quote)
			if rel < 0 {
				if cache != nil {
					if quote == '"' {
						if cache.noDoubleQuoteFrom < 0 || valStart < cache.noDoubleQuoteFrom {
							cache.noDoubleQuoteFrom = valStart
						}
					} else {
						if cache.noSingleQuoteFrom < 0 || valStart < cache.noSingleQuoteFrom {
							cache.noSingleQuoteFrom = valStart
						}
					}
				}
				res.unclosedStart = valStart
				break
			}
			valEnd := valStart + rel
			p = valEnd + 1 // skip closing quote
			if collectAttrs {
				res.attrs = append(res.attrs, xmlAttr{name: aName, valStart: valStart, valEnd: valEnd, endPos: p})
			}
			continue
		}

		// Unquoted attribute value: ends at whitespace, '>', '/>', or '<'.
		if s[p] == '>' || s[p] == '<' || (s[p] == '/' && p+1 < limit && s[p+1] == '>') {
			continue
		}
		valStart := p
		for p < limit {
			c := s[p]
			if isXMLSpace(c) || c == '>' || c == '<' {
				break
			}
			if c == '/' && p+1 < limit && s[p+1] == '>' {
				break
			}
			p++
		}
		valEnd := p
		if collectAttrs {
			res.attrs = append(res.attrs, xmlAttr{name: aName, valStart: valStart, valEnd: valEnd, endPos: valEnd})
		}
	}

	res.tagEnd = p
	if !res.foundClose && cache != nil && len(visitedAttrStarts) > 0 {
		if cache.deadAttrPos == nil {
			cache.deadAttrPos = make(map[int]struct{}, len(visitedAttrStarts))
		}
		for _, pos := range visitedAttrStarts {
			cache.deadAttrPos[pos] = struct{}{}
		}
	}

	return res
}

func parseXMLCloseTag(s string, tagStart, limit int) (string, int, bool) {
	if tagStart+2 >= limit || s[tagStart] != '<' || s[tagStart+1] != '/' {
		return "", 0, false
	}
	nameStart := tagStart + 2
	if !isXMLNameStart(s[nameStart]) {
		return "", 0, false
	}
	nameEnd := nameStart
	for nameEnd < limit && isXMLNameByte(s[nameEnd]) {
		nameEnd++
	}
	p := nameEnd
	for p < limit && (s[p] == ' ' || s[p] == '\t' || s[p] == '\r' || s[p] == '\n') {
		p++
	}
	if p >= limit || s[p] != '>' {
		return "", 0, false
	}
	return s[nameStart:nameEnd], p + 1, true
}

func isXMLNameStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isXMLNameByte(c byte) bool {
	return isXMLNameStart(c) || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == ':'
}

// ============================================================================
// 9. Structured KV / JSON / YAML Block Scalar / Query Parameter Scanner (H-01, M-02)
// ============================================================================

func replaceKVSecrets(s string) (string, int) {
	var b strings.Builder
	last := 0
	count := 0
	pos := 0

	for pos < len(s) {
		rel := strings.IndexAny(s[pos:], ":=")
		if rel < 0 {
			break
		}
		sepIdx := pos + rel
		sep := s[sepIdx]
		pos = sepIdx + 1

		// Extract key immediately preceding optional horizontal whitespace before ':' / '='.
		keyEnd := sepIdx
		for keyEnd > 0 && (s[keyEnd-1] == ' ' || s[keyEnd-1] == '\t') {
			keyEnd--
		}
		if keyEnd == 0 {
			continue
		}

		quoted := false
		var quoteChar byte
		identEnd := keyEnd
		if s[keyEnd-1] == '"' || s[keyEnd-1] == '\'' {
			quoted = true
			quoteChar = s[keyEnd-1]
			identEnd = keyEnd - 1
		}

		identStart := identEnd
		for identStart > 0 && isKVKeyByte(s[identStart-1]) {
			identStart--
		}
		identLen := identEnd - identStart
		if identLen == 0 || identLen > 64 {
			continue
		}
		firstIdent := s[identStart]
		if !((firstIdent >= 'A' && firstIdent <= 'Z') || (firstIdent >= 'a' && firstIdent <= 'z')) {
			continue
		}

		matchStart := identStart
		if quoted {
			if identStart == 0 || s[identStart-1] != quoteChar {
				continue
			}
			matchStart = identStart - 1
		}

		if matchStart < last {
			continue
		}

		// Reject filesystem path segments such as "/var/run/.../token: permission denied"
		// or "C:\app\secret: not found".
		if matchStart > 0 {
			prev := s[matchStart-1]
			if prev == '/' || prev == '\\' {
				continue
			}
			if !quoted && (isIdentByte(prev) || prev == '-' || prev == '.') {
				continue
			}
		}

		// Guard against URL schemes like `secret://...`.
		if sep == ':' && strings.HasPrefix(s[sepIdx+1:], "//") {
			continue
		}

		unquotedKey := s[identStart:identEnd]
		isQueryParamOnly := false
		if !isSensitiveKey(unquotedKey) {
			if quoted || sep != '=' || !isSensitiveQueryParamKey(unquotedKey) {
				continue
			}
			isQueryParamOnly = true
		}

		valStart := sepIdx + 1
		for valStart < len(s) && (s[valStart] == ' ' || s[valStart] == '\t') {
			valStart++
		}
		if valStart >= len(s) {
			continue
		}

		// Case 1: Double-quoted value (JSON escape-aware: handles \" and \\; fail-closed on unclosed quotes).
		if s[valStart] == '"' {
			if isQueryParamOnly {
				continue
			}
			endQuote, ok := scanDoubleQuotedValue(s, valStart)
			if !ok {
				lineEnd := valStart + 1
				for lineEnd < len(s) && s[lineEnd] != '\r' && s[lineEnd] != '\n' {
					lineEnd++
				}
				inner := s[valStart+1 : lineEnd]
				if !isAlreadyRedacted(inner) && !isNonSecretLiteral(inner) {
					if count == 0 {
						b.Grow(len(s))
					}
					b.WriteString(s[last : valStart+1])
					b.WriteString(RedactedPlaceholder)
					last = lineEnd
					count++
				}
				pos = lineEnd
				continue
			}
			inner := s[valStart+1 : endQuote]
			if !isAlreadyRedacted(inner) && !isNonSecretLiteral(inner) {
				if count == 0 {
					b.Grow(len(s))
				}
				b.WriteString(s[last : valStart+1])
				b.WriteString(RedactedPlaceholder)
				last = endQuote
				count++
			}
			pos = endQuote + 1
			continue
		}

		// Case 2: Single-quoted value (handles YAML '' and \' escapes; fail-closed on unclosed quotes).
		if s[valStart] == '\'' {
			if isQueryParamOnly {
				continue
			}
			endQuote, ok := scanSingleQuotedValue(s, valStart)
			if !ok {
				lineEnd := valStart + 1
				for lineEnd < len(s) && s[lineEnd] != '\r' && s[lineEnd] != '\n' {
					lineEnd++
				}
				inner := s[valStart+1 : lineEnd]
				if !isAlreadyRedacted(inner) && !isNonSecretLiteral(inner) {
					if count == 0 {
						b.Grow(len(s))
					}
					b.WriteString(s[last : valStart+1])
					b.WriteString(RedactedPlaceholder)
					last = lineEnd
					count++
				}
				pos = lineEnd
				continue
			}
			inner := s[valStart+1 : endQuote]
			if !isAlreadyRedacted(inner) && !isNonSecretLiteral(inner) {
				if count == 0 {
					b.Grow(len(s))
				}
				b.WriteString(s[last : valStart+1])
				b.WriteString(RedactedPlaceholder)
				last = endQuote
				count++
			}
			pos = endQuote + 1
			continue
		}

		// Case 3: YAML block scalar (`|`, `|-`, `|+`, `>`, `>-`, `>+`).
		if sep == ':' && (s[valStart] == '|' || s[valStart] == '>') {
			if bodyStart, bodyEnd, bodyIndent, ok := scanYAMLBlockScalar(s, matchStart, valStart); ok {
				body := s[bodyStart:bodyEnd]
				if !isAlreadyRedacted(body) {
					if count == 0 {
						b.Grow(len(s))
					}
					b.WriteString(s[last:bodyStart])
					b.WriteString(bodyIndent)
					b.WriteString(RedactedPlaceholder)
					last = bodyEnd
					count++
				}
				pos = bodyEnd
				continue
			}
		}

		// Case 4: Unquoted value (logfmt, env, INI, query strings, YAML unquoted).
		if strings.HasPrefix(s[valStart:], "[REDACTED") {
			continue
		}
		valEnd := valStart
		for valEnd < len(s) {
			c := s[valEnd]
			if c <= ' ' || c == '"' || c == '\'' || c == ',' || c == ';' ||
				c == '&' || c == '(' || c == ')' || c == '{' || c == '}' ||
				c == '[' || c == ']' || c == '<' || c == '>' {
				break
			}
			valEnd++
		}
		if valEnd == valStart {
			continue
		}
		val := s[valStart:valEnd]
		if isAlreadyRedacted(val) || isNonSecretLiteral(val) {
			pos = valEnd
			continue
		}

		if count == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:valStart])
		b.WriteString(RedactedPlaceholder)
		last = valEnd
		pos = valEnd
		count++
	}

	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
}

func isKVKeyByte(c byte) bool {
	return isIdentByte(c) || c == '-' || c == '.'
}

func scanDoubleQuotedValue(s string, openQuote int) (int, bool) {
	i := openQuote + 1
	for i < len(s) {
		c := s[i]
		if c == '\\' {
			if i+1 >= len(s) {
				return 0, false
			}
			i += 2
			continue
		}
		if c == '"' {
			return i, true
		}
		if c == '\r' || c == '\n' {
			return 0, false
		}
		i++
	}
	return 0, false
}

func scanSingleQuotedValue(s string, openQuote int) (int, bool) {
	i := openQuote + 1
	for i < len(s) {
		c := s[i]
		if c == '\\' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '\\') {
			i += 2
			continue
		}
		if c == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				i += 2
				continue
			}
			return i, true
		}
		if c == '\r' || c == '\n' {
			return 0, false
		}
		i++
	}
	return 0, false
}

// scanYAMLBlockScalar parses a YAML block scalar starting at `valStart` (`|` or `>`).
// Returns (bodyStart, bodyEnd, bodyIndentStr, ok) where bodyStart is the first byte of
// the first line after the indicator newline and bodyEnd is the end of the last indented
// block body line (excluding trailing newline).
func scanYAMLBlockScalar(s string, keyStart, valStart int) (int, int, string, bool) {
	p := valStart + 1
	// Optional chomping indicator ('-' / '+') and/or explicit indentation digit ('1'..'9'), in either order.
	for n := 0; n < 2 && p < len(s); n++ {
		c := s[p]
		if c == '-' || c == '+' || (c >= '1' && c <= '9') {
			p++
		} else {
			break
		}
	}
	// Remainder of the indicator line must be spaces/tabs and optional `# comment` before newline.
	for p < len(s) && (s[p] == ' ' || s[p] == '\t') {
		p++
	}
	if p < len(s) && s[p] == '#' {
		for p < len(s) && s[p] != '\r' && s[p] != '\n' {
			p++
		}
	}
	if p >= len(s) || (s[p] != '\r' && s[p] != '\n') {
		return 0, 0, "", false
	}
	if s[p] == '\r' {
		p++
	}
	if p < len(s) && s[p] == '\n' {
		p++
	}

	// Determine indentation of the line containing the key.
	lineStart := strings.LastIndexByte(s[:keyStart], '\n') + 1
	keyIndent := countLeadingIndent(s[lineStart:keyStart])

	bodyStart := p
	bodyEnd := -1
	bodyIndent := ""

	cur := p
	for cur < len(s) {
		lEnd := cur
		for lEnd < len(s) && s[lEnd] != '\r' && s[lEnd] != '\n' {
			lEnd++
		}
		line := s[cur:lEnd]
		trimmed := strings.Trim(line, " \t")
		if trimmed != "" {
			indent := countLeadingIndent(line)
			if indent <= keyIndent {
				break
			}
			if bodyIndent == "" {
				bodyIndent = line[:indent]
			}
			bodyEnd = lEnd
		}
		// Advance past line ending.
		if lEnd < len(s) && s[lEnd] == '\r' {
			lEnd++
		}
		if lEnd < len(s) && s[lEnd] == '\n' {
			lEnd++
		}
		cur = lEnd
	}

	if bodyEnd <= bodyStart {
		return 0, 0, "", false
	}
	return bodyStart, bodyEnd, bodyIndent, true
}

func countLeadingIndent(line string) int {
	n := 0
	for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
		n++
	}
	return n
}

func isIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '_'
}
