package attachments

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/redact"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

const (
	// DefaultMaxLogBytes is the default per-log-file hard upload limit (10 MiB).
	DefaultMaxLogBytes int64 = 10 * 1024 * 1024
	// MaxLogLineBytes caps a single normalized log line (32 KiB) to prevent memory/UI DoS.
	MaxLogLineBytes = 32 * 1024
	// MaxLogSummaryBytes caps the serialized deterministic summary_json payload (4 KiB).
	MaxLogSummaryBytes = 4 * 1024

	// DefaultLogInlineMaxBytes is the maximum byte size for Track 1 (inline_full) hydration.
	DefaultLogInlineMaxBytes int64 = 32 * 1024
	// DefaultLogInlineMaxLines is the maximum line count for Track 1 (inline_full) hydration.
	DefaultLogInlineMaxLines = 400

	logLineTruncatedSuffix      = "[...line truncated]"
	logEncodingSampleBytes      = 64 * 1024
	deferredEncodingSampleBytes = 8 * 1024
	maxControlCharRatio         = 0.02
	maxTopErrorFingerprints = 10
	maxTrackedFingerprints  = 4096
	maxFingerprintBytes     = 200
)

// LogTimeRange captures the earliest and latest recognized timestamp strings observed in a log.
type LogTimeRange struct {
	First string `json:"first,omitempty"`
	Last  string `json:"last,omitempty"`
}

// LogLevelCounts summarizes recognized severity levels observed across log lines.
type LogLevelCounts struct {
	Fatal int `json:"fatal"`
	Error int `json:"error"`
	Warn  int `json:"warn"`
}

// LogErrorFingerprint aggregates occurrences of a normalized error signature.
type LogErrorFingerprint struct {
	Fingerprint string `json:"fingerprint"`
	Count       int    `json:"count"`
	FirstLine   int    `json:"first_line"`
	LastLine    int    `json:"last_line"`
}

// LogSummary is the deterministic JSON structure persisted in session_attachments.summary_json.
type LogSummary struct {
	Version        int                   `json:"version"`
	LineCount      int                   `json:"line_count"`
	SizeBytes      int64                 `json:"size_bytes"`
	Encoding       string                `json:"encoding"`
	RedactionCount int                   `json:"redaction_count"`
	TimeRange      *LogTimeRange         `json:"time_range,omitempty"`
	LevelCounts    LogLevelCounts        `json:"level_counts"`
	TopErrors      []LogErrorFingerprint `json:"top_errors,omitempty"`
}

// ValidatedLog contains the normalized, ANSI-stripped, credential-redacted UTF-8+LF log
// payload and its deterministic precomputed metadata ready for atomic storage.
type ValidatedLog struct {
	Data           []byte
	MIMEType       string
	Extension      string
	Encoding       string
	LineCount      int
	RedactionCount int
	SizeBytes      int64
	SHA256         string
	Summary        LogSummary
	SummaryJSON    string
}

var (
	// ANSI CSI, OSC, and 2-byte ESC terminal sequences.
	reANSICSI   = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	reANSIOSC   = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	reANSIShort = regexp.MustCompile(`\x1b(?:[()][A-Za-z0-9]|[@-Z\\-_])`)

	// Common ops log timestamp formats (ISO-8601/RFC3339, slash datetime, syslog, CLF).
	reLogTimestamp = regexp.MustCompile(
		`(?:\b\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?(?:Z|[+-]\d{2}:?\d{2})?\b|\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[ ]+\d{1,2}[ ]+\d{2}:\d{2}:\d{2}\b|\b\d{2}/(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)/\d{4}:\d{2}:\d{2}:\d{2}\b)`,
	)

	// Log level indicators (ordered by precedence: fatal > error > warn).
	reLevelFatal = regexp.MustCompile(`(?i)\b(?:FATAL|CRITICAL|CRIT|PANIC|EMERG)\b`)
	reLevelError = regexp.MustCompile(`(?i)(?:\b(?:ERROR|ERR|SEVERE)\b|\bORA-\d{4,5}\b|\b[A-Za-z0-9_.]*(?:Exception|Error):|\bHTTP/[0-9.]+"?\s+5\d{2}\b)`)
	reLevelWarn  = regexp.MustCompile(`(?i)\b(?:WARN|WARNING)\b`)

	// Normalization regexes for deterministic error fingerprinting.
	reLeadingPrefix = regexp.MustCompile(`^\s*(?:\[?\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?(?:Z|[+-]\d{2}:?\d{2})?\]?\s*|\[?(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[ ]+\d{1,2}[ ]+\d{2}:\d{2}:\d{2}\]?\s*|\[?\d{2}/(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)/\d{4}:\d{2}:\d{2}:\d{2}(?:\s*[+-]\d{4})?\]?\s*)`)
	reLeadingLevel  = regexp.MustCompile(`(?i)^\s*\[?(?:FATAL|CRITICAL|CRIT|PANIC|EMERG|ERROR|ERR|SEVERE)\]?[:\-\s]+`)
	reUUID          = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reHexLiteral    = regexp.MustCompile(`\b0[xX][0-9a-fA-F]{4,}\b`)
	reIPv4Port      = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	reNumberToken   = regexp.MustCompile(`\b\d+\b`)
	reMultiSpace    = regexp.MustCompile(`\s+`)
)

type countingLimitReader struct {
	r        io.Reader
	maxBytes int64
	read     int64
	exceeded bool
}

func (c *countingLimitReader) Read(p []byte) (int, error) {
	if c.exceeded {
		return 0, fmt.Errorf("log payload size exceeds %d bytes: %w", c.maxBytes, ErrTooLarge)
	}
	rem := (c.maxBytes + 1) - c.read
	if rem <= 0 {
		c.exceeded = true
		return 0, fmt.Errorf("log payload size exceeds %d bytes: %w", c.maxBytes, ErrTooLarge)
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read > c.maxBytes {
		c.exceeded = true
		return n, fmt.Errorf("log payload size exceeds %d bytes: %w", c.maxBytes, ErrTooLarge)
	}
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return n, fmt.Errorf("request body limit exceeded: %w", ErrTooLarge)
		}
	}
	return n, err
}

// ValidateLogReader streams up to maxBytes from r, performing encoding auto-detection,
// binary magic rejection, line-ending normalization, ANSI stripping, and 32 KiB per-line
// tail discarding on the fly so pathological single-line inputs do not amplify heap memory (M-09).
func ValidateLogReader(r io.Reader, maxBytes int64) (*ValidatedLog, error) {
	if r == nil {
		return nil, fmt.Errorf("nil log reader: %w", ErrUnsupportedMediaType)
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}

	clr := &countingLimitReader{r: r, maxBytes: maxBytes}

	// Read initial probe window (up to 64 KiB) for binary magic & encoding detection.
	probeCap := logEncodingSampleBytes
	if int64(probeCap) > maxBytes+1 {
		probeCap = int(maxBytes + 1)
	}
	headBuf := make([]byte, probeCap)
	headN, headErr := io.ReadFull(clr, headBuf)
	if headErr != nil && !errors.Is(headErr, io.EOF) && !errors.Is(headErr, io.ErrUnexpectedEOF) {
		if errors.Is(headErr, ErrTooLarge) {
			return nil, headErr
		}
		return nil, fmt.Errorf("read log attachment payload: %w", headErr)
	}
	head := headBuf[:headN]
	if len(head) == 0 {
		return nil, fmt.Errorf("empty log payload: %w", ErrUnsupportedMediaType)
	}
	if clr.exceeded || int64(len(head)) > maxBytes {
		return nil, fmt.Errorf("log payload size exceeds %d bytes: %w", maxBytes, ErrTooLarge)
	}
	hitEOFInProbe := errors.Is(headErr, io.EOF) || errors.Is(headErr, io.ErrUnexpectedEOF)

	if magicKind, isBinary := detectBlockedBinaryMagic(head); isBinary {
		return nil, fmt.Errorf("detected binary or archive signature (%s): %w", magicKind, ErrUnsupportedMediaType)
	}

	var rest io.Reader = bytes.NewReader(nil)
	if !hitEOFInProbe {
		rest = clr
	}

	stream, err := openDecodedLogStream(head, rest, hitEOFInProbe)
	if err != nil {
		return nil, err
	}

	normalized, err := streamNormalizeAndTruncateLines(stream, MaxLogLineBytes)
	if err != nil {
		return nil, err
	}
	encodingName := stream.encodingName
	if clr.exceeded || clr.read > maxBytes {
		return nil, fmt.Errorf("log payload size exceeds %d bytes: %w", maxBytes, ErrTooLarge)
	}
	if stream.requireEvenBytes && clr.read%2 != 0 {
		return nil, fmt.Errorf("odd byte length for UTF-16 payload: %w", ErrUnsupportedMediaType)
	}

	// Scrub credentials once before persistence so disk, download, inline, and tool share one truth.
	redactedText, redactionCount := redact.RedactText(normalized)
	finalBytes := []byte(redactedText)
	sum := sha256.Sum256(finalBytes)
	shaHex := hex.EncodeToString(sum[:])

	summary, summaryJSON, err := buildDeterministicLogSummary(redactedText, int64(len(finalBytes)), encodingName, redactionCount)
	if err != nil {
		return nil, fmt.Errorf("build log summary: %w", err)
	}

	return &ValidatedLog{
		Data:           finalBytes,
		MIMEType:       "text/plain; charset=utf-8",
		Extension:      ".log",
		Encoding:       encodingName,
		LineCount:      summary.LineCount,
		RedactionCount: redactionCount,
		SizeBytes:      int64(len(finalBytes)),
		SHA256:         shaHex,
		Summary:        summary,
		SummaryJSON:    summaryJSON,
	}, nil
}

// ValidateLogBytes validates an in-memory log payload via the streaming pipeline.
func ValidateLogBytes(data []byte, maxBytes int64) (*ValidatedLog, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty log payload: %w", ErrUnsupportedMediaType)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("log payload size exceeds %d bytes: %w", maxBytes, ErrTooLarge)
	}
	return ValidateLogReader(bytes.NewReader(data), maxBytes)
}

type decodedLogStream struct {
	reader           io.Reader
	encodingName     string
	strictUTF8       bool
	requireEvenBytes bool
	checkReplacement bool

	// R2-L-02: Deferred UTF-8 vs GB18030 detection when the initial 64 KiB probe
	// window is pure ASCII (100% byte-identical in UTF-8 and GB18030).
	deferred bool
	headRem  []byte
	rest     io.Reader
	pending  []byte
	srcEOF   bool
}

func (d *decodedLogStream) Read(p []byte) (int, error) {
	if !d.deferred {
		return d.reader.Read(p)
	}
	if len(d.headRem) > 0 {
		n := copy(p, d.headRem)
		d.headRem = d.headRem[n:]
		return n, nil
	}
	if len(d.pending) > 0 {
		if err := d.resolveDeferred(); err != nil {
			return 0, err
		}
		return d.reader.Read(p)
	}
	if d.srcEOF {
		d.deferred = false
		return 0, io.EOF
	}

	n, err := d.rest.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, err
	}
	if errors.Is(err, io.EOF) {
		d.srcEOF = true
	}
	if n == 0 {
		if d.srcEOF {
			d.deferred = false
			return 0, io.EOF
		}
		return 0, nil
	}

	firstNonASCII := -1
	for i := 0; i < n; i++ {
		b := p[i]
		if b == 0x00 {
			return 0, fmt.Errorf("nul byte detected in log payload: %w", ErrUnsupportedMediaType)
		}
		if b >= 0x80 {
			firstNonASCII = i
			break
		}
	}
	if firstNonASCII < 0 {
		if d.srcEOF {
			d.deferred = false
			return n, io.EOF
		}
		return n, nil
	}
	if firstNonASCII > 0 {
		d.pending = append([]byte(nil), p[firstNonASCII:n]...)
		return firstNonASCII, nil
	}

	d.pending = append([]byte(nil), p[:n]...)
	if rerr := d.resolveDeferred(); rerr != nil {
		return 0, rerr
	}
	return d.reader.Read(p)
}

func (d *decodedLogStream) resolveDeferred() error {
	if !d.srcEOF && len(d.pending) < deferredEncodingSampleBytes {
		extra := make([]byte, deferredEncodingSampleBytes-len(d.pending))
		rn, rerr := io.ReadFull(d.rest, extra)
		if rn > 0 {
			d.pending = append(d.pending, extra[:rn]...)
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			d.srcEOF = true
		} else if rerr != nil {
			return rerr
		}
	}
	if bytes.IndexByte(d.pending, 0x00) >= 0 {
		return fmt.Errorf("nul byte detected in log payload: %w", ErrUnsupportedMediaType)
	}

	sample := d.pending
	hitSampleEOF := d.srcEOF
	if len(sample) > deferredEncodingSampleBytes {
		sample = sample[:deferredEncodingSampleBytes]
		hitSampleEOF = false
	}
	if !hitSampleEOF {
		sample = trimIncompleteTrailingUTF8(sample)
	}

	var tail io.Reader = bytes.NewReader(d.pending)
	if !d.srcEOF {
		tail = io.MultiReader(tail, d.rest)
	}
	d.pending = nil
	d.deferred = false

	if utf8.Valid(sample) {
		d.encodingName = "utf-8"
		d.strictUTF8 = true
		d.checkReplacement = false
		d.reader = tail
		return nil
	}
	if err := checkRawControlBytes(sample); err != nil {
		return err
	}
	d.encodingName = "gb18030"
	d.strictUTF8 = false
	d.checkReplacement = true
	d.reader = transform.NewReader(tail, simplifiedchinese.GB18030.NewDecoder())
	return nil
}

func isAllASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

func openDecodedLogStream(head []byte, rest io.Reader, hitEOF bool) (*decodedLogStream, error) {
	// 1. UTF-8 BOM.
	if len(head) >= 3 && head[0] == 0xef && head[1] == 0xbb && head[2] == 0xbf {
		body := head[3:]
		if len(body) == 0 && hitEOF {
			return nil, fmt.Errorf("empty log payload after UTF-8 BOM: %w", ErrUnsupportedMediaType)
		}
		if bytes.IndexByte(body, 0x00) >= 0 {
			return nil, fmt.Errorf("nul byte detected in UTF-8 log: %w", ErrUnsupportedMediaType)
		}
		return &decodedLogStream{
			reader:       io.MultiReader(bytes.NewReader(body), rest),
			encodingName: "utf-8",
			strictUTF8:   true,
		}, nil
	}

	// 2. UTF-16LE / UTF-16BE BOM.
	if len(head) >= 2 && ((head[0] == 0xff && head[1] == 0xfe) || (head[0] == 0xfe && head[1] == 0xff)) {
		if len(head) == 2 && hitEOF {
			return nil, fmt.Errorf("empty log payload after UTF-16 BOM: %w", ErrUnsupportedMediaType)
		}
		if hitEOF && len(head)%2 != 0 {
			return nil, fmt.Errorf("odd byte length for UTF-16 payload: %w", ErrUnsupportedMediaType)
		}
		endian := unicode.LittleEndian
		encName := "utf-16le"
		if head[0] == 0xfe && head[1] == 0xff {
			endian = unicode.BigEndian
			encName = "utf-16be"
		}
		dec := unicode.UTF16(endian, unicode.UseBOM).NewDecoder()
		return &decodedLogStream{
			reader:           transform.NewReader(io.MultiReader(bytes.NewReader(head), rest), dec),
			encodingName:     encName,
			requireEvenBytes: true,
			checkReplacement: true,
		}, nil
	}

	// 3. No BOM: any NUL byte in sample immediately disqualifies the file as binary.
	if bytes.IndexByte(head, 0x00) >= 0 {
		return nil, fmt.Errorf("nul byte detected in log payload: %w", ErrUnsupportedMediaType)
	}

	// 4. Pure-ASCII probe window without EOF: defer UTF-8 vs GB18030 classification
	//    until the first >= 0x80 byte appears in the stream (fixes R2-L-02 without
	//    buffering the full payload).
	if !hitEOF && isAllASCII(head) {
		return &decodedLogStream{
			encodingName: "utf-8",
			strictUTF8:   true,
			deferred:     true,
			headRem:      head,
			rest:         rest,
		}, nil
	}

	// 5. Valid UTF-8 (fast path; ignore up to 3 trailing incomplete UTF-8 bytes if not at EOF).
	utf8Sample := head
	if !hitEOF {
		utf8Sample = trimIncompleteTrailingUTF8(head)
	}
	if utf8.Valid(utf8Sample) {
		return &decodedLogStream{
			reader:       io.MultiReader(bytes.NewReader(head), rest),
			encodingName: "utf-8",
			strictUTF8:   true,
		}, nil
	}

	// 6. Non-UTF-8 fallback: probe raw control bytes and stream-decode as GB18030.
	if err := checkRawControlBytes(head); err != nil {
		return nil, err
	}
	dec := simplifiedchinese.GB18030.NewDecoder()
	return &decodedLogStream{
		reader:           transform.NewReader(io.MultiReader(bytes.NewReader(head), rest), dec),
		encodingName:     "gb18030",
		checkReplacement: true,
	}, nil
}

func trimIncompleteTrailingUTF8(b []byte) []byte {
	n := len(b)
	for i := 1; i <= 3 && i <= n; i++ {
		c := b[n-i]
		if c < 0x80 {
			return b
		}
		if utf8.RuneStart(c) {
			if !utf8.FullRune(b[n-i:]) {
				return b[:n-i]
			}
			return b
		}
	}
	return b
}

type ansiState uint8

const (
	ansiGround ansiState = iota
	ansiEsc
	ansiCSI
	ansiOSC
	ansiOSCEsc
	ansiCharset
)

// streamNormalizeAndTruncateLines reads decoded UTF-8 chunks, normalizes CRLF/CR to LF,
// strips ANSI CSI/OSC/short escape sequences, enforces NUL / UTF-8 / control-char /
// replacement-char gates, and caps every line to maxLineBytes by discarding excess tail
// bytes immediately during streaming (preventing 4x memory amplification on huge single lines).
func streamNormalizeAndTruncateLines(stream *decodedLogStream, maxLineBytes int) (string, error) {
	truncLimit := maxLineBytes - len(logLineTruncatedSuffix)
	if truncLimit < 0 {
		truncLimit = 0
	}

	var (
		outBuf           bytes.Buffer
		lineBuf          bytes.Buffer
		lineOverflowed   bool
		lineTruncatedLen int
		prevCR           bool

		aState ansiState
		aBuf   []byte

		sampleBytes      int
		sampleRunes      int
		sampleCtrl       int
		totalRunes       int
		totalCtrl        int
		replacementRunes int
	)

	emitCleanRune := func(ru rune, encoded []byte) error {
		if ru == 0x00 {
			return fmt.Errorf("nul character detected: %w", ErrUnsupportedMediaType)
		}

		// Handle CRLF / CR normalization to LF.
		if prevCR {
			prevCR = false
			if ru == '\n' {
				return nil
			}
		}
		isNewline := false
		if ru == '\r' {
			prevCR = true
			ru = '\n'
			encoded = []byte{'\n'}
			isNewline = true
		} else if ru == '\n' {
			isNewline = true
		}

		totalRunes++
		if stream.checkReplacement && ru == utf8.RuneError {
			replacementRunes++
		}
		disallowed := isDisallowedControlRune(ru, false)
		if disallowed {
			totalCtrl++
		}
		if sampleBytes < logEncodingSampleBytes {
			sampleBytes += len(encoded)
			sampleRunes++
			if disallowed {
				sampleCtrl++
			}
		}

		if isNewline {
			if lineOverflowed {
				outBuf.Write(lineBuf.Bytes()[:lineTruncatedLen])
				outBuf.WriteString(logLineTruncatedSuffix)
			} else {
				outBuf.Write(lineBuf.Bytes())
			}
			outBuf.WriteByte('\n')
			lineBuf.Reset()
			lineOverflowed = false
			lineTruncatedLen = 0
			return nil
		}

		if lineOverflowed {
			// Tail of oversized line: already accounted for validation metrics, drop bytes!
			return nil
		}
		if lineBuf.Len()+len(encoded) > maxLineBytes {
			// Exceeded 32 KiB cap: freeze UTF-8-aligned prefix up to truncLimit and drop tail.
			raw := lineBuf.Bytes()
			cut := len(raw)
			if cut > truncLimit {
				cut = truncLimit
				for cut > 0 && !utf8.RuneStart(raw[cut]) {
					cut--
				}
			}
			lineTruncatedLen = cut
			lineOverflowed = true
			return nil
		}
		lineBuf.Write(encoded)
		return nil
	}

	flushRawBytes := func(raw []byte) error {
		for len(raw) > 0 {
			ru, sz := utf8.DecodeRune(raw)
			if stream.strictUTF8 && ru == utf8.RuneError && sz == 1 {
				return fmt.Errorf("invalid UTF-8 byte sequence in log: %w", ErrUnsupportedMediaType)
			}
			if err := emitCleanRune(ru, raw[:sz]); err != nil {
				return err
			}
			raw = raw[sz:]
		}
		return nil
	}

	var processByte func(b byte) error
	processByte = func(b byte) error {
		switch aState {
		case ansiGround:
			if b == 0x1b {
				aState = ansiEsc
				aBuf = append(aBuf[:0], b)
				return nil
			}
			return nil // caller handles non-ESC UTF-8 runes directly
		case ansiEsc:
			if b == '[' {
				aState = ansiCSI
				aBuf = append(aBuf, b)
				return nil
			}
			if b == ']' {
				aState = ansiOSC
				aBuf = append(aBuf, b)
				return nil
			}
			if b == '(' || b == ')' {
				aState = ansiCharset
				aBuf = append(aBuf, b)
				return nil
			}
			if (b >= '@' && b <= 'Z') || b == '\\' || b == '-' || b == '_' {
				// Valid 2-byte short ESC sequence -> strip.
				aState = ansiGround
				aBuf = aBuf[:0]
				return nil
			}
			// Bare/invalid ESC: flush buffered ESC, then handle b in ground state.
			aState = ansiGround
			saved := append([]byte(nil), aBuf...)
			aBuf = aBuf[:0]
			if err := flushRawBytes(saved); err != nil {
				return err
			}
			if b == 0x1b {
				aState = ansiEsc
				aBuf = append(aBuf[:0], b)
				return nil
			}
			return flushRawBytes([]byte{b})
		case ansiCharset:
			if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
				aState = ansiGround
				aBuf = aBuf[:0]
				return nil
			}
			aState = ansiGround
			saved := append([]byte(nil), aBuf...)
			aBuf = aBuf[:0]
			if err := flushRawBytes(saved); err != nil {
				return err
			}
			if b == 0x1b {
				aState = ansiEsc
				aBuf = append(aBuf[:0], b)
				return nil
			}
			return flushRawBytes([]byte{b})
		case ansiCSI:
			if b >= 0x40 && b <= 0x7e {
				// Valid CSI terminator -> strip.
				aState = ansiGround
				aBuf = aBuf[:0]
				return nil
			}
			if b >= 0x20 && b <= 0x3f && len(aBuf) < 256 {
				aBuf = append(aBuf, b)
				return nil
			}
			aState = ansiGround
			saved := append([]byte(nil), aBuf...)
			aBuf = aBuf[:0]
			if err := flushRawBytes(saved); err != nil {
				return err
			}
			if b == 0x1b {
				aState = ansiEsc
				aBuf = append(aBuf[:0], b)
				return nil
			}
			return flushRawBytes([]byte{b})
		case ansiOSC:
			if b == 0x07 {
				aState = ansiGround
				aBuf = aBuf[:0]
				return nil
			}
			if b == 0x1b {
				aState = ansiOSCEsc
				aBuf = append(aBuf, b)
				return nil
			}
			if len(aBuf) < 4096 {
				aBuf = append(aBuf, b)
				return nil
			}
			aState = ansiGround
			saved := append([]byte(nil), aBuf...)
			aBuf = aBuf[:0]
			if err := flushRawBytes(saved); err != nil {
				return err
			}
			return flushRawBytes([]byte{b})
		case ansiOSCEsc:
			if b == '\\' {
				aState = ansiGround
				aBuf = aBuf[:0]
				return nil
			}
			aState = ansiGround
			saved := append([]byte(nil), aBuf...)
			aBuf = aBuf[:0]
			if err := flushRawBytes(saved); err != nil {
				return err
			}
			if b == 0x1b {
				aState = ansiEsc
				aBuf = append(aBuf[:0], b)
				return nil
			}
			return flushRawBytes([]byte{b})
		}
		return nil
	}

	readBuf := make([]byte, 32*1024)
	var carry [4]byte
	carryLen := 0

	for {
		n, rerr := stream.Read(readBuf)
		eof := errors.Is(rerr, io.EOF)
		if rerr != nil && !eof {
			if errors.Is(rerr, ErrTooLarge) || errors.Is(rerr, ErrUnsupportedMediaType) {
				return "", rerr
			}
			var maxBytesErr *http.MaxBytesError
			if errors.As(rerr, &maxBytesErr) {
				return "", fmt.Errorf("request body limit exceeded: %w", ErrTooLarge)
			}
			return "", fmt.Errorf("decode log stream: %v: %w", rerr, ErrUnsupportedMediaType)
		}

		var work []byte
		if carryLen > 0 {
			work = make([]byte, carryLen+n)
			copy(work, carry[:carryLen])
			copy(work[carryLen:], readBuf[:n])
			carryLen = 0
		} else {
			work = readBuf[:n]
		}

		pos := 0
		for pos < len(work) {
			if aState != ansiGround {
				b := work[pos]
				pos++
				if err := processByte(b); err != nil {
					return "", err
				}
				continue
			}

			b := work[pos]
			if b == 0x1b {
				pos++
				if err := processByte(b); err != nil {
					return "", err
				}
				continue
			}

			if b < 0x80 {
				// Fast path for ASCII byte.
				if err := emitCleanRune(rune(b), work[pos:pos+1]); err != nil {
					return "", err
				}
				pos++
				continue
			}

			if !eof && !utf8.FullRune(work[pos:]) {
				carryLen = copy(carry[:], work[pos:])
				break
			}
			ru, sz := utf8.DecodeRune(work[pos:])
			if stream.strictUTF8 && ru == utf8.RuneError && sz == 1 {
				return "", fmt.Errorf("invalid UTF-8 bytes in log payload: %w", ErrUnsupportedMediaType)
			}
			if err := emitCleanRune(ru, work[pos:pos+sz]); err != nil {
				return "", err
			}
			pos += sz
		}

		if eof {
			break
		}
	}

	// Flush any unfinished ESC sequence at EOF as raw bytes.
	if aState != ansiGround && len(aBuf) > 0 {
		if err := flushRawBytes(aBuf); err != nil {
			return "", err
		}
		aBuf = aBuf[:0]
		aState = ansiGround
	}
	if carryLen > 0 {
		if err := flushRawBytes(carry[:carryLen]); err != nil {
			return "", err
		}
	}

	// Flush final line (if non-empty).
	if lineOverflowed {
		outBuf.Write(lineBuf.Bytes()[:lineTruncatedLen])
		outBuf.WriteString(logLineTruncatedSuffix)
	} else if lineBuf.Len() > 0 {
		outBuf.Write(lineBuf.Bytes())
	}

	if totalRunes == 0 {
		return "", fmt.Errorf("empty decoded log payload: %w", ErrUnsupportedMediaType)
	}
	if sampleRunes > 0 && float64(sampleCtrl)/float64(sampleRunes) > maxControlCharRatio {
		return "", fmt.Errorf("control character ratio %.2f%% exceeds %.0f%%: %w", float64(sampleCtrl)*100/float64(sampleRunes), maxControlCharRatio*100, ErrUnsupportedMediaType)
	}
	if totalRunes > 0 && float64(totalCtrl)/float64(totalRunes) > maxControlCharRatio {
		return "", fmt.Errorf("control character ratio %.2f%% exceeds %.0f%%: %w", float64(totalCtrl)*100/float64(totalRunes), maxControlCharRatio*100, ErrUnsupportedMediaType)
	}
	if stream.checkReplacement && totalRunes > 0 && float64(replacementRunes)/float64(totalRunes) > maxControlCharRatio {
		return "", fmt.Errorf("undecodable character ratio %.2f%% exceeds %.0f%%: %w", float64(replacementRunes)*100/float64(totalRunes), maxControlCharRatio*100, ErrUnsupportedMediaType)
	}

	return outBuf.String(), nil
}

// detectBlockedBinaryMagic checks for common executable, image, archive, document,
// and database magic headers to reject non-text payloads early.
func detectBlockedBinaryMagic(data []byte) (string, bool) {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "png", true
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "jpeg", true
	}
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return "gif", true
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "webp", true
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return "elf", true
	}
	if len(data) >= 4 && (bytes.Equal(data[:4], []byte{0xfe, 0xed, 0xfa, 0xce}) ||
		bytes.Equal(data[:4], []byte{0xfe, 0xed, 0xfa, 0xcf}) ||
		bytes.Equal(data[:4], []byte{0xce, 0xfa, 0xed, 0xfe}) ||
		bytes.Equal(data[:4], []byte{0xcf, 0xfa, 0xed, 0xfe}) ||
		bytes.Equal(data[:4], []byte{0xca, 0xfe, 0xba, 0xbe})) {
		return "macho_or_class", true
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x00, 'a', 's', 'm'}) {
		return "wasm", true
	}
	// Windows PE/MZ executables: verify either NUL byte in DOS header or PE signature.
	if len(data) >= 64 && data[0] == 'M' && data[1] == 'Z' {
		if bytes.IndexByte(data[:64], 0x00) >= 0 {
			return "pe_mz", true
		}
		peOffset := int(binary.LittleEndian.Uint32(data[60:64]))
		if peOffset > 0 && peOffset+4 <= len(data) && bytes.Equal(data[peOffset:peOffset+4], []byte{'P', 'E', 0x00, 0x00}) {
			return "pe_mz", true
		}
	}
	if len(data) >= 4 && (bytes.Equal(data[:4], []byte{'P', 'K', 0x03, 0x04}) ||
		bytes.Equal(data[:4], []byte{'P', 'K', 0x05, 0x06}) ||
		bytes.Equal(data[:4], []byte{'P', 'K', 0x07, 0x08})) {
		return "zip", true
	}
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return "gzip", true
	}
	if len(data) >= 10 && bytes.Equal(data[:3], []byte("BZh")) && data[3] >= '1' && data[3] <= '9' &&
		bytes.Equal(data[4:10], []byte{0x31, 0x41, 0x59, 0x26, 0x53, 0x59}) {
		return "bzip2", true
	}
	if len(data) >= 6 && bytes.Equal(data[:6], []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}) {
		return "xz", true
	}
	if len(data) >= 6 && bytes.Equal(data[:6], []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}) {
		return "7z", true
	}
	if len(data) >= 6 && bytes.Equal(data[:6], []byte{'R', 'a', 'r', '!', 0x1a, 0x07}) {
		return "rar", true
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		return "zstd", true
	}
	if len(data) >= 263 && bytes.Equal(data[257:263], []byte("ustar\x00")) {
		return "tar", true
	}
	if len(data) >= 5 && bytes.Equal(data[:5], []byte("%PDF-")) {
		return "pdf", true
	}
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}) {
		return "ole2", true
	}
	if len(data) >= 16 && bytes.Equal(data[:16], []byte("SQLite format 3\x00")) {
		return "sqlite", true
	}

	// L-03 / R2-L-01: Windowed scan across the full 64 KiB probe buffer for
	// text-prefixed binary/archive polyglots (%PDF-, \x7fELF, PK\x03\x04).
	scanWindow := data
	if len(scanWindow) > logEncodingSampleBytes {
		scanWindow = data[:logEncodingSampleBytes]
	}
	if bytes.Contains(scanWindow, []byte("%PDF-")) {
		return "pdf", true
	}
	if bytes.Contains(scanWindow, []byte{0x7f, 'E', 'L', 'F'}) {
		return "elf", true
	}
	if bytes.Contains(scanWindow, []byte{'P', 'K', 0x03, 0x04}) {
		return "zip", true
	}
	return "", false
}

// decodeAndValidateTextEncoding detects UTF-8 (with or without BOM), UTF-16LE/BE BOM,
// or GB18030, transcodes to valid UTF-8, and enforces NUL and control-character limits.
func decodeAndValidateTextEncoding(data []byte) (string, string, error) {
	// 1. UTF-8 BOM.
	if len(data) >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		body := data[3:]
		if len(body) == 0 {
			return "", "", fmt.Errorf("empty log payload after UTF-8 BOM: %w", ErrUnsupportedMediaType)
		}
		if bytes.IndexByte(body, 0x00) >= 0 {
			return "", "", fmt.Errorf("nul byte detected in UTF-8 log: %w", ErrUnsupportedMediaType)
		}
		if !utf8.Valid(body) {
			return "", "", fmt.Errorf("invalid UTF-8 bytes after UTF-8 BOM: %w", ErrUnsupportedMediaType)
		}
		text := string(body)
		if err := checkControlCharRatio(text, true); err != nil {
			return "", "", err
		}
		return text, "utf-8", nil
	}

	// 2. UTF-16LE / UTF-16BE BOM.
	if len(data) >= 2 && ((data[0] == 0xff && data[1] == 0xfe) || (data[0] == 0xfe && data[1] == 0xff)) {
		if len(data) == 2 {
			return "", "", fmt.Errorf("empty log payload after UTF-16 BOM: %w", ErrUnsupportedMediaType)
		}
		if len(data)%2 != 0 {
			return "", "", fmt.Errorf("odd byte length for UTF-16 payload: %w", ErrUnsupportedMediaType)
		}
		endian := unicode.LittleEndian
		encName := "utf-16le"
		if data[0] == 0xfe && data[1] == 0xff {
			endian = unicode.BigEndian
			encName = "utf-16be"
		}
		dec := unicode.UTF16(endian, unicode.UseBOM).NewDecoder()
		decoded, err := dec.Bytes(data)
		if err != nil {
			return "", "", fmt.Errorf("decode %s payload: %v: %w", encName, err, ErrUnsupportedMediaType)
		}
		if len(decoded) == 0 {
			return "", "", fmt.Errorf("empty decoded %s payload: %w", encName, ErrUnsupportedMediaType)
		}
		if bytes.IndexByte(decoded, 0x00) >= 0 {
			return "", "", fmt.Errorf("nul rune detected in %s payload: %w", encName, ErrUnsupportedMediaType)
		}
		text := string(decoded)
		if err := checkControlCharRatio(text, true); err != nil {
			return "", "", err
		}
		if err := checkReplacementCharRatio(text); err != nil {
			return "", "", err
		}
		return text, encName, nil
	}

	// 3. No BOM: any NUL byte immediately disqualifies the file as binary.
	if bytes.IndexByte(data, 0x00) >= 0 {
		return "", "", fmt.Errorf("nul byte detected in log payload: %w", ErrUnsupportedMediaType)
	}

	// 4. Valid UTF-8 (fast path).
	if utf8.Valid(data) {
		text := string(data)
		if err := checkControlCharRatio(text, true); err != nil {
			return "", "", err
		}
		return text, "utf-8", nil
	}

	// 5. Non-UTF-8 fallback: probe sample (first 64 KiB) and decode full payload as GB18030.
	sample := data
	if len(sample) > logEncodingSampleBytes {
		sample = data[:logEncodingSampleBytes]
	}
	// Reject raw sample if non-ESC C0 control bytes already exceed 2%.
	if err := checkRawControlBytes(sample); err != nil {
		return "", "", err
	}

	dec := simplifiedchinese.GB18030.NewDecoder()
	decoded, err := dec.Bytes(data)
	if err != nil {
		return "", "", fmt.Errorf("decode gb18030 payload: %v: %w", err, ErrUnsupportedMediaType)
	}
	if !utf8.Valid(decoded) || bytes.IndexByte(decoded, 0x00) >= 0 {
		return "", "", fmt.Errorf("invalid decoded gb18030 payload: %w", ErrUnsupportedMediaType)
	}
	text := string(decoded)
	if err := checkControlCharRatio(text, true); err != nil {
		return "", "", err
	}
	if err := checkReplacementCharRatio(text); err != nil {
		return "", "", err
	}
	return text, "gb18030", nil
}

func checkRawControlBytes(sample []byte) error {
	if len(sample) == 0 {
		return nil
	}
	ctrl := 0
	for _, b := range sample {
		if b == 0x00 {
			return fmt.Errorf("nul byte detected: %w", ErrUnsupportedMediaType)
		}
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' && b != 0x1b) || b == 0x7f {
			ctrl++
		}
	}
	if float64(ctrl)/float64(len(sample)) > maxControlCharRatio {
		return fmt.Errorf("control byte ratio %.2f%% exceeds %.0f%%: %w", float64(ctrl)*100/float64(len(sample)), maxControlCharRatio*100, ErrUnsupportedMediaType)
	}
	return nil
}

func checkControlCharRatio(text string, allowESC bool) error {
	if len(text) == 0 {
		return nil
	}
	checkSegment := func(seg string) error {
		totalRunes := 0
		disallowed := 0
		for _, r := range seg {
			totalRunes++
			if r == 0x00 {
				return fmt.Errorf("nul character detected: %w", ErrUnsupportedMediaType)
			}
			if isDisallowedControlRune(r, allowESC) {
				disallowed++
			}
		}
		if totalRunes > 0 && float64(disallowed)/float64(totalRunes) > maxControlCharRatio {
			return fmt.Errorf("control character ratio %.2f%% exceeds %.0f%%: %w", float64(disallowed)*100/float64(totalRunes), maxControlCharRatio*100, ErrUnsupportedMediaType)
		}
		return nil
	}

	// Check leading 64 KiB sample first, then full text so trailing binary smuggling is also caught.
	if len(text) > logEncodingSampleBytes {
		cut := logEncodingSampleBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if err := checkSegment(text[:cut]); err != nil {
			return err
		}
	}
	return checkSegment(text)
}

func checkReplacementCharRatio(text string) error {
	if len(text) == 0 {
		return nil
	}
	totalRunes := 0
	replaced := 0
	for _, r := range text {
		totalRunes++
		if r == utf8.RuneError {
			replaced++
		}
	}
	if totalRunes > 0 && float64(replaced)/float64(totalRunes) > maxControlCharRatio {
		return fmt.Errorf("undecodable character ratio %.2f%% exceeds %.0f%%: %w", float64(replaced)*100/float64(totalRunes), maxControlCharRatio*100, ErrUnsupportedMediaType)
	}
	return nil
}

func isDisallowedControlRune(r rune, allowESC bool) bool {
	if r < 0x20 {
		switch r {
		case '\t', '\n', '\r', '\f':
			return false
		case 0x1b:
			return !allowESC
		default:
			return true
		}
	}
	if r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return true
	}
	return false
}

func normalizeLineEndings(s string) string {
	if strings.IndexByte(s, '\r') < 0 {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func stripANSI(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 {
		return s
	}
	out := reANSIOSC.ReplaceAllString(s, "")
	out = reANSICSI.ReplaceAllString(out, "")
	out = reANSIShort.ReplaceAllString(out, "")
	return out
}

func truncateLongLines(s string, maxLineBytes int) string {
	if maxLineBytes <= len(logLineTruncatedSuffix) || len(s) <= maxLineBytes {
		return s
	}
	// Fast scan to check if any line actually exceeds maxLineBytes.
	needsTruncate := false
	lineStart := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i-lineStart > maxLineBytes {
				needsTruncate = true
				break
			}
			lineStart = i + 1
		}
	}
	if !needsTruncate && len(s)-lineStart > maxLineBytes {
		needsTruncate = true
	}
	if !needsTruncate {
		return s
	}

	limit := maxLineBytes - len(logLineTruncatedSuffix)
	var b strings.Builder
	b.Grow(len(s))
	start := 0
	for start <= len(s) {
		rel := strings.IndexByte(s[start:], '\n')
		var line string
		hasNewline := false
		if rel < 0 {
			line = s[start:]
			start = len(s) + 1
		} else {
			line = s[start : start+rel]
			start += rel + 1
			hasNewline = true
		}

		if len(line) > maxLineBytes {
			cut := limit
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			b.WriteString(line[:cut])
			b.WriteString(logLineTruncatedSuffix)
		} else {
			b.WriteString(line)
		}
		if hasNewline {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func buildDeterministicLogSummary(text string, sizeBytes int64, encoding string, redactionCount int) (LogSummary, string, error) {
	summary := LogSummary{
		Version:        1,
		SizeBytes:      sizeBytes,
		Encoding:       encoding,
		RedactionCount: redactionCount,
	}

	var (
		firstTS   string
		lastTS    string
		errCounts = make(map[string]*LogErrorFingerprint)
	)

	lineNum := 0
	if len(text) > 0 {
		pos := 0
		for pos < len(text) {
			rel := strings.IndexByte(text[pos:], '\n')
			var line string
			if rel < 0 {
				line = text[pos:]
				pos = len(text)
			} else {
				line = text[pos : pos+rel]
				pos += rel + 1
			}
			lineNum++

			if ts := reLogTimestamp.FindString(line); ts != "" {
				if firstTS == "" {
					firstTS = ts
				}
				lastTS = ts
			}

			isErrLine := false
			switch {
			case reLevelFatal.MatchString(line):
				summary.LevelCounts.Fatal++
				isErrLine = true
			case reLevelError.MatchString(line):
				summary.LevelCounts.Error++
				isErrLine = true
			case reLevelWarn.MatchString(line):
				summary.LevelCounts.Warn++
			}

			if isErrLine {
				fp := normalizeErrorFingerprint(line, maxFingerprintBytes)
				if fp != "" {
					if existing, ok := errCounts[fp]; ok {
						existing.Count++
						existing.LastLine = lineNum
					} else if len(errCounts) < maxTrackedFingerprints {
						errCounts[fp] = &LogErrorFingerprint{
							Fingerprint: fp,
							Count:       1,
							FirstLine:   lineNum,
							LastLine:    lineNum,
						}
					}
				}
			}
		}
	}

	summary.LineCount = lineNum
	if firstTS != "" {
		summary.TimeRange = &LogTimeRange{
			First: firstTS,
			Last:  lastTS,
		}
	}

	if len(errCounts) > 0 {
		fps := make([]LogErrorFingerprint, 0, len(errCounts))
		for _, item := range errCounts {
			fps = append(fps, *item)
		}
		sort.Slice(fps, func(i, j int) bool {
			if fps[i].Count != fps[j].Count {
				return fps[i].Count > fps[j].Count
			}
			if fps[i].FirstLine != fps[j].FirstLine {
				return fps[i].FirstLine < fps[j].FirstLine
			}
			return fps[i].Fingerprint < fps[j].Fingerprint
		})
		if len(fps) > maxTopErrorFingerprints {
			fps = fps[:maxTopErrorFingerprints]
		}
		summary.TopErrors = fps
	}

	raw, err := marshalBoundedLogSummary(&summary, MaxLogSummaryBytes)
	if err != nil {
		return LogSummary{}, "", err
	}
	return summary, string(raw), nil
}

func normalizeErrorFingerprint(line string, maxBytes int) string {
	s := strings.TrimSpace(line)
	if s == "" {
		return ""
	}
	// Strip leading timestamp and severity level token so identical errors share a fingerprint.
	s = reLeadingPrefix.ReplaceAllString(s, "")
	s = reLeadingLevel.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if s == "" {
		s = strings.TrimSpace(line)
	}

	s = reUUID.ReplaceAllString(s, "<UUID>")
	s = reHexLiteral.ReplaceAllString(s, "<HEX>")
	s = reIPv4Port.ReplaceAllString(s, "<IP>")

	// Replace standalone numbers with <N> while preserving error codes like ORA-01555,
	// ERR-500, HTTP/1.1, and HTTP 502 status codes.
	locs := reNumberToken.FindAllStringIndex(s, -1)
	if len(locs) > 0 {
		var b strings.Builder
		b.Grow(len(s))
		last := 0
		for _, loc := range locs {
			start, end := loc[0], loc[1]
			if shouldPreserveNumberToken(s, start, end) {
				continue
			}
			b.WriteString(s[last:start])
			b.WriteString("<N>")
			last = end
		}
		b.WriteString(s[last:])
		s = b.String()
	}

	s = reMultiSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	return truncateUTF8Bytes(s, maxBytes)
}

func shouldPreserveNumberToken(s string, start, end int) bool {
	// Preserve hyphenated error codes like ORA-01555, ERR-502, SQL-1064.
	if start >= 2 && s[start-1] == '-' {
		prev := s[start-2]
		if (prev >= 'A' && prev <= 'Z') || (prev >= 'a' && prev <= 'z') {
			return true
		}
	}
	// Preserve HTTP/1.1 or HTTP/2.0 tokens.
	if start >= 5 && strings.EqualFold(s[start-5:start], "HTTP/") {
		return true
	}
	if start >= 7 && s[start-1] == '.' && strings.EqualFold(s[start-7:start-2], "HTTP/") {
		return true
	}
	// Preserve HTTP 4xx/5xx status codes immediately following "HTTP " or "HTTP/1.1 ".
	if end-start == 3 && (s[start] == '4' || s[start] == '5') && start >= 5 {
		prefix := strings.ToUpper(s[max(0, start-10):start])
		if strings.HasSuffix(prefix, "HTTP ") || strings.Contains(prefix, "HTTP/") {
			return true
		}
	}
	return false
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}

func marshalBoundedLogSummary(summary *LogSummary, maxBytes int) ([]byte, error) {
	raw, err := json.Marshal(summary)
	if err != nil {
		return nil, err
	}
	if len(raw) <= maxBytes {
		return raw, nil
	}

	// Step 1: progressively shorten fingerprint strings while keeping all top errors.
	for _, fpCap := range []int{120, 80, 48} {
		for i := range summary.TopErrors {
			summary.TopErrors[i].Fingerprint = truncateUTF8Bytes(summary.TopErrors[i].Fingerprint, fpCap)
		}
		raw, err = json.Marshal(summary)
		if err != nil {
			return nil, err
		}
		if len(raw) <= maxBytes {
			return raw, nil
		}
	}

	// Step 2: drop lowest-ranked top errors until within budget.
	for len(summary.TopErrors) > 0 {
		summary.TopErrors = summary.TopErrors[:len(summary.TopErrors)-1]
		raw, err = json.Marshal(summary)
		if err != nil {
			return nil, err
		}
		if len(raw) <= maxBytes {
			return raw, nil
		}
	}

	// Step 3: safety cap on time_range if still oversized.
	summary.TimeRange = nil
	raw, err = json.Marshal(summary)
	if err != nil {
		return nil, err
	}
	return raw, nil
}
