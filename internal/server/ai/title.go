package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// DefaultAutoTitleTimeout bounds the independent sidecar LLM request used
	// for automatic session title generation.
	DefaultAutoTitleTimeout = 25 * time.Second

	autoTitleMaxTokensStandard         = 256
	autoTitleMaxTokensReasoning        = 1024
	autoTitleMaxTokensRetry            = 1536
	autoTitleGemini25ProThinkingBudget = 128
	autoTitleMaxAttempts               = 3
	autoTitleRetryBackoff              = 600 * time.Millisecond
	autoTitleMaxRunes                  = 40
	autoTitleFallbackMaxRunes          = 28
	autoTitleMaxUserRunes              = 400
	autoTitleMaxAssistantRunes         = 280
	autoTitleMaxNodeNames              = 5
	autoTitleMaxNodeNameRunes          = 48
)

const autoTitleSystemPrompt = `You generate a concise title for an IT operations / server troubleshooting session.
Rules:
1. Match the language of the user's message (Chinese for Chinese, English for English).
2. Summarize the core issue, target service, or troubleshooting goal in 6-18 Chinese characters (or under 40 characters for English/mixed).
3. Output ONLY the raw title text on a single line.
4. Do NOT include any prefix (such as "标题:" or "Title:"), quotes, markdown formatting, numbering, trailing punctuation, or explanations.`

var (
	reClosedThinkBlocks = regexp.MustCompile(`(?is)<(think|thought|reasoning)\b[^>]*>.*?</(think|thought|reasoning)>`)
	reOpenThinkTail     = regexp.MustCompile(`(?is)<(think|thought|reasoning)\b[^>]*>.*$`)
	reOrphanThinkTag    = regexp.MustCompile(`(?is)</?(think|thought|reasoning)\b[^>]*>`)
	reLeadingListPrefix = regexp.MustCompile(`^(?:[-*•]+|\d+[.)、])\s+`)
	reLeadingHeading    = regexp.MustCompile(`^(?:#+|>+)\s*`)
	reTitlePrefix       = regexp.MustCompile(`(?i)^(?:会话标题|排障标题|排查标题|排查主题|会话名称|对话标题|标题|主题|名称|摘要|session\s+title|chat\s+title|title|topic|subject|summary)\s*(?:[:：\-—–]\s*|$)`)
	rePureSeparator     = regexp.MustCompile(`^[\s\-_=*~` + "`" + `]+$`)
)

// SanitizeSessionTitle cleans raw sidecar LLM output into a compact, single-line
// display title. Returns an empty string when the output is empty, reasoning-only,
// punctuation-only, or still equals the default placeholder title.
func SanitizeSessionTitle(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}

	cleaned := reClosedThinkBlocks.ReplaceAllString(raw, "\n")
	cleaned = reOpenThinkTail.ReplaceAllString(cleaned, "")
	cleaned = reOrphanThinkTag.ReplaceAllString(cleaned, "")
	cleaned = StripANSI(cleaned)

	candidate := selectFirstMeaningfulTitleLine(cleaned)
	if candidate == "" {
		return ""
	}

	for i := 0; i < 8; i++ {
		prev := candidate
		candidate = strings.TrimSpace(candidate)
		candidate = stripCodeFenceInline(candidate)
		candidate = reLeadingHeading.ReplaceAllString(candidate, "")
		candidate = reLeadingListPrefix.ReplaceAllString(candidate, "")
		candidate = stripMarkdownEmphasisWrappers(candidate)
		candidate = strings.TrimSpace(candidate)
		candidate = reTitlePrefix.ReplaceAllString(candidate, "")
		candidate = trimTrailingTitlePunctuation(candidate)
		candidate = stripSurroundingPairs(candidate)
		candidate = strings.Trim(candidate, "*_`~")
		candidate = strings.TrimSpace(candidate)
		if candidate == prev {
			break
		}
	}

	// Remove remaining inline markdown markers that occasionally linger.
	candidate = strings.ReplaceAll(candidate, "**", "")
	candidate = strings.ReplaceAll(candidate, "__", "")
	candidate = strings.ReplaceAll(candidate, "`", "")

	// Collapse all internal whitespace (spaces, tabs, newlines) into single spaces.
	candidate = strings.Join(strings.Fields(candidate), " ")
	candidate = trimTrailingTitlePunctuation(candidate)
	candidate = strings.TrimSpace(candidate)

	if candidate == "" || candidate == store.DefaultSessionTitle || !hasMeaningfulTitleRune(candidate) {
		return ""
	}

	if utf8.RuneCountInString(candidate) > autoTitleMaxRunes {
		candidate = truncateRunes(candidate, autoTitleMaxRunes)
		candidate = trimTrailingTitlePunctuation(strings.TrimSpace(candidate))
	}

	if candidate == "" || candidate == store.DefaultSessionTitle || !hasMeaningfulTitleRune(candidate) {
		return ""
	}
	return candidate
}

func selectFirstMeaningfulTitleLine(s string) string {
	lines := strings.Split(s, "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || rePureSeparator.MatchString(line) {
			continue
		}
		// Skip standalone code fence markers like ``` or ```text.
		if strings.HasPrefix(line, "```") {
			inner := strings.TrimSpace(strings.TrimPrefix(line, "```"))
			if inner == "" || !strings.ContainsAny(inner, " \t") && len(inner) <= 16 {
				continue
			}
		}
		// If a line is purely a heading label like "标题：" or "**Title:**", skip to the next line.
		probe := strings.TrimSpace(reLeadingHeading.ReplaceAllString(line, ""))
		probe = strings.TrimSpace(stripMarkdownEmphasisWrappers(probe))
		probe = strings.TrimSpace(strings.Trim(probe, "*_`~"))
		if reTitlePrefix.MatchString(probe) && strings.TrimSpace(reTitlePrefix.ReplaceAllString(probe, "")) == "" {
			continue
		}
		return line
	}
	return ""
}

func stripCodeFenceInline(s string) string {
	if strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") && len(s) >= 6 {
		return strings.TrimSpace(s[3 : len(s)-3])
	}
	return s
}

func stripMarkdownEmphasisWrappers(s string) string {
	wrappers := []string{"**", "__", "~~", "`"}
	for _, w := range wrappers {
		if strings.HasPrefix(s, w) && strings.HasSuffix(s, w) && len(s) >= 2*len(w) {
			return strings.TrimSpace(s[len(w) : len(s)-len(w)])
		}
	}
	if strings.HasPrefix(s, "*") && strings.HasSuffix(s, "*") && len(s) >= 2 && !strings.HasPrefix(s, "**") {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func stripSurroundingPairs(s string) string {
	pairs := [][2]string{
		{`"`, `"`},
		{`'`, `'`},
		{"`", "`"},
		{"“", "”"},
		{"‘", "’"},
		{"「", "」"},
		{"『", "』"},
		{"《", "》"},
		{"【", "】"},
		{"[", "]"},
		{"(", ")"},
		{"（", "）"},
	}
	for _, p := range pairs {
		if strings.HasPrefix(s, p[0]) && strings.HasSuffix(s, p[1]) && len(s) > len(p[0])+len(p[1]) {
			return strings.TrimSpace(s[len(p[0]) : len(s)-len(p[1])])
		}
	}
	return s
}

func trimTrailingTitlePunctuation(s string) string {
	return strings.TrimRightFunc(s, func(r rune) bool {
		switch r {
		case '.', '。', '!', '！', '?', '？', ';', '；', ',', '，', ':', '：', '、':
			return true
		default:
			return unicode.IsSpace(r)
		}
	})
}

func hasMeaningfulTitleRune(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// formatAutoTitleUserText builds the text-only user request representation for
// sidecar auto-title generation, ensuring image-only and multimodal first turns
// trigger naming without ever transmitting raw image bytes to the sidecar LLM.
func formatAutoTitleUserText(userText string, imageCount int) string {
	trimmed := strings.TrimSpace(userText)
	if imageCount <= 0 {
		return trimmed
	}
	if trimmed == "" {
		return fmt.Sprintf("[用户上传了 %d 张排障截图]", imageCount)
	}
	return fmt.Sprintf("[附 %d 张图] %s", imageCount, trimmed)
}

func countMessageImageBlocks(m *store.Message) int {
	if m == nil || strings.TrimSpace(m.BlocksJSON) == "" {
		return 0
	}
	msg, ok := reconstructUnifiedMessageFromBlocks(m)
	if !ok {
		return 0
	}
	count := 0
	for _, blk := range msg.Blocks {
		if blk.Type == wire.BlockTypeImage {
			count++
		}
	}
	return count
}

// buildAutoTitleInput produces a tightly bounded, ANSI-stripped, secret-redacted
// prompt input containing only the first user turn, optional bound node names, and
// optional short assistant text (never command execution stdout/stderr logs).
func buildAutoTitleInput(userText string, nodeNames []string, assistantText string) string {
	cleanUser := sanitizeTitlePromptFragment(userText, autoTitleMaxUserRunes)
	if cleanUser == "" {
		return ""
	}

	var b strings.Builder
	b.WriteString("User request:\n")
	b.WriteString(cleanUser)

	if len(nodeNames) > 0 {
		cleanNodes := make([]string, 0, min(len(nodeNames), autoTitleMaxNodeNames))
		for _, name := range nodeNames {
			if len(cleanNodes) >= autoTitleMaxNodeNames {
				break
			}
			cn := sanitizeTitlePromptFragment(name, autoTitleMaxNodeNameRunes)
			if cn != "" {
				cleanNodes = append(cleanNodes, cn)
			}
		}
		if len(cleanNodes) > 0 {
			b.WriteString("\n\nTarget nodes: ")
			b.WriteString(strings.Join(cleanNodes, ", "))
		}
	}

	if cleanAsst := sanitizeTitlePromptFragment(assistantText, autoTitleMaxAssistantRunes); cleanAsst != "" {
		b.WriteString("\n\nInitial assistant summary:\n")
		b.WriteString(cleanAsst)
	}

	return b.String()
}

func sanitizeTitlePromptFragment(raw string, maxRunes int) string {
	cleaned := StripANSI(raw)
	cleaned = netguard.RedactSecrets(cleaned)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	if maxRunes > 0 && utf8.RuneCountInString(cleaned) > maxRunes {
		cleaned = truncateRunes(cleaned, maxRunes)
	}
	return strings.TrimSpace(cleaned)
}

// BuildFallbackSessionTitle builds a deterministic, redacted, single-line
// session title from the first meaningful user request when repeated sidecar
// LLM auto-title attempts have all been exhausted.
func BuildFallbackSessionTitle(userText string, imageCount int) string {
	clean := sanitizeTitlePromptFragment(userText, autoTitleFallbackMaxRunes*2)
	if clean != "" {
		clean = SanitizeSessionTitle(clean)
		if clean != "" {
			if utf8.RuneCountInString(clean) > autoTitleFallbackMaxRunes {
				clean = truncateRunes(clean, autoTitleFallbackMaxRunes)
				clean = trimTrailingTitlePunctuation(strings.TrimSpace(clean))
			}
			if clean != "" && clean != store.DefaultSessionTitle && hasMeaningfulTitleRune(clean) {
				return clean
			}
		}
	}
	if imageCount > 0 {
		return fmt.Sprintf("截图排障 (%d 张图)", imageCount)
	}
	return ""
}

func resolveAutoTitleRequestParams(resolved resolvedLLM) (maxTokens int, thinkingLevel wire.ThinkingLevel, thinkingBudget int, omitThinkingConfig bool) {
	lowerModel := strings.ToLower(strings.TrimSpace(resolved.modelID))
	var (
		providerType store.ProviderType
		wireAPI      store.WireAPI
	)
	if resolved.provider != nil {
		providerType = resolved.provider.ProviderType
		wireAPI = resolved.provider.WireAPI
	}

	switch {
	case wireAPI == store.WireAPIGeminiGenerate && isGeminiV3PlusModelName(lowerModel):
		// Gemini 3+ ignores ThinkingLevelOff (falls back to default thinking); MINIMAL minimizes reasoning overhead.
		maxTokens = autoTitleMaxTokensReasoning
		thinkingLevel = wire.ThinkingLevelMinimal
	case wireAPI == store.WireAPIGeminiGenerate && strings.Contains(lowerModel, "gemini-2.5-pro"):
		// Gemini 2.5 Pro requires thinking enabled; cap thinkingBudget strictly below
		// maxOutputTokens (official minimum is 128) so thoughts never starve visible output.
		maxTokens = autoTitleMaxTokensReasoning
		thinkingLevel = wire.ThinkingLevelLow
		thinkingBudget = autoTitleGemini25ProThinkingBudget
	case (wireAPI == store.WireAPIOpenAIResponses || wireAPI == store.WireAPIOpenAIChat) &&
		(providerType == store.ProviderTypeCodex || isOpenAIReasoningModelName(lowerModel)):
		// OpenAI o1/o3/o4/gpt-5/gpt-6 and Codex models default to medium/high reasoning
		// when effort is omitted; explicitly use low effort + headroom to prevent timeouts.
		maxTokens = autoTitleMaxTokensReasoning
		thinkingLevel = wire.ThinkingLevelLow
	case isAlwaysReasoningModelName(lowerModel):
		maxTokens = autoTitleMaxTokensReasoning
		thinkingLevel = wire.ThinkingLevelOff
	default:
		maxTokens = autoTitleMaxTokensStandard
		thinkingLevel = wire.ThinkingLevelOff
	}

	if resolved.maxTokens > 0 && resolved.maxTokens < maxTokens {
		maxTokens = resolved.maxTokens
	}
	if thinkingBudget > 0 && maxTokens > 0 && maxTokens <= thinkingBudget {
		// L-08: Never clamp below a model's official minimum thinking budget (e.g.
		// 128 for Gemini 2.5 Pro). When maxTokens <= minimum budget, explicitly
		// suppress thinkingConfig (OmitThinkingConfig=true) and clear request-level
		// thinking fields so the Gemini driver never falls back to provider-level
		// cfg.ThinkingLevel / cfg.ThinkingBudget (e.g. 2048 or 128).
		thinkingBudget = 0
		thinkingLevel = ""
		omitThinkingConfig = true
	}
	return maxTokens, thinkingLevel, thinkingBudget, omitThinkingConfig
}

func isGeminiV3PlusModelName(lowerModel string) bool {
	return strings.Contains(lowerModel, "gemini-3") || strings.Contains(lowerModel, "gemini-4")
}

func isOpenAIReasoningModelName(lowerModel string) bool {
	if lowerModel == "" {
		return false
	}
	// Match bare model names or gateway-prefixed names like "openai/o3-mini".
	base := lowerModel
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	return strings.HasPrefix(base, "o1") ||
		strings.HasPrefix(base, "o3") ||
		strings.HasPrefix(base, "o4") ||
		strings.HasPrefix(base, "gpt-5") ||
		strings.HasPrefix(base, "gpt-6")
}

func isAlwaysReasoningModelName(lowerModel string) bool {
	return strings.Contains(lowerModel, "reasoner") ||
		strings.Contains(lowerModel, "deepseek-r1") ||
		strings.Contains(lowerModel, "-r1") ||
		strings.Contains(lowerModel, "deepseek-v3.2") ||
		strings.Contains(lowerModel, "deepseek-v4") ||
		strings.Contains(lowerModel, "qwq") ||
		strings.Contains(lowerModel, "qwen3") ||
		strings.Contains(lowerModel, "glm-z1") ||
		strings.Contains(lowerModel, "kimi-k2") ||
		strings.Contains(lowerModel, "thinking")
}

func isRetryableAutoTitleError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, wire.ErrAuth) ||
		errors.Is(err, wire.ErrInvalidRequest) ||
		errors.Is(err, wire.ErrContextLength) ||
		errors.Is(err, wire.ErrVisionNotSupported) ||
		errors.Is(err, wire.ErrPayloadTooLarge) {
		return false
	}
	if errors.Is(err, wire.ErrRateLimit) ||
		errors.Is(err, wire.ErrUpstream) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func hasThinkingBlock(blocks []wire.ContentBlock) bool {
	for _, blk := range blocks {
		if blk.Type == wire.BlockTypeThinking {
			return true
		}
	}
	return false
}

func nextRetryAutoTitleMaxTokens(currentMax, providerCap int) int {
	nextMax := autoTitleMaxTokensRetry
	if currentMax >= nextMax {
		nextMax = currentMax * 2
	}
	if providerCap > 0 && providerCap < nextMax {
		nextMax = providerCap
	}
	return nextMax
}

func shouldRetryEmptyAutoTitle(resp *wire.ChatResponse, currentMax, providerCap int) (int, bool) {
	if resp == nil {
		return currentMax, false
	}
	if resp.StopReason != wire.StopReasonLength && !hasThinkingBlock(resp.Blocks) {
		return currentMax, false
	}
	nextMax := nextRetryAutoTitleMaxTokens(currentMax, providerCap)
	if nextMax <= currentMax {
		return currentMax, false
	}
	return nextMax, true
}

// maybeTriggerAutoTitle asynchronously triggers a bounded sidecar LLM title
// generation for sessions that still hold the default placeholder title once
// an interaction reaches a stable boundary (assistant reply completed, entering
// approval wait, step limit reached, or summarize completed). Failed attempts
// remain eligible on subsequent turns up to autoTitleMaxAttempts.
func (o *Orchestrator) maybeTriggerAutoTitle(
	ctx context.Context,
	sessionID string,
	resolved resolvedLLM,
	assistantHint string,
	sink func(Event),
) {
	sessionID = strings.TrimSpace(sessionID)
	if o == nil || sessionID == "" || resolved.client == nil {
		return
	}

	// Fast in-memory check before any DB I/O.
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	if _, busy := o.titleInFlight[sessionID]; busy {
		o.mu.Unlock()
		return
	}
	if o.titleAttempts[sessionID] >= autoTitleMaxAttempts {
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()

	if ctx == nil || ctx.Err() != nil {
		ctx = o.baseCtx
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	sess, err := o.store.Sessions().GetByID(checkCtx, sessionID)
	if err != nil || sess == nil {
		return
	}
	if sess.TitleSource != store.SessionTitleSourceDefault {
		o.markTitleDone(sessionID)
		return
	}

	history, err := o.store.Messages().ListBySession(checkCtx, sessionID)
	if err != nil {
		return
	}

	var (
		firstUserText      string
		firstUserImages    int
		hasUserMessage     bool
		firstAssistantText string
	)
	for _, m := range history {
		if m == nil {
			continue
		}
		switch m.Role {
		case store.RoleUser:
			if !hasUserMessage {
				imgCount := countMessageImageBlocks(m)
				if formatAutoTitleUserText(m.Content, imgCount) != "" {
					firstUserText = m.Content
					firstUserImages = imgCount
					hasUserMessage = true
				}
			}
		case store.RoleAssistant:
			if firstAssistantText == "" && strings.TrimSpace(m.Content) != "" {
				firstAssistantText = m.Content
			}
		}
	}

	if !hasUserMessage {
		return
	}
	formattedUserText := formatAutoTitleUserText(firstUserText, firstUserImages)
	if formattedUserText == "" {
		return
	}
	if strings.TrimSpace(firstAssistantText) == "" {
		firstAssistantText = assistantHint
	}

	var nodeNames []string
	if scoped, nerr := o.loadScopedNodeSet(checkCtx, sessionID); nerr == nil && len(scoped) > 0 {
		nodeNames = make([]string, 0, len(scoped))
		for _, n := range scoped {
			if n == nil {
				continue
			}
			label := strings.TrimSpace(n.Name)
			if label == "" {
				label = strings.TrimSpace(n.ID)
			}
			if label != "" {
				nodeNames = append(nodeNames, label)
			}
		}
		slices.Sort(nodeNames)
	}

	promptInput := buildAutoTitleInput(formattedUserText, nodeNames, firstAssistantText)
	if promptInput == "" {
		return
	}

	// Atomically claim the single-flight slot and bounded attempt budget so
	// concurrent approval waits or duplicate events never start more than one
	// sidecar request at a time for the same session.
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	if _, busy := o.titleInFlight[sessionID]; busy {
		o.mu.Unlock()
		return
	}
	if o.titleAttempts[sessionID] >= autoTitleMaxAttempts {
		o.mu.Unlock()
		return
	}
	attempt := o.titleAttempts[sessionID] + 1
	o.titleAttempts[sessionID] = attempt
	o.titleInFlight[sessionID] = struct{}{}
	o.bgWG.Add(1)
	o.mu.Unlock()

	go func() {
		defer o.bgWG.Done()
		defer func() {
			o.mu.Lock()
			delete(o.titleInFlight, sessionID)
			o.mu.Unlock()
		}()
		o.runAutoTitleGeneration(sessionID, resolved, promptInput, firstUserText, firstUserImages, attempt, sink)
	}()
}

func (o *Orchestrator) markTitleDone(sessionID string) {
	o.mu.Lock()
	if !o.closed {
		o.titleAttempts[sessionID] = autoTitleMaxAttempts
	}
	o.mu.Unlock()
}

func (o *Orchestrator) runAutoTitleGeneration(
	sessionID string,
	resolved resolvedLLM,
	promptInput string,
	firstUserText string,
	firstUserImages int,
	attempt int,
	sink func(Event),
) {
	timeout := o.autoTitleTimeout
	if timeout <= 0 {
		timeout = DefaultAutoTitleTimeout
	}
	titleCtx, cancel := context.WithTimeout(o.baseCtx, timeout)
	defer cancel()

	var (
		providerType store.ProviderType
		wireAPI      store.WireAPI
	)
	if resolved.provider != nil {
		providerType = resolved.provider.ProviderType
		wireAPI = resolved.provider.WireAPI
	}

	maxTokens, thinkingLevel, thinkingBudget, omitThinkingConfig := resolveAutoTitleRequestParams(resolved)
	title := ""

	for inFlightTry := 0; inFlightTry < 2; inFlightTry++ {
		titleReq := wire.ChatRequest{
			// Leave SessionID & AffinityKey empty and PromptCaching=false so the sidecar
			// request never pollutes or contends with the main session's prefix cache or
			// sticky affinity routing.
			SessionID:          "",
			AffinityKey:        "",
			Model:              resolved.modelID,
			SystemPrompt:       autoTitleSystemPrompt,
			Messages:           []wire.UnifiedMessage{{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: promptInput}}}},
			Tools:              nil,
			ToolChoice:         "",
			MaxTokens:          maxTokens,
			ThinkingLevel:      thinkingLevel,
			ThinkingBudget:     thinkingBudget,
			OmitThinkingConfig: omitThinkingConfig,
			PromptCaching:      boolPtrAI(false),
		}

		resp, err := resolved.client.StreamChat(titleCtx, titleReq, func(wire.StreamEvent) {})
		if err != nil {
			if o.baseCtx.Err() != nil {
				if o.logger != nil {
					o.logger.Debug("auto session title generation canceled on shutdown",
						slog.String("session_id", sessionID),
					)
				}
				return
			}
			if inFlightTry == 0 && titleCtx.Err() == nil && isRetryableAutoTitleError(err) {
				if o.logger != nil {
					o.logger.Debug("auto session title generation hit retryable error; retrying once",
						slog.String("session_id", sessionID),
						slog.String("provider_type", string(providerType)),
						slog.String("wire_api", string(wireAPI)),
						slog.String("model", resolved.modelID),
						slog.Int("attempt", attempt),
						slog.Any("err", err),
					)
				}
				timer := time.NewTimer(autoTitleRetryBackoff)
				select {
				case <-timer.C:
					continue
				case <-titleCtx.Done():
					timer.Stop()
					if o.baseCtx.Err() != nil {
						return
					}
				}
			}
			if o.logger != nil {
				o.logger.Warn("auto session title generation failed; keeping default title for now",
					slog.String("session_id", sessionID),
					slog.String("provider_type", string(providerType)),
					slog.String("wire_api", string(wireAPI)),
					slog.String("model", resolved.modelID),
					slog.Int("attempt", attempt),
					slog.Int("max_attempts", autoTitleMaxAttempts),
					slog.Any("err", err),
				)
			}
			break
		}

		rawTitle := ""
		stopReason := wire.StopReason("")
		outputTokens := 0
		reasoningTokens := 0
		if resp != nil {
			rawTitle = extractVisibleText(resp.Blocks)
			stopReason = resp.StopReason
			if resp.Usage != nil {
				outputTokens = resp.Usage.OutputTokens
				reasoningTokens = resp.Usage.ReasoningTokens
			}
		}

		title = SanitizeSessionTitle(rawTitle)
		if title != "" {
			break
		}

		if inFlightTry == 0 && titleCtx.Err() == nil {
			if nextMax, retry := shouldRetryEmptyAutoTitle(resp, maxTokens, resolved.maxTokens); retry {
				if o.logger != nil {
					o.logger.Debug("auto session title returned empty visible text after thinking/length cap; retrying with higher max_tokens",
						slog.String("session_id", sessionID),
						slog.String("provider_type", string(providerType)),
						slog.String("wire_api", string(wireAPI)),
						slog.String("model", resolved.modelID),
						slog.String("stop_reason", string(stopReason)),
						slog.Int("prev_max_tokens", maxTokens),
						slog.Int("next_max_tokens", nextMax),
						slog.Int("output_tokens", outputTokens),
						slog.Int("reasoning_tokens", reasoningTokens),
					)
				}
				maxTokens = nextMax
				continue
			}
		}

		if o.logger != nil {
			o.logger.Warn("auto session title empty or invalid after sanitization; keeping default title for now",
				slog.String("session_id", sessionID),
				slog.String("provider_type", string(providerType)),
				slog.String("wire_api", string(wireAPI)),
				slog.String("model", resolved.modelID),
				slog.String("stop_reason", string(stopReason)),
				slog.Int("max_tokens", maxTokens),
				slog.Int("raw_len", len(rawTitle)),
				slog.Int("output_tokens", outputTokens),
				slog.Int("reasoning_tokens", reasoningTokens),
				slog.Int("attempt", attempt),
				slog.Int("max_attempts", autoTitleMaxAttempts),
			)
		}
		break
	}

	if title == "" {
		if attempt < autoTitleMaxAttempts {
			return
		}
		fallback := BuildFallbackSessionTitle(firstUserText, firstUserImages)
		if fallback == "" {
			return
		}
		title = fallback
		if o.logger != nil {
			o.logger.Info("auto session title fell back to deterministic summary after exhausted LLM attempts",
				slog.String("session_id", sessionID),
				slog.Int("attempt", attempt),
			)
		}
	}

	// Re-check shutdown before persisting; use a bounded context derived from baseCtx.
	if o.baseCtx.Err() != nil {
		return
	}
	persistCtx, persistCancel := context.WithTimeout(o.baseCtx, 5*time.Second)
	defer persistCancel()

	now := o.now()
	updated, err := o.store.Sessions().UpdateAutoTitle(persistCtx, sessionID, title, now)
	if err != nil {
		if o.logger != nil {
			o.logger.Warn("persist auto session title failed",
				slog.String("session_id", sessionID),
				slog.Any("err", err),
			)
		}
		return
	}
	o.markTitleDone(sessionID)
	if !updated {
		if o.logger != nil {
			o.logger.Debug("auto session title skipped: session already manually renamed, auto-named, or deleted",
				slog.String("session_id", sessionID),
			)
		}
		return
	}

	updatedAt := now
	o.emit(sink, Event{
		Type:        EventSessionTitleUpdated,
		SessionID:   sessionID,
		Timestamp:   now,
		Title:       title,
		TitleSource: store.SessionTitleSourceAuto,
		UpdatedAt:   &updatedAt,
	})
}
