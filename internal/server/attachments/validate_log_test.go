package attachments

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
)

func TestStoreLogExtensionAndMIMEWhitelists(t *testing.T) {
	if err := ValidateExtension(".log"); err != nil {
		t.Fatalf("ValidateExtension(.log) failed: %v", err)
	}
	for _, mime := range []string{"text/plain", "text/plain; charset=utf-8", "TEXT/PLAIN; CHARSET=UTF-8"} {
		ext, err := CanonicalExtensionForMIME(mime)
		if err != nil || ext != ".log" {
			t.Fatalf("CanonicalExtensionForMIME(%q) = (%q, %v), want (.log, nil)", mime, ext, err)
		}
	}

	// Verify LocalStore Save/Open/Delete round-trip for .log files.
	ctx := context.Background()
	ls, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	content := []byte("2026-12-28 10:00:00 ERROR ORA-01555: snapshot too old\n")
	blob, err := ls.Save(ctx, "sess_log_1", "att_log_1", ".log", bytes.NewReader(content))
	if err != nil {
		t.Fatalf("LocalStore.Save(.log): %v", err)
	}
	rc, err := ls.Open(ctx, blob.StorageKey)
	if err != nil {
		t.Fatalf("LocalStore.Open(.log): %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("round-trip mismatch: got=%q err=%v", string(got), err)
	}
}

func TestValidateLog_UTF8UTF16AndGB18030Normalization(t *testing.T) {
	t.Run("utf8_with_bom_crlf_ansi_and_redaction", func(t *testing.T) {
		rawText := strings.Join([]string{
			"\x1b[31m2026-12-27 14:02:11 ERROR\x1b[0m ORA-01555: snapshot too old: rollback segment number 12",
			"\x1b]0;ops-terminal\x072026-12-27 14:03:00 WARN retrying connection to 10.0.0.5:1521",
			"2026-12-27 14:04:00 ERROR Authorization: Bearer tok_super_secret_12345 api_key=sk-proj-secretKey00001111",
			"2026-12-27 16:48:09 FATAL ORA-01555: snapshot too old: rollback segment number 88",
		}, "\r\n") + "\r\n"
		withBOM := append([]byte{0xef, 0xbb, 0xbf}, []byte(rawText)...)

		got, err := ValidateLogReader(bytes.NewReader(withBOM), DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("ValidateLogReader failed: %v", err)
		}
		if got.MIMEType != "text/plain; charset=utf-8" || got.Extension != ".log" || got.Encoding != "utf-8" {
			t.Fatalf("unexpected metadata: mime=%q ext=%q enc=%q", got.MIMEType, got.Extension, got.Encoding)
		}
		if got.LineCount != 4 {
			t.Fatalf("LineCount = %d, want 4", got.LineCount)
		}
		if got.RedactionCount != 2 {
			t.Fatalf("RedactionCount = %d, want 2", got.RedactionCount)
		}
		outStr := string(got.Data)
		if strings.Contains(outStr, "\r") || strings.Contains(outStr, "\x1b") {
			t.Fatalf("expected LF-only ANSI-free output, got %q", outStr)
		}
		if strings.Contains(outStr, "tok_super_secret_12345") || strings.Contains(outStr, "sk-proj-secretKey00001111") {
			t.Fatalf("redaction leaked secret in output: %s", outStr)
		}
		if !strings.Contains(outStr, "10.0.0.5:1521") || !strings.Contains(outStr, "ORA-01555") {
			t.Fatalf("expected IP and ORA error code preserved: %s", outStr)
		}
		// Verify SHA256 and SizeBytes match final redacted Data.
		wantSum := sha256.Sum256(got.Data)
		if got.SizeBytes != int64(len(got.Data)) || got.SHA256 != hex.EncodeToString(wantSum[:]) {
			t.Fatalf("size/sha mismatch: size=%d len=%d sha=%s", got.SizeBytes, len(got.Data), got.SHA256)
		}
		// Verify SummaryJSON fields and determinism.
		if len(got.SummaryJSON) > MaxLogSummaryBytes || !json.Valid([]byte(got.SummaryJSON)) {
			t.Fatalf("invalid or oversized summary_json (%d bytes): %s", len(got.SummaryJSON), got.SummaryJSON)
		}
		if got.Summary.LevelCounts.Fatal != 1 || got.Summary.LevelCounts.Error != 2 || got.Summary.LevelCounts.Warn != 1 {
			t.Fatalf("unexpected level_counts: %+v", got.Summary.LevelCounts)
		}
		if got.Summary.TimeRange == nil || got.Summary.TimeRange.First != "2026-12-27 14:02:11" || got.Summary.TimeRange.Last != "2026-12-27 16:48:09" {
			t.Fatalf("unexpected time_range: %+v", got.Summary.TimeRange)
		}
		if len(got.Summary.TopErrors) == 0 || got.Summary.TopErrors[0].Count != 2 || !strings.Contains(got.Summary.TopErrors[0].Fingerprint, "ORA-01555") {
			t.Fatalf("unexpected top_errors: %+v", got.Summary.TopErrors)
		}
		// Second validation on original input must yield byte-for-byte identical SummaryJSON.
		got2, err := ValidateLogBytes(withBOM, DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("second ValidateLogBytes failed: %v", err)
		}
		if got2.SummaryJSON != got.SummaryJSON || got2.SHA256 != got.SHA256 {
			t.Fatalf("non-deterministic output:\n1: %s\n2: %s", got.SummaryJSON, got2.SummaryJSON)
		}
	})

	t.Run("gb18030_chinese_log", func(t *testing.T) {
		utf8Src := "2026-12-28 09:00:01 ERROR 数据库连接池耗尽，主机 10.10.1.8 连接超时 password=DbPass123\r\n2026-12-28 09:00:02 WARN 正在重试连接\r\n"
		gbBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(utf8Src))
		if err != nil {
			t.Fatalf("encode gb18030: %v", err)
		}
		if utf8.Valid(gbBytes) {
			t.Fatalf("test fixture unexpectedly valid utf8")
		}

		got, err := ValidateLogBytes(gbBytes, DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("ValidateLogBytes(gb18030) failed: %v", err)
		}
		if got.Encoding != "gb18030" {
			t.Fatalf("Encoding = %q, want gb18030", got.Encoding)
		}
		outStr := string(got.Data)
		if !utf8.ValidString(outStr) || !strings.Contains(outStr, "数据库连接池耗尽") {
			t.Fatalf("decoded Chinese text missing or invalid UTF-8: %q", outStr)
		}
		if strings.Contains(outStr, "DbPass123") || !strings.Contains(outStr, "password=[REDACTED]") {
			t.Fatalf("gb18030 password redaction failed: %q", outStr)
		}
		if got.RedactionCount != 1 || got.LineCount != 2 {
			t.Fatalf("unexpected counts: redaction=%d lines=%d", got.RedactionCount, got.LineCount)
		}
	})

	t.Run("utf16le_and_utf16be_bom", func(t *testing.T) {
		src := "2026-12-28 11:00:00 ERROR 服务启动失败 token=secret_utf16_tok\r\n"
		for _, tc := range []struct {
			name   string
			endian unicode.Endianness
		}{
			{"utf-16le", unicode.LittleEndian},
			{"utf-16be", unicode.BigEndian},
		} {
			enc := unicode.UTF16(tc.endian, unicode.ExpectBOM).NewEncoder()
			encoded, err := enc.Bytes([]byte(src))
			if err != nil {
				t.Fatalf("encode %s: %v", tc.name, err)
			}
			got, err := ValidateLogBytes(encoded, DefaultMaxLogBytes)
			if err != nil {
				t.Fatalf("ValidateLogBytes(%s) failed: %v", tc.name, err)
			}
			if got.Encoding != tc.name {
				t.Fatalf("Encoding = %q, want %q", got.Encoding, tc.name)
			}
			if !strings.Contains(string(got.Data), "服务启动失败") || strings.Contains(string(got.Data), "secret_utf16_tok") {
				t.Fatalf("unexpected decoded %s output: %q", tc.name, string(got.Data))
			}
		}
	})
}

func TestValidateLog_AdversarialCases(t *testing.T) {
	t.Run("rejects_binary_magic_headers", func(t *testing.T) {
		cases := []struct {
			name    string
			payload []byte
		}{
			{"elf", append([]byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0}, bytes.Repeat([]byte("A"), 100)...)},
			{"pe_mz", append([]byte{'M', 'Z', 0x90, 0x00, 0x03, 0x00}, make([]byte, 80)...)},
			{"zip", append([]byte{'P', 'K', 0x03, 0x04, 0x14, 0x00}, bytes.Repeat([]byte("x"), 64)...)},
			{"gzip", append([]byte{0x1f, 0x8b, 0x08, 0x00}, bytes.Repeat([]byte("x"), 64)...)},
			{"pdf", []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n")},
			{"ole2", append([]byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}, bytes.Repeat([]byte("x"), 64)...)},
			{"png", makeValidPNG(t, 4, 4)},
			{"jpeg", makeValidJPEG(t, 4, 4)},
			{"webp", makeMinimalStaticWebP()},
			{"sqlite", append([]byte("SQLite format 3\x00"), make([]byte, 64)...)},
			{"macho", append([]byte{0xcf, 0xfa, 0xed, 0xfe}, bytes.Repeat([]byte("x"), 64)...)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ValidateLogBytes(tc.payload, DefaultMaxLogBytes); !errors.Is(err, ErrUnsupportedMediaType) {
					t.Fatalf("%s: got err=%v, want ErrUnsupportedMediaType", tc.name, err)
				}
			})
		}
	})

	t.Run("rejects_nul_bytes_and_excess_control_chars", func(t *testing.T) {
		// Single NUL byte embedded in ASCII log.
		withNUL := []byte("2026-12-28 INFO normal log line\x00with nul\n")
		if _, err := ValidateLogBytes(withNUL, DefaultMaxLogBytes); !errors.Is(err, ErrUnsupportedMediaType) {
			t.Fatalf("NUL byte got err=%v, want ErrUnsupportedMediaType", err)
		}

		// >2% control chars (e.g. 5% 0x07 BEL).
		ctrlHeavy := append(bytes.Repeat([]byte("a"), 950), bytes.Repeat([]byte{0x07}, 50)...)
		if _, err := ValidateLogBytes(ctrlHeavy, DefaultMaxLogBytes); !errors.Is(err, ErrUnsupportedMediaType) {
			t.Fatalf("control-heavy payload got err=%v, want ErrUnsupportedMediaType", err)
		}

		// Bare ESC flooding (not valid ANSI sequences) must also fail post-ANSI check.
		bareESC := append(bytes.Repeat([]byte("a"), 900), bytes.Repeat([]byte{0x1b}, 100)...)
		if _, err := ValidateLogBytes(bareESC, DefaultMaxLogBytes); !errors.Is(err, ErrUnsupportedMediaType) {
			t.Fatalf("bare ESC flood got err=%v, want ErrUnsupportedMediaType", err)
		}

		// Empty and nil reader.
		if _, err := ValidateLogReader(nil, DefaultMaxLogBytes); !errors.Is(err, ErrUnsupportedMediaType) {
			t.Fatalf("nil reader got err=%v, want ErrUnsupportedMediaType", err)
		}
		if _, err := ValidateLogBytes(nil, DefaultMaxLogBytes); !errors.Is(err, ErrUnsupportedMediaType) {
			t.Fatalf("empty bytes got err=%v, want ErrUnsupportedMediaType", err)
		}
	})

	t.Run("enforces_10MiB_max_size_limit", func(t *testing.T) {
		tooBig := bytes.Repeat([]byte("a"), int(DefaultMaxLogBytes)+1)
		if _, err := ValidateLogReader(bytes.NewReader(tooBig), DefaultMaxLogBytes); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("10MiB+1 got err=%v, want ErrTooLarge", err)
		}
	})

	t.Run("truncates_32KiB_single_line_without_splitting_utf8", func(t *testing.T) {
		// 1 MiB single line made of 3-byte Chinese runes, no newlines.
		hugeLine := strings.Repeat("错", 350_000)
		got, err := ValidateLogBytes([]byte(hugeLine), DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("ValidateLogBytes(huge single line) failed: %v", err)
		}
		if got.LineCount != 1 {
			t.Fatalf("LineCount = %d, want 1", got.LineCount)
		}
		if len(got.Data) > MaxLogLineBytes {
			t.Fatalf("truncated line len = %d, want <= %d", len(got.Data), MaxLogLineBytes)
		}
		if !utf8.Valid(got.Data) {
			t.Fatalf("truncated line is not valid UTF-8")
		}
		if !strings.HasSuffix(string(got.Data), logLineTruncatedSuffix) {
			t.Fatalf("expected suffix %q, got tail %q", logLineTruncatedSuffix, string(got.Data[len(got.Data)-32:]))
		}
	})

	t.Run("caps_summary_json_at_4KiB_deterministically", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 30; i++ {
			// Generate 30 distinct long error lines so TopErrors hits 10 long fingerprints.
			fmt.Fprintf(&b, "2026-12-28 12:00:%02d ERROR category_%02d %s\n", i, i, strings.Repeat("中文错误上下文详情信息", 25))
		}
		got, err := ValidateLogBytes([]byte(b.String()), DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("ValidateLogBytes failed: %v", err)
		}
		if len(got.SummaryJSON) > MaxLogSummaryBytes {
			t.Fatalf("SummaryJSON len = %d, want <= %d", len(got.SummaryJSON), MaxLogSummaryBytes)
		}
		if !json.Valid([]byte(got.SummaryJSON)) {
			t.Fatalf("SummaryJSON is not valid JSON: %s", got.SummaryJSON)
		}
		if len(got.Summary.TopErrors) > maxTopErrorFingerprints {
			t.Fatalf("TopErrors len = %d, want <= %d", len(got.Summary.TopErrors), maxTopErrorFingerprints)
		}
	})

	t.Run("multiline_pem_key_redacted_before_disk", func(t *testing.T) {
		logText := strings.Join([]string{
			"2026-12-28 13:00:00 ERROR failed loading TLS key:",
			"-----BEGIN RSA PRIVATE KEY-----",
			"MIIEowIBAAKCAQEA00001111222233334444555566667777",
			"88889999aaaabbbbccccddddeeeeffff",
			"-----END RSA PRIVATE KEY-----",
			"2026-12-28 13:00:01 INFO fallback cert active",
		}, "\n") + "\n"

		got, err := ValidateLogBytes([]byte(logText), DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("ValidateLogBytes(PEM) failed: %v", err)
		}
		if got.RedactionCount != 1 {
			t.Fatalf("RedactionCount = %d, want 1", got.RedactionCount)
		}
		if strings.Contains(string(got.Data), "MIIEowIBAAKCAQEA") {
			t.Fatalf("PEM private key body leaked: %s", string(got.Data))
		}
	})
}

// TestM09_StreamingSingleLine10MiBMemoryBounded verifies M-09:
// A 10 MiB single-line log streamed through ValidateLogReader drops excess line tail bytes
// on the fly rather than allocating 4x input memory.
func TestM09_StreamingSingleLine10MiBMemoryBounded(t *testing.T) {
	const totalBytes = 10 * 1024 * 1024
	r := io.LimitReader(&repeatByteReader{b: 'A'}, totalBytes)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	got, err := ValidateLogReader(r, DefaultMaxLogBytes)
	if err != nil {
		t.Fatalf("ValidateLogReader(10MiB single line) failed: %v", err)
	}

	runtime.ReadMemStats(&after)
	allocDelta := after.TotalAlloc - before.TotalAlloc

	if got.LineCount != 1 {
		t.Fatalf("LineCount = %d, want 1", got.LineCount)
	}
	if len(got.Data) != MaxLogLineBytes {
		t.Fatalf("truncated line len = %d, want %d", len(got.Data), MaxLogLineBytes)
	}
	if !utf8.Valid(got.Data) {
		t.Fatalf("truncated line is not valid UTF-8")
	}
	if !strings.HasSuffix(string(got.Data), logLineTruncatedSuffix) {
		t.Fatalf("missing truncation suffix")
	}
	// Streaming pipeline should allocate well below 1x input (previous implementation allocated 42.5 MiB / 4.25x).
	const maxAllowedAlloc = 8 * 1024 * 1024
	if allocDelta > maxAllowedAlloc {
		t.Fatalf("M-09 memory amplification regression: TotalAlloc delta = %d bytes (limit %d)", allocDelta, maxAllowedAlloc)
	}
}

type repeatByteReader struct {
	b byte
}

func (r *repeatByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

// TestL03_WindowedBinaryMagicBlocksTextPrefixedPolyglots verifies L-03 & R2-L-01:
// Text-prefixed PDF, ELF, and ZIP signatures anywhere within the 64 KiB probe window
// (including 2 KiB PDF, 5 KiB ELF/ZIP, and 32 KiB prefixes) are rejected with 415.
func TestL03_WindowedBinaryMagicBlocksTextPrefixedPolyglots(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{"prefixed_pdf", []byte("junk line before header\n%PDF-1.7\n1 0 obj\nendobj\n")},
		{"prefixed_elf", append([]byte("junk line\n\x7fELF"), []byte("payload text")...)},
		{"prefixed_zip", append([]byte("junk line\nPK\x03\x04"), []byte("payload text")...)},
		{"pdf_2KiB_prefix", append(bytes.Repeat([]byte("A"), 2048), []byte("\n%PDF-1.7\n1 0 obj\nendobj\n")...)},
		{"elf_5KiB_prefix", append(bytes.Repeat([]byte("A"), 5000), []byte("\n\x7fELFrest\n")...)},
		{"zip_5KiB_prefix", append(bytes.Repeat([]byte("A"), 5000), []byte("\nPK\x03\x04rest\n")...)},
		{"pdf_32KiB_prefix", append(bytes.Repeat([]byte("A"), 32*1024), []byte("\n%PDF-1.7\n")...)},
		{"elf_32KiB_prefix", append(bytes.Repeat([]byte("A"), 32*1024), []byte("\n\x7fELFrest\n")...)},
		{"zip_32KiB_prefix", append(bytes.Repeat([]byte("A"), 32*1024), []byte("\nPK\x03\x04rest\n")...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateLogBytes(tc.raw, DefaultMaxLogBytes); !errors.Is(err, ErrUnsupportedMediaType) {
				t.Fatalf("ValidateLogBytes(%s) err = %v, want ErrUnsupportedMediaType", tc.name, err)
			}
		})
	}
}

// TestR2L02_DeferredEncodingAfter64KiBASCIIPrefix verifies R2-L-02:
// Logs starting with >64 KiB of pure ASCII followed by either GB18030 or UTF-8
// Chinese text are classified dynamically without false 415 rejections or full-file buffering.
func TestR2L02_DeferredEncodingAfter64KiBASCIIPrefix(t *testing.T) {
	// 70,000 bytes of pure ASCII lines (> 64 KiB probe window).
	asciiPrefix := bytes.Repeat([]byte("2026-12-29 10:00:00 INFO normal ascii log line 0123456789abcdef\n"), 1100)
	if len(asciiPrefix) <= logEncodingSampleBytes {
		t.Fatalf("test fixture prefix too short: %d <= %d", len(asciiPrefix), logEncodingSampleBytes)
	}

	t.Run("gb18030_after_70KB_ascii_prefix", func(t *testing.T) {
		gbTail, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("2026-12-29 10:01:00 ERROR 中文日志内容正常解码\n"))
		if err != nil {
			t.Fatalf("encode gb18030 tail: %v", err)
		}
		payload := append(append([]byte(nil), asciiPrefix...), gbTail...)

		got, err := ValidateLogBytes(payload, DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("R2-L-02 ValidateLogBytes(70KB ASCII + GB18030) failed: %v", err)
		}
		if got.Encoding != "gb18030" {
			t.Fatalf("Encoding = %q, want gb18030", got.Encoding)
		}
		if !utf8.Valid(got.Data) || !strings.Contains(string(got.Data), "中文日志内容正常解码") {
			t.Fatalf("decoded GB18030 Chinese tail missing or invalid UTF-8")
		}
	})

	t.Run("utf8_after_70KB_ascii_prefix", func(t *testing.T) {
		utf8Tail := []byte("2026-12-29 10:01:00 ERROR 中文UTF8日志正常通过\n")
		payload := append(append([]byte(nil), asciiPrefix...), utf8Tail...)

		got, err := ValidateLogBytes(payload, DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("R2-L-02 ValidateLogBytes(70KB ASCII + UTF-8) failed: %v", err)
		}
		if got.Encoding != "utf-8" {
			t.Fatalf("Encoding = %q, want utf-8", got.Encoding)
		}
		if !utf8.Valid(got.Data) || !strings.Contains(string(got.Data), "中文UTF8日志正常通过") {
			t.Fatalf("decoded UTF-8 Chinese tail missing or invalid UTF-8")
		}
	})

	t.Run("gb18030_after_70KB_single_line_ascii_prefix", func(t *testing.T) {
		gbTail, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("\n中文\n"))
		if err != nil {
			t.Fatalf("encode gb18030: %v", err)
		}
		payload := append(bytes.Repeat([]byte("A"), 70_000), gbTail...)
		got, err := ValidateLogBytes(payload, DefaultMaxLogBytes)
		if err != nil {
			t.Fatalf("R2-L-02 single-line 70KB ASCII + GB18030 failed: %v", err)
		}
		if got.Encoding != "gb18030" {
			t.Fatalf("Encoding = %q, want gb18030", got.Encoding)
		}
		if !strings.Contains(string(got.Data), "中文") {
			t.Fatalf("missing decoded Chinese text in output")
		}
	})
}
