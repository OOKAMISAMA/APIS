package wire

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// DefaultMaxSSELineBytes caps a single SSE line at 4 MiB to prevent OOM
	// while avoiding bufio.Scanner's 64 KiB default token limit.
	DefaultMaxSSELineBytes = 4 * 1024 * 1024

	// DefaultMaxSSEEventDataBytes caps accumulated multi-line `data:` bytes
	// within a single SSE event frame (BUG-07).
	DefaultMaxSSEEventDataBytes = 4 * 1024 * 1024

	// DefaultMaxSSEStreamBytes caps total raw bytes read across an entire
	// streaming LLM response (BUG-07).
	DefaultMaxSSEStreamBytes = 16 * 1024 * 1024

	// DefaultMaxSSEEvents caps total SSE events dispatched in one response.
	DefaultMaxSSEEvents = 65536

	defaultSSEReaderBufSize = 64 * 1024
)

var (
	// ErrSSELineTooLong is returned when a single SSE line exceeds the configured byte cap.
	ErrSSELineTooLong = errors.New("wire: sse line exceeds maximum length")
	// ErrSSEEventTooLarge is returned when accumulated `data:` lines in one SSE event exceed the cap.
	ErrSSEEventTooLarge = errors.New("wire: sse event exceeds maximum size")
	// ErrSSEStreamTooLarge is returned when total stream bytes or event count exceed the hard cap.
	ErrSSEStreamTooLarge = errors.New("wire: sse stream exceeds maximum size")
)

// SSEEvent represents one decoded Server-Sent Event frame.
type SSEEvent struct {
	Event string
	Data  string
	ID    string
}

// SSEDecoder is a pure-Go RFC/WHATWG-compliant Server-Sent Events stream decoder
// built on bufio.Reader with bounded line memory and context cancellation support.
type SSEDecoder struct {
	reader         *bufio.Reader
	maxLineBytes   int
	maxEventBytes  int
	maxStreamBytes int64
	maxEvents      int
	totalBytes     int64
	eventCount     int
	firstLine      bool
	eof            bool
}

// NewSSEDecoder initializes an SSEDecoder with default per-line, per-event,
// total-stream-byte, and total-event-count caps.
func NewSSEDecoder(r io.Reader) *SSEDecoder {
	return NewSSEDecoderWithLimits(
		r,
		DefaultMaxSSELineBytes,
		DefaultMaxSSEEventDataBytes,
		DefaultMaxSSEStreamBytes,
		DefaultMaxSSEEvents,
	)
}

// NewSSEDecoderWithLimit initializes an SSEDecoder with an explicit per-line byte limit
// and default event/stream caps. If maxLineBytes <= 0, DefaultMaxSSELineBytes (4 MiB) is used.
func NewSSEDecoderWithLimit(r io.Reader, maxLineBytes int) *SSEDecoder {
	return NewSSEDecoderWithLimits(
		r,
		maxLineBytes,
		DefaultMaxSSEEventDataBytes,
		DefaultMaxSSEStreamBytes,
		DefaultMaxSSEEvents,
	)
}

// NewSSEDecoderWithLimits initializes an SSEDecoder with explicit hard caps on
// single-line length, accumulated single-event data bytes, total raw stream bytes,
// and total dispatched events. Non-positive arguments use safe defaults.
func NewSSEDecoderWithLimits(r io.Reader, maxLineBytes, maxEventBytes int, maxStreamBytes int64, maxEvents int) *SSEDecoder {
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultMaxSSELineBytes
	}
	if maxEventBytes <= 0 {
		maxEventBytes = DefaultMaxSSEEventDataBytes
	}
	if maxStreamBytes <= 0 {
		maxStreamBytes = DefaultMaxSSEStreamBytes
	}
	if maxEvents <= 0 {
		maxEvents = DefaultMaxSSEEvents
	}
	bufSize := defaultSSEReaderBufSize
	if maxLineBytes+2 < bufSize {
		bufSize = maxLineBytes + 2
	}
	if bufSize < 16 {
		bufSize = 16
	}
	return &SSEDecoder{
		reader:         bufio.NewReaderSize(r, bufSize),
		maxLineBytes:   maxLineBytes,
		maxEventBytes:  maxEventBytes,
		maxStreamBytes: maxStreamBytes,
		maxEvents:      maxEvents,
		firstLine:      true,
	}
}

// Next reads and decodes the next SSE event frame from the stream.
// It returns io.EOF when the stream ends cleanly, or a wrapped context error
// if ctx is canceled before or during reading.
func (d *SSEDecoder) Next(ctx context.Context) (SSEEvent, error) {
	if d == nil || d.reader == nil {
		return SSEEvent{}, io.EOF
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return SSEEvent{}, fmt.Errorf("sse decode canceled: %w", err)
		}
	}
	if d.eof {
		return SSEEvent{}, io.EOF
	}

	var (
		eventType string
		eventID   string
		dataBuf   strings.Builder
		hasData   bool
	)

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return SSEEvent{}, fmt.Errorf("sse decode canceled: %w", err)
			}
		}

		line, lineEOF, err := d.readLine(ctx)
		if err != nil {
			return SSEEvent{}, err
		}

		if d.firstLine {
			d.firstLine = false
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
		}

		if line == "" {
			if hasData {
				if lineEOF {
					d.eof = true
				}
				d.eventCount++
				if d.maxEvents > 0 && d.eventCount > d.maxEvents {
					return SSEEvent{}, fmt.Errorf("sse event count %d exceeds limit %d: %w", d.eventCount, d.maxEvents, ErrSSEStreamTooLarge)
				}
				return SSEEvent{
					Event: eventType,
					Data:  dataBuf.String(),
					ID:    eventID,
				}, nil
			}
			// Reset pending event metadata on empty dispatch boundary without data.
			eventType = ""
			eventID = ""
			if lineEOF {
				d.eof = true
				return SSEEvent{}, io.EOF
			}
			continue
		}

		// Lines starting with ':' are SSE comments (e.g. keep-alive heartbeats).
		if line[0] != ':' {
			field := line
			value := ""
			if colon := strings.IndexByte(line, ':'); colon >= 0 {
				field = line[:colon]
				value = line[colon+1:]
				if len(value) > 0 && value[0] == ' ' {
					// WHATWG SSE spec strips at most one leading U+0020 space.
					value = value[1:]
				}
			}

			switch field {
			case "event":
				eventType = value
			case "data":
				addLen := len(value)
				if hasData {
					addLen++
				}
				if d.maxEventBytes > 0 && dataBuf.Len()+addLen > d.maxEventBytes {
					return SSEEvent{}, fmt.Errorf("sse event data length %d exceeds limit %d: %w", dataBuf.Len()+addLen, d.maxEventBytes, ErrSSEEventTooLarge)
				}
				if hasData {
					dataBuf.WriteByte('\n')
				}
				dataBuf.WriteString(value)
				hasData = true
			case "id":
				if !strings.ContainsRune(value, '\x00') {
					eventID = value
				}
			}
		}

		if lineEOF {
			d.eof = true
			if hasData {
				d.eventCount++
				if d.maxEvents > 0 && d.eventCount > d.maxEvents {
					return SSEEvent{}, fmt.Errorf("sse event count %d exceeds limit %d: %w", d.eventCount, d.maxEvents, ErrSSEStreamTooLarge)
				}
				return SSEEvent{
					Event: eventType,
					Data:  dataBuf.String(),
					ID:    eventID,
				}, nil
			}
			return SSEEvent{}, io.EOF
		}
	}
}

// readLine reads a single '\n'-delimited line (stripping trailing '\n' and optional '\r')
// while strictly bounding buffered memory to d.maxLineBytes.
func (d *SSEDecoder) readLine(ctx context.Context) (string, bool, error) {
	var acc []byte

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return "", false, fmt.Errorf("sse read line canceled: %w", err)
			}
		}

		frag, err := d.reader.ReadSlice('\n')
		if len(frag) > 0 {
			d.totalBytes += int64(len(frag))
			if d.maxStreamBytes > 0 && d.totalBytes > d.maxStreamBytes {
				return "", false, fmt.Errorf("sse stream bytes %d exceeds limit %d: %w", d.totalBytes, d.maxStreamBytes, ErrSSEStreamTooLarge)
			}
		}
		if err == nil {
			if len(acc) == 0 {
				trimmed := trimLineEnding(frag)
				if len(trimmed) > d.maxLineBytes {
					return "", false, fmt.Errorf("sse line length %d exceeds limit %d: %w", len(trimmed), d.maxLineBytes, ErrSSELineTooLong)
				}
				return string(trimmed), false, nil
			}
			acc = append(acc, frag...)
			trimmed := trimLineEnding(acc)
			if len(trimmed) > d.maxLineBytes {
				return "", false, fmt.Errorf("sse line length %d exceeds limit %d: %w", len(trimmed), d.maxLineBytes, ErrSSELineTooLong)
			}
			return string(trimmed), false, nil
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			// Allow up to maxLineBytes+1 temporarily in case a '\r' sits right before '\n'.
			if len(acc)+len(frag) > d.maxLineBytes+1 {
				return "", false, fmt.Errorf("sse line exceeds limit %d: %w", d.maxLineBytes, ErrSSELineTooLong)
			}
			acc = append(acc, frag...)
			continue
		}

		if errors.Is(err, io.EOF) {
			if len(acc) == 0 && len(frag) == 0 {
				return "", true, nil
			}
			var raw []byte
			if len(acc) == 0 {
				raw = frag
			} else {
				raw = append(acc, frag...)
			}
			trimmed := trimLineEnding(raw)
			if len(trimmed) > d.maxLineBytes {
				return "", false, fmt.Errorf("sse line length %d exceeds limit %d: %w", len(trimmed), d.maxLineBytes, ErrSSELineTooLong)
			}
			return string(trimmed), true, nil
		}

		if ctx != nil && ctx.Err() != nil {
			return "", false, fmt.Errorf("sse read line canceled: %w", ctx.Err())
		}
		return "", false, fmt.Errorf("sse read line: %w", err)
	}
}

func trimLineEnding(line []byte) []byte {
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return line
}
