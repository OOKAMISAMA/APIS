package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// OrphanToolResultText is inserted as a synthetic error tool result when an
	// assistant tool call lacks a matching result (e.g. after a mid-turn abort).
	OrphanToolResultText = "命令未返回结果（会话曾中断）"

	// SystemContextUpdatePrefix is prepended to mid-conversation system messages
	// when converting them into user text blocks for Anthropic or Gemini.
	SystemContextUpdatePrefix = "[系统上下文更新]\n"

	// DeepSeekReasoningSignature marks synthesized or normalized DeepSeek reasoning blocks.
	DeepSeekReasoningSignature = "reasoning_content"

	// DefaultImageOnlyUserPrompt is deterministically injected when a vision-capable
	// target receives a user message with only image blocks and no non-empty text.
	DefaultImageOnlyUserPrompt = "请分析我上传的图片内容，结合当前会话上下文与可用节点信息协助排查问题。"
)

// TransformTarget describes the destination provider, wire protocol, model,
// vision capability, and reasoning-replay requirements for TransformMessages.
type TransformTarget struct {
	ProviderType store.ProviderType
	WireAPI      store.WireAPI
	ModelID      string

	// SupportsVision indicates whether the target model accepts BlockTypeImage blocks.
	// When false, all BlockTypeImage blocks are deterministically downgraded to
	// BlockTypeText placeholders on cloned messages without mutating caller input.
	SupportsVision bool

	// RequiresReasoningContentOnCurrentTurn, when true, ensures every assistant
	// message after the last non-empty user message includes a BlockTypeThinking
	// block (synthesizing an empty "" reasoning_content block if absent).
	RequiresReasoningContentOnCurrentTurn bool

	// StripReasoningOnHistoricalTurns, when true (or automatically when
	// ProviderType == store.ProviderTypeDeepSeek or
	// RequiresReasoningContentOnCurrentTurn == true), strips BlockTypeThinking
	// from assistant messages before the last non-empty user message.
	StripReasoningOnHistoricalTurns bool
}

func (t TransformTarget) stripsHistoricalReasoning() bool {
	return t.ProviderType == store.ProviderTypeDeepSeek ||
		t.StripReasoningOnHistoricalTurns ||
		t.RequiresReasoningContentOnCurrentTurn
}

func (t TransformTarget) requiresAlternatingRoles() bool {
	return t.WireAPI == store.WireAPIAnthropicMessages ||
		t.WireAPI == store.WireAPIGeminiGenerate
}

// TransformMessages deterministically sanitizes conversation history before a
// wire driver serializes a request, without mutating the input slice.
//
// It enforces all 5 replay rules from docs/designs/design-llm-providers.md Section 3.1(2):
//  1. Same-origin signature preservation vs. cross-model/cross-protocol stripping
//     and target-compliant ToolCallID normalization (with synchronized ToolResult
//     ToolCallID rewriting).
//  2. DeepSeek turn-boundary rule anchored at the last non-empty user message
//     index (lastUserIdx): keep/synthesize reasoning_content on current-turn
//     assistant messages (index > lastUserIdx), strip it on historical turns
//     (index < lastUserIdx).
//  3. Orphan ToolCall fallback: synthesize an error ToolResult before the next
//     non-tool-result message or end of transcript whenever an assistant ToolCall
//     has no matching ToolResult.
//  4. Mid-conversation system conversion for Anthropic and Gemini: convert
//     role=="system" messages to role=="user" text blocks prefixed with
//     "[系统上下文更新]\n".
//  5. Adjacent same-role merging for Anthropic and Gemini (including folding
//     tool_result messages into user role) so the resulting message roles
//     strictly alternate.
func TransformMessages(messages []UnifiedMessage, target TransformTarget) []UnifiedMessage {
	if len(messages) == 0 {
		return nil
	}

	lastUserIdx := findLastNonEmptyUserIdx(messages)
	stripHistReasoning := target.stripsHistoricalReasoning()

	idMap := make(map[string]string)
	usedIDs := make(map[string]struct{})
	var pendingCalls []ContentBlock
	synthSeq := 0

	nextSynthID := func(prefix string) string {
		for {
			synthSeq++
			candidate := fmt.Sprintf("%s_%d", prefix, synthSeq)
			if _, exists := usedIDs[candidate]; !exists {
				usedIDs[candidate] = struct{}{}
				return candidate
			}
		}
	}

	out := make([]UnifiedMessage, 0, len(messages))

	flushOrphans := func() {
		if len(pendingCalls) == 0 {
			return
		}
		for _, tc := range pendingCalls {
			out = append(out, UnifiedMessage{
				Role: RoleToolResult,
				Blocks: []ContentBlock{
					{
						Type:           BlockTypeToolResult,
						ToolCallID:     tc.ToolCallID,
						ToolName:       tc.ToolName,
						ToolResultText: OrphanToolResultText,
						IsError:        true,
					},
				},
			})
		}
		pendingCalls = pendingCalls[:0]
	}

	markSatisfied := func(toolCallID string) {
		if len(pendingCalls) == 0 || toolCallID == "" {
			return
		}
		kept := pendingCalls[:0]
		removed := false
		for _, tc := range pendingCalls {
			if !removed && tc.ToolCallID == toolCallID {
				removed = true
				continue
			}
			kept = append(kept, tc)
		}
		pendingCalls = kept
	}

	for i, msg := range messages {
		switch msg.Role {
		case RoleToolResult:
			cloned := UnifiedMessage{
				Role:   RoleToolResult,
				Blocks: make([]ContentBlock, 0, len(msg.Blocks)),
			}
			for _, b := range msg.Blocks {
				bc := b
				if bc.Type == BlockTypeImage && !target.SupportsVision {
					cloned.Blocks = append(cloned.Blocks, ContentBlock{
						Type: BlockTypeText,
						Text: formatDowngradedImageBlock(bc),
					})
					continue
				}
				if bc.Type == BlockTypeLogAttachment {
					cloned.Blocks = append(cloned.Blocks, ContentBlock{
						Type: BlockTypeText,
						Text: formatDowngradedLogAttachmentBlock(bc),
					})
					continue
				}
				if bc.Type == BlockTypeToolResult {
					if mapped, ok := idMap[bc.ToolCallID]; ok {
						bc.ToolCallID = mapped
					}
					markSatisfied(bc.ToolCallID)
				}
				cloned.Blocks = append(cloned.Blocks, bc)
			}
			if len(cloned.Blocks) > 0 {
				out = append(out, cloned)
			}

		case RoleAssistant:
			flushOrphans()

			sameOrigin := isSameOrigin(msg.Origin, target)
			isHistoricalTurn := lastUserIdx >= 0 && i < lastUserIdx
			isCurrentTurn := i > lastUserIdx

			keepThinking := sameOrigin && !(stripHistReasoning && isHistoricalTurn)

			blocks := make([]ContentBlock, 0, len(msg.Blocks))
			hasThinking := false

			for _, b := range msg.Blocks {
				bc := b
				switch bc.Type {
				case BlockTypeThinking:
					if !keepThinking {
						continue
					}
					hasThinking = true
					blocks = append(blocks, bc)

				case BlockTypeText:
					if !sameOrigin {
						bc.TextSignature = ""
					}
					blocks = append(blocks, bc)

				case BlockTypeToolCall:
					origID := bc.ToolCallID
					if !sameOrigin {
						bc.ThoughtSignature = ""
						normID := normalizeToolCallID(origID, target.WireAPI, usedIDs, nextSynthID)
						if origID != "" {
							idMap[origID] = normID
						}
						bc.ToolCallID = normID
					} else {
						if bc.ToolCallID == "" {
							bc.ToolCallID = nextSynthID("call")
						} else {
							usedIDs[bc.ToolCallID] = struct{}{}
						}
					}
					blocks = append(blocks, bc)
					pendingCalls = append(pendingCalls, bc)

				case BlockTypeImage:
					if !target.SupportsVision {
						blocks = append(blocks, ContentBlock{
							Type: BlockTypeText,
							Text: formatDowngradedImageBlock(bc),
						})
					} else {
						blocks = append(blocks, bc)
					}

				case BlockTypeLogAttachment:
					blocks = append(blocks, ContentBlock{
						Type: BlockTypeText,
						Text: formatDowngradedLogAttachmentBlock(bc),
					})

				default:
					blocks = append(blocks, bc)
				}
			}

			if target.RequiresReasoningContentOnCurrentTurn && isCurrentTurn && !hasThinking && len(blocks) > 0 {
				synthThinking := ContentBlock{
					Type:              BlockTypeThinking,
					Thinking:          "",
					ThinkingSignature: DeepSeekReasoningSignature,
				}
				blocks = append([]ContentBlock{synthThinking}, blocks...)
			}

			if len(blocks) == 0 {
				continue
			}

			var originCopy *MessageOrigin
			if sameOrigin && msg.Origin != nil {
				cp := *msg.Origin
				originCopy = &cp
			}

			out = append(out, UnifiedMessage{
				Role:   RoleAssistant,
				Blocks: blocks,
				Origin: originCopy,
			})

		case RoleUser:
			// If a user message already carries embedded ToolResult blocks (e.g.
			// idempotent re-transformation of Anthropic/Gemini history), rewrite
			// and satisfy matching pending calls before flushing any truly missing ones.
			blocks := make([]ContentBlock, 0, len(msg.Blocks)+1)
			hasImage := false
			hasNonEmptyText := false
			firstImageIdx := -1

			for _, b := range msg.Blocks {
				bc := b
				switch bc.Type {
				case BlockTypeImage:
					if !target.SupportsVision {
						blocks = append(blocks, ContentBlock{
							Type: BlockTypeText,
							Text: formatDowngradedImageBlock(bc),
						})
						hasNonEmptyText = true
						continue
					}
					hasImage = true
					if firstImageIdx < 0 {
						firstImageIdx = len(blocks)
					}
					blocks = append(blocks, bc)

				case BlockTypeLogAttachment:
					blocks = append(blocks, ContentBlock{
						Type: BlockTypeText,
						Text: formatDowngradedLogAttachmentBlock(bc),
					})
					hasNonEmptyText = true

				case BlockTypeText:
					if strings.TrimSpace(bc.Text) != "" {
						hasNonEmptyText = true
					}
					blocks = append(blocks, bc)

				case BlockTypeToolResult:
					if mapped, ok := idMap[bc.ToolCallID]; ok {
						bc.ToolCallID = mapped
					}
					markSatisfied(bc.ToolCallID)
					blocks = append(blocks, bc)

				default:
					blocks = append(blocks, bc)
				}
			}

			// For vision-capable targets receiving an image-only user turn, inject
			// a deterministic guiding text block right before the first image block
			// (keeping any leading tool_result blocks first and keeping the final
			// static image block at the tail for Anthropic BP3 cache anchoring).
			if target.SupportsVision && hasImage && !hasNonEmptyText {
				guide := ContentBlock{
					Type: BlockTypeText,
					Text: DefaultImageOnlyUserPrompt,
				}
				if firstImageIdx >= 0 && firstImageIdx <= len(blocks) {
					blocks = append(blocks, ContentBlock{})
					copy(blocks[firstImageIdx+1:], blocks[firstImageIdx:])
					blocks[firstImageIdx] = guide
				} else {
					blocks = append(blocks, guide)
				}
			}

			flushOrphans()
			out = append(out, UnifiedMessage{
				Role:   RoleUser,
				Blocks: blocks,
			})

		default:
			flushOrphans()
			blocks := make([]ContentBlock, 0, len(msg.Blocks))
			for _, b := range msg.Blocks {
				if b.Type == BlockTypeImage && !target.SupportsVision {
					blocks = append(blocks, ContentBlock{
						Type: BlockTypeText,
						Text: formatDowngradedImageBlock(b),
					})
					continue
				}
				if b.Type == BlockTypeLogAttachment {
					blocks = append(blocks, ContentBlock{
						Type: BlockTypeText,
						Text: formatDowngradedLogAttachmentBlock(b),
					})
					continue
				}
				blocks = append(blocks, b)
			}
			out = append(out, UnifiedMessage{
				Role:   msg.Role,
				Blocks: blocks,
			})
		}
	}

	flushOrphans()

	if !target.requiresAlternatingRoles() {
		return out
	}

	return normalizeAndMergeForAlternatingRoles(out)
}

func isSameOrigin(origin *MessageOrigin, target TransformTarget) bool {
	if origin == nil {
		return false
	}
	if origin.ProviderType == "" || origin.WireAPI == "" || origin.ModelID == "" {
		return false
	}
	return origin.ProviderType == target.ProviderType &&
		origin.WireAPI == target.WireAPI &&
		origin.ModelID == target.ModelID
}

func findLastNonEmptyUserIdx(messages []UnifiedMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != RoleUser {
			continue
		}
		if hasNonEmptyUserContent(messages[i].Blocks) {
			return i
		}
	}
	return -1
}

func hasNonEmptyUserContent(blocks []ContentBlock) bool {
	for _, b := range blocks {
		if b.Type == BlockTypeText && strings.TrimSpace(b.Text) != "" {
			return true
		}
		if b.Type == BlockTypeImage || b.Type == BlockTypeLogAttachment {
			return true
		}
	}
	return false
}

func formatDowngradedLogAttachmentBlock(b ContentBlock) string {
	id := strings.TrimSpace(b.AttachmentID)
	fn := strings.TrimSpace(b.Filename)
	var parts []string
	if id != "" {
		parts = append(parts, fmt.Sprintf("id=%s", id))
	}
	if fn != "" {
		parts = append(parts, fmt.Sprintf("filename=%s", fn))
	}
	if b.LineCount > 0 {
		parts = append(parts, fmt.Sprintf("lines=%d", b.LineCount))
	}
	if b.SizeBytes > 0 {
		parts = append(parts, fmt.Sprintf("bytes=%d", b.SizeBytes))
	}
	if len(parts) > 0 {
		return fmt.Sprintf("[日志附件未水合: %s]", strings.Join(parts, ", "))
	}
	return "[日志附件未水合]"
}

func formatDowngradedImageBlock(b ContentBlock) string {
	mime := strings.TrimSpace(b.MIMEType)
	if mime == "" {
		mime = "image/*"
	}
	fn := strings.TrimSpace(b.Filename)
	if fn != "" {
		return fmt.Sprintf("[历史图片已省略：当前模型不支持视觉输入 (%s, %s, %dx%d)]", fn, mime, b.Width, b.Height)
	}
	return fmt.Sprintf("[历史图片已省略：当前模型不支持视觉输入 (%s, %dx%d)]", mime, b.Width, b.Height)
}

// normalizeAndMergeForAlternatingRoles applies rules (d) and (e) for Anthropic
// and Gemini:
//   - Converts mid-conversation system messages to user text blocks prefixed
//     with "[系统上下文更新]\n".
//   - Maps tool_result messages into user role so tool results and follow-up
//     system/user blocks merge cleanly into a single user turn.
//   - Merges adjacent messages with the same role preserving exact block order.
func normalizeAndMergeForAlternatingRoles(messages []UnifiedMessage) []UnifiedMessage {
	merged := make([]UnifiedMessage, 0, len(messages))

	for _, msg := range messages {
		var converted UnifiedMessage
		switch msg.Role {
		case RoleSystem:
			text := joinSystemText(msg.Blocks)
			if strings.TrimSpace(text) == "" {
				continue
			}
			if !strings.HasPrefix(text, SystemContextUpdatePrefix) {
				text = SystemContextUpdatePrefix + text
			}
			converted = UnifiedMessage{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{
						Type: BlockTypeText,
						Text: text,
					},
				},
			}
		case RoleToolResult:
			if len(msg.Blocks) == 0 {
				continue
			}
			converted = UnifiedMessage{
				Role:   RoleUser,
				Blocks: msg.Blocks,
			}
		default:
			converted = msg
		}

		if len(merged) > 0 && merged[len(merged)-1].Role == converted.Role {
			prev := &merged[len(merged)-1]
			prev.Blocks = append(prev.Blocks, converted.Blocks...)
			if prev.Role == RoleAssistant && !equalOrigin(prev.Origin, converted.Origin) {
				prev.Origin = nil
			}
			continue
		}

		merged = append(merged, converted)
	}

	return merged
}

func joinSystemText(blocks []ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == BlockTypeText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func equalOrigin(a, b *MessageOrigin) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// normalizeToolCallID deterministically converts a cross-origin ToolCallID into
// a target-protocol-valid identifier while avoiding collisions across the call.
func normalizeToolCallID(
	rawID string,
	targetWire store.WireAPI,
	usedIDs map[string]struct{},
	nextSynthID func(prefix string) string,
) string {
	var candidate string

	switch targetWire {
	case store.WireAPIOpenAIChat:
		candidate = normalizeOpenAIChatToolID(rawID, nextSynthID)
	case store.WireAPIOpenAIResponses:
		candidate = normalizeOpenAIResponsesToolID(rawID, nextSynthID)
	case store.WireAPIAnthropicMessages, store.WireAPIGeminiGenerate:
		candidate = normalizeStrictAlnumID(rawID, 64, "toolu", nextSynthID)
	default:
		candidate = normalizeStrictAlnumID(rawID, 64, "call", nextSynthID)
	}

	return ensureUniqueToolID(candidate, targetWire, usedIDs)
}

func normalizeOpenAIChatToolID(rawID string, nextSynthID func(string) string) string {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		return nextSynthID("call")
	}

	// Unwrap OpenAI Responses "{call_id}|{item_id}" format to its call_id segment.
	base := trimmed
	hadPipe := false
	if idx := strings.IndexByte(base, '|'); idx >= 0 {
		base = base[:idx]
		hadPipe = true
	}

	if !hadPipe && isStrictAlnumID(base) && len(base) <= 40 {
		return base
	}
	if hadPipe && isStrictAlnumID(base) && len(base) > 0 && len(base) <= 40 {
		return base
	}

	return sanitizeWithHash(base, trimmed, 40, "call")
}

func normalizeOpenAIResponsesToolID(rawID string, nextSynthID func(string) string) string {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		callID := nextSynthID("call")
		itemID := "fc_" + shortHashHex(callID, 12)
		return callID + "|" + itemID
	}

	callPart := trimmed
	itemPart := ""
	if idx := strings.IndexByte(trimmed, '|'); idx >= 0 {
		callPart = trimmed[:idx]
		itemPart = trimmed[idx+1:]
	}

	if !isStrictAlnumID(callPart) || len(callPart) > 64 {
		callPart = sanitizeWithHash(callPart, trimmed, 64, "call")
	}

	if !strings.HasPrefix(itemPart, "fc_") || !isStrictAlnumID(itemPart) || len(itemPart) > 64 {
		itemPart = "fc_" + shortHashHex(trimmed, 16)
	}

	return callPart + "|" + itemPart
}

func normalizeStrictAlnumID(rawID string, maxLen int, fallbackPrefix string, nextSynthID func(string) string) string {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		return nextSynthID(fallbackPrefix)
	}
	if isStrictAlnumID(trimmed) && len(trimmed) <= maxLen {
		return trimmed
	}
	return sanitizeWithHash(trimmed, trimmed, maxLen, fallbackPrefix)
}

func sanitizeWithHash(base, hashInput string, maxLen int, fallbackPrefix string) string {
	cleaned := sanitizeAlnumUnderscoreDash(base)
	if cleaned == "" {
		cleaned = fallbackPrefix
	}
	suffix := "_" + shortHashHex(hashInput, 8)
	maxPrefix := maxLen - len(suffix)
	if maxPrefix < 1 {
		return shortHashHex(hashInput, maxLen)
	}
	if len(cleaned) > maxPrefix {
		cleaned = cleaned[:maxPrefix]
	}
	return cleaned + suffix
}

func ensureUniqueToolID(candidate string, targetWire store.WireAPI, usedIDs map[string]struct{}) string {
	if _, exists := usedIDs[candidate]; !exists {
		usedIDs[candidate] = struct{}{}
		return candidate
	}

	for n := 2; ; n++ {
		suffix := fmt.Sprintf("_%d", n)
		var next string
		switch targetWire {
		case store.WireAPIOpenAIResponses:
			parts := strings.SplitN(candidate, "|", 2)
			callPart := appendSuffixBounded(parts[0], suffix, 64)
			itemPart := "fc_" + shortHashHex(candidate+suffix, 16)
			if len(parts) == 2 {
				itemPart = appendSuffixBounded(parts[1], suffix, 64)
			}
			next = callPart + "|" + itemPart
		case store.WireAPIOpenAIChat:
			next = appendSuffixBounded(candidate, suffix, 40)
		default:
			next = appendSuffixBounded(candidate, suffix, 64)
		}
		if _, exists := usedIDs[next]; !exists {
			usedIDs[next] = struct{}{}
			return next
		}
	}
}

func appendSuffixBounded(base, suffix string, maxLen int) string {
	if len(base)+len(suffix) <= maxLen {
		return base + suffix
	}
	keep := maxLen - len(suffix)
	if keep < 0 {
		keep = 0
	}
	return base[:keep] + suffix
}

func isStrictAlnumID(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isStrictAlnumByte(c) {
			return false
		}
	}
	return true
}

func isStrictAlnumByte(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '_' || c == '-'
}

func sanitizeAlnumUnderscoreDash(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isStrictAlnumByte(c) {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func shortHashHex(input string, hexLen int) string {
	sum := sha256.Sum256([]byte(input))
	full := hex.EncodeToString(sum[:])
	if hexLen >= len(full) {
		return full
	}
	return full[:hexLen]
}
