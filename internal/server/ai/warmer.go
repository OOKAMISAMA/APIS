package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// DefaultCacheWarmingMinContextTokens is the minimum last_context_tokens required
	// before approval-scoped cache warming is allowed to run (Guardrail #2).
	DefaultCacheWarmingMinContextTokens = 16000

	// DefaultCacheWarmingInterval is 90% of Anthropic's 5-minute ephemeral cache TTL (270s).
	DefaultCacheWarmingInterval = 270 * time.Second

	// DefaultCacheWarmingMaxRefreshes caps warming refreshes to 3 (~13.5-15 min window).
	DefaultCacheWarmingMaxRefreshes = 3

	// DefaultCacheWarmingMaxPayloadBytes skips approval-time cache warming when the
	// estimated request payload (including hydrated ImageBase64 bytes) exceeds 8 MiB
	// to avoid repeatedly uploading large multimodal payloads while awaiting approval.
	DefaultCacheWarmingMaxPayloadBytes int64 = 8 * 1024 * 1024
)

// warmingSnapshot captures the exact replayable request state from the immediately
// preceding successful LLM turn so approval-time warming hits the exact same upstream
// cache bucket without altering SystemPrompt, Tools, Messages, Model, or AffinityKey.
type warmingSnapshot struct {
	sessionID         string
	resolved          resolvedLLM
	request           wire.ChatRequest
	lastContextTokens int
}

// IsApprovalCacheWarmingEnabled reads the global setting `approval_cache_warming_enabled`.
// Defaults strictly to false when unset, empty, or malformed.
func IsApprovalCacheWarmingEnabled(ctx context.Context, st store.Store) bool {
	if st == nil {
		return false
	}
	setting, err := st.Settings().Get(ctx, store.SettingKeyApprovalCacheWarmingEnabled)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return false
		}
		return false
	}
	return DecodeBoolSettingJSON(setting.ValueJSON)
}

// DecodeBoolSettingJSON decodes a boolean KV setting stored either as JSON bool (`true`/`false`)
// or object (`{"enabled":true}`). Defaults to false.
func DecodeBoolSettingJSON(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return false
	}
	var asBool bool
	if err := json.Unmarshal([]byte(trimmed), &asBool); err == nil {
		return asBool
	}
	var asObj struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal([]byte(trimmed), &asObj); err == nil {
		return asObj.Enabled
	}
	return false
}

// isCacheWarmingReplayable implements Guardrail #1 using a conservative whitelist strategy:
//   - Skips local ollama_pro or any provider with Prompt Caching disabled;
//   - Skips Anthropic providers already configured with cache_ttl == "1h";
//   - Skips non-adaptive budget-based thinking models (where budget_tokens conflicts with max_tokens=1);
//   - Conservatively skips reasoning/thinking modes with max_tokens=1 compatibility risks.
func isCacheWarmingReplayable(resolved resolvedLLM, req wire.ChatRequest) (bool, string) {
	if resolved.client == nil {
		return false, "nil_client"
	}
	if req.PromptCaching != nil && !*req.PromptCaching {
		return false, "request_prompt_caching_disabled"
	}

	// Unit-test bare mock clients without a backing store.LLMProvider record.
	if resolved.provider == nil {
		if req.ThinkingBudget > 0 {
			return false, "budget_thinking_incompatible"
		}
		if req.ThinkingLevel != "" && req.ThinkingLevel != wire.ThinkingLevelOff {
			if !wire.AnthropicSupportsAdaptiveThinking(req.Model) {
				return false, "thinking_mode_conservative_skip"
			}
		}
		return true, ""
	}

	prov := *resolved.provider
	prov.ApplyDefaults()

	if prov.ProviderType == store.ProviderTypeOllamaPro || prov.WireAPI == store.WireAPIOllamaChat {
		return false, "ollama_local_provider"
	}
	if prov.ProviderType == store.ProviderTypeCodex {
		return false, "codex_no_max_tokens_cap"
	}

	extra, err := providers.ParseExtraConfig(prov.ExtraConfigJSON)
	if err != nil {
		return false, "invalid_extra_config"
	}
	if extra.PromptCaching != nil && !*extra.PromptCaching {
		return false, "provider_prompt_caching_disabled"
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(prov.ModelID)
	}
	lowerModel := strings.ToLower(model)

	effectiveLevel := req.ThinkingLevel
	if effectiveLevel == "" {
		effectiveLevel = extra.ThinkingLevel
	}
	effectiveBudget := req.ThinkingBudget
	if effectiveBudget <= 0 && req.ThinkingLevel == "" {
		effectiveBudget = extra.ThinkingBudget
	}
	thinkingActive := effectiveBudget > 0 || (effectiveLevel != "" && effectiveLevel != wire.ThinkingLevelOff)

	switch prov.WireAPI {
	case store.WireAPIAnthropicMessages:
		if extra.CacheTTL == wire.CacheTTL1h {
			return false, "anthropic_1h_ttl"
		}
		if thinkingActive {
			// Only Claude 4.6+ adaptive thinking (no explicit budget_tokens) is safe with max_tokens=1.
			if wire.AnthropicSupportsAdaptiveThinking(model) && effectiveBudget <= 0 {
				return true, ""
			}
			return false, "anthropic_budget_thinking_incompatible"
		}
		return true, ""

	case store.WireAPIOpenAIChat:
		if thinkingActive {
			return false, "openai_chat_thinking_conservative_skip"
		}
		if strings.Contains(lowerModel, "reasoner") ||
			strings.HasPrefix(lowerModel, "o1") ||
			strings.HasPrefix(lowerModel, "o3") ||
			strings.HasPrefix(lowerModel, "o4") {
			return false, "reasoning_model_conservative_skip"
		}
		return true, ""

	case store.WireAPIOpenAIResponses:
		if thinkingActive {
			return false, "openai_responses_thinking_conservative_skip"
		}
		if strings.HasPrefix(lowerModel, "o1") ||
			strings.HasPrefix(lowerModel, "o3") ||
			strings.HasPrefix(lowerModel, "o4") {
			return false, "reasoning_model_conservative_skip"
		}
		return true, ""

	default:
		// Whitelist-first: skip Gemini and any other protocols with uncertain 1-token warming semantics.
		return false, "wire_api_not_whitelisted"
	}
}

// estimateWarmingPayloadBytes estimates the serialized outbound payload size of req
// (counting static prompt, ephemeral tail, message text/tool payloads, and active-window
// hydrated ImageBase64 bytes) so approval warming skips oversized multimodal requests.
func estimateWarmingPayloadBytes(req wire.ChatRequest) int64 {
	total := int64(len(req.SystemPrompt)) + int64(len(req.EphemeralTail))
	for _, msg := range req.Messages {
		for _, blk := range msg.Blocks {
			switch blk.Type {
			case wire.BlockTypeText:
				total += int64(len(blk.Text))
			case wire.BlockTypeThinking:
				total += int64(len(blk.Thinking)) + int64(len(blk.ThinkingSignature))
			case wire.BlockTypeToolCall:
				total += int64(len(blk.ToolName)) + int64(len(blk.Arguments))
			case wire.BlockTypeToolResult:
				total += int64(len(blk.ToolResultText))
			case wire.BlockTypeImage:
				if len(blk.ImageBase64) > 0 {
					total += int64(len(blk.ImageBase64))
				} else if len(blk.ImageData) > 0 {
					total += int64(base64.StdEncoding.EncodedLen(len(blk.ImageData)))
				} else if blk.SizeBytes > 0 {
					total += int64(base64.StdEncoding.EncodedLen(int(blk.SizeBytes)))
				}
			}
		}
	}
	return total
}

// buildWarmingReplayRequest clones the exact last LLM ChatRequest so every cache-relevant
// field (SystemPrompt, Tools, ToolChoice, Messages, Model, AffinityKey, EphemeralTail, etc.)
// matches byte-for-byte, overriding ONLY MaxTokens = 1.
func buildWarmingReplayRequest(src wire.ChatRequest) wire.ChatRequest {
	req := src
	req.MaxTokens = 1
	return req
}

type approvalWarmer struct {
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// Stop cancels the warming timer and any in-flight warming HTTP request immediately,
// then waits for the warming goroutine to exit cleanly to prevent leaks or races.
func (w *approvalWarmer) Stop() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		w.cancel()
		<-w.done
	})
}

func (o *Orchestrator) startApprovalWarmer(
	parentCtx context.Context,
	snap *warmingSnapshot,
	sink func(Event),
) *approvalWarmer {
	if snap == nil || parentCtx == nil || parentCtx.Err() != nil {
		return nil
	}
	// Global toggle (default false).
	if !IsApprovalCacheWarmingEnabled(parentCtx, o.store) {
		return nil
	}
	// Guardrail #1: Replayability whitelist.
	if ok, reason := isCacheWarmingReplayable(snap.resolved, snap.request); !ok {
		if o.logger != nil {
			o.logger.Debug("approval cache warming skipped by replayability gate",
				slog.String("session_id", snap.sessionID),
				slog.String("model", snap.request.Model),
				slog.String("reason", reason),
			)
		}
		return nil
	}
	// Guardrail #2: Minimum context threshold (>= 16,000 tokens).
	if snap.lastContextTokens < DefaultCacheWarmingMinContextTokens {
		if o.logger != nil {
			o.logger.Debug("approval cache warming skipped: context below 16K threshold",
				slog.String("session_id", snap.sessionID),
				slog.Int("last_context_tokens", snap.lastContextTokens),
				slog.Int("min_context_tokens", DefaultCacheWarmingMinContextTokens),
			)
		}
		return nil
	}
	// Guardrail #3: Estimated request payload size cap (default 8 MiB) to avoid
	// repeatedly re-uploading large hydrated image Base64 payloads during approval wait.
	maxPayloadBytes := o.warmingMaxPayloadBytes
	if maxPayloadBytes <= 0 {
		maxPayloadBytes = DefaultCacheWarmingMaxPayloadBytes
	}
	if payloadBytes := estimateWarmingPayloadBytes(snap.request); payloadBytes > maxPayloadBytes {
		if o.logger != nil {
			o.logger.Debug("approval cache warming skipped: payload exceeds max threshold",
				slog.String("session_id", snap.sessionID),
				slog.Int64("estimated_payload_bytes", payloadBytes),
				slog.Int64("max_payload_bytes", maxPayloadBytes),
			)
		}
		return nil
	}

	interval := o.warmingInterval
	if interval <= 0 {
		interval = DefaultCacheWarmingInterval
	}
	maxRefreshes := o.warmingMaxRefreshes
	if maxRefreshes <= 0 {
		maxRefreshes = DefaultCacheWarmingMaxRefreshes
	}

	warmCtx, cancel := context.WithCancel(parentCtx)
	w := &approvalWarmer{
		cancel: cancel,
		done:   make(chan struct{}),
	}

	// Copy snapshot fields by value so the goroutine is completely race-free.
	replayReq := buildWarmingReplayRequest(snap.request)
	resolved := snap.resolved
	sessionID := snap.sessionID

	go func() {
		defer close(w.done)
		timer := time.NewTimer(interval)
		defer timer.Stop()

		for refresh := 1; refresh <= maxRefreshes; refresh++ {
			select {
			case <-warmCtx.Done():
				return
			case <-timer.C:
			}

			if warmCtx.Err() != nil {
				return
			}

			// Single attempt (MaxRetries = 0): no-op stream callback so nothing leaks to ChatStream.
			warmCallCtx := usage.WithAttribution(warmCtx, usage.Attribution{
				Purpose:   store.UsagePurposeWarmer,
				SessionID: sessionID,
				ActorType: store.UsageActorSystem,
			})
			resp, err := resolved.client.StreamChat(warmCallCtx, replayReq, func(wire.StreamEvent) {})
			if err != nil {
				if warmCtx.Err() != nil {
					return
				}
				if o.logger != nil {
					o.logger.Warn("approval cache warming refresh failed (ignored)",
						slog.String("session_id", sessionID),
						slog.Int("refresh", refresh),
						slog.Any("err", err),
					)
				}
			} else {
				o.recordWarmingUsage(warmCtx, sessionID, resp, resolved, sink)
			}

			if refresh < maxRefreshes {
				timer.Reset(interval)
			}
		}
	}()

	return w
}

func (o *Orchestrator) recordWarmingUsage(
	ctx context.Context,
	sessionID string,
	resp *wire.ChatResponse,
	resolved resolvedLLM,
	sink func(Event),
) {
	if ctx.Err() != nil {
		return
	}
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		return
	}
	stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
	stats.Version = 1
	stats.WarmingCount++

	if resp != nil && resp.Usage != nil {
		u := *resp.Usage
		clamp0 := func(v int) int {
			if v < 0 {
				return 0
			}
			return v
		}
		inTok := clamp0(u.InputTokens)
		cacheRead := clamp0(u.CacheReadTokens)
		cacheWrite := clamp0(u.CacheWriteTokens)
		outTok := clamp0(u.OutputTokens)

		stats.TotalInputTokens += int64(inTok)
		stats.TotalCacheReadTokens += int64(cacheRead)
		stats.TotalCacheWriteTokens += int64(cacheWrite)
		stats.TotalOutputTokens += int64(outTok)

		totalAllIn := stats.TotalInputTokens + stats.TotalCacheReadTokens + stats.TotalCacheWriteTokens
		if totalAllIn > 0 {
			stats.AvgHitRate = float64(stats.TotalCacheReadTokens) / float64(totalAllIn)
		}
	}

	now := o.now()
	if err := o.store.Sessions().UpdateCacheStats(ctx, sessionID, store.MarshalSessionCacheStats(stats), now); err != nil {
		if o.logger != nil {
			o.logger.Warn("persist warming cache stats failed", slog.String("session_id", sessionID), slog.Any("err", err))
		}
		return
	}

	budget := providers.ComputeContextBudget(stats.LastContextTokens, resolved.effectiveContextWindow(), resolved.maxTokens, sess.RollupAnchorMessageID != "")
	epoch := sess.AffinityEpoch
	supported := resolved.supportsAffinityRouting()
	o.emit(sink, Event{
		Type:                    EventSessionCacheUpdated,
		SessionID:               sessionID,
		Timestamp:               now,
		AffinityEpoch:           &epoch,
		AffinityKey:             wire.DeriveAffinityKey(sessionID, epoch, AffinityMaxKeyRunes),
		SupportsAffinityRouting: &supported,
		CacheStats:              &stats,
		ContextBudget:           &budget,
	})
}
