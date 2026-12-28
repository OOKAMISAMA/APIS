package usage

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// EventSink receives normalized LLMUsageEvent entries for asynchronous persistence.
// Implementations MUST be non-blocking so usage recording never stalls LLM calls.
type EventSink interface {
	Enqueue(event *store.LLMUsageEvent)
}

// ProviderMeta captures an immutable snapshot of provider metadata attached to
// every usage event emitted by a RecordingClient.
type ProviderMeta struct {
	ProviderID     string
	ProviderName   string
	ProviderType   string
	WireAPI        string
	DefaultModelID string
}

// RecordingClient decorates a wire.LLMClient to record normalized token usage,
// latency, and execution outcome for every StreamChat and TestConnection call
// while transparently forwarding optional wire.AffinityCapable and wire.VisionCapable
// capability interfaces to the inner client.
type RecordingClient struct {
	inner wire.LLMClient
	meta  ProviderMeta
	sink  EventSink
}

var (
	_ wire.LLMClient       = (*RecordingClient)(nil)
	_ wire.AffinityCapable = (*RecordingClient)(nil)
	_ wire.VisionCapable   = (*RecordingClient)(nil)
)

// NewRecordingClient wraps inner with token usage recording using meta and sink.
func NewRecordingClient(inner wire.LLMClient, meta ProviderMeta, sink EventSink) *RecordingClient {
	return &RecordingClient{
		inner: inner,
		meta: ProviderMeta{
			ProviderID:     strings.TrimSpace(meta.ProviderID),
			ProviderName:   strings.TrimSpace(meta.ProviderName),
			ProviderType:   strings.TrimSpace(meta.ProviderType),
			WireAPI:        strings.TrimSpace(meta.WireAPI),
			DefaultModelID: strings.TrimSpace(meta.DefaultModelID),
		},
		sink: sink,
	}
}

// SupportsAffinityRouting forwards capability detection to the wrapped client.
func (c *RecordingClient) SupportsAffinityRouting() bool {
	if c == nil || c.inner == nil {
		return false
	}
	if ac, ok := c.inner.(wire.AffinityCapable); ok {
		return ac.SupportsAffinityRouting()
	}
	return false
}

// SupportsVision forwards capability detection to the wrapped client.
func (c *RecordingClient) SupportsVision() bool {
	if c == nil || c.inner == nil {
		return false
	}
	if vc, ok := c.inner.(wire.VisionCapable); ok {
		return vc.SupportsVision()
	}
	return false
}

// StreamChat delegates to the inner client, intercepts StreamEventUsage frames
// for interrupted-stream fallback, normalizes token metrics, and enqueues an
// append-only ledger event before returning the original response and error.
func (c *RecordingClient) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	if c == nil || c.inner == nil {
		return nil, errors.New("usage recording client: inner llm client is nil")
	}

	start := time.Now()
	var (
		usageMu         sync.Mutex
		lastStreamUsage *wire.TokenUsage
	)

	wrappedOnEvent := func(ev wire.StreamEvent) {
		if ev.Type == wire.StreamEventUsage && ev.Usage != nil {
			uCopy := *ev.Usage
			usageMu.Lock()
			lastStreamUsage = &uCopy
			usageMu.Unlock()
		}
		if onEvent != nil {
			onEvent(ev)
		}
	}

	resp, err := c.inner.StreamChat(ctx, req, wrappedOnEvent)

	usageMu.Lock()
	capturedStreamUsage := lastStreamUsage
	usageMu.Unlock()

	var (
		rawUsage    *wire.TokenUsage
		usageStatus store.UsageStatus
	)
	switch {
	case err == nil && resp != nil && resp.Usage != nil:
		rawUsage = resp.Usage
		usageStatus = store.UsageStatusExact
	case err == nil && capturedStreamUsage != nil:
		rawUsage = capturedStreamUsage
		usageStatus = store.UsageStatusExact
	case err != nil && capturedStreamUsage != nil:
		rawUsage = capturedStreamUsage
		usageStatus = store.UsageStatusPartial
	default:
		rawUsage = nil
		usageStatus = store.UsageStatusUnavailable
	}

	outcome := classifyOutcome(ctx, err)

	stopReason := ""
	if resp != nil {
		stopReason = strings.TrimSpace(string(resp.StopReason))
	}

	modelID := ""
	if resp != nil {
		modelID = strings.TrimSpace(resp.Model)
	}
	if modelID == "" {
		modelID = strings.TrimSpace(req.Model)
	}
	if modelID == "" {
		modelID = c.meta.DefaultModelID
	}

	if c.sink != nil {
		attr := AttributionFromContext(ctx)
		norm := NormalizeUsage(rawUsage)
		now := time.Now().UTC()
		latencyMS := time.Since(start).Milliseconds()
		if latencyMS < 0 {
			latencyMS = 0
		}

		c.sink.Enqueue(&store.LLMUsageEvent{
			CreatedAt:           now,
			UsageDate:           now.Format("2006-01-02"),
			Purpose:             attr.Purpose,
			SessionID:           attr.SessionID,
			TriageRunID:         attr.TriageRunID,
			CronJobID:           attr.CronJobID,
			ActorType:           attr.ActorType,
			ActorID:             attr.ActorID,
			ProviderID:          c.meta.ProviderID,
			ProviderName:        c.meta.ProviderName,
			ProviderType:        c.meta.ProviderType,
			WireAPI:             c.meta.WireAPI,
			ModelID:             modelID,
			UncachedInputTokens: int64(norm.UncachedInput),
			CacheReadTokens:     int64(norm.CacheRead),
			CacheWriteTokens:    int64(norm.CacheWrite),
			OutputTokens:        int64(norm.Output),
			ReasoningTokens:     int64(norm.Reasoning),
			TotalTokens:         int64(norm.TotalTokens),
			UsageStatus:         usageStatus,
			Outcome:             outcome,
			StopReason:          stopReason,
			AffinityHit:         norm.AffinityHit,
			LatencyMS:           latencyMS,
		})
	}

	return resp, err
}

// TestConnection delegates to the inner client and records a connection_test
// event with unavailable token usage status.
func (c *RecordingClient) TestConnection(ctx context.Context) (*wire.ConnectionTestResult, error) {
	if c == nil || c.inner == nil {
		return nil, errors.New("usage recording client: inner llm client is nil")
	}

	start := time.Now()
	res, err := c.inner.TestConnection(ctx)

	if c.sink != nil {
		attr := AttributionFromContext(ctx)
		if attr.Purpose == "" || attr.Purpose == store.UsagePurposeUnknown {
			attr.Purpose = store.UsagePurposeConnectionTest
		}

		var outcome store.UsageOutcome
		switch {
		case err == nil && res != nil && res.OK:
			outcome = store.UsageOutcomeCompleted
		case isCanceledError(ctx, err):
			outcome = store.UsageOutcomeCancelled
		default:
			outcome = store.UsageOutcomeError
		}

		modelID := ""
		if res != nil {
			modelID = strings.TrimSpace(res.Model)
		}
		if modelID == "" {
			modelID = c.meta.DefaultModelID
		}

		now := time.Now().UTC()
		latencyMS := time.Since(start).Milliseconds()
		if latencyMS < 0 {
			latencyMS = 0
		}

		c.sink.Enqueue(&store.LLMUsageEvent{
			CreatedAt:    now,
			UsageDate:    now.Format("2006-01-02"),
			Purpose:      attr.Purpose,
			SessionID:    attr.SessionID,
			TriageRunID:  attr.TriageRunID,
			CronJobID:    attr.CronJobID,
			ActorType:    attr.ActorType,
			ActorID:      attr.ActorID,
			ProviderID:   c.meta.ProviderID,
			ProviderName: c.meta.ProviderName,
			ProviderType: c.meta.ProviderType,
			WireAPI:      c.meta.WireAPI,
			ModelID:      modelID,
			UsageStatus:  store.UsageStatusUnavailable,
			Outcome:      outcome,
			LatencyMS:    latencyMS,
		})
	}

	return res, err
}

func classifyOutcome(ctx context.Context, err error) store.UsageOutcome {
	if err == nil {
		return store.UsageOutcomeCompleted
	}
	if isCanceledError(ctx, err) {
		return store.UsageOutcomeCancelled
	}
	return store.UsageOutcomeError
}

func isCanceledError(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return true
	}
	return false
}
