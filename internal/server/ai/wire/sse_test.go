package wire

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestSSEDecoder_EventsMultilineDataCommentsAndCRLF(t *testing.T) {
	stream := "\xef\xbb\xbf" +
		": keep-alive comment before first event\r\n" +
		"event: message_start\r\n" +
		"id: evt_1\r\n" +
		"data: {\"type\":\"message_start\"}\r\n" +
		"\r\n" +
		": comment inside stream\n" +
		"event: content_block_delta\n" +
		"data: line 1\n" +
		"data:  line 2 with preserved second space\n" +
		"data:line 3 without leading space\n" +
		"\n" +
		"event: ignored_event_without_data\n" +
		"\n" +
		"data: final event without trailing blank line"

	dec := NewSSEDecoder(strings.NewReader(stream))
	ctx := context.Background()

	var events []SSEEvent
	for {
		ev, err := dec.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		events = append(events, ev)
	}

	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d: %+v", len(events), events)
	}

	if events[0].Event != "message_start" || events[0].ID != "evt_1" || events[0].Data != `{"type":"message_start"}` {
		t.Fatalf("unexpected event[0]: %+v", events[0])
	}

	wantMulti := "line 1\n line 2 with preserved second space\nline 3 without leading space"
	if events[1].Event != "content_block_delta" || events[1].Data != wantMulti {
		t.Fatalf("unexpected event[1]: got %+v, want data %q", events[1], wantMulti)
	}

	if events[2].Event != "" || events[2].Data != "final event without trailing blank line" {
		t.Fatalf("unexpected event[2]: %+v", events[2])
	}
}

func TestSSEDecoder_LargeLineOver64KBAndUnder4MiB(t *testing.T) {
	// 128 KiB single JSON data line: would overflow bufio.Scanner's default 64 KiB token limit.
	payload := strings.Repeat("x", 128*1024)
	stream := "event: response.output_item.done\ndata: " + payload + "\n\n"

	dec := NewSSEDecoder(strings.NewReader(stream))
	ev, err := dec.Next(context.Background())
	if err != nil {
		t.Fatalf("unexpected error on 128 KiB line: %v", err)
	}
	if ev.Event != "response.output_item.done" {
		t.Fatalf("unexpected event type %q", ev.Event)
	}
	if len(ev.Data) != len(payload) || ev.Data != payload {
		t.Fatalf("payload mismatch: got len=%d want len=%d", len(ev.Data), len(payload))
	}

	if _, err := dec.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after single event, got %v", err)
	}
}

func TestSSEDecoder_Exceeds4MiBLineCapReturnsErrorWithoutOOM(t *testing.T) {
	// Test both explicit small cap and default 4 MiB cap.
	t.Run("custom_limit", func(t *testing.T) {
		dec := NewSSEDecoderWithLimit(strings.NewReader("data: "+strings.Repeat("a", 64)+"\n\n"), 32)
		_, err := dec.Next(context.Background())
		if !errors.Is(err, ErrSSELineTooLong) {
			t.Fatalf("expected ErrSSELineTooLong, got %v", err)
		}
	})

	t.Run("default_4MiB_limit", func(t *testing.T) {
		// Construct a reader emitting > 4 MiB without newline.
		oversized := strings.NewReader("data: " + strings.Repeat("b", DefaultMaxSSELineBytes+1024))
		dec := NewSSEDecoder(oversized)
		_, err := dec.Next(context.Background())
		if !errors.Is(err, ErrSSELineTooLong) {
			t.Fatalf("expected ErrSSELineTooLong for >4MiB line, got %v", err)
		}
	})
}

func TestSSEDecoder_ContextCancellation(t *testing.T) {
	t.Run("pre_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		dec := NewSSEDecoder(strings.NewReader("data: hello\n\n"))
		_, err := dec.Next(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("mid_stream_cancel", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			_, _ = io.WriteString(pw, "data: first\n\n")
		}()

		dec := NewSSEDecoder(pr)
		ev, err := dec.Next(ctx)
		if err != nil {
			t.Fatalf("expected first event, got err: %v", err)
		}
		if ev.Data != "first" {
			t.Fatalf("unexpected first event data: %q", ev.Data)
		}

		// Cancel context and unblock underlying pipe (mirroring http.Client body close on cancel).
		cancel()
		_ = pw.Close()

		_, err = dec.Next(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on second Next, got %v", err)
		}
	})
}
