package wire

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch3_BUG07_SSEDecoderEventDataCap(t *testing.T) {
	// 10 lines of 200 bytes each = ~2000 bytes in a SINGLE event (each line < maxLineBytes=512),
	// exceeding maxEventBytes=1024.
	var sb strings.Builder
	chunk := strings.Repeat("a", 200)
	for i := 0; i < 10; i++ {
		sb.WriteString("data: ")
		sb.WriteString(chunk)
		sb.WriteByte('\n')
	}
	sb.WriteByte('\n')

	dec := NewSSEDecoderWithLimits(strings.NewReader(sb.String()), 512, 1024, 1024*1024, 1000)
	_, err := dec.Next(context.Background())
	if !errors.Is(err, ErrSSEEventTooLarge) {
		t.Fatalf("SECURITY/STABILITY FAILURE (BUG-07): expected ErrSSEEventTooLarge, got %v", err)
	}
}

func TestBatch3_BUG07_SSEDecoderTotalStreamBytesCap(t *testing.T) {
	// Many small valid events whose total bytes exceed maxStreamBytes=1024.
	var sb strings.Builder
	for i := 0; i < 30; i++ {
		sb.WriteString("data: ")
		sb.WriteString(strings.Repeat("x", 60))
		sb.WriteString("\n\n")
	}

	dec := NewSSEDecoderWithLimits(strings.NewReader(sb.String()), 512, 512, 1024, 1000)
	var gotErr error
	for {
		_, err := dec.Next(context.Background())
		if err != nil {
			gotErr = err
			break
		}
	}
	if !errors.Is(gotErr, ErrSSEStreamTooLarge) {
		t.Fatalf("SECURITY/STABILITY FAILURE (BUG-07): expected ErrSSEStreamTooLarge on total bytes, got %v", gotErr)
	}
}

func TestBatch3_BUG07_SSEDecoderTotalEventsCap(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 20; i++ {
		sb.WriteString("data: hi\n\n")
	}

	dec := NewSSEDecoderWithLimits(strings.NewReader(sb.String()), 512, 512, 1024*1024, 5)
	count := 0
	var gotErr error
	for {
		_, err := dec.Next(context.Background())
		if err != nil {
			gotErr = err
			break
		}
		count++
	}
	if !errors.Is(gotErr, ErrSSEStreamTooLarge) {
		t.Fatalf("expected ErrSSEStreamTooLarge after maxEvents=5, got count=%d err=%v", count, gotErr)
	}
	if count > 5 {
		t.Fatalf("expected at most 5 events before cap, got %d", count)
	}
}

func TestBatch3_BUG07_OllamaNDJSONStreamBytesCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		line := `{"model":"llama3","message":{"role":"assistant","content":"` + strings.Repeat("z", 120) + `"},"done":false}` + "\n"
		for i := 0; i < 30; i++ {
			_, _ = w.Write([]byte(line))
		}
	}))
	defer srv.Close()

	drv := &OllamaChatDriver{
		maxLineBytes:   1024,
		maxStreamBytes: 1024,
	}
	_, err := drv.StreamChat(context.Background(), DriverConfig{
		ProviderType: store.ProviderTypeOllamaPro,
		BaseURL:      srv.URL,
		ModelID:      "llama3",
		HTTPClient:   srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
	}, nil)
	if !errors.Is(err, ErrSSEStreamTooLarge) {
		t.Fatalf("SECURITY/STABILITY FAILURE (BUG-07): expected ErrSSEStreamTooLarge from OllamaChatDriver, got %v", err)
	}
}
