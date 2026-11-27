package ai

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestStripANSI(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "sgr_and_truecolor",
			in:   "\x1b[31mERROR\x1b[0m \x1b[38;2;255;100;0m服务异常\x1b[0m",
			want: "ERROR 服务异常",
		},
		{
			name: "cursor_and_erase_sequences",
			in:   "\x1b[2J\x1b[H\x1b[10;20Hhello\x1b[K",
			want: "hello",
		},
		{
			name: "osc_bel_and_st",
			in:   "\x1b]0;window title\x07ok-\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\",
			want: "ok-link",
		},
		{
			name: "dcs_and_charset_esc",
			in:   "\x1bP1$q\x1b\\\x1b(B\x1b=ready",
			want: "ready",
		},
		{
			name: "c1_csi_and_controls",
			in:   "\u009b32mgreen\u009b0m\x00\x01\x07\x7f\u0085",
			want: "green",
		},
		{
			name: "crlf_and_tabs_and_invalid_utf8",
			in:   "line1\r\nline2\tcol2\r\xff\xfe中文",
			want: "line1\nline2\tcol2中文",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := StripANSI(tc.in)
			if got != tc.want {
				t.Fatalf("StripANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("StripANSI produced invalid UTF-8: %q", got)
			}
		})
	}
}

func TestSanitizeAndTruncate_UnderThreshold(t *testing.T) {
	t.Parallel()

	raw := "\x1b[32mOK\x1b[0m\nline 2\nline 3\n"
	pair := SanitizeAndTruncate(raw, TruncateConfig{})

	if pair.AuditText != raw {
		t.Fatalf("AuditText did not preserve raw ANSI: got %q, want %q", pair.AuditText, raw)
	}
	if pair.AuditTruncated {
		t.Fatalf("expected AuditTruncated=false")
	}
	if pair.LLMTruncated {
		t.Fatalf("expected LLMTruncated=false")
	}
	if pair.LLMText != "OK\nline 2\nline 3\n" {
		t.Fatalf("unexpected LLMText: %q", pair.LLMText)
	}
	if pair.TotalLines != 3 {
		t.Fatalf("TotalLines = %d, want 3", pair.TotalLines)
	}
}

func TestSanitizeAndTruncate_Over200Lines_Head80Tail80(t *testing.T) {
	t.Parallel()

	var rawBuilder strings.Builder
	for i := 1; i <= 250; i++ {
		fmt.Fprintf(&rawBuilder, "\x1b[33m[line-%03d]\x1b[0m 日志内容\n", i)
	}
	raw := rawBuilder.String()

	pair := SanitizeAndTruncate(raw, TruncateConfig{})
	if pair.AuditTruncated {
		t.Fatalf("expected AuditTruncated=false")
	}
	if pair.AuditText != raw {
		t.Fatalf("expected AuditText to preserve full 250 ANSI lines")
	}
	if !pair.LLMTruncated {
		t.Fatalf("expected LLMTruncated=true")
	}
	if pair.TotalLines != 250 || pair.OmittedLines != 90 {
		t.Fatalf("TotalLines=%d OmittedLines=%d, want 250 and 90", pair.TotalLines, pair.OmittedLines)
	}
	if strings.Contains(pair.LLMText, "\x1b") {
		t.Fatalf("LLMText must not contain ANSI escape sequences")
	}

	wantMarker := "[... 已省略中间 90 行日志，完整输出已展示给用户 ...]"
	if !strings.Contains(pair.LLMText, wantMarker) {
		t.Fatalf("LLMText missing marker %q", wantMarker)
	}
	// Head 80 lines: line-001 .. line-080
	if !strings.Contains(pair.LLMText, "[line-001] 日志内容") || !strings.Contains(pair.LLMText, "[line-080] 日志内容") {
		t.Fatalf("LLMText missing head 80 lines")
	}
	if strings.Contains(pair.LLMText, "[line-081] 日志内容") {
		t.Fatalf("LLMText should omit line-081")
	}
	// Tail 80 lines: line-171 .. line-250
	if strings.Contains(pair.LLMText, "[line-170] 日志内容") {
		t.Fatalf("LLMText should omit line-170")
	}
	if !strings.Contains(pair.LLMText, "[line-171] 日志内容") || !strings.Contains(pair.LLMText, "[line-250] 日志内容") {
		t.Fatalf("LLMText missing tail 80 lines")
	}
}

func TestSanitizeAndTruncate_Over8KB_SingleLineUTF8Safe(t *testing.T) {
	t.Parallel()

	// 6000 Chinese characters (~18 KB) on a single line.
	raw := "HEAD-" + strings.Repeat("中", 6000) + "-TAIL"
	pair := SanitizeAndTruncate(raw, TruncateConfig{})

	if !pair.LLMTruncated {
		t.Fatalf("expected LLMTruncated=true")
	}
	if len(pair.LLMText) > DefaultLLMMaxBytes {
		t.Fatalf("LLMText length %d exceeds 8KB cap %d", len(pair.LLMText), DefaultLLMMaxBytes)
	}
	if !utf8.ValidString(pair.LLMText) {
		t.Fatalf("LLMText is not valid UTF-8")
	}
	if !strings.HasPrefix(pair.LLMText, "HEAD-") || !strings.HasSuffix(pair.LLMText, "-TAIL") {
		t.Fatalf("expected HEAD- prefix and -TAIL suffix preserved")
	}
	if !strings.Contains(pair.LLMText, "字节日志，完整输出已展示给用户") {
		t.Fatalf("expected byte omission marker in LLMText")
	}
}

func TestSanitizeAndTruncate_Over1MB_AuditCapUTF8Safe(t *testing.T) {
	t.Parallel()

	// ~1.2 MiB of 3-byte UTF-8 runes.
	raw := strings.Repeat("测", 410*1024)
	pair := SanitizeAndTruncate(raw, TruncateConfig{})

	if !pair.AuditTruncated {
		t.Fatalf("expected AuditTruncated=true")
	}
	if len(pair.AuditText) > 1048576 {
		t.Fatalf("AuditText length %d exceeds 1MiB cap", len(pair.AuditText))
	}
	if !utf8.ValidString(pair.AuditText) {
		t.Fatalf("AuditText split a multi-byte UTF-8 rune")
	}
}

func TestOutputAccumulator_ConcurrentAndCap(t *testing.T) {
	t.Parallel()

	acc := NewOutputAccumulator(100)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				acc.WriteChunk("日志abc-")
			}
		}()
	}
	wg.Wait()

	if !acc.Truncated() {
		t.Fatalf("expected Truncated()=true")
	}
	if acc.Len() > 100 {
		t.Fatalf("Len()=%d exceeds cap 100", acc.Len())
	}
	if !utf8.ValidString(acc.String()) {
		t.Fatalf("accumulated string is invalid UTF-8")
	}
}
