package ai

import (
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// TruncateConfig configures the dual-path output pipeline defined in
// docs/specs/APIS-tech-spec-v1.0.md Section 6.3.
type TruncateConfig struct {
	MaxAuditBytes int
	MaxLLMBytes   int
	MaxLLMLines   int
	HeadLines     int
	TailLines     int
	HardLLMBytes  int
}

// OutputPair holds both the audit/frontend output (up to 1 MiB, raw ANSI kept)
// and the sanitized, head+tail truncated output fed back to the LLM.
type OutputPair struct {
	AuditText      string
	AuditTruncated bool
	LLMText        string
	LLMTruncated   bool
	TotalLines     int
	OmittedLines   int
}

func (c TruncateConfig) withDefaults() TruncateConfig {
	if c.MaxAuditBytes <= 0 {
		c.MaxAuditBytes = protocol.DefaultMaxOutputBytes
	}
	if c.MaxLLMBytes <= 0 {
		c.MaxLLMBytes = DefaultLLMMaxBytes
	}
	if c.MaxLLMLines <= 0 {
		c.MaxLLMLines = DefaultLLMMaxLines
	}
	if c.HeadLines <= 0 {
		c.HeadLines = DefaultLLMHeadLines
	}
	if c.TailLines <= 0 {
		c.TailLines = DefaultLLMTailLines
	}
	if c.HardLLMBytes <= 0 {
		c.HardLLMBytes = DefaultLLMHardBytes
	}
	return c
}

// StripANSI strips ANSI/VT escape sequences (CSI, OSC, DCS/SOS/PM/APC, 2-byte
// ESC sequences, 8-bit C1 CSI), normalizes CRLF to LF, and filters NUL, non-printable
// binary control bytes, and invalid UTF-8 sequences while preserving '\n', '\t',
// and valid printable Unicode (such as CJK text).
func StripANSI(s string) string {
	if s == "" {
		return ""
	}

	var b strings.Builder
	b.Grow(len(s))

	i := 0
	for i < len(s) {
		ch := s[i]

		// Handle ESC sequences.
		if ch == 0x1b {
			i = skipEscapeSequence(s, i)
			continue
		}

		// Normalize CRLF -> LF and drop standalone CR.
		if ch == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				b.WriteByte('\n')
				i += 2
			} else {
				i++
			}
			continue
		}

		if ch == '\n' || ch == '\t' {
			b.WriteByte(ch)
			i++
			continue
		}

		// Fast path for printable ASCII.
		if ch >= 0x20 && ch < 0x7f {
			b.WriteByte(ch)
			i++
			continue
		}

		// Drop C0 controls and DEL.
		if ch < 0x20 || ch == 0x7f {
			i++
			continue
		}

		// Decode multi-byte UTF-8 rune.
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// Invalid UTF-8 byte: drop it.
			i++
			continue
		}
		// Handle 8-bit CSI (U+009B).
		if r == 0x9b {
			i += size
			i = skipCSIParams(s, i)
			continue
		}
		// Drop C1 control characters (U+0080..U+009F).
		if r >= 0x80 && r <= 0x9f {
			i += size
			continue
		}

		b.WriteRune(r)
		i += size
	}

	return b.String()
}

func skipEscapeSequence(s string, escIdx int) int {
	n := len(s)
	i := escIdx + 1
	if i >= n {
		return n
	}

	next := s[i]
	switch next {
	case '[':
		// CSI: ESC [ params (0x30-0x3F)* intermediates (0x20-0x2F)* final (0x40-0x7E)
		return skipCSIParams(s, i+1)
	case ']':
		// OSC: ESC ] ... (BEL or ST ESC \)
		return skipStringTerminated(s, i+1, true)
	case 'P', 'X', '^', '_':
		// DCS, SOS, PM, APC: terminated by ST (ESC \)
		return skipStringTerminated(s, i+1, false)
	default:
		// Standard 2+ byte ESC sequence: intermediate bytes (0x20-0x2F)* + final byte (0x30-0x7E)
		for i < n && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < n && s[i] >= 0x30 && s[i] <= 0x7e {
			return i + 1
		}
		return i
	}
}

func skipCSIParams(s string, i int) int {
	n := len(s)
	for i < n && s[i] >= 0x30 && s[i] <= 0x3f {
		i++
	}
	for i < n && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < n && s[i] >= 0x40 && s[i] <= 0x7e {
		return i + 1
	}
	return i
}

func skipStringTerminated(s string, i int, allowBEL bool) int {
	n := len(s)
	for i < n {
		if allowBEL && s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b {
			if i+1 < n && s[i+1] == '\\' {
				return i + 2
			}
		}
		i++
	}
	return n
}

// TruncateUTF8 caps s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// SanitizeAndTruncate implements the dual-path output pipeline:
//   - Audit/frontend path retains up to MaxAuditBytes (1 MiB) with raw ANSI preserved.
//   - LLM path strips ANSI/binary controls and, if output exceeds MaxLLMBytes (8 KiB)
//     or MaxLLMLines (200), retains HeadLines (80) + marker + TailLines (80).
func SanitizeAndTruncate(raw string, cfg TruncateConfig) OutputPair {
	cfg = cfg.withDefaults()

	auditText, auditTrunc := TruncateUTF8(raw, cfg.MaxAuditBytes)
	clean := StripANSI(auditText)

	lines := splitLogicalLines(clean)
	totalLines := len(lines)

	if len(clean) <= cfg.MaxLLMBytes && totalLines <= cfg.MaxLLMLines {
		return OutputPair{
			AuditText:      auditText,
			AuditTruncated: auditTrunc,
			LLMText:        clean,
			LLMTruncated:   false,
			TotalLines:     totalLines,
			OmittedLines:   0,
		}
	}

	if totalLines > cfg.HeadLines+cfg.TailLines {
		omitted := totalLines - cfg.HeadLines - cfg.TailLines
		marker := fmt.Sprintf("[... 已省略中间 %d 行日志，完整输出已展示给用户 ...]", omitted)

		headPart := strings.Join(lines[:cfg.HeadLines], "\n")
		tailPart := strings.Join(lines[totalLines-cfg.TailLines:], "\n")
		combined := headPart + "\n" + marker + "\n" + tailPart

		if len(combined) > cfg.HardLLMBytes {
			combined = truncateHeadTailBytes(combined, cfg.HardLLMBytes)
		}

		return OutputPair{
			AuditText:      auditText,
			AuditTruncated: auditTrunc,
			LLMText:        combined,
			LLMTruncated:   true,
			TotalLines:     totalLines,
			OmittedLines:   omitted,
		}
	}

	// Few long lines exceeding MaxLLMBytes (e.g., a single 20 KiB line).
	llmText := truncateHeadTailBytes(clean, cfg.MaxLLMBytes)
	return OutputPair{
		AuditText:      auditText,
		AuditTruncated: auditTrunc,
		LLMText:        llmText,
		LLMTruncated:   true,
		TotalLines:     totalLines,
		OmittedLines:   0,
	}
}

func splitLogicalLines(s string) []string {
	if s == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(s, "\n")
	if trimmed == "" {
		return []string{""}
	}
	return strings.Split(trimmed, "\n")
}

func truncateHeadTailBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 64 {
		out, _ := TruncateUTF8(s, maxBytes)
		return out
	}

	// Reserve space for the omission marker; compute exact omitted bytes once.
	placeholder := "\n[... 已省略中间 0000000 字节日志，完整输出已展示给用户 ...]\n"
	avail := maxBytes - len(placeholder)
	if avail < 32 {
		out, _ := TruncateUTF8(s, maxBytes)
		return out
	}

	headBudget := avail / 2
	tailBudget := avail - headBudget

	head, _ := TruncateUTF8(s, headBudget)
	tail := suffixUTF8(s, tailBudget)
	omitted := len(s) - len(head) - len(tail)
	if omitted < 0 {
		omitted = 0
	}

	marker := fmt.Sprintf("\n[... 已省略中间 %d 字节日志，完整输出已展示给用户 ...]\n", omitted)
	combined := head + marker + tail
	if len(combined) > maxBytes {
		// Re-trim head/tail slightly if digit width grew beyond placeholder estimate.
		excess := len(combined) - maxBytes
		if len(head) > excess {
			head, _ = TruncateUTF8(head, len(head)-excess)
			omitted = len(s) - len(head) - len(tail)
			marker = fmt.Sprintf("\n[... 已省略中间 %d 字节日志，完整输出已展示给用户 ...]\n", omitted)
			combined = head + marker + tail
		}
		if len(combined) > maxBytes {
			combined, _ = TruncateUTF8(combined, maxBytes)
		}
	}
	return combined
}

func suffixUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// OutputAccumulator collects streaming command output safely up to a hard byte
// cap (default 1 MiB) while preserving UTF-8 boundaries.
type OutputAccumulator struct {
	mu        sync.Mutex
	buf       strings.Builder
	maxBytes  int
	truncated bool
}

// NewOutputAccumulator creates an OutputAccumulator capped at maxBytes.
func NewOutputAccumulator(maxBytes int) *OutputAccumulator {
	if maxBytes <= 0 {
		maxBytes = protocol.DefaultMaxOutputBytes
	}
	return &OutputAccumulator{
		maxBytes: maxBytes,
	}
}

// WriteChunk appends chunk up to the configured byte cap on UTF-8 rune boundaries.
func (a *OutputAccumulator) WriteChunk(chunk string) {
	if chunk == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.truncated {
		return
	}

	remaining := a.maxBytes - a.buf.Len()
	if remaining <= 0 {
		a.truncated = true
		return
	}

	if len(chunk) <= remaining {
		a.buf.WriteString(chunk)
		return
	}

	part, _ := TruncateUTF8(chunk, remaining)
	a.buf.WriteString(part)
	a.truncated = true
}

// String returns the accumulated output string.
func (a *OutputAccumulator) String() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.buf.String()
}

// Truncated reports whether incoming chunks exceeded maxBytes.
func (a *OutputAccumulator) Truncated() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.truncated
}

// Len returns the number of accumulated bytes.
func (a *OutputAccumulator) Len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.buf.Len()
}
