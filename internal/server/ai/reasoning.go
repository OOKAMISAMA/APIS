package ai

import (
	"encoding/json"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
)

// ExtractReasoningText extracts human-readable thinking text from ordered content blocks.
// It strictly ignores redacted thinking blocks, provider signatures, encrypted payloads,
// non-thinking blocks, and whitespace-only thinking blocks.
func ExtractReasoningText(blocks []wire.ContentBlock) string {
	if len(blocks) == 0 {
		return ""
	}

	var parts []string
	for _, blk := range blocks {
		if blk.Type != wire.BlockTypeThinking || blk.Redacted {
			continue
		}
		if strings.TrimSpace(blk.Thinking) == "" {
			continue
		}
		parts = append(parts, blk.Thinking)
	}
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}

	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			prev := b.String()
			switch {
			case strings.HasSuffix(prev, "\n\n") || strings.HasPrefix(part, "\n\n"):
			case strings.HasSuffix(prev, "\n") || strings.HasPrefix(part, "\n"):
				b.WriteByte('\n')
			default:
				b.WriteString("\n\n")
			}
		}
		b.WriteString(part)
	}
	return b.String()
}

// ExtractReasoningFromBlocksJSON parses a persisted messages.blocks_json envelope
// in read-only mode and extracts only human-readable thinking text, never exposing
// signatures, encrypted reasoning blobs, or raw envelope JSON.
func ExtractReasoningFromBlocksJSON(blocksJSON string) string {
	raw := strings.TrimSpace(blocksJSON)
	if raw == "" || raw == "{}" || raw == "null" {
		return ""
	}
	var env wire.MessageBlocksEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil || len(env.Blocks) == 0 {
		return ""
	}
	return ExtractReasoningText(env.Blocks)
}
