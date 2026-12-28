package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// MinRollupContextWindow is the minimum model context window eligible for automatic Rollup.
	MinRollupContextWindow = 8192

	// DefaultRollupImageMaxBytes triggers proactive image-offload Rollup when the
	// total raw byte size of active unarchived images exceeds 16 MiB (provided at
	// least 1 image resides in the archivable prefix before the protected tail).
	DefaultRollupImageMaxBytes int64 = 16 * 1024 * 1024

	// DefaultRollupImageMaxCount triggers proactive image-offload Rollup when the
	// number of active unarchived images exceeds 12 (with the same archivable guard).
	DefaultRollupImageMaxCount = 12

	// DefaultRollupLogMaxBytes triggers proactive log-offload Rollup when the
	// total active unarchived inline log text bytes exceed 256 KiB (with the
	// same archivable prefix guard before the protected tail).
	DefaultRollupLogMaxBytes int64 = 256 * 1024

	// DefaultRollupImageKeepRecentTurns protects the most recent user turns during
	// proactive image-driven Rollup so immediate follow-up turns retain image context.
	DefaultRollupImageKeepRecentTurns = 2

	rollupMinArchivedMessages = 2
	rollupToolResultMaxChars  = 2000
	rollupSummaryMaxTokens    = 3072
)

const rollupSummarizerSystemPrompt = `你是 APIS 运维排障平台的会话检查点归档助手。
请将输入的早期排障记录（及可能存在的前序检查点摘要）增量折叠为一份简洁、高密度的中文运维检查点摘要，以便后续排障无缝接续。

硬性要求：
1. 必须严格输出以下 6 个固定中文章节标题（缺一不可，即使某章节暂无内容也要写“无”）：
## 1. 排查目标与故障现象
## 2. 当前作用域节点与拓扑状态
## 3. 已确认事实与关键证据
## 4. 已执行的变更操作（L2/L3）与结果
## 5. 已排除的假设
## 6. 待办排查/修复下一步

2. 保留精确的 node_id、错误码、文件路径、进程名、关键指标异常值以及已审批/修改/拒绝的 L2/L3 写操作（防止后续重复执行非幂等写操作）。
3. 严禁臆造未在上下文中出现的事实；如存在前序摘要，必须完整保留其中仍然有效的核心事实并将新归档片段合并进去。
4. 控制总篇幅紧凑精炼（目标小于 3000 tokens），勿原样粘贴冗长日志。`

// RollupResult summarizes the outcome of a manual or automatic batch Rollup compaction.
type RollupResult struct {
	SessionID             string                  `json:"session_id"`
	AnchorMessageID       string                  `json:"anchor_message_id"`
	SummaryText           string                  `json:"summary_text"`
	ArchivedMessagesCount int                     `json:"archived_messages_count"`
	KeptMessagesCount     int                     `json:"kept_messages_count"`
	EstimatedBeforeTokens int                     `json:"estimated_before_tokens"`
	EstimatedAfterTokens  int                     `json:"estimated_after_tokens"`
	SavedTokens           int                     `json:"saved_tokens"`
	RollupCount           int                     `json:"rollup_count"`
	AffinityEpoch         int                     `json:"affinity_epoch"`
	AffinityKey           string                  `json:"affinity_key"`
	AffinityBumped        bool                    `json:"affinity_bumped"`
	CacheStats            store.SessionCacheStats `json:"cache_stats"`
	ContextBudget         providers.ContextBudget `json:"context_budget"`
}

// ComputeRollupWatermarks calculates adaptive dual-watermark thresholds aligned with
// docs/designs/design-session-cache-affinity.md Section 8.1 and enforces the hard invariant:
// for any contextWindow >= 8192, 0 < keepRecentTokens < highWatermark < contextWindow.
func ComputeRollupWatermarks(contextWindow, maxTokens int) (eligible bool, reserveTokens, highWatermark, keepRecentTokens int) {
	if contextWindow < MinRollupContextWindow {
		return false, 0, 0, 0
	}
	if maxTokens < 0 {
		maxTokens = 0
	}

	reserveTokens = maxTokens + 2048
	if reserveTokens < 4096 {
		reserveTokens = 4096
	}
	if capReserve := contextWindow / 4; reserveTokens > capReserve {
		reserveTokens = capReserve
	}

	budget := providers.ComputeContextBudget(0, contextWindow, maxTokens, false)
	highWatermark = budget.HighWatermarkTokens
	keepRecentTokens = budget.KeepRecentTokens

	if !(0 < keepRecentTokens && keepRecentTokens < highWatermark && highWatermark < contextWindow) {
		return false, 0, 0, 0
	}
	return true, reserveTokens, highWatermark, keepRecentTokens
}

// EstimateTextTokens estimates token count without a heavy tokenizer:
// ASCII characters contribute 1/4 token each; non-ASCII runes contribute 1.5 tokens each.
func EstimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	var asciiCount, nonASCIICount int
	for _, r := range text {
		if r < 128 {
			asciiCount++
		} else {
			nonASCIICount++
		}
	}
	est := float64(asciiCount)/4.0 + float64(nonASCIICount)*1.5
	return int(math.Ceil(est))
}

// EstimateImageTokens conservatively estimates the input token cost of a single
// image using a deterministic tile model (mirroring OpenAI/Anthropic high-watermark
// tiling), clamped to [256, 2048] with a 1024-token fallback for invalid dimensions.
func EstimateImageTokens(width, height int) int {
	const (
		minImageTokens = 256
		maxImageTokens = 2048
		baseTokens     = 85
		tileSize       = 512
		tokensPerTile  = 170
	)
	if width <= 0 || height <= 0 {
		return 1024
	}
	w, h := float64(width), float64(height)
	if maxSide := math.Max(w, h); maxSide > 2048 {
		scale := 2048.0 / maxSide
		w *= scale
		h *= scale
	}
	if minSide := math.Min(w, h); minSide > 768 {
		scale := 768.0 / minSide
		w *= scale
		h *= scale
	}
	tilesX := int(math.Ceil(w / tileSize))
	tilesY := int(math.Ceil(h / tileSize))
	est := baseTokens + tilesX*tilesY*tokensPerTile
	if est < minImageTokens {
		return minImageTokens
	}
	if est > maxImageTokens {
		return maxImageTokens
	}
	return est
}

// EstimateLogAttachmentTokens conservatively estimates the token cost of a
// BlockTypeLogAttachment: small inline logs use ceil(bytes/2.5)+80, and large
// digest-mode logs use a fixed 2200-token conservative budget.
func EstimateLogAttachmentTokens(sizeBytes int64, lineCount int) int {
	if isInlineFullLog(sizeBytes, lineCount) {
		if sizeBytes < 0 {
			sizeBytes = 0
		}
		return int(math.Ceil(float64(sizeBytes)/2.5)) + 80
	}
	return 2200
}

// EstimateStoreMessageTokens estimates the token footprint of a persisted store.Message.
func EstimateStoreMessageTokens(m *store.Message) int {
	if m == nil {
		return 0
	}
	msg, ok := parseStoredMessageBlocks(m)
	if !ok {
		return 4 + EstimateTextTokens(m.Content)
	}
	return EstimateUnifiedMessageTokens(msg)
}

// EstimateUnifiedMessageTokens estimates the token footprint of a wire.UnifiedMessage.
func EstimateUnifiedMessageTokens(msg wire.UnifiedMessage) int {
	tokens := 4 // per-message framing overhead
	for _, blk := range msg.Blocks {
		switch blk.Type {
		case wire.BlockTypeText:
			tokens += EstimateTextTokens(blk.Text)
		case wire.BlockTypeThinking:
			tokens += EstimateTextTokens(blk.Thinking)
		case wire.BlockTypeToolCall:
			tokens += 8 + EstimateTextTokens(blk.ToolName) + EstimateTextTokens(blk.Arguments)
		case wire.BlockTypeToolResult:
			tokens += 6 + EstimateTextTokens(blk.ToolName) + EstimateTextTokens(blk.ToolResultText)
		case wire.BlockTypeImage:
			tokens += EstimateImageTokens(blk.Width, blk.Height)
		case wire.BlockTypeLogAttachment:
			tokens += EstimateLogAttachmentTokens(blk.SizeBytes, blk.LineCount)
		}
	}
	return tokens
}

// FormatRollupCheckpointMessage wraps summaryText into the canonical non-destructive
// checkpoint prefix injected before anchor..tail active messages.
func FormatRollupCheckpointMessage(summaryText string) string {
	trimmed := strings.TrimSpace(summaryText)
	if trimmed == "" {
		return ""
	}
	return "<session_rollup_checkpoint>\n" +
		"以下是本会话早期排障记录的非破坏性归档检查点摘要（原始完整记录仍保留在审计日志中），请在此基础上接续排查：\n\n" +
		trimmed +
		"\n</session_rollup_checkpoint>"
}

// sliceActiveHistory returns the active message window starting at anchorID (inclusive).
// When anchorID is empty it returns history unchanged. When anchorID is non-empty but
// unexpectedly missing from history, anchorMissing is true and full history is returned safely.
func sliceActiveHistory(history []*store.Message, anchorID string) (active []*store.Message, anchorActive bool, anchorMissing bool) {
	anchorID = strings.TrimSpace(anchorID)
	if anchorID == "" {
		return history, false, false
	}
	for i, m := range history {
		if m != nil && m.ID == anchorID {
			return history[i:], true, false
		}
	}
	return history, false, true
}

// EstimateHybridContextTokens estimates current active context size using stats.LastContextTokens
// (normalized via usage.TotalInputTokens()) as anchor when available and up-to-date after any
// prior rollup, adding heuristic estimates only for messages appended since the last assistant turn.
func EstimateHybridContextTokens(
	sysPrompt string,
	sess *store.Session,
	activeHistory []*store.Message,
	anchorActive bool,
	stats store.SessionCacheStats,
) int {
	fullHeuristic := func() int {
		total := EstimateTextTokens(sysPrompt)
		if anchorActive && sess != nil && strings.TrimSpace(sess.RollupSummaryText) != "" {
			total += EstimateTextTokens(FormatRollupCheckpointMessage(sess.RollupSummaryText))
		}
		for _, m := range activeHistory {
			total += EstimateStoreMessageTokens(m)
		}
		return total
	}

	if stats.LastContextTokens <= 0 {
		return fullHeuristic()
	}

	lastAsstIdx := -1
	for i := len(activeHistory) - 1; i >= 0; i-- {
		if activeHistory[i] != nil && activeHistory[i].Role == store.RoleAssistant {
			lastAsstIdx = i
			break
		}
	}

	// Only trust LastContextTokens as an exact LLM anchor if either no rollup has occurred yet,
	// or a real assistant response occurred AFTER LastRollupAt.
	if stats.LastRollupAt != nil {
		if lastAsstIdx < 0 || !activeHistory[lastAsstIdx].CreatedAt.After(*stats.LastRollupAt) {
			return fullHeuristic()
		}
	}

	if lastAsstIdx >= 0 {
		delta := 0
		for i := lastAsstIdx; i < len(activeHistory); i++ {
			delta += EstimateStoreMessageTokens(activeHistory[i])
		}
		return stats.LastContextTokens + delta
	}

	// No assistant message yet, but stats carries a positive baseline: be conservative.
	if h := fullHeuristic(); h > stats.LastContextTokens {
		return h
	}
	return stats.LastContextTokens
}

func extractStoreMessageToolCallIDs(m *store.Message) []string {
	if m == nil || m.Role != store.RoleAssistant {
		return nil
	}
	var ids []string
	if msg, ok := reconstructUnifiedMessageFromBlocks(m); ok {
		for _, blk := range msg.Blocks {
			if blk.Type == wire.BlockTypeToolCall {
				if id := strings.TrimSpace(blk.ToolCallID); id != "" {
					ids = append(ids, id)
				}
			}
		}
		return ids
	}
	if trimmed := strings.TrimSpace(m.ToolCallsJSON); trimmed != "" && trimmed != "[]" {
		var tcs []ToolCall
		if json.Unmarshal([]byte(trimmed), &tcs) == nil {
			for _, tc := range tcs {
				if id := strings.TrimSpace(tc.ID); id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
}

func extractStoreMessageToolResultCallIDs(m *store.Message) []string {
	if m == nil || m.Role != store.RoleTool {
		return nil
	}
	var ids []string
	if msg, ok := reconstructUnifiedMessageFromBlocks(m); ok {
		for _, blk := range msg.Blocks {
			if blk.Type == wire.BlockTypeToolResult {
				if id := strings.TrimSpace(blk.ToolCallID); id != "" {
					ids = append(ids, id)
				}
			}
		}
		return ids
	}
	if trimmed := strings.TrimSpace(m.ToolCallsJSON); trimmed != "" {
		var meta toolMessageMeta
		if json.Unmarshal([]byte(trimmed), &meta) == nil {
			if id := strings.TrimSpace(meta.ToolCallID); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// selectSafeRollupCut selects the index of the first message to keep verbatim (firstKept)
// within activeMessages (which MUST already be sliced to start at any previous rollup anchor).
//
// Invariants strictly enforced:
//  1. At least rollupMinArchivedMessages (2) effective messages are archived (cutIdx >= 2).
//  2. activeMessages[cutIdx] is strictly RoleUser or RoleAssistant (NEVER RoleTool).
//  3. Atomic tool-call group integrity: NO RoleTool message in activeMessages[cutIdx:] may
//     reference or belong to an assistant(tool_call) in activeMessages[:cutIdx].
//  4. If no safe cut exists, returns ErrNoSafeRollupCut without corrupting conversation validity.
func selectSafeRollupCut(activeMessages []*store.Message, keepRecentTokens int) (int, error) {
	n := len(activeMessages)
	if n < rollupMinArchivedMessages+1 {
		return 0, ErrNoSafeRollupCut
	}

	// Map each tool_call_id to the index of the assistant message that emitted it.
	callDefinedAt := make(map[string]int)
	lastAsstBefore := make([]int, n)
	lastAsst := -1
	for i, m := range activeMessages {
		lastAsstBefore[i] = lastAsst
		if m == nil {
			continue
		}
		if m.Role == store.RoleAssistant {
			lastAsst = i
			for _, id := range extractStoreMessageToolCallIDs(m) {
				if _, exists := callDefinedAt[id]; !exists {
					callDefinedAt[id] = i
				}
			}
		}
	}

	// For each suffix starting at i, compute the earliest assistant index owning any
	// RoleTool message present in activeMessages[i:]. A cut at i is tool-group safe
	// iff minOwnerInSuffix[i] >= i (so zero orphaned tool_results survive in activeMessages[i:]).
	minOwnerInSuffix := make([]int, n+1)
	minOwnerInSuffix[n] = n
	for i := n - 1; i >= 0; i-- {
		minOwner := minOwnerInSuffix[i+1]
		m := activeMessages[i]
		if m != nil && m.Role == store.RoleTool {
			owner := -1
			resIDs := extractStoreMessageToolResultCallIDs(m)
			for _, id := range resIDs {
				if defIdx, ok := callDefinedAt[id]; ok {
					if owner == -1 || defIdx < owner {
						owner = defIdx
					}
				}
			}
			if owner == -1 {
				owner = lastAsstBefore[i]
			}
			if owner < minOwner {
				minOwner = owner
			}
		}
		minOwnerInSuffix[i] = minOwner
	}

	// Precompute effective (non-nil) prefix counts so archived count >= 2 is guaranteed.
	nonNilPrefix := make([]int, n+1)
	for i := 0; i < n; i++ {
		nonNilPrefix[i+1] = nonNilPrefix[i]
		if activeMessages[i] != nil {
			nonNilPrefix[i+1]++
		}
	}

	isSafeCut := func(i int) bool {
		if i < rollupMinArchivedMessages || i >= n {
			return false
		}
		if nonNilPrefix[i] < rollupMinArchivedMessages {
			return false
		}
		m := activeMessages[i]
		if m == nil {
			return false
		}
		if m.Role != store.RoleUser && m.Role != store.RoleAssistant {
			return false
		}
		return minOwnerInSuffix[i] >= i
	}

	keptTokens := 0
	lastSafeBeforeTarget := -1
	for i := n - 1; i >= rollupMinArchivedMessages; i-- {
		keptTokens += EstimateStoreMessageTokens(activeMessages[i])
		if isSafeCut(i) {
			if keptTokens >= keepRecentTokens {
				return i, nil
			}
			lastSafeBeforeTarget = i
		}
	}

	// If no safe boundary existed at/before crossing keepRecentTokens (e.g., a giant atomic
	// tool group spans the target boundary), fall back to the nearest safe boundary AFTER
	// that group as long as total tokens actually exceed keepRecentTokens.
	if lastSafeBeforeTarget >= rollupMinArchivedMessages {
		totalTokens := keptTokens
		for i := rollupMinArchivedMessages - 1; i >= 0; i-- {
			totalTokens += EstimateStoreMessageTokens(activeMessages[i])
		}
		if keepRecentTokens <= 0 || totalTokens > keepRecentTokens {
			return lastSafeBeforeTarget, nil
		}
	}

	return 0, ErrNoSafeRollupCut
}

func computeSafeCutPredicate(activeMessages []*store.Message) func(int) bool {
	n := len(activeMessages)
	callDefinedAt := make(map[string]int)
	lastAsstBefore := make([]int, n)
	lastAsst := -1
	for i, m := range activeMessages {
		lastAsstBefore[i] = lastAsst
		if m == nil {
			continue
		}
		if m.Role == store.RoleAssistant {
			lastAsst = i
			for _, id := range extractStoreMessageToolCallIDs(m) {
				if _, exists := callDefinedAt[id]; !exists {
					callDefinedAt[id] = i
				}
			}
		}
	}

	minOwnerInSuffix := make([]int, n+1)
	minOwnerInSuffix[n] = n
	for i := n - 1; i >= 0; i-- {
		minOwner := minOwnerInSuffix[i+1]
		m := activeMessages[i]
		if m != nil && m.Role == store.RoleTool {
			owner := -1
			for _, id := range extractStoreMessageToolResultCallIDs(m) {
				if defIdx, ok := callDefinedAt[id]; ok {
					if owner == -1 || defIdx < owner {
						owner = defIdx
					}
				}
			}
			if owner == -1 {
				owner = lastAsstBefore[i]
			}
			if owner < minOwner {
				minOwner = owner
			}
		}
		minOwnerInSuffix[i] = minOwner
	}

	nonNilPrefix := make([]int, n+1)
	for i := 0; i < n; i++ {
		nonNilPrefix[i+1] = nonNilPrefix[i]
		if activeMessages[i] != nil {
			nonNilPrefix[i+1]++
		}
	}

	return func(i int) bool {
		if i < rollupMinArchivedMessages || i >= n {
			return false
		}
		if nonNilPrefix[i] < rollupMinArchivedMessages {
			return false
		}
		m := activeMessages[i]
		if m == nil {
			return false
		}
		if m.Role != store.RoleUser && m.Role != store.RoleAssistant {
			return false
		}
		return minOwnerInSuffix[i] >= i
	}
}

// countActiveWindowImages counts BlockTypeImage blocks and sums their raw SizeBytes
// across msgs without touching disk.
func countActiveWindowImages(msgs []*store.Message) (count int, totalBytes int64) {
	for _, m := range msgs {
		if m == nil || strings.TrimSpace(m.BlocksJSON) == "" {
			continue
		}
		u, ok := reconstructUnifiedMessageFromBlocks(m)
		if !ok {
			continue
		}
		for _, blk := range u.Blocks {
			if blk.Type == wire.BlockTypeImage {
				count++
				if blk.SizeBytes > 0 {
					totalBytes += blk.SizeBytes
				}
			}
		}
	}
	return count, totalBytes
}

// selectSafeImageRollupCut selects a tool-group-safe archive boundary protecting
// the most recent keepRecentTurns user turns. It guarantees the archived prefix
// has >= rollupMinArchivedMessages and preserves atomic tool-call groups.
func selectSafeImageRollupCut(activeMessages []*store.Message, keepRecentTurns int) (int, error) {
	n := len(activeMessages)
	if n < rollupMinArchivedMessages+1 {
		return 0, ErrNoSafeRollupCut
	}
	if keepRecentTurns <= 0 {
		keepRecentTurns = DefaultRollupImageKeepRecentTurns
	}

	tailStart := -1
	userTurnsSeen := 0
	for i := n - 1; i >= 0; i-- {
		if activeMessages[i] != nil && activeMessages[i].Role == store.RoleUser {
			userTurnsSeen++
			if userTurnsSeen == keepRecentTurns {
				tailStart = i
				break
			}
		}
	}
	if tailStart < rollupMinArchivedMessages {
		return 0, ErrNoSafeRollupCut
	}

	isSafeCut := computeSafeCutPredicate(activeMessages)
	for i := tailStart; i >= rollupMinArchivedMessages; i-- {
		if isSafeCut(i) {
			return i, nil
		}
	}
	return 0, ErrNoSafeRollupCut
}

// hasArchivableImagesInRange reports whether the archivable prefix (before the
// protected keepRecentTurns tail) contains at least 1 image block.
func hasArchivableImagesInRange(activeMessages []*store.Message, keepRecentTurns int) (bool, int) {
	cutIdx, err := selectSafeImageRollupCut(activeMessages, keepRecentTurns)
	if err != nil {
		return false, 0
	}
	archivedImgs, _ := countActiveWindowImages(activeMessages[:cutIdx])
	if archivedImgs <= 0 {
		return false, 0
	}
	return true, cutIdx
}

// shouldTriggerImageRollup checks the active-window image count/byte guardrails
// (> 16 MiB raw bytes or > 12 images) AND enforces the anti-loop invariant:
// at least 1 image must live in the archivable prefix before the protected tail.
func shouldTriggerImageRollup(activeHistory []*store.Message, keepRecentTurns int) (trigger bool, cutIdx int, imgCount int, imgBytes int64) {
	imgCount, imgBytes = countActiveWindowImages(activeHistory)
	if imgBytes <= DefaultRollupImageMaxBytes && imgCount <= DefaultRollupImageMaxCount {
		return false, 0, imgCount, imgBytes
	}
	hasArchivable, cut := hasArchivableImagesInRange(activeHistory, keepRecentTurns)
	if !hasArchivable {
		return false, 0, imgCount, imgBytes
	}
	return true, cut, imgCount, imgBytes
}

const rollupDigestLogEstimatedInlineBytes int64 = 8 * 1024

// countActiveWindowLogs counts BlockTypeLogAttachment blocks and sums their
// estimated active inline hydrated byte footprint without touching disk.
func countActiveWindowLogs(msgs []*store.Message) (count int, inlineBytes int64) {
	for _, m := range msgs {
		if m == nil || strings.TrimSpace(m.BlocksJSON) == "" {
			continue
		}
		u, ok := reconstructUnifiedMessageFromBlocks(m)
		if !ok {
			continue
		}
		for _, blk := range u.Blocks {
			if blk.Type == wire.BlockTypeLogAttachment {
				count++
				if isInlineFullLog(blk.SizeBytes, blk.LineCount) {
					if blk.SizeBytes > 0 {
						inlineBytes += blk.SizeBytes
					}
				} else {
					inlineBytes += rollupDigestLogEstimatedInlineBytes
				}
			}
		}
	}
	return count, inlineBytes
}

// shouldTriggerLogRollup checks the active-window inline log byte guardrail
// (> DefaultRollupLogMaxBytes = 256 KiB) AND enforces the anti-loop invariant:
// at least 1 log attachment must reside in the archivable prefix before the protected tail.
func shouldTriggerLogRollup(activeHistory []*store.Message, keepRecentTurns int) (trigger bool, cutIdx int, logCount int, logBytes int64) {
	logCount, logBytes = countActiveWindowLogs(activeHistory)
	if logBytes <= DefaultRollupLogMaxBytes {
		return false, 0, logCount, logBytes
	}
	cut, err := selectSafeImageRollupCut(activeHistory, keepRecentTurns)
	if err != nil {
		return false, 0, logCount, logBytes
	}
	archivedLogs, _ := countActiveWindowLogs(activeHistory[:cut])
	if archivedLogs <= 0 {
		return false, 0, logCount, logBytes
	}
	return true, cut, logCount, logBytes
}

func formatRollupLogAttachmentPlaceholder(blk wire.ContentBlock) string {
	id := strings.TrimSpace(blk.AttachmentID)
	fn := fallbackText(blk.Filename, "unknown.log")
	if id != "" {
		return fmt.Sprintf("[已归档日志附件 id=%q filename=%q lines=%d；如需复查请调用 inspect_log_attachment]", id, fn, blk.LineCount)
	}
	return fmt.Sprintf("[已归档日志附件 filename=%q lines=%d]", fn, blk.LineCount)
}

func formatRollupImagePlaceholder(blk wire.ContentBlock) string {
	fn := strings.TrimSpace(blk.Filename)
	if fn != "" {
		return fmt.Sprintf("[用户上传图片: %s, %dx%d]", fn, blk.Width, blk.Height)
	}
	return fmt.Sprintf("[用户上传图片: %dx%d]", blk.Width, blk.Height)
}

// buildRollupSummarizationInput formats the optional previous summary plus the archived
// message slice into a compact transcript: thinking blocks are stripped, BlockTypeImage
// blocks are deterministically offloaded to text metadata placeholders (zero raw images
// are ever sent to the summarizer), and tool_result payloads are pre-truncated.
func buildRollupSummarizationInput(prevSummary string, toArchive []*store.Message) string {
	var b strings.Builder

	if prev := strings.TrimSpace(prevSummary); prev != "" {
		b.WriteString("<previous_rollup_summary>\n")
		b.WriteString(prev)
		b.WriteString("\n</previous_rollup_summary>\n\n")
	}

	b.WriteString("<messages_to_archive>\n")
	for idx, m := range toArchive {
		if m == nil {
			continue
		}
		msg, ok := parseStoredMessageBlocks(m)
		if !ok {
			continue
		}

		var parts []string
		for _, blk := range msg.Blocks {
			switch blk.Type {
			case wire.BlockTypeThinking:
				// Explicitly strip thinking blocks to save summarizer budget.
				continue
			case wire.BlockTypeText:
				if t := strings.TrimSpace(blk.Text); t != "" {
					parts = append(parts, t)
				}
			case wire.BlockTypeImage:
				parts = append(parts, formatRollupImagePlaceholder(blk))
			case wire.BlockTypeLogAttachment:
				parts = append(parts, formatRollupLogAttachmentPlaceholder(blk))
			case wire.BlockTypeToolCall:
				parts = append(parts, fmt.Sprintf("[TOOL_CALL id=%s name=%s args=%s]",
					blk.ToolCallID, blk.ToolName, truncateRollupText(blk.Arguments, rollupToolResultMaxChars)))
			case wire.BlockTypeToolResult:
				errTag := ""
				if blk.IsError {
					errTag = " is_error=true"
				}
				parts = append(parts, fmt.Sprintf("[TOOL_RESULT id=%s name=%s%s]\n%s",
					blk.ToolCallID, blk.ToolName, errTag, truncateRollupText(blk.ToolResultText, rollupToolResultMaxChars)))
			}
		}
		if len(parts) == 0 {
			continue
		}
		fmt.Fprintf(&b, "[#%d role=%s id=%s]\n%s\n\n", idx+1, msg.Role, m.ID, strings.Join(parts, "\n"))
	}
	b.WriteString("</messages_to_archive>\n\n请基于以上内容生成更新后的 6 章节中文运维检查点摘要。")
	return b.String()
}

func truncateRollupText(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if maxRunes <= 0 {
		return trimmed
	}
	trunc := truncateRunes(trimmed, maxRunes)
	if len(trunc) < len(trimmed) {
		return trunc + "\n...[已截断]"
	}
	return trunc
}

func boolPtrAI(v bool) *bool {
	return &v
}

// CompactSession manually triggers a non-destructive dual-watermark Rollup archive
// for an idle session. Returns ErrSessionBusy if the session currently has an active run,
// or ErrNoSafeRollupCut if there is insufficient history or no safe cut point.
func (o *Orchestrator) CompactSession(ctx context.Context, sessionID string, opts ...RunOptions) (*RollupResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("compact session: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("compact session: empty session_id: %w", ErrInvalidConfig)
	}

	var opt RunOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("compact session %q: %w", sessionID, ErrSessionNotFound)
		}
		return nil, fmt.Errorf("compact session load %q: %w", sessionID, err)
	}

	resolved, err := o.resolveLLMClient(ctx, sess, opt)
	if err != nil {
		return nil, err
	}

	run, runCtx, err := o.acquireSessionRun(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer o.releaseSessionRun(sessionID, run)

	ctxWindow := resolved.effectiveContextWindow()
	budget := providers.ComputeContextBudget(0, ctxWindow, resolved.maxTokens, sess.RollupAnchorMessageID != "")
	keepTarget := budget.KeepRecentTokens
	if keepTarget <= 0 {
		keepTarget = 4096
	}
	return o.executeRollup(runCtx, sessionID, resolved, keepTarget, true, opt.EventSink)
}

func (o *Orchestrator) hasArchivableImagesForRollup(
	ctx context.Context,
	sessionID string,
	keepRecentTurns int,
) (bool, error) {
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		return false, err
	}
	history, err := o.store.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		return false, err
	}
	activeHistory, anchorActive, _ := sliceActiveHistory(history, sess.RollupAnchorMessageID)
	if !anchorActive {
		activeHistory = skipLeadingSystemMessages(activeHistory)
	}
	ok, _ := hasArchivableImagesInRange(activeHistory, keepRecentTurns)
	return ok, nil
}

func (o *Orchestrator) maybeProactiveRollup(
	runCtx context.Context,
	sessionID string,
	resolved resolvedLLM,
	sink func(Event),
) (bool, error) {
	ctxWindow := resolved.effectiveContextWindow()
	eligible, _, highWatermark, keepRecent := ComputeRollupWatermarks(ctxWindow, resolved.maxTokens)
	if !eligible {
		return false, nil
	}

	sess, err := o.store.Sessions().GetByID(runCtx, sessionID)
	if err != nil {
		return false, err
	}
	history, err := o.store.Messages().ListBySession(runCtx, sessionID)
	if err != nil {
		return false, err
	}

	activeHistory, anchorActive, _ := sliceActiveHistory(history, sess.RollupAnchorMessageID)
	if !anchorActive {
		activeHistory = skipLeadingSystemMessages(activeHistory)
	}
	stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
	estimated := EstimateHybridContextTokens(sess.SystemPromptSnapshot, sess, activeHistory, anchorActive, stats)

	if estimated >= highWatermark {
		if o.logger != nil {
			o.logger.Info("proactive rollup triggered at high watermark",
				slog.String("session_id", sessionID),
				slog.Int("estimated_tokens", estimated),
				slog.Int("high_watermark", highWatermark),
				slog.Int("keep_recent_tokens", keepRecent),
				slog.Int("context_window", ctxWindow),
			)
		}
		_, err = o.executeRollup(runCtx, sessionID, resolved, keepRecent, false, sink)
	} else if triggerImg, _, imgCount, imgBytes := shouldTriggerImageRollup(activeHistory, DefaultRollupImageKeepRecentTurns); triggerImg {
		if o.logger != nil {
			o.logger.Info("proactive image-offload rollup triggered",
				slog.String("session_id", sessionID),
				slog.Int("active_image_count", imgCount),
				slog.Int64("active_image_bytes", imgBytes),
				slog.Int("keep_recent_turns", DefaultRollupImageKeepRecentTurns),
			)
		}
		_, err = o.executeImageRollup(runCtx, sessionID, resolved, DefaultRollupImageKeepRecentTurns, sink)
	} else if triggerLog, _, logCount, logBytes := shouldTriggerLogRollup(activeHistory, DefaultRollupImageKeepRecentTurns); triggerLog {
		if o.logger != nil {
			o.logger.Info("proactive log-offload rollup triggered",
				slog.String("session_id", sessionID),
				slog.Int("active_log_count", logCount),
				slog.Int64("active_inline_log_bytes", logBytes),
				slog.Int("keep_recent_turns", DefaultRollupImageKeepRecentTurns),
			)
		}
		_, err = o.executeLogRollup(runCtx, sessionID, resolved, DefaultRollupImageKeepRecentTurns, sink)
	} else {
		return false, nil
	}

	if err != nil {
		if errors.Is(err, ErrNoSafeRollupCut) || errors.Is(err, ErrRollupNotEligible) {
			if o.logger != nil {
				o.logger.Warn("proactive rollup skipped: no safe cut point",
					slog.String("session_id", sessionID),
					slog.Int("estimated_tokens", estimated),
					slog.Any("err", err),
				)
			}
			return false, nil
		}
		if runCtx.Err() != nil {
			return false, err
		}
		if o.logger != nil {
			o.logger.Warn("proactive rollup summarization failed; proceeding without archive",
				slog.String("session_id", sessionID),
				slog.Any("err", err),
			)
		}
		return false, nil
	}
	return true, nil
}

func (o *Orchestrator) executeRollup(
	ctx context.Context,
	sessionID string,
	resolved resolvedLLM,
	keepRecentTokens int,
	allowRelaxedKeep bool,
	sink func(Event),
) (*RollupResult, error) {
	return o.executeRollupWithCutSelector(ctx, sessionID, resolved, sink, func(activeHistory []*store.Message) (int, error) {
		cutIdx, err := selectSafeRollupCut(activeHistory, keepRecentTokens)
		if errors.Is(err, ErrNoSafeRollupCut) && allowRelaxedKeep && len(activeHistory) >= rollupMinArchivedMessages+1 {
			activeMsgTokens := 0
			for _, m := range activeHistory {
				activeMsgTokens += EstimateStoreMessageTokens(m)
			}
			if relaxed := activeMsgTokens / 2; relaxed < keepRecentTokens {
				cutIdx, err = selectSafeRollupCut(activeHistory, relaxed)
			}
			if errors.Is(err, ErrNoSafeRollupCut) {
				cutIdx, err = selectSafeRollupCut(activeHistory, 0)
			}
		}
		return cutIdx, err
	})
}

func (o *Orchestrator) executeImageRollup(
	ctx context.Context,
	sessionID string,
	resolved resolvedLLM,
	keepRecentTurns int,
	sink func(Event),
) (*RollupResult, error) {
	return o.executeRollupWithCutSelector(ctx, sessionID, resolved, sink, func(activeHistory []*store.Message) (int, error) {
		cutIdx, err := selectSafeImageRollupCut(activeHistory, keepRecentTurns)
		if err != nil {
			return 0, err
		}
		archivedImgs, _ := countActiveWindowImages(activeHistory[:cutIdx])
		if archivedImgs <= 0 {
			return 0, ErrNoSafeRollupCut
		}
		return cutIdx, nil
	})
}

func (o *Orchestrator) executeLogRollup(
	ctx context.Context,
	sessionID string,
	resolved resolvedLLM,
	keepRecentTurns int,
	sink func(Event),
) (*RollupResult, error) {
	return o.executeRollupWithCutSelector(ctx, sessionID, resolved, sink, func(activeHistory []*store.Message) (int, error) {
		cutIdx, err := selectSafeImageRollupCut(activeHistory, keepRecentTurns)
		if err != nil {
			return 0, err
		}
		archivedLogs, _ := countActiveWindowLogs(activeHistory[:cutIdx])
		if archivedLogs <= 0 {
			return 0, ErrNoSafeRollupCut
		}
		return cutIdx, nil
	})
}

func (o *Orchestrator) executeRollupWithCutSelector(
	ctx context.Context,
	sessionID string,
	resolved resolvedLLM,
	sink func(Event),
	selectCut func(activeHistory []*store.Message) (int, error),
) (*RollupResult, error) {
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("rollup load session %q: %w", sessionID, ErrSessionNotFound)
		}
		return nil, fmt.Errorf("rollup load session %q: %w", sessionID, err)
	}

	history, err := o.store.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("rollup list messages %q: %w", sessionID, err)
	}

	activeHistory, anchorActive, anchorMissing := sliceActiveHistory(history, sess.RollupAnchorMessageID)
	if anchorMissing && o.logger != nil {
		o.logger.Warn("rollup anchor missing from history; falling back to full message scan",
			slog.String("session_id", sessionID),
			slog.String("missing_anchor_id", sess.RollupAnchorMessageID),
		)
	}
	if !anchorActive {
		activeHistory = skipLeadingSystemMessages(activeHistory)
	}

	stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
	beforeTokens := EstimateHybridContextTokens(sess.SystemPromptSnapshot, sess, activeHistory, anchorActive, stats)

	cutIdx, err := selectCut(activeHistory)
	if err != nil {
		return nil, err
	}

	toArchive := activeHistory[:cutIdx]
	kept := activeHistory[cutIdx:]
	anchorMsg := kept[0]

	prevSummary := ""
	if anchorActive {
		prevSummary = sess.RollupSummaryText
	}
	summarizerInput := buildRollupSummarizationInput(prevSummary, toArchive)

	summaryMaxTokens := rollupSummaryMaxTokens
	if resolved.maxTokens > 0 && resolved.maxTokens < summaryMaxTokens {
		summaryMaxTokens = resolved.maxTokens
	}
	summaryReq := wire.ChatRequest{
		SessionID:      sessionID,
		Model:          resolved.modelID,
		SystemPrompt:   rollupSummarizerSystemPrompt,
		Messages:       []wire.UnifiedMessage{{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: summarizerInput}}}},
		Tools:          nil,
		ToolChoice:     "",
		MaxTokens:      summaryMaxTokens,
		ThinkingLevel:  wire.ThinkingLevelOff,
		ThinkingBudget: 0,
		PromptCaching:  boolPtrAI(false),
	}

	rollupCtx := usage.WithAttribution(ctx, usage.Attribution{
		Purpose:   store.UsagePurposeRollup,
		SessionID: sessionID,
		ActorType: store.UsageActorSystem,
	})
	resp, err := resolved.client.StreamChat(rollupCtx, summaryReq, func(wire.StreamEvent) {})
	if err != nil {
		return nil, fmt.Errorf("rollup summarization llm call: %w", err)
	}
	summaryText := strings.TrimSpace(extractVisibleText(resp.Blocks))
	if summaryText == "" {
		return nil, fmt.Errorf("rollup summarization returned empty summary")
	}

	// Rebuild fresh static system_prompt_snapshot and meta from current GlobalContext + bound nodes + enabled Ops Skills.
	globalCtx, err := LoadGlobalContext(ctx, o.store)
	if err != nil {
		return nil, fmt.Errorf("rollup load global context: %w", err)
	}
	nodeCtxs, err := LoadSessionNodeContexts(ctx, o.store, o.dispatcher, sessionID)
	if err != nil {
		return nil, fmt.Errorf("rollup load session nodes: %w", err)
	}
	skillsIdx, _, err := LoadEnabledSkillsIndex(ctx, o.store)
	if err != nil {
		return nil, fmt.Errorf("rollup load enabled skills: %w", err)
	}
	buildOpts := PromptBuildOptions{
		SkillsIndex:       skillsIdx,
		SubagentEnabled:   o.subagentRunner != nil,
		LogInspectEnabled: o.attachments != nil,
	}
	newSnapshot := BuildStaticSystemPromptWithBuildOptions(globalCtx, nodeCtxs, buildOpts)
	newMeta := BuildPromptSnapshotMetaWithBuildOptions(globalCtx, nodeCtxs, buildOpts)
	if len(kept) > 0 && kept[len(kept)-1] != nil {
		newMeta.RollupCutoffMessageID = kept[len(kept)-1].ID
	}

	afterTokens := EstimateTextTokens(newSnapshot) + EstimateTextTokens(FormatRollupCheckpointMessage(summaryText))
	for _, m := range kept {
		afterTokens += EstimateStoreMessageTokens(m)
	}
	savedTokens := beforeTokens - afterTokens
	if savedTokens < 0 {
		savedTokens = 0
	}

	now := o.now()
	bumpAffinity := resolved.supportsAffinityRouting()
	stats.Version = 1
	stats.RollupCount++
	stats.LastRollupAt = &now
	stats.LastContextTokens = afterTokens
	if bumpAffinity {
		stats.LastEpochBumpReason = EpochBumpReasonRollupReset
		stats.LastEpochBumpedAt = &now
	}

	newEpoch, err := o.store.Sessions().UpdateRollupState(ctx, store.RollupStateUpdate{
		SessionID:              sessionID,
		RollupAnchorMessageID:  anchorMsg.ID,
		RollupSummaryText:      summaryText,
		SystemPromptSnapshot:   newSnapshot,
		PromptSnapshotMetaJSON: MarshalPromptSnapshotMeta(newMeta),
		CacheStatsJSON:         store.MarshalSessionCacheStats(stats),
		BumpAffinityEpoch:      bumpAffinity,
		UpdatedAt:              now,
	})
	if err != nil {
		return nil, fmt.Errorf("persist rollup state %q: %w", sessionID, err)
	}

	if bumpAffinity {
		o.breaker.RecordSuccess(sessionID, resolved.providerID())
	}

	ctxWindow := resolved.effectiveContextWindow()
	budget := providers.ComputeContextBudget(afterTokens, ctxWindow, resolved.maxTokens, true)
	affKey := wire.DeriveAffinityKey(sessionID, newEpoch, AffinityMaxKeyRunes)

	o.emit(sink, Event{
		Type:                    EventSessionRollupCompleted,
		SessionID:               sessionID,
		Timestamp:               now,
		RollupCount:             stats.RollupCount,
		RollupAnchorMessageID:   anchorMsg.ID,
		SavedTokens:             savedTokens,
		AffinityEpoch:           &newEpoch,
		AffinityKey:             affKey,
		SupportsAffinityRouting: &bumpAffinity,
		CacheStats:              &stats,
		ContextBudget:           &budget,
	})

	if bumpAffinity {
		o.emit(sink, Event{
			Type:                    EventSessionAffinityChanged,
			SessionID:               sessionID,
			Timestamp:               now,
			AffinityEpoch:           &newEpoch,
			AffinityKey:             affKey,
			SupportsAffinityRouting: &bumpAffinity,
			Reason:                  EpochBumpReasonRollupReset,
			CacheStats:              &stats,
		})
	}

	return &RollupResult{
		SessionID:             sessionID,
		AnchorMessageID:       anchorMsg.ID,
		SummaryText:           summaryText,
		ArchivedMessagesCount: len(toArchive),
		KeptMessagesCount:     len(kept),
		EstimatedBeforeTokens: beforeTokens,
		EstimatedAfterTokens:  afterTokens,
		SavedTokens:           savedTokens,
		RollupCount:           stats.RollupCount,
		AffinityEpoch:         newEpoch,
		AffinityKey:           affKey,
		AffinityBumped:        bumpAffinity,
		CacheStats:            stats,
		ContextBudget:         budget,
	}, nil
}

func skipLeadingSystemMessages(history []*store.Message) []*store.Message {
	for i, m := range history {
		if m == nil {
			continue
		}
		if m.Role != store.RoleSystem {
			return history[i:]
		}
	}
	return nil
}

const (
	skillsIndexDeltaHeader      = "[运维技能索引更新]"
	skillsIndexDeltaLegacyLabel = "— 运维技能索引已更新 —"
	archivedSkillRollupNote     = "该技能早期正文已在上下文压缩中归档，如需参考请重新调用 `load_skill`。"
)

// stripSkillsIndexDeltaText removes stale pre-rollup `[运维技能索引更新]` sections
// from a system Delta text payload while preserving any unrelated delta sections
// (e.g. node scope or global context updates) bundled in the same message.
func stripSkillsIndexDeltaText(text string) string {
	trimmedAll := strings.TrimSpace(text)
	if trimmedAll == skillsIndexDeltaLegacyLabel {
		return ""
	}
	if !strings.Contains(text, skillsIndexDeltaHeader) {
		return text
	}
	parts := strings.Split(text, "\n\n")
	kept := make([]string, 0, len(parts))
	skipping := false
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if strings.HasPrefix(trimmed, skillsIndexDeltaHeader) {
			skipping = true
			continue
		}
		if skipping {
			if strings.HasPrefix(trimmed, "[") && strings.Contains(trimmed, "]") {
				skipping = false
			} else {
				continue
			}
		}
		if trimmed != "" {
			kept = append(kept, part)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n\n"))
}

// stripStaleSkillsDeltaFromMessage sanitizes a pre-rollup RoleSystem message in
// memory so stale `[运维技能索引更新]` deltas already superseded by the rebuilt L0
// snapshot are not forwarded to the LLM. Returns ok=false when nothing remains.
func stripStaleSkillsDeltaFromMessage(msg wire.UnifiedMessage) (wire.UnifiedMessage, bool) {
	if len(msg.Blocks) == 0 {
		return wire.UnifiedMessage{}, false
	}
	outBlocks := make([]wire.ContentBlock, 0, len(msg.Blocks))
	for _, blk := range msg.Blocks {
		if blk.Type == wire.BlockTypeText {
			cleaned := stripSkillsIndexDeltaText(blk.Text)
			if cleaned == "" {
				continue
			}
			blk.Text = cleaned
		}
		outBlocks = append(outBlocks, blk)
	}
	if len(outBlocks) == 0 {
		return wire.UnifiedMessage{}, false
	}
	msg.Blocks = outBlocks
	return msg, true
}

// rewriteArchivedAlreadyLoadedSkillMsg rewrites a kept `already_loaded`
// load_skill tool result in memory when its full body was archived before
// RollupAnchorMessageID, prompting the model to re-call load_skill if needed.
func rewriteArchivedAlreadyLoadedSkillMsg(msg wire.UnifiedMessage, slug string) wire.UnifiedMessage {
	if len(msg.Blocks) == 0 {
		return msg
	}
	rewrittenText := marshalLoadSkillJSON(loadSkillAlreadyLoadedPayload{
		Slug:   slug,
		Status: "archived_by_rollup",
		Note:   archivedSkillRollupNote,
	})
	cloned := make([]wire.ContentBlock, len(msg.Blocks))
	copy(cloned, msg.Blocks)
	for i := range cloned {
		if cloned[i].Type == wire.BlockTypeToolResult {
			cloned[i].ToolResultText = rewrittenText
		}
	}
	msg.Blocks = cloned
	return msg
}
