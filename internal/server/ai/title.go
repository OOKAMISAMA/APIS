package ai

import (
	"context"
	"fmt"
	"log/slog"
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
	DefaultAutoTitleTimeout = 15 * time.Second

	autoTitleMaxTokensStandard  = 96
	autoTitleMaxTokensReasoning = 512
	autoTitleMaxRunes           = 40
	autoTitleMaxUserRunes       = 400
	autoTitleMaxAssistantRunes  = 280
	autoTitleMaxNodeNames       = 5
	autoTitleMaxNodeNameRunes   = 48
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

func resolveAutoTitleRequestParams(resolved resolvedLLM) (maxTokens int, thinkingLevel wire.ThinkingLevel) {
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
		// Gemini 2.5 Pro requires thinking enabled; use low effort + headroom.
		maxTokens = autoTitleMaxTokensReasoning
		thinkingLevel = wire.ThinkingLevelLow
	case (wireAPI == store.WireAPIOpenAIResponses || wireAPI == store.WireAPIOpenAIChat) &&
		providerType != store.ProviderTypeCodex &&
		isOpenAIReasoningModelName(lowerModel):
		// OpenAI o1/o3/o4/gpt-5 reasoning models default to medium reasoning when effort is omitted.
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
	return maxTokens, thinkingLevel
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
		strings.HasPrefix(base, "gpt-5")
}

func isAlwaysReasoningModelName(lowerModel string) bool {
	return strings.Contains(lowerModel, "reasoner") ||
		strings.Contains(lowerModel, "deepseek-r1") ||
		strings.Contains(lowerModel, "-r1") ||
		strings.Contains(lowerModel, "qwq") ||
		strings.Contains(lowerModel, "thinking")
}

// maybeTriggerAutoTitle asynchronously triggers a one-shot sidecar LLM title
// generation for sessions that still hold the default placeholder title after
// their first meaningful interaction reaches a stable boundary (first assistant
// reply completed, entering approval wait, or step limit reached).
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
	if _, attempted := o.titleAttempted[sessionID]; attempted {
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
		o.markTitleAttempted(sessionID)
		return
	}

	history, err := o.store.Messages().ListBySession(checkCtx, sessionID)
	if err != nil {
		return
	}

	var (
		userCount          int
		firstUserText      string
		firstUserImages    int
		firstAssistantText string
	)
	for _, m := range history {
		if m == nil {
			continue
		}
		switch m.Role {
		case store.RoleUser:
			userCount++
			if userCount == 1 {
				firstUserText = m.Content
				firstUserImages = countMessageImageBlocks(m)
			}
		case store.RoleAssistant:
			if firstAssistantText == "" && strings.TrimSpace(m.Content) != "" {
				firstAssistantText = m.Content
			}
		}
	}

	// Trigger strictly on the first user turn to avoid repeated token consumption.
	if userCount != 1 {
		if userCount > 1 {
			o.markTitleAttempted(sessionID)
		}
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

	// Atomically claim the single-flight slot so concurrent approval waits or
	// duplicate events never start more than one sidecar request per session.
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	if _, busy := o.titleInFlight[sessionID]; busy {
		o.mu.Unlock()
		return
	}
	if _, attempted := o.titleAttempted[sessionID]; attempted {
		o.mu.Unlock()
		return
	}
	o.titleInFlight[sessionID] = struct{}{}
	o.titleAttempted[sessionID] = struct{}{}
	o.bgWG.Add(1)
	o.mu.Unlock()

	go func() {
		defer o.bgWG.Done()
		defer func() {
			o.mu.Lock()
			delete(o.titleInFlight, sessionID)
			o.mu.Unlock()
		}()
		o.runAutoTitleGeneration(sessionID, resolved, promptInput, sink)
	}()
}

func (o *Orchestrator) markTitleAttempted(sessionID string) {
	o.mu.Lock()
	if !o.closed {
		o.titleAttempted[sessionID] = struct{}{}
	}
	o.mu.Unlock()
}

func (o *Orchestrator) runAutoTitleGeneration(
	sessionID string,
	resolved resolvedLLM,
	promptInput string,
	sink func(Event),
) {
	timeout := o.autoTitleTimeout
	if timeout <= 0 {
		timeout = DefaultAutoTitleTimeout
	}
	titleCtx, cancel := context.WithTimeout(o.baseCtx, timeout)
	defer cancel()

	maxTokens, thinkingLevel := resolveAutoTitleRequestParams(resolved)
	titleReq := wire.ChatRequest{
		// Leave SessionID & AffinityKey empty and PromptCaching=false so the sidecar
		// request never pollutes or contends with the main session's prefix cache or
		// sticky affinity routing.
		SessionID:      "",
		AffinityKey:    "",
		Model:          resolved.modelID,
		SystemPrompt:   autoTitleSystemPrompt,
		Messages:       []wire.UnifiedMessage{{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: promptInput}}}},
		Tools:          nil,
		ToolChoice:     "",
		MaxTokens:      maxTokens,
		ThinkingLevel:  thinkingLevel,
		ThinkingBudget: 0,
		PromptCaching:  boolPtrAI(false),
	}

	resp, err := resolved.client.StreamChat(titleCtx, titleReq, func(wire.StreamEvent) {})
	if err != nil {
		if o.logger != nil {
			if o.baseCtx.Err() != nil {
				o.logger.Debug("auto session title generation canceled on shutdown",
					slog.String("session_id", sessionID),
				)
			} else {
				o.logger.Warn("auto session title generation failed; keeping default title",
					slog.String("session_id", sessionID),
					slog.Any("err", err),
				)
			}
		}
		return
	}

	rawTitle := ""
	if resp != nil {
		rawTitle = extractVisibleText(resp.Blocks)
	}
	title := SanitizeSessionTitle(rawTitle)
	if title == "" {
		if o.logger != nil {
			o.logger.Warn("auto session title empty or invalid after sanitization; keeping default title",
				slog.String("session_id", sessionID),
			)
		}
		return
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
