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
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// MinRollupContextWindow is the minimum model context window eligible for automatic Rollup.
	MinRollupContextWindow = 8192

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
// docs/design-session-cache-affinity.md Section 8.1 and enforces the hard invariant:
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

// EstimateStoreMessageTokens estimates the token footprint of a persisted store.Message.
func EstimateStoreMessageTokens(m *store.Message) int {
	if m == nil {
		return 0
	}
	var msg wire.UnifiedMessage
	if reconstructed, ok := reconstructUnifiedMessageFromBlocks(m); ok {
		msg = reconstructed
	} else if legacy, ok := reconstructLegacyMessage(m); ok {
		msg = legacy
	} else {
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

// buildRollupSummarizationInput formats the optional previous summary plus the archived
// message slice into a compact transcript: thinking blocks are stripped and every
// tool_result payload is pre-truncated to <= rollupToolResultMaxChars (2000) runes.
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
		var msg wire.UnifiedMessage
		if u, ok := reconstructUnifiedMessageFromBlocks(m); ok {
			msg = u
		} else if leg, ok := reconstructLegacyMessage(m); ok {
			msg = leg
		} else {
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
	if estimated < highWatermark {
		return false, nil
	}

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

	resp, err := resolved.client.StreamChat(ctx, summaryReq, func(wire.StreamEvent) {})
	if err != nil {
		return nil, fmt.Errorf("rollup summarization llm call: %w", err)
	}
	summaryText := strings.TrimSpace(extractVisibleText(resp.Blocks))
	if summaryText == "" {
		return nil, fmt.Errorf("rollup summarization returned empty summary")
	}

	// Rebuild fresh static system_prompt_snapshot and meta from current GlobalContext + bound nodes.
	globalCtx, err := LoadGlobalContext(ctx, o.store)
	if err != nil {
		return nil, fmt.Errorf("rollup load global context: %w", err)
	}
	nodeCtxs, err := LoadSessionNodeContexts(ctx, o.store, o.dispatcher, sessionID)
	if err != nil {
		return nil, fmt.Errorf("rollup load session nodes: %w", err)
	}
	newSnapshot := BuildStaticSystemPrompt(globalCtx, nodeCtxs)
	newMeta := BuildPromptSnapshotMeta(globalCtx, nodeCtxs)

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
