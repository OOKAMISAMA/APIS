package wire

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestBatch4_R12_WireBuildersLinearManySmallDeltas(t *testing.T) {
	t.Parallel()

	const deltaCount = 12000
	var sb strings.Builder
	for i := 0; i < deltaCount; i++ {
		sb.WriteString("data: {\"id\":\"chatcmpl-1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n")
	}
	sb.WriteString("data: {\"id\":\"chatcmpl-1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	sb.WriteString("data: [DONE]\n\n")
	payload := sb.String()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	driver := NewOpenAIChatDriver()
	start := time.Now()
	resp, err := driver.StreamChat(context.Background(), DriverConfig{
		BaseURL:    srv.URL,
		APIKey:     "test-key",
		ModelID:    "gpt-4o",
		HTTPClient: srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	var gotLen int
	for _, blk := range resp.Blocks {
		if blk.Type == BlockTypeText {
			gotLen += len(blk.Text)
		}
	}
	if gotLen != deltaCount {
		t.Fatalf("accumulated text len = %d, want %d", gotLen, deltaCount)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("12000 small deltas took %v (suspected quadratic concatenation)", elapsed)
	}
}

func TestBatch5_R12_OpenAIResponsesRepeatedDoneDeltaLinearAlloc(t *testing.T) {
	// Measure allocations for 1000 vs 2000 pairs of (output_text.delta + output_item.done)
	// with 64-byte deltas. Quadratic builder recreation causes ~4x TotalAlloc growth
	// (>100 MB at 2000 pairs); reusing the builder keeps allocations strictly linear (~2x, <25 MB).
	chunk := strings.Repeat("x", 64)
	runPairs := func(pairs int) (uint64, int) {
		var sb strings.Builder
		sb.WriteString("event: response.output_item.added\ndata: {\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\"}}\n\n")
		for i := 0; i < pairs; i++ {
			sb.WriteString("event: response.output_text.delta\ndata: {\"output_index\":0,\"item_id\":\"msg_1\",\"delta\":\"" + chunk + "\"}\n\n")
			sb.WriteString("event: response.output_item.done\ndata: {\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\"}}\n\n")
		}
		sb.WriteString("event: response.completed\ndata: {\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5-codex\",\"status\":\"completed\"}}\n\n")
		payload := sb.String()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(payload))
		}))
		defer srv.Close()

		driver := NewOpenAIResponsesDriver()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		resp, err := driver.StreamChat(context.Background(), DriverConfig{
			BaseURL:    srv.URL,
			APIKey:     "test-key",
			ModelID:    "gpt-5-codex",
			HTTPClient: srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("StreamChat(%d pairs): %v", pairs, err)
		}
		var totalLen int
		for _, b := range resp.Blocks {
			if b.Type == BlockTypeText {
				totalLen += len(b.Text)
			}
		}
		return after.TotalAlloc - before.TotalAlloc, totalLen
	}

	alloc1k, len1k := runPairs(1000)
	alloc2k, len2k := runPairs(2000)
	if len1k != 1000*64 || len2k != 2000*64 {
		t.Fatalf("unexpected text lengths: 1k=%d (want %d), 2k=%d (want %d)", len1k, 1000*64, len2k, 2000*64)
	}
	// Quadratic bug allocated ~140 MB at 2000 pairs (~3.8x of 1000 pairs).
	// Linear builder reuse stays well under 30 MB at 2000 pairs and ratio <= 2.6x.
	const maxLinearAlloc2k = 30 * 1024 * 1024
	if alloc2k > maxLinearAlloc2k {
		t.Fatalf("R-12 FAILURE: 2000 repeated done/delta pairs allocated %d bytes (> %d, 1k=%d); suspected quadratic copy",
			alloc2k, maxLinearAlloc2k, alloc1k)
	}
}
