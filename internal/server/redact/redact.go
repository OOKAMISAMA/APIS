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
	// 1. PEM private key header/footer markers (scanned by state machine).
	rePEMPrivateKeyBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMPrivateKeyEnd   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY-----`)

	// 2. URI scheme and Oracle JDBC prefix anchors (parsed by authority-aware scanners).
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

	// 8. Key-separator anchor for structured KV / JSON / YAML / query parameter scanning.
	reKVKeySep = regexp.MustCompile(`(["']?[A-Za-z][A-Za-z0-9_.-]{0,63}["']?)[ \t]*([:=])[ \t]*`)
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
	if strings.Contains(strings.ToLower(out), "jdbc:oracle:") {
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
	out, n = replaceAllCounting(out, reTelegramRawToken, RedactedPlaceholder)
	total += n

	// 4. HTTP Authorization (Bearer / Basic) and standalone Bearer / Basic.
	out, n = replaceAuthHeaders(out)
	total += n
	out, n = replaceBearerTokens(out)
	total += n
	out, n = replaceStandaloneBasic(out)
	total += n

	// 5. JWT tokens.
	if strings.Contains(out, "eyJ") {
		out, n = replaceAllCounting(out, reJWT, RedactedPlaceholder)
		total += n
	}

	// 6. Common API keys (order matters: sk-ant- before sk-).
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
		loc := rePEMPrivateKeyBegin.FindStringIndex(s[pos:])
		if loc == nil {
			break
		}
		beginStart := pos + loc[0]
		headerEnd := pos + loc[1]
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
		if endOffset, ok := consumePEMInlineBody(s, wsEnd); ok {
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

func consumePEMInlineBody(s string, start int) (int, bool) {
	if start >= len(s) {
		return start, false
	}
	if loc := rePEMPrivateKeyEnd.FindStringIndex(s[start:]); loc != nil && loc[0] == 0 {
		return start + loc[1], true
	}
	if !isBase64Byte(s[start]) {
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
			if loc := rePEMPrivateKeyEnd.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
				return i + loc[1], true
			}
		}
		// Allow single/multiple horizontal spaces if immediately followed by more base64 or END.
		if s[i] == ' ' || s[i] == '\t' {
			j := i
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			if j < len(s) {
				if loc := rePEMPrivateKeyEnd.FindStringIndex(s[j:]); loc != nil && loc[0] == 0 {
					return j + loc[1], true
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

		if endLoc := rePEMPrivateKeyEnd.FindStringIndex(seg); endLoc != nil {
			prefix := strings.Trim(seg[:endLoc[0]], " \t")
			if prefix == "" || isPEMBodyChunk(prefix, false) {
				return segStart + endLoc[1]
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
		if isPEMHeaderLine(trimmed) || isPEMBodyChunk(trimmed, blankRun > 0) {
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

		if endLoc := rePEMPrivateKeyEnd.FindStringIndex(line); endLoc != nil {
			prefix := strings.Trim(line[:endLoc[0]], " \t")
			if prefix == "" || isPEMBodyChunk(prefix, false) {
				return lineStart + endLoc[1]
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
		if isPEMHeaderLine(trimmed) || isPEMBodyChunk(trimmed, blankRun > 0) {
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

func isPEMBodyChunk(trimmed string, afterBlank bool) bool {
	if len(trimmed) < 2 {
		return false
	}
	hasUpper := false
	hasDigit := false
	hasSymbol := false
	hasEq := false
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !isBase64Byte(c) {
			return false
		}
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '+' || c == '/':
			hasSymbol = true
		case c == '=':
			hasEq = true
		}
	}
	if afterBlank {
		// Require stronger base64 signal after a blank line to avoid swallowing unrelated prose.
		if len(trimmed) >= 16 {
			return true
		}
		return len(trimmed) >= 8 && (hasUpper || hasDigit || hasSymbol || hasEq)
	}
	if hasEq && strings.HasSuffix(trimmed, "=") {
		return true
	}
	if len(trimmed) >= 8 {
		return true
	}
	// Short-wrapped PEM chunks (4..7 chars): accept if mixed/upper/digit/symbol so plain lowercase words like "done" don't get eaten.
	return len(trimmed) >= 4 && (hasUpper || hasDigit || hasSymbol)
}

func isBase64Byte(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '+' || c == '/' || c == '='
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

		// Scan forward until URI token boundary (stop before whitespace, quotes except single-quote inside pass,
		// brackets, commas, semicolons, and query/fragment delimiters '?' / '#').
		searchEnd := afterScheme
		for searchEnd < len(s) {
			c := s[searchEnd]
			if c <= ' ' || c == '"' || c == '`' || c == '<' || c == '>' ||
				c == ',' || c == ';' || c == ')' || c == ']' || c == '}' ||
				c == '?' || c == '#' {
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
		// Guard against HTTP(S) `host:port/path/email@domain` false positives.
		scheme := strings.ToLower(s[schemeStart : afterScheme-3])
		if (scheme == "http" || scheme == "https") && looksLikeHostPortPath(user, pass) {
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

func looksLikeHostPortPath(user, pass string) bool {
	if user == "" || (!strings.Contains(user, ".") && !strings.EqualFold(user, "localhost")) {
		return false
	}
	slashIdx := strings.IndexByte(pass, '/')
	if slashIdx <= 0 || slashIdx > 5 {
		return false
	}
	for i := 0; i < slashIdx; i++ {
		if pass[i] < '0' || pass[i] > '9' {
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
// 8b. XML Elements & Attributes Scanner (H-01)
// ============================================================================

type spanEdit struct {
	start int
	end   int
}

type xmlAttr struct {
	name     string
	valStart int
	valEnd   int
}

func replaceXMLSecrets(s string) (string, int) {
	var edits []spanEdit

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
		next := s[tagStart+1]
		// Skip closing tags, comments, processing instructions, CDATA, and non-tag '<'.
		if next == '/' || next == '?' || next == '!' || !isXMLNameStart(next) {
			i = tagStart + 1
			continue
		}

		// Parse tag name.
		nameStart := tagStart + 1
		nameEnd := nameStart
		for nameEnd < len(s) && isXMLNameByte(s[nameEnd]) {
			nameEnd++
		}
		tagName := s[nameStart:nameEnd]

		// Scan attributes until closing '>' or '/>'.
		p := nameEnd
		var attrs []xmlAttr
		selfClosing := false
		foundClose := false

		for p < len(s) {
			for p < len(s) && (s[p] == ' ' || s[p] == '\t' || s[p] == '\r' || s[p] == '\n') {
				p++
			}
			if p >= len(s) {
				break
			}
			if s[p] == '>' {
				foundClose = true
				p++
				break
			}
			if s[p] == '/' && p+1 < len(s) && s[p+1] == '>' {
				selfClosing = true
				foundClose = true
				p += 2
				break
			}
			if !isXMLNameStart(s[p]) {
				// Not a valid XML tag; bail out of this '<'.
				break
			}
			aNameStart := p
			for p < len(s) && isXMLNameByte(s[p]) {
				p++
			}
			aName := s[aNameStart:p]
			for p < len(s) && (s[p] == ' ' || s[p] == '\t' || s[p] == '\r' || s[p] == '\n') {
				p++
			}
			if p >= len(s) || s[p] != '=' {
				continue
			}
			p++ // skip '='
			for p < len(s) && (s[p] == ' ' || s[p] == '\t' || s[p] == '\r' || s[p] == '\n') {
				p++
			}
			if p >= len(s) || (s[p] != '"' && s[p] != '\'') {
				break
			}
			quote := s[p]
			p++
			valStart := p
			for p < len(s) && s[p] != quote {
				p++
			}
			if p >= len(s) {
				break
			}
			valEnd := p
			p++ // skip closing quote
			attrs = append(attrs, xmlAttr{name: aName, valStart: valStart, valEnd: valEnd})
		}

		if !foundClose {
			i = tagStart + 1
			continue
		}

		tagEnd := p
		// Evaluate attributes (supports any attribute order and case-insensitivity).
		var propKeySensitive bool
		var valueAttr *xmlAttr
		for idx := range attrs {
			a := &attrs[idx]
			lowerName := strings.ToLower(a.name)
			if lowerName == "name" || lowerName == "key" {
				if isSensitiveKey(s[a.valStart:a.valEnd]) {
					propKeySensitive = true
				}
			}
			if lowerName == "value" || lowerName == "val" {
				valueAttr = a
			}
			if isSensitiveKey(a.name) {
				val := s[a.valStart:a.valEnd]
				if !isAlreadyRedacted(val) && !isNonSecretLiteral(val) {
					edits = append(edits, spanEdit{start: a.valStart, end: a.valEnd})
				}
			}
		}
		if propKeySensitive && valueAttr != nil {
			val := s[valueAttr.valStart:valueAttr.valEnd]
			if !isAlreadyRedacted(val) && !isNonSecretLiteral(val) {
				edits = append(edits, spanEdit{start: valueAttr.valStart, end: valueAttr.valEnd})
			}
		}

		// Evaluate element body if not self-closing and either tag name or name/key attribute is sensitive.
		if !selfClosing && (isSensitiveKey(tagName) || (propKeySensitive && valueAttr == nil)) {
			closeTag := "</" + tagName + ">"
			if bodyEnd, afterClose, ok := findXMLClosingTag(s, tagEnd, closeTag); ok {
				rawBody := s[tagEnd:bodyEnd]
				// Handle CDATA body `<![CDATA[...]]>`.
				trimmedBody := strings.TrimSpace(rawBody)
				if strings.HasPrefix(trimmedBody, "<![CDATA[") && strings.HasSuffix(trimmedBody, "]]>") {
					cdataRel := strings.Index(rawBody, "<![CDATA[")
					innerStart := tagEnd + cdataRel + len("<![CDATA[")
					innerEnd := tagEnd + strings.LastIndex(rawBody, "]]>")
					if innerEnd > innerStart {
						inner := s[innerStart:innerEnd]
						if !isAlreadyRedacted(inner) && !isNonSecretLiteral(inner) {
							edits = append(edits, spanEdit{start: innerStart, end: innerEnd})
						}
					}
					i = afterClose
					continue
				}
				// Plain text body without nested tags.
				if !strings.Contains(rawBody, "<") && !isAlreadyRedacted(rawBody) && !isNonSecretLiteral(rawBody) {
					edits = append(edits, spanEdit{start: tagEnd, end: bodyEnd})
					i = afterClose
					continue
				}
			}
		}

		i = tagEnd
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

func findXMLClosingTag(s string, from int, closeTag string) (int, int, bool) {
	// Case-insensitive search for `</tagName>` (allowing optional whitespace before `>`).
	tagLower := strings.ToLower(closeTag[:len(closeTag)-1]) // `</tagname`
	search := strings.ToLower(s[from:])
	idx := strings.Index(search, tagLower)
	if idx < 0 {
		return 0, 0, false
	}
	endPos := from + idx + len(tagLower)
	for endPos < len(s) && (s[endPos] == ' ' || s[endPos] == '\t') {
		endPos++
	}
	if endPos >= len(s) || s[endPos] != '>' {
		return 0, 0, false
	}
	return from + idx, endPos + 1, true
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
	locs := reKVKeySep.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s, 0
	}

	var b strings.Builder
	last := 0
	count := 0
	skipUntil := 0

	for _, loc := range locs {
		matchStart := loc[0]
		if matchStart < skipUntil {
			continue
		}

		rawKey := s[loc[2]:loc[3]]
		sep := s[loc[4]]
		valStart := loc[1]

		// Reject filesystem path segments such as "/var/run/.../token: permission denied"
		// or "C:\app\secret: not found".
		if matchStart > 0 {
			prev := s[matchStart-1]
			if prev == '/' || prev == '\\' {
				continue
			}
			first := s[matchStart]
			if first != '"' && first != '\'' && (isIdentByte(prev) || prev == '-' || prev == '.') {
				continue
			}
		}

		// If quoted key, opening and closing quote must match.
		quoted := false
		unquotedKey := rawKey
		if rawKey[0] == '"' || rawKey[0] == '\'' {
			if len(rawKey) < 2 || rawKey[len(rawKey)-1] != rawKey[0] {
				continue
			}
			quoted = true
			unquotedKey = rawKey[1 : len(rawKey)-1]
		} else if rawKey[len(rawKey)-1] == '"' || rawKey[len(rawKey)-1] == '\'' {
			continue
		}

		// Guard against URL schemes like `secret://...`.
		if sep == ':' && strings.HasPrefix(s[loc[5]:], "//") {
			continue
		}

		isQueryParamOnly := false
		if !isSensitiveKey(unquotedKey) {
			if quoted || sep != '=' || !isSensitiveQueryParamKey(unquotedKey) {
				continue
			}
			isQueryParamOnly = true
		}

		if valStart >= len(s) {
			continue
		}

		// Case 1: Double-quoted value (JSON escape-aware: handles \" and \\).
		if s[valStart] == '"' {
			if isQueryParamOnly {
				continue
			}
			endQuote, ok := scanDoubleQuotedValue(s, valStart)
			if !ok {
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
			skipUntil = endQuote + 1
			continue
		}

		// Case 2: Single-quoted value (handles YAML '' and \' escapes).
		if s[valStart] == '\'' {
			if isQueryParamOnly {
				continue
			}
			endQuote, ok := scanSingleQuotedValue(s, valStart)
			if !ok {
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
			skipUntil = endQuote + 1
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
				skipUntil = bodyEnd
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
			skipUntil = valEnd
			continue
		}

		if count == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:valStart])
		b.WriteString(RedactedPlaceholder)
		last = valEnd
		skipUntil = valEnd
		count++
	}

	if count == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), count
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
