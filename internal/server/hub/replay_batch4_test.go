package hub

import (
	"fmt"
	"testing"
	"time"
)

func TestBatch4_R08_LongPollSustainedHighRateDoesNotSelf401(t *testing.T) {
	t.Parallel()

	cfg := (Config{}).withDefaults()
	cache := newNonceReplayCacheWithPerNode(cfg.NonceReplayWindow, cfg.MaxReplayEntries, cfg.MaxReplayEntriesPerNode)

	// Simulate sustained LongPoll streaming at 20 req/s over the entire replay window
	// plus burst margin (at least 6000 requests in one window, which previously
	// exhausted the 4096/node cap and caused self-401 within ~3-7 minutes).
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	windowSec := int(cfg.NonceReplayWindow.Seconds())
	if windowSec <= 0 {
		t.Fatalf("invalid default NonceReplayWindow: %v", cfg.NonceReplayWindow)
	}
	// Test both full window at 20 req/s AND a sustained burst of 6000 frames inside one window.
	totalReqs := windowSec * 20
	if totalReqs < 6000 {
		totalReqs = 6000
	}

	for i := 0; i < totalReqs; i++ {
		ts := base.Add(time.Duration(i*10) * time.Millisecond)
		nonce := fmt.Sprintf("%064x", i+1)
		if !cache.CheckAndRecord("node-busy-1", nonce, ts) {
			t.Fatalf("R-08 REGRESSION: legitimate busy node rejected at request %d/%d (window=%v maxPerNode=%d maxGlobal=%d)",
				i+1, totalReqs, cfg.NonceReplayWindow, cfg.MaxReplayEntriesPerNode, cfg.MaxReplayEntries)
		}
	}

	// Replaying an already-seen nonce inside the window MUST still fail closed.
	replayNonce := fmt.Sprintf("%064x", totalReqs)
	if cache.CheckAndRecord("node-busy-1", replayNonce, base.Add(time.Duration(totalReqs*10)*time.Millisecond+time.Second)) {
		t.Fatal("replayed nonce within window must still be rejected")
	}
}
