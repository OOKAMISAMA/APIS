package skills

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxFrontmatterLines = 64
	maxRawTagsInput     = 64
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$`)

// ValidateSlug verifies that slug is lowercase kebab-case of length 3..64.
func ValidateSlug(slug string) error {
	if strings.ContainsRune(slug, '\x00') {
		return fmt.Errorf("validate slug: %w", ErrNULByte)
	}
	if len(slug) < MinSlugLen || len(slug) > MaxSlugLen || !slugPattern.MatchString(slug) {
		return fmt.Errorf("validate slug %q: %w", slug, ErrInvalidSlug)
	}
	return nil
}

// NormalizeLineEndings converts CRLF and lone CR sequences to LF.
func NormalizeLineEndings(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func isLineOrParagraphSeparator(r rune) bool {
	return unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

func isForbiddenFormatControl(r rune) bool {
	return unicode.Is(unicode.Cf, r)
}

func isForbiddenSingleLineRune(r rune) bool {
	return unicode.IsControl(r) || isLineOrParagraphSeparator(r) || isForbiddenFormatControl(r)
}

// NormalizeTags trims, lowercases, validates, deduplicates, and sorts tags in
// deterministic ASCII ascending order.
func NormalizeTags(tags []string) ([]string, error) {
	if len(tags) == 0 {
		return []string{}, nil
	}
	if len(tags) > maxRawTagsInput {
		return nil, fmt.Errorf("normalize tags: too many entries (%d): %w", len(tags), ErrInvalidTags)
	}

	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		if strings.ContainsRune(raw, '\x00') {
			return nil, fmt.Errorf("normalize tags: %w", ErrNULByte)
		}
		if !utf8.ValidString(raw) {
			return nil, fmt.Errorf("normalize tags: invalid UTF-8: %w", ErrInvalidTags)
		}
		for _, r := range raw {
			if isForbiddenSingleLineRune(r) {
				return nil, fmt.Errorf("normalize tags: forbidden character U+%04X in %q: %w", r, raw, ErrInvalidTags)
			}
		}
		clean := strings.ToLower(strings.TrimSpace(raw))
		if clean == "" {
			return nil, fmt.Errorf("normalize tags: empty tag entry: %w", ErrInvalidTags)
		}
		if n := utf8.RuneCountInString(clean); n < 1 || n > MaxTagRunes {
			return nil, fmt.Errorf("normalize tags: tag %q length %d exceeds %d runes: %w", clean, n, MaxTagRunes, ErrInvalidTags)
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	if len(out) > MaxTags {
		return nil, fmt.Errorf("normalize tags: %d unique tags exceeds max %d: %w", len(out), MaxTags, ErrInvalidTags)
	}
	sort.Strings(out)
	return out, nil
}

// NormalizeAndValidate normalizes and validates all content fields of skill
// in place and computes a deterministic ContentSHA256 digest.
func NormalizeAndValidate(skill *Skill) error {
	if skill == nil {
		return fmt.Errorf("validate skill: nil skill: %w", ErrInvalidFrontmatter)
	}
	if err := ValidateSlug(skill.Slug); err != nil {
		return err
	}

	name, err := normalizeName(skill.Name)
	if err != nil {
		return err
	}
	desc, err := normalizeDescription(skill.Description)
	if err != nil {
		return err
	}
	tags, err := NormalizeTags(skill.Tags)
	if err != nil {
		return err
	}
	body, err := normalizeBody(skill.BodyMarkdown)
	if err != nil {
		return err
	}
	if skill.Source != "" && !skill.Source.IsValid() {
		return fmt.Errorf("validate skill: unsupported source %q: %w", skill.Source, ErrInvalidSource)
	}

	canonical := renderCanonicalMarkdown(skill.Slug, name, desc, tags, body)
	if len(canonical) > MaxImportBytes {
		return fmt.Errorf("validate skill: canonical SKILL.md size %d bytes exceeds %d: %w", len(canonical), MaxImportBytes, ErrImportTooLarge)
	}

	skill.Name = name
	skill.Description = desc
	skill.Tags = tags
	skill.BodyMarkdown = body
	sum := sha256.Sum256([]byte(canonical))
	skill.ContentSHA256 = hex.EncodeToString(sum[:])
	return nil
}

func normalizeName(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("validate name: %w", ErrNULByte)
	}
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("validate name: invalid UTF-8: %w", ErrInvalidName)
	}
	for _, r := range raw {
		if isForbiddenSingleLineRune(r) {
			return "", fmt.Errorf("validate name: forbidden character U+%04X: %w", r, ErrInvalidName)
		}
	}
	clean := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(clean)
	if n < 1 || n > MaxNameRunes {
		return "", fmt.Errorf("validate name: rune length %d out of range [1, %d]: %w", n, MaxNameRunes, ErrInvalidName)
	}
	return clean, nil
}

func normalizeDescription(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("validate description: %w", ErrNULByte)
	}
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("validate description: invalid UTF-8: %w", ErrInvalidDescription)
	}
	normalized := NormalizeLineEndings(raw)
	var b strings.Builder
	b.Grow(len(normalized))
	for _, r := range normalized {
		switch {
		case r == '\n' || r == '\t' || isLineOrParagraphSeparator(r):
			b.WriteByte(' ')
		case unicode.IsControl(r) || isForbiddenFormatControl(r):
			return "", fmt.Errorf("validate description: forbidden character U+%04X: %w", r, ErrInvalidDescription)
		default:
			b.WriteRune(r)
		}
	}
	clean := strings.TrimSpace(b.String())
	n := utf8.RuneCountInString(clean)
	if n < 1 || n > MaxDescriptionRunes {
		return "", fmt.Errorf("validate description: rune length %d out of range [1, %d]: %w", n, MaxDescriptionRunes, ErrInvalidDescription)
	}
	return clean, nil
}

func normalizeBody(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("validate body: %w", ErrNULByte)
	}
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("validate body: invalid UTF-8: %w", ErrInvalidBody)
	}
	normalized := NormalizeLineEndings(raw)
	clean := strings.Trim(normalized, "\n")
	if strings.TrimSpace(clean) == "" {
		return "", fmt.Errorf("validate body: body markdown is empty: %w", ErrInvalidBody)
	}
	n := utf8.RuneCountInString(clean)
	if n > MaxBodyRunes {
		return "", fmt.Errorf("validate body: rune length %d exceeds max %d: %w", n, MaxBodyRunes, ErrInvalidBody)
	}
	return clean, nil
}

// ComputeContentSHA256 computes the deterministic hex-encoded SHA-256 digest of
// the canonical SKILL.md representation for the given normalized fields.
func ComputeContentSHA256(slug, name, description string, tags []string, bodyMarkdown string) string {
	canonical := renderCanonicalMarkdown(slug, name, description, tags, bodyMarkdown)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// FormatMarkdown validates/normalizes skill and serializes it into a canonical
// standard SKILL.md document with restricted YAML Frontmatter and LF endings.
func FormatMarkdown(skill Skill) (string, error) {
	copySkill := skill.Clone()
	if err := NormalizeAndValidate(&copySkill); err != nil {
		return "", err
	}
	return renderCanonicalMarkdown(
		copySkill.Slug,
		copySkill.Name,
		copySkill.Description,
		copySkill.Tags,
		copySkill.BodyMarkdown,
	), nil
}

func renderCanonicalMarkdown(slug, name, description string, tags []string, bodyMarkdown string) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("slug: ")
	b.WriteString(slug)
	b.WriteByte('\n')
	b.WriteString("name: ")
	b.WriteString(formatYAMLScalar(name))
	b.WriteByte('\n')
	b.WriteString("description: ")
	b.WriteString(formatYAMLScalar(description))
	b.WriteByte('\n')
	if len(tags) == 0 {
		b.WriteString("tags: []\n")
	} else {
		b.WriteString("tags:\n")
		for _, tag := range tags {
			b.WriteString("  - ")
			b.WriteString(formatYAMLScalar(tag))
			b.WriteByte('\n')
		}
	}
	b.WriteString("---\n\n")
	b.WriteString(bodyMarkdown)
	b.WriteByte('\n')
	return b.String()
}

func formatYAMLScalar(s string) string {
	if s == "" || needsYAMLQuoting(s) {
		return strconv.Quote(s)
	}
	return s
}

func needsYAMLQuoting(s string) bool {
	if s == "" {
		return true
	}
	if strings.TrimSpace(s) != s {
		return true
	}
	switch s[0] {
	case '-', '?', ':', ',', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '\'', '"', '%', '@', '`':
		return true
	}
	lower := strings.ToLower(s)
	switch lower {
	case "null", "~", "true", "false", "yes", "no", "on", "off":
		return true
	}
	if strings.Contains(s, ": ") || strings.HasSuffix(s, ":") || strings.Contains(s, " #") {
		return true
	}
	for _, r := range s {
		if isForbiddenSingleLineRune(r) {
			return true
		}
	}
	return false
}

// ParseMarkdown strictly parses a standard SKILL.md document (restricted YAML
// Frontmatter + Markdown body) using pure Go standard library code.
//
// It enforces the 64 KiB import cap, rejects NUL bytes, rejects YAML anchors,
// aliases, tags, multi-document streams, unknown or duplicate keys, and returns
// a normalized Skill with deterministic ContentSHA256.
func ParseMarkdown(raw []byte) (*Skill, error) {
	if len(raw) > MaxImportBytes {
		return nil, fmt.Errorf("parse SKILL.md: size %d bytes exceeds %d: %w", len(raw), MaxImportBytes, ErrImportTooLarge)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, fmt.Errorf("parse SKILL.md: %w", ErrNULByte)
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("parse SKILL.md: invalid UTF-8 encoding: %w", ErrInvalidFrontmatter)
	}

	text := string(raw)
	// Strip optional UTF-8 BOM.
	text = strings.TrimPrefix(text, "\uFEFF")
	text = NormalizeLineEndings(text)

	lines := strings.Split(text, "\n")
	if len(lines) < 3 || !isFrontmatterDelimiter(lines[0]) {
		return nil, fmt.Errorf("parse SKILL.md: must start with '---' frontmatter delimiter: %w", ErrInvalidFrontmatter)
	}

	closingIdx := -1
	for i := 1; i < len(lines); i++ {
		if i > maxFrontmatterLines+1 {
			return nil, fmt.Errorf("parse SKILL.md: frontmatter exceeds %d lines: %w", maxFrontmatterLines, ErrInvalidFrontmatter)
		}
		line := lines[i]
		if isFrontmatterDelimiter(line) {
			closingIdx = i
			break
		}
		if isDocumentEndMarker(line) {
			return nil, fmt.Errorf("parse SKILL.md: multi-document YAML stream marker '...' is forbidden: %w", ErrInvalidFrontmatter)
		}
	}
	if closingIdx == -1 {
		return nil, fmt.Errorf("parse SKILL.md: missing closing '---' frontmatter delimiter: %w", ErrInvalidFrontmatter)
	}

	fmLines := lines[1:closingIdx]
	bodyLines := lines[closingIdx+1:]

	// Reject multi-document YAML stream right after closing delimiter (e.g.
	// "---\n...\n---\nslug: evil\n---\nbody" or "---\n...\n---\n---\n").
	if looksLikeSecondFrontmatterStream(bodyLines) {
		return nil, fmt.Errorf("parse SKILL.md: multi-document YAML stream is forbidden: %w", ErrInvalidFrontmatter)
	}

	parsed, err := parseRestrictedFrontmatter(fmLines)
	if err != nil {
		return nil, err
	}

	parsed.BodyMarkdown = strings.Join(bodyLines, "\n")
	if err := NormalizeAndValidate(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

func isFrontmatterDelimiter(line string) bool {
	return strings.TrimRight(line, " \t") == "---"
}

func isDocumentEndMarker(line string) bool {
	return strings.TrimRight(line, " \t") == "..."
}

// looksLikeSecondFrontmatterStream rejects inputs that immediately follow the
// closing delimiter with another YAML document start (`---`) or end (`...`)
// marker before any Markdown content.
func looksLikeSecondFrontmatterStream(bodyLines []string) bool {
	for _, line := range bodyLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		return isFrontmatterDelimiter(line) || isDocumentEndMarker(line)
	}
	return false
}

func parseRestrictedFrontmatter(lines []string) (*Skill, error) {
	seenKeys := make(map[string]bool, 4)
	var (
		skill  Skill
		inTags bool
	)

	for idx, rawLine := range lines {
		lineNo := idx + 2
		if strings.HasPrefix(rawLine, "\t") {
			return nil, fmt.Errorf("parse frontmatter line %d: tab indentation is forbidden: %w", lineNo, ErrInvalidFrontmatter)
		}
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "%") {
			return nil, fmt.Errorf("parse frontmatter line %d: YAML directives are forbidden: %w", lineNo, ErrInvalidFrontmatter)
		}

		// Handle block list items under `tags:`.
		if inTags && strings.HasPrefix(trimmed, "-") && (len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t') {
			itemRaw := strings.TrimSpace(trimmed[1:])
			val, err := parseYAMLScalar(itemRaw, lineNo)
			if err != nil {
				return nil, err
			}
			skill.Tags = append(skill.Tags, val)
			if len(skill.Tags) > maxRawTagsInput {
				return nil, fmt.Errorf("parse frontmatter line %d: too many tags: %w", lineNo, ErrInvalidTags)
			}
			continue
		}

		// Indented non-list lines are disallowed (no nested maps or multiline scalars).
		if strings.HasPrefix(rawLine, " ") {
			return nil, fmt.Errorf("parse frontmatter line %d: unexpected indentation: %w", lineNo, ErrInvalidFrontmatter)
		}

		inTags = false

		colonIdx := strings.IndexByte(rawLine, ':')
		if colonIdx <= 0 {
			return nil, fmt.Errorf("parse frontmatter line %d: expected 'key: value': %w", lineNo, ErrInvalidFrontmatter)
		}

		key := strings.TrimSpace(rawLine[:colonIdx])
		if key != rawLine[:colonIdx] || key == "" {
			return nil, fmt.Errorf("parse frontmatter line %d: malformed key %q: %w", lineNo, rawLine[:colonIdx], ErrInvalidFrontmatter)
		}
		if key == "<<" {
			return nil, fmt.Errorf("parse frontmatter line %d: YAML merge key '<<' is forbidden: %w", lineNo, ErrInvalidFrontmatter)
		}

		// Ensure ':' is followed by end-of-line or whitespace (standard YAML mapping).
		afterColon := rawLine[colonIdx+1:]
		if afterColon != "" && afterColon[0] != ' ' && afterColon[0] != '\t' {
			return nil, fmt.Errorf("parse frontmatter line %d: missing space after ':' for key %q: %w", lineNo, key, ErrInvalidFrontmatter)
		}

		switch key {
		case "slug", "name", "description", "tags":
		default:
			return nil, fmt.Errorf("parse frontmatter line %d: unknown key %q: %w", lineNo, key, ErrInvalidFrontmatter)
		}
		if seenKeys[key] {
			return nil, fmt.Errorf("parse frontmatter line %d: duplicate key %q: %w", lineNo, key, ErrInvalidFrontmatter)
		}
		seenKeys[key] = true

		valRaw := strings.TrimSpace(afterColon)
		if key == "tags" {
			if valRaw == "" || strings.HasPrefix(valRaw, "#") {
				inTags = true
				continue
			}
			if strings.HasPrefix(valRaw, "&") || strings.HasPrefix(valRaw, "*") || strings.HasPrefix(valRaw, "!") {
				return nil, fmt.Errorf("parse frontmatter line %d: YAML anchors/aliases/tags are forbidden: %w", lineNo, ErrInvalidFrontmatter)
			}
			if strings.HasPrefix(valRaw, "[") {
				tags, err := parseYAMLFlowStringList(valRaw, lineNo)
				if err != nil {
					return nil, err
				}
				skill.Tags = tags
				continue
			}
			return nil, fmt.Errorf("parse frontmatter line %d: tags must be a YAML sequence: %w", lineNo, ErrInvalidFrontmatter)
		}

		if valRaw == "" {
			return nil, fmt.Errorf("parse frontmatter line %d: key %q requires a single-line scalar value: %w", lineNo, key, ErrInvalidFrontmatter)
		}
		val, err := parseYAMLScalar(valRaw, lineNo)
		if err != nil {
			return nil, err
		}

		switch key {
		case "slug":
			skill.Slug = val
		case "name":
			skill.Name = val
		case "description":
			skill.Description = val
		}
	}

	if !seenKeys["slug"] {
		return nil, fmt.Errorf("parse frontmatter: missing required key \"slug\": %w", ErrInvalidSlug)
	}
	if !seenKeys["name"] {
		return nil, fmt.Errorf("parse frontmatter: missing required key \"name\": %w", ErrInvalidName)
	}
	if !seenKeys["description"] {
		return nil, fmt.Errorf("parse frontmatter: missing required key \"description\": %w", ErrInvalidDescription)
	}

	return &skill, nil
}

func parseYAMLScalar(raw string, lineNo int) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("parse frontmatter line %d: empty scalar value: %w", lineNo, ErrInvalidFrontmatter)
	}
	switch raw[0] {
	case '&', '*':
		return "", fmt.Errorf("parse frontmatter line %d: YAML anchor/alias is forbidden: %w", lineNo, ErrInvalidFrontmatter)
	case '!':
		return "", fmt.Errorf("parse frontmatter line %d: YAML explicit tag is forbidden: %w", lineNo, ErrInvalidFrontmatter)
	case '|', '>':
		return "", fmt.Errorf("parse frontmatter line %d: YAML block scalar is forbidden: %w", lineNo, ErrInvalidFrontmatter)
	case '{', '[', '?', '%', '@', '`':
		return "", fmt.Errorf("parse frontmatter line %d: unsupported YAML construct starting with %q: %w", lineNo, raw[0], ErrInvalidFrontmatter)
	case '"':
		return parseDoubleQuotedYAML(raw, lineNo)
	case '\'':
		return parseSingleQuotedYAML(raw, lineNo)
	}

	// Plain unquoted scalar: strip trailing unquoted comment (` #...`) if present.
	val := raw
	if commentIdx := strings.Index(val, " #"); commentIdx >= 0 {
		val = strings.TrimRight(val[:commentIdx], " \t")
	}
	// Reject embedded alias/anchor markers that look like YAML node syntax (e.g.
	// trailing inline constructs are prevented above; keep plain text safe).
	return val, nil
}

func parseDoubleQuotedYAML(raw string, lineNo int) (string, error) {
	var b strings.Builder
	i := 1
	closed := false
	for i < len(raw) {
		ch := raw[i]
		if ch == '"' {
			closed = true
			i++
			break
		}
		if ch == '\\' {
			i++
			if i >= len(raw) {
				return "", fmt.Errorf("parse frontmatter line %d: unterminated escape sequence: %w", lineNo, ErrInvalidFrontmatter)
			}
			esc := raw[i]
			switch esc {
			case '"', '\\', '/':
				b.WriteByte(esc)
				i++
			case 'n':
				b.WriteByte('\n')
				i++
			case 'r':
				b.WriteByte('\r')
				i++
			case 't':
				b.WriteByte('\t')
				i++
			case '0':
				return "", fmt.Errorf("parse frontmatter line %d: escaped NUL byte: %w", lineNo, ErrNULByte)
			case 'u':
				if i+5 > len(raw) {
					return "", fmt.Errorf("parse frontmatter line %d: invalid \\u escape: %w", lineNo, ErrInvalidFrontmatter)
				}
				code, err := strconv.ParseUint(raw[i+1:i+5], 16, 32)
				if err != nil {
					return "", fmt.Errorf("parse frontmatter line %d: invalid \\u escape: %w", lineNo, ErrInvalidFrontmatter)
				}
				if code == 0 {
					return "", fmt.Errorf("parse frontmatter line %d: escaped NUL byte: %w", lineNo, ErrNULByte)
				}
				r := rune(code)
				if !utf8.ValidRune(r) {
					return "", fmt.Errorf("parse frontmatter line %d: invalid unicode scalar \\u%s: %w", lineNo, raw[i+1:i+5], ErrInvalidFrontmatter)
				}
				b.WriteRune(r)
				i += 5
			case 'U':
				if i+9 > len(raw) {
					return "", fmt.Errorf("parse frontmatter line %d: invalid \\U escape: %w", lineNo, ErrInvalidFrontmatter)
				}
				code, err := strconv.ParseUint(raw[i+1:i+9], 16, 32)
				if err != nil {
					return "", fmt.Errorf("parse frontmatter line %d: invalid \\U escape: %w", lineNo, ErrInvalidFrontmatter)
				}
				if code == 0 {
					return "", fmt.Errorf("parse frontmatter line %d: escaped NUL byte: %w", lineNo, ErrNULByte)
				}
				r := rune(code)
				if code > utf8.MaxRune || !utf8.ValidRune(r) {
					return "", fmt.Errorf("parse frontmatter line %d: invalid unicode scalar \\U%s: %w", lineNo, raw[i+1:i+9], ErrInvalidFrontmatter)
				}
				b.WriteRune(r)
				i += 9
			default:
				return "", fmt.Errorf("parse frontmatter line %d: unsupported escape \\%c: %w", lineNo, esc, ErrInvalidFrontmatter)
			}
			continue
		}
		b.WriteByte(ch)
		i++
	}
	if !closed {
		return "", fmt.Errorf("parse frontmatter line %d: unterminated double-quoted string: %w", lineNo, ErrInvalidFrontmatter)
	}
	trailing := strings.TrimSpace(raw[i:])
	if trailing != "" && !strings.HasPrefix(trailing, "#") {
		return "", fmt.Errorf("parse frontmatter line %d: unexpected trailing content %q after quoted string: %w", lineNo, trailing, ErrInvalidFrontmatter)
	}
	return b.String(), nil
}

func parseSingleQuotedYAML(raw string, lineNo int) (string, error) {
	var b strings.Builder
	i := 1
	closed := false
	for i < len(raw) {
		if raw[i] == '\'' {
			if i+1 < len(raw) && raw[i+1] == '\'' {
				b.WriteByte('\'')
				i += 2
				continue
			}
			closed = true
			i++
			break
		}
		b.WriteByte(raw[i])
		i++
	}
	if !closed {
		return "", fmt.Errorf("parse frontmatter line %d: unterminated single-quoted string: %w", lineNo, ErrInvalidFrontmatter)
	}
	trailing := strings.TrimSpace(raw[i:])
	if trailing != "" && !strings.HasPrefix(trailing, "#") {
		return "", fmt.Errorf("parse frontmatter line %d: unexpected trailing content %q after quoted string: %w", lineNo, trailing, ErrInvalidFrontmatter)
	}
	return b.String(), nil
}

func parseYAMLFlowStringList(raw string, lineNo int) ([]string, error) {
	// Strip optional trailing comment outside brackets.
	closeIdx := -1
	inSingle := false
	inDouble := false
	escaped := false
	for i := 1; i < len(raw); i++ {
		ch := raw[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(raw) && raw[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[', '{', '}':
			return nil, fmt.Errorf("parse frontmatter line %d: nested collections in tags are forbidden: %w", lineNo, ErrInvalidFrontmatter)
		case ']':
			closeIdx = i
		}
		if closeIdx != -1 {
			break
		}
	}
	if closeIdx == -1 {
		return nil, fmt.Errorf("parse frontmatter line %d: unterminated flow sequence for tags: %w", lineNo, ErrInvalidFrontmatter)
	}
	trailing := strings.TrimSpace(raw[closeIdx+1:])
	if trailing != "" && !strings.HasPrefix(trailing, "#") {
		return nil, fmt.Errorf("parse frontmatter line %d: unexpected trailing content %q after tags list: %w", lineNo, trailing, ErrInvalidFrontmatter)
	}

	inner := strings.TrimSpace(raw[1:closeIdx])
	if inner == "" {
		return []string{}, nil
	}

	var parts []string
	start := 0
	inSingle = false
	inDouble = false
	escaped = false
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(inner) && inner[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ',':
			parts = append(parts, strings.TrimSpace(inner[start:i]))
			start = i + 1
		}
	}
	parts = append(parts, strings.TrimSpace(inner[start:]))

	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("parse frontmatter line %d: empty element in tags flow sequence: %w", lineNo, ErrInvalidTags)
		}
		val, err := parseYAMLScalar(p, lineNo)
		if err != nil {
			return nil, err
		}
		out = append(out, val)
		if len(out) > maxRawTagsInput {
			return nil, fmt.Errorf("parse frontmatter line %d: too many tags: %w", lineNo, ErrInvalidTags)
		}
	}
	return out, nil
}
