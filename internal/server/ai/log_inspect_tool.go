package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// LogInspectActionStats, LogInspectActionSlice, and LogInspectActionSearch
	// are the supported actions for inspect_log_attachment.
	LogInspectActionStats  = "stats"
	LogInspectActionSlice  = "slice"
	LogInspectActionSearch = "search"

	// DefaultLogInspectTimeout bounds a single inspect_log_attachment execution.
	DefaultLogInspectTimeout = 3 * time.Second

	// LogInspectMaxOutputBytes caps the inner excerpt payload returned by a single
	// inspect_log_attachment call (24 KiB).
	LogInspectMaxOutputBytes = 24 * 1024

	// LogInspectMaxLineBytes caps any single displayed line (2048 bytes, UTF-8 safe).
	LogInspectMaxLineBytes = 2048

	// LogInspectMaxQueryBytes caps the search query byte length (256 bytes).
	LogInspectMaxQueryBytes = 256

	LogInspectDefaultSliceLimit   = 120
	LogInspectMaxSliceLimit       = 300
	LogInspectDefaultContextLines = 2
	LogInspectMaxContextLines     = 5
	LogInspectDefaultMaxMatches   = 25
	LogInspectMaxMatches          = 50

	// logInspectMaxScanLineBytes bounds in-memory buffering of a single raw line
	// during bufio.Reader streaming (excess bytes on pathological lines are drained).
	logInspectMaxScanLineBytes = 64 * 1024

	// logInspectFooterReserveBytes reserves headroom inside LogInspectMaxOutputBytes
	// so the truncation/cursor footer never pushes inner excerpt bytes above 24 KiB.
	logInspectFooterReserveBytes = 160

	logHydrationModeInlineFull    = "inline_full"
	logHydrationModeDigestTool    = "digest_tool"
	logHydrationModeInlineExcerpt = "inline_excerpt"
)

// InspectLogArgs holds strictly validated arguments for inspect_log_attachment.
type InspectLogArgs struct {
	AttachmentID    string `json:"attachment_id"`
	Action          string `json:"action"`
	StartLine       int    `json:"start_line,omitempty"`
	EndLine         int    `json:"end_line,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	Query           string `json:"query,omitempty"`
	FixedString     bool   `json:"fixed_string,omitempty"`
	CaseInsensitive bool   `json:"case_insensitive,omitempty"`
	ContextLines    int    `json:"context_lines,omitempty"`
	MaxMatches      int    `json:"max_matches,omitempty"`
	OffsetMatch     int    `json:"offset_match,omitempty"`
}

// inspectLogAttachmentSchemaBytes is a pre-encoded immutable JSON Schema for
// inspect_log_attachment so every Wire driver serializes identical bytes with
// zero map-iteration drift.
var inspectLogAttachmentSchemaBytes = json.RawMessage(`{"type":"object","properties":{"attachment_id":{"type":"string","description":"当前会话中日志附件的唯一 ID（形如 att_xxx）"},"action":{"type":"string","enum":["stats","slice","search"],"description":"stats=结构与错误指纹概览；slice=按行号区间读取；search=正则或字面量检索"},"start_line":{"type":"integer","minimum":1,"description":"1-based 起始行号（slice 必填；search 可选范围起点）"},"end_line":{"type":"integer","minimum":1,"description":"1-based 结束行号（slice/search 可选范围终点）"},"limit":{"type":"integer","minimum":1,"maximum":300,"description":"slice 返回的最大行数（默认 120，上限 300）"},"query":{"type":"string","maxLength":256,"description":"search 必填：Go RE2 正则表达式或字面量关键字（<=256 字节）"},"fixed_string":{"type":"boolean","description":"search 可选：为 true 时按纯字面量匹配，不解析正则（默认 false）"},"case_insensitive":{"type":"boolean","description":"search 可选：忽略大小写（默认 false）"},"context_lines":{"type":"integer","minimum":0,"maximum":5,"description":"search 可选：每处命中前后附带的上下文行数（默认 2，上限 5）"},"max_matches":{"type":"integer","minimum":1,"maximum":50,"description":"search 可选：单次返回最大命中条数（默认 25，上限 50）"},"offset_match":{"type":"integer","minimum":0,"description":"search 可选：跳过前 N 条命中用于分页翻页（默认 0）"}},"required":["attachment_id","action"],"additionalProperties":false}`)

// InspectLogAttachmentToolUnified returns the protocol-agnostic
// inspect_log_attachment tool definition consumed by all 5 Wire protocol drivers.
func InspectLogAttachmentToolUnified() wire.ToolDefinition {
	return wire.ToolDefinition{
		Name:        InspectLogAttachmentToolName,
		Description: "在服务端只读检索当前会话已上传的文本日志附件（支持 stats 摘要概览、search 正则/字面量检索、slice 按行号精读上下文），无需审批也不依赖在线 Agent。",
		Parameters:  inspectLogAttachmentSchemaBytes,
	}
}

// ParseInspectLogArgs strictly decodes and validates inspect_log_attachment JSON
// arguments as a single JSON object enforcing additionalProperties: false, exact
// field types, bounds, and action-specific requirements.
func ParseInspectLogArgs(raw string) (InspectLogArgs, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return InspectLogArgs{}, fmt.Errorf("empty inspect_log_attachment arguments: %w", ErrInvalidConfig)
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var rawObj map[string]json.RawMessage
	if err := dec.Decode(&rawObj); err != nil {
		return InspectLogArgs{}, fmt.Errorf("decode inspect_log_attachment arguments: %w", ErrInvalidConfig)
	}
	if rawObj == nil {
		return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment arguments must be a JSON object: %w", ErrInvalidConfig)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment arguments contain trailing data: %w", ErrInvalidConfig)
	}

	for k := range rawObj {
		switch k {
		case "attachment_id", "action", "start_line", "end_line", "limit",
			"query", "fixed_string", "case_insensitive",
			"context_lines", "max_matches", "offset_match":
		default:
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment unexpected argument %q (additionalProperties is false): %w", k, ErrInvalidConfig)
		}
	}

	var args InspectLogArgs

	rawAttID, ok := rawObj["attachment_id"]
	if !ok {
		return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment missing required field \"attachment_id\": %w", ErrInvalidConfig)
	}
	attID, err := parseStrictJSONString(rawAttID, "attachment_id")
	if err != nil {
		return InspectLogArgs{}, err
	}
	attID = strings.TrimSpace(attID)
	if attID == "" || strings.IndexByte(attID, 0x00) >= 0 {
		return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment invalid \"attachment_id\": %w", ErrInvalidConfig)
	}
	args.AttachmentID = attID

	rawAction, ok := rawObj["action"]
	if !ok {
		return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment missing required field \"action\": %w", ErrInvalidConfig)
	}
	action, err := parseStrictJSONString(rawAction, "action")
	if err != nil {
		return InspectLogArgs{}, err
	}
	switch action {
	case LogInspectActionStats, LogInspectActionSlice, LogInspectActionSearch:
		args.Action = action
	default:
		return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment unsupported action %q: %w", action, ErrInvalidConfig)
	}

	var (
		hasStartLine    bool
		hasEndLine      bool
		hasLimit        bool
		hasQuery        bool
		hasContextLines bool
		hasMaxMatches   bool
	)

	if v, exists := rawObj["start_line"]; exists {
		n, err := parseStrictJSONInt(v, "start_line")
		if err != nil {
			return InspectLogArgs{}, err
		}
		if n < 1 {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment field \"start_line\" must be >= 1: %w", ErrInvalidConfig)
		}
		args.StartLine = n
		hasStartLine = true
	}

	if v, exists := rawObj["end_line"]; exists {
		n, err := parseStrictJSONInt(v, "end_line")
		if err != nil {
			return InspectLogArgs{}, err
		}
		if n < 1 {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment field \"end_line\" must be >= 1: %w", ErrInvalidConfig)
		}
		args.EndLine = n
		hasEndLine = true
	}

	if hasStartLine && hasEndLine && args.EndLine < args.StartLine {
		return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment \"end_line\" (%d) must be >= \"start_line\" (%d): %w", args.EndLine, args.StartLine, ErrInvalidConfig)
	}

	if v, exists := rawObj["limit"]; exists {
		n, err := parseStrictJSONInt(v, "limit")
		if err != nil {
			return InspectLogArgs{}, err
		}
		if n < 1 || n > LogInspectMaxSliceLimit {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment field \"limit\" must be between 1 and %d: %w", LogInspectMaxSliceLimit, ErrInvalidConfig)
		}
		args.Limit = n
		hasLimit = true
	}

	if v, exists := rawObj["query"]; exists {
		q, err := parseStrictJSONString(v, "query")
		if err != nil {
			return InspectLogArgs{}, err
		}
		if len(q) > LogInspectMaxQueryBytes {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment field \"query\" exceeds %d bytes: %w", LogInspectMaxQueryBytes, ErrInvalidConfig)
		}
		args.Query = q
		hasQuery = true
	}

	if v, exists := rawObj["fixed_string"]; exists {
		b, err := parseStrictJSONBool(v, "fixed_string")
		if err != nil {
			return InspectLogArgs{}, err
		}
		args.FixedString = b
	}

	if v, exists := rawObj["case_insensitive"]; exists {
		b, err := parseStrictJSONBool(v, "case_insensitive")
		if err != nil {
			return InspectLogArgs{}, err
		}
		args.CaseInsensitive = b
	}

	if v, exists := rawObj["context_lines"]; exists {
		n, err := parseStrictJSONInt(v, "context_lines")
		if err != nil {
			return InspectLogArgs{}, err
		}
		if n < 0 || n > LogInspectMaxContextLines {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment field \"context_lines\" must be between 0 and %d: %w", LogInspectMaxContextLines, ErrInvalidConfig)
		}
		args.ContextLines = n
		hasContextLines = true
	}

	if v, exists := rawObj["max_matches"]; exists {
		n, err := parseStrictJSONInt(v, "max_matches")
		if err != nil {
			return InspectLogArgs{}, err
		}
		if n < 1 || n > LogInspectMaxMatches {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment field \"max_matches\" must be between 1 and %d: %w", LogInspectMaxMatches, ErrInvalidConfig)
		}
		args.MaxMatches = n
		hasMaxMatches = true
	}

	if v, exists := rawObj["offset_match"]; exists {
		n, err := parseStrictJSONInt(v, "offset_match")
		if err != nil {
			return InspectLogArgs{}, err
		}
		if n < 0 {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment field \"offset_match\" must be >= 0: %w", ErrInvalidConfig)
		}
		args.OffsetMatch = n
	}

	switch args.Action {
	case LogInspectActionSlice:
		if !hasStartLine {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment action \"slice\" requires \"start_line\": %w", ErrInvalidConfig)
		}
		if !hasLimit {
			args.Limit = LogInspectDefaultSliceLimit
		}
	case LogInspectActionSearch:
		if !hasQuery || args.Query == "" {
			return InspectLogArgs{}, fmt.Errorf("inspect_log_attachment action \"search\" requires non-empty \"query\": %w", ErrInvalidConfig)
		}
		if !hasContextLines {
			args.ContextLines = LogInspectDefaultContextLines
		}
		if !hasMaxMatches {
			args.MaxMatches = LogInspectDefaultMaxMatches
		}
	}

	return args, nil
}

func parseStrictJSONString(raw json.RawMessage, field string) (string, error) {
	tok := bytes.TrimSpace(raw)
	if len(tok) == 0 || tok[0] != '"' {
		return "", fmt.Errorf("inspect_log_attachment field %q must be a string: %w", field, ErrInvalidConfig)
	}
	var s string
	if err := json.Unmarshal(tok, &s); err != nil {
		return "", fmt.Errorf("inspect_log_attachment invalid string for %q: %w", field, ErrInvalidConfig)
	}
	return s, nil
}

func parseStrictJSONBool(raw json.RawMessage, field string) (bool, error) {
	tok := bytes.TrimSpace(raw)
	if bytes.Equal(tok, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(tok, []byte("false")) {
		return false, nil
	}
	return false, fmt.Errorf("inspect_log_attachment field %q must be a boolean: %w", field, ErrInvalidConfig)
}

func parseStrictJSONInt(raw json.RawMessage, field string) (int, error) {
	tok := bytes.TrimSpace(raw)
	if len(tok) == 0 {
		return 0, fmt.Errorf("inspect_log_attachment field %q must be an integer: %w", field, ErrInvalidConfig)
	}
	// Reject strings, booleans, null, arrays, objects, and fractional/exponential numbers.
	if tok[0] != '-' && (tok[0] < '0' || tok[0] > '9') {
		return 0, fmt.Errorf("inspect_log_attachment field %q must be an integer: %w", field, ErrInvalidConfig)
	}
	for i := 1; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return 0, fmt.Errorf("inspect_log_attachment field %q must be an integer: %w", field, ErrInvalidConfig)
		}
	}
	n, err := strconv.Atoi(string(tok))
	if err != nil {
		return 0, fmt.Errorf("inspect_log_attachment field %q integer out of range: %w", field, ErrInvalidConfig)
	}
	return n, nil
}

type logInspectErrorPayload struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Note   string `json:"note"`
}

func marshalLogInspectError(code, note string) string {
	raw, err := json.Marshal(logInspectErrorPayload{
		Status: "error",
		Error:  code,
		Note:   note,
	})
	if err != nil {
		return `{"status":"error","error":"MARSHAL_FAILED","note":"内部序列化失败"}`
	}
	return string(raw)
}

// escapeUntrustedLogContent neutralizes any case- or whitespace-variant
// <untrusted_log_excerpt> / </untrusted_log_excerpt> and
// <untrusted_log_attachment> / </untrusted_log_attachment> tags on UTF-8 byte offsets.
func escapeUntrustedLogContent(s string) string {
	if !strings.ContainsRune(s, '<') {
		return s
	}
	out := SanitizeTagBreakout(s, "untrusted_log_excerpt")
	out = SanitizeTagBreakout(out, "untrusted_log_attachment")
	return out
}

// truncateLogDisplayLine ensures a single displayed log line is strictly <= maxBytes
// on a valid UTF-8 rune boundary, appending a truncation indicator when bytes were omitted.
func truncateLogDisplayLine(line string, extraBytes int, maxBytes int) string {
	totalBytes := len(line) + extraBytes
	if maxBytes <= 0 || totalBytes <= maxBytes {
		return line
	}
	// Start with an initial estimate of omitted bytes, then refine once so the
	// reported omitted byte count matches the exact cut point and final len <= maxBytes.
	cut := maxBytes
	if cut > len(line) {
		cut = len(line)
	}
	for iter := 0; iter < 3; iter++ {
		omitted := totalBytes - cut
		if omitted < 1 {
			omitted = 1
		}
		suffix := fmt.Sprintf("[...line truncated, %d bytes omitted]", omitted)
		if len(suffix) >= maxBytes {
			return truncateUTF8BytesLog(line, maxBytes)
		}
		allowed := maxBytes - len(suffix)
		if allowed > len(line) {
			allowed = len(line)
		}
		nextCut := utf8SafeCut(line, allowed)
		if nextCut == cut {
			return line[:cut] + suffix
		}
		cut = nextCut
	}
	omitted := totalBytes - cut
	if omitted < 1 {
		omitted = 1
	}
	suffix := fmt.Sprintf("[...line truncated, %d bytes omitted]", omitted)
	if len(suffix) >= maxBytes {
		return truncateUTF8BytesLog(line, maxBytes)
	}
	cut = utf8SafeCut(line, min(cut, maxBytes-len(suffix)))
	omitted = totalBytes - cut
	suffix = fmt.Sprintf("[...line truncated, %d bytes omitted]", omitted)
	if cut+len(suffix) > maxBytes {
		cut = utf8SafeCut(line, max(0, maxBytes-len(suffix)))
		omitted = totalBytes - cut
		suffix = fmt.Sprintf("[...line truncated, %d bytes omitted]", omitted)
	}
	return line[:cut] + suffix
}

func utf8SafeCut(s string, maxBytes int) int {
	if maxBytes <= 0 {
		return 0
	}
	if maxBytes >= len(s) {
		return len(s)
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}

func truncateUTF8BytesLog(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	return s[:utf8SafeCut(s, maxBytes)]
}

// readStreamLine reads one LF-delimited line from br without allocating unbounded memory.
// At most maxCapture bytes are retained in line; any excess bytes before '\n'/EOF are
// drained and counted in extraBytes. Trailing '\n' and '\r' are stripped.
func readStreamLine(br *bufio.Reader, maxCapture int) (line string, extraBytes int, hasLine bool, err error) {
	var buf []byte
	for {
		frag, readErr := br.ReadSlice('\n')
		if len(frag) > 0 {
			hasLine = true
			if len(buf) < maxCapture {
				remain := maxCapture - len(buf)
				if len(frag) <= remain {
					buf = append(buf, frag...)
				} else {
					buf = append(buf, frag[:remain]...)
					extraBytes += len(frag) - remain
				}
			} else {
				extraBytes += len(frag)
			}
		}
		if readErr == nil {
			break
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		return "", 0, hasLine, readErr
	}

	if !hasLine {
		return "", 0, false, io.EOF
	}

	// Strip trailing LF/CR only when no extra bytes were drained after buf
	// (if extra bytes were drained, '\n' was in the drained tail).
	if extraBytes == 0 {
		if n := len(buf); n > 0 && buf[n-1] == '\n' {
			buf = buf[:n-1]
		}
		if n := len(buf); n > 0 && buf[n-1] == '\r' {
			buf = buf[:n-1]
		}
	} else if extraBytes > 0 {
		// At least one trailing '\n' may have been drained; keep count conservative.
		extraBytes--
		if extraBytes < 0 {
			extraBytes = 0
		}
	}

	return string(buf), extraBytes, true, nil
}

type logInspectTool struct {
	orch    *Orchestrator
	timeout time.Duration
}

var _ Tool = (*logInspectTool)(nil)

func newLogInspectTool(orch *Orchestrator) Tool {
	return &logInspectTool{
		orch:    orch,
		timeout: DefaultLogInspectTimeout,
	}
}

func (t *logInspectTool) Name() string {
	return InspectLogAttachmentToolName
}

func (t *logInspectTool) Definition() wire.ToolDefinition {
	return InspectLogAttachmentToolUnified()
}

func (t *logInspectTool) effectiveTimeout() time.Duration {
	if t != nil && t.timeout > 0 {
		return t.timeout
	}
	return DefaultLogInspectTimeout
}

func (t *logInspectTool) emitInspectEvent(call ToolCallContext, status string, meta *logInspectToolMeta, errCode string) {
	if t == nil || t.orch == nil {
		return
	}
	ev := Event{
		Type:       EventToolResult,
		SessionID:  call.SessionID,
		MessageID:  call.AssistantMsgID,
		ToolCallID: call.ToolCallID,
		ToolName:   InspectLogAttachmentToolName,
		Status:     status,
		Error:      errCode,
	}
	if meta != nil {
		ev.LogInspect = meta.toEventMeta()
		ev.Truncated = meta.Truncated
		ev.DurationMS = meta.DurationMS
	}
	t.orch.emit(call.EventSink, ev)
}

func (t *logInspectTool) notFoundOutcome(call ToolCallContext, action string, start time.Time) ToolExecutionOutcome {
	dur := clampNonNegativeMS(time.Since(start).Milliseconds())
	meta := &logInspectToolMeta{
		Action:     action,
		DurationMS: dur,
		Error:      "LOG_ATTACHMENT_NOT_FOUND",
	}
	t.emitInspectEvent(call, "error", meta, "LOG_ATTACHMENT_NOT_FOUND")
	return ToolExecutionOutcome{
		Text:           marshalLogInspectError("LOG_ATTACHMENT_NOT_FOUND", "指定的日志附件不存在或当前会话无权访问。"),
		IsError:        true,
		logInspectMeta: meta,
	}
}

func (t *logInspectTool) Execute(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
	started := time.Now()
	if ctx.Err() != nil {
		return ToolExecutionOutcome{
			Text:    marshalLogInspectError("CANCELED", "日志检索已取消。"),
			IsError: true,
		}, ctx.Err()
	}

	if t.orch == nil || t.orch.store == nil || t.orch.store.Sessions() == nil ||
		t.orch.store.Attachments() == nil || t.orch.attachments == nil {
		return t.notFoundOutcome(call, "", started), nil
	}

	// Defense-in-depth auth step 1: non-empty SessionID and session LogInspectToolEnabled gate.
	sessionID := strings.TrimSpace(call.SessionID)
	if sessionID == "" {
		return t.notFoundOutcome(call, "", started), nil
	}
	sess, err := t.orch.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return t.notFoundOutcome(call, "", started), nil
		}
		if t.orch.logger != nil {
			t.orch.logger.Warn("inspect_log_attachment session lookup failed",
				slog.String("session_id", sessionID),
				slog.Any("err", err),
			)
		}
		meta := &logInspectToolMeta{
			DurationMS: clampNonNegativeMS(time.Since(started).Milliseconds()),
			Error:      "LOG_INSPECT_FAILED",
		}
		t.emitInspectEvent(call, "error", meta, "LOG_INSPECT_FAILED")
		return ToolExecutionOutcome{
			Text:           marshalLogInspectError("LOG_INSPECT_FAILED", "校验会话日志检索权限失败，请稍后重试。"),
			IsError:        true,
			logInspectMeta: meta,
		}, nil
	}
	if sess == nil || !ParsePromptSnapshotMeta(sess.PromptSnapshotMetaJSON).LogInspectToolEnabled {
		return t.notFoundOutcome(call, "", started), nil
	}

	// Strict argument validation (single JSON object, additionalProperties: false).
	args, err := ParseInspectLogArgs(call.RawArguments)
	if err != nil {
		meta := &logInspectToolMeta{
			DurationMS: clampNonNegativeMS(time.Since(started).Milliseconds()),
			Error:      "INVALID_ARGUMENTS",
		}
		t.emitInspectEvent(call, "error", meta, "INVALID_ARGUMENTS")
		return ToolExecutionOutcome{
			Text:           marshalLogInspectError("INVALID_ARGUMENTS", "inspect_log_attachment 参数校验失败: "+err.Error()),
			IsError:        true,
			logInspectMeta: meta,
		}, nil
	}

	// Defense-in-depth auth step 2: valid attachment ID, same session, Kind==text_log, bound (MessageID != nil).
	if err := attachments.ValidateIDSegment(args.AttachmentID); err != nil {
		return t.notFoundOutcome(call, args.Action, started), nil
	}
	records, err := t.orch.store.Attachments().ListByIDs(ctx, sessionID, []string{args.AttachmentID})
	if err != nil {
		if t.orch.logger != nil {
			t.orch.logger.Warn("inspect_log_attachment attachment lookup failed",
				slog.String("session_id", sessionID),
				slog.String("attachment_id", args.AttachmentID),
				slog.Any("err", err),
			)
		}
		meta := &logInspectToolMeta{
			AttachmentID: args.AttachmentID,
			Action:       args.Action,
			DurationMS:   clampNonNegativeMS(time.Since(started).Milliseconds()),
			Error:        "LOG_INSPECT_FAILED",
		}
		t.emitInspectEvent(call, "error", meta, "LOG_INSPECT_FAILED")
		return ToolExecutionOutcome{
			Text:           marshalLogInspectError("LOG_INSPECT_FAILED", "读取日志附件元数据失败，请稍后重试。"),
			IsError:        true,
			logInspectMeta: meta,
		}, nil
	}
	var att *store.SessionAttachment
	for _, rec := range records {
		if rec != nil && rec.ID == args.AttachmentID {
			att = rec
			break
		}
	}
	if att == nil ||
		att.SessionID != sessionID ||
		att.Kind != store.AttachmentKindTextLog ||
		att.MessageID == nil ||
		strings.TrimSpace(*att.MessageID) == "" {
		return t.notFoundOutcome(call, args.Action, started), nil
	}

	scanCtx, cancel := context.WithTimeout(ctx, t.effectiveTimeout())
	defer cancel()

	switch args.Action {
	case LogInspectActionStats:
		return t.executeStats(call, att, started), nil
	case LogInspectActionSlice:
		return t.executeSlice(scanCtx, call, att, args, started), nil
	case LogInspectActionSearch:
		return t.executeSearch(scanCtx, call, att, args, started), nil
	default:
		meta := &logInspectToolMeta{
			AttachmentID: att.ID,
			Filename:     att.OriginalFilename,
			Action:       args.Action,
			DurationMS:   clampNonNegativeMS(time.Since(started).Milliseconds()),
			Error:        "INVALID_ARGUMENTS",
		}
		t.emitInspectEvent(call, "error", meta, "INVALID_ARGUMENTS")
		return ToolExecutionOutcome{
			Text:           marshalLogInspectError("INVALID_ARGUMENTS", "不支持的 action 类型。"),
			IsError:        true,
			logInspectMeta: meta,
		}, nil
	}
}

func (t *logInspectTool) executeStats(call ToolCallContext, att *store.SessionAttachment, started time.Time) ToolExecutionOutcome {
	body := formatLogSummaryBody(att, true)
	wrapped := wrapUntrustedLogExcerpt(att.ID, att.OriginalFilename, LogInspectActionStats, nil, body)
	dur := clampNonNegativeMS(time.Since(started).Milliseconds())
	meta := &logInspectToolMeta{
		AttachmentID: att.ID,
		Filename:     att.OriginalFilename,
		Action:       LogInspectActionStats,
		TotalLines:   att.LineCount,
		DurationMS:   dur,
	}
	t.emitInspectEvent(call, "completed", meta, "")
	return ToolExecutionOutcome{
		Text:           wrapped,
		IsError:        false,
		logInspectMeta: meta,
	}
}

func (t *logInspectTool) openLogReader(scanCtx context.Context, att *store.SessionAttachment) (io.ReadSeekCloser, func(), error) {
	rc, err := t.orch.attachments.Open(scanCtx, att.StorageKey)
	if err != nil {
		return nil, nil, err
	}
	stopClose := context.AfterFunc(scanCtx, func() {
		_ = rc.Close()
	})
	cleanup := func() {
		stopClose()
		_ = rc.Close()
	}
	return rc, cleanup, nil
}

func (t *logInspectTool) handleScanError(call ToolCallContext, att *store.SessionAttachment, args InspectLogArgs, started time.Time, err error) ToolExecutionOutcome {
	dur := clampNonNegativeMS(time.Since(started).Milliseconds())
	code := "LOG_INSPECT_FAILED"
	note := "读取日志文件失败，请稍后重试。"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = "LOG_INSPECT_TIMEOUT"
		note = "日志检索超时（超过 3 秒上限），请缩小行号范围或使用更具体的关键字重试。"
	case errors.Is(err, context.Canceled):
		code = "CANCELED"
		note = "日志检索已取消。"
	case errors.Is(err, attachments.ErrNotFound) || errors.Is(err, os.ErrNotExist):
		code = "LOG_ATTACHMENT_FILE_MISSING"
		note = "日志文件在存储目录中已丢失，无法读取正文。"
	}
	meta := &logInspectToolMeta{
		AttachmentID:    att.ID,
		Filename:        att.OriginalFilename,
		Action:          args.Action,
		Query:           args.Query,
		FixedString:     args.FixedString,
		CaseInsensitive: args.CaseInsensitive,
		StartLine:       args.StartLine,
		EndLine:         args.EndLine,
		TotalLines:      att.LineCount,
		DurationMS:      dur,
		Error:           code,
	}
	t.emitInspectEvent(call, "error", meta, code)
	return ToolExecutionOutcome{
		Text:           marshalLogInspectError(code, note),
		IsError:        true,
		logInspectMeta: meta,
	}
}

func (t *logInspectTool) executeSlice(
	scanCtx context.Context,
	call ToolCallContext,
	att *store.SessionAttachment,
	args InspectLogArgs,
	started time.Time,
) ToolExecutionOutcome {
	rc, cleanup, err := t.openLogReader(scanCtx, att)
	if err != nil {
		return t.handleScanError(call, att, args, started, err)
	}
	defer cleanup()

	maxEndLine := args.StartLine + args.Limit - 1
	if args.EndLine > 0 && args.EndLine < maxEndLine {
		maxEndLine = args.EndLine
	}

	br := bufio.NewReaderSize(rc, 64*1024)
	var (
		outBuf        strings.Builder
		lineNum       int
		returnedLines int
		actualStart   int
		actualEnd     int
		truncated     bool
		nextStartLine int
		hasMoreAfter  bool
	)

	for {
		if lineNum&127 == 0 && scanCtx.Err() != nil {
			return t.handleScanError(call, att, args, started, scanCtx.Err())
		}
		rawLine, extraBytes, hasLine, readErr := readStreamLine(br, logInspectMaxScanLineBytes)
		if !hasLine {
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				if scanCtx.Err() != nil {
					return t.handleScanError(call, att, args, started, scanCtx.Err())
				}
				return t.handleScanError(call, att, args, started, readErr)
			}
			break
		}
		lineNum++

		if lineNum < args.StartLine {
			continue
		}
		if lineNum > maxEndLine {
			hasMoreAfter = true
			break
		}

		dispLine := truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes)
		safeLine := escapeUntrustedLogContent(dispLine)
		formatted := fmt.Sprintf("%d| %s\n", lineNum, safeLine)

		if outBuf.Len()+len(formatted)+logInspectFooterReserveBytes > LogInspectMaxOutputBytes {
			truncated = true
			nextStartLine = lineNum
			break
		}
		if actualStart == 0 {
			actualStart = lineNum
		}
		actualEnd = lineNum
		returnedLines++
		outBuf.WriteString(formatted)
	}

	if scanCtx.Err() != nil {
		return t.handleScanError(call, att, args, started, scanCtx.Err())
	}

	totalLines := att.LineCount
	if lineNum > totalLines {
		totalLines = lineNum
	}
	if !truncated && hasMoreAfter && actualEnd > 0 {
		nextStartLine = actualEnd + 1
	}

	body := strings.TrimSuffix(outBuf.String(), "\n")
	if returnedLines == 0 {
		body = fmt.Sprintf("[请求起始行 %d 超出当前日志总行数 %d，无内容返回]", args.StartLine, totalLines)
	} else if truncated {
		body += fmt.Sprintf("\n[输出达到 24KiB 上限已截断；如需继续阅读请调用 slice(start_line=%d)]", nextStartLine)
	}

	attrs := [][2]string{
		{"start_line", strconv.Itoa(args.StartLine)},
		{"end_line", strconv.Itoa(actualEnd)},
		{"total_lines", strconv.Itoa(totalLines)},
		{"returned_lines", strconv.Itoa(returnedLines)},
		{"truncated", strconv.FormatBool(truncated)},
	}
	if nextStartLine > 0 {
		attrs = append(attrs, [2]string{"next_start_line", strconv.Itoa(nextStartLine)})
	}
	wrapped := wrapUntrustedLogExcerpt(att.ID, att.OriginalFilename, LogInspectActionSlice, attrs, body)

	dur := clampNonNegativeMS(time.Since(started).Milliseconds())
	metaStart := actualStart
	if metaStart == 0 {
		metaStart = args.StartLine
	}
	meta := &logInspectToolMeta{
		AttachmentID:  att.ID,
		Filename:      att.OriginalFilename,
		Action:        LogInspectActionSlice,
		StartLine:     metaStart,
		EndLine:       actualEnd,
		TotalLines:    totalLines,
		ReturnedLines: returnedLines,
		Truncated:     truncated,
		DurationMS:    dur,
	}
	t.emitInspectEvent(call, "completed", meta, "")
	return ToolExecutionOutcome{
		Text:           wrapped,
		IsError:        false,
		logInspectMeta: meta,
	}
}

type numberedDisplayLine struct {
	num     int
	display string
}

func (t *logInspectTool) executeSearch(
	scanCtx context.Context,
	call ToolCallContext,
	att *store.SessionAttachment,
	args InspectLogArgs,
	started time.Time,
) ToolExecutionOutcome {
	pattern := args.Query
	if args.FixedString {
		pattern = regexp.QuoteMeta(pattern)
	}
	if args.CaseInsensitive {
		pattern = "(?i)" + pattern
	}
	re, compileErr := regexp.Compile(pattern)
	if compileErr != nil {
		dur := clampNonNegativeMS(time.Since(started).Milliseconds())
		meta := &logInspectToolMeta{
			AttachmentID:    att.ID,
			Filename:        att.OriginalFilename,
			Action:          LogInspectActionSearch,
			Query:           args.Query,
			FixedString:     args.FixedString,
			CaseInsensitive: args.CaseInsensitive,
			TotalLines:      att.LineCount,
			DurationMS:      dur,
			Error:           "INVALID_REGEX",
		}
		t.emitInspectEvent(call, "error", meta, "INVALID_REGEX")
		return ToolExecutionOutcome{
			Text:           marshalLogInspectError("INVALID_REGEX", "正则表达式语法无效（Go RE2）: "+compileErr.Error()+"；如只需字面量匹配请设置 fixed_string=true。"),
			IsError:        true,
			logInspectMeta: meta,
		}
	}

	rc, cleanup, err := t.openLogReader(scanCtx, att)
	if err != nil {
		return t.handleScanError(call, att, args, started, err)
	}
	defer cleanup()

	br := bufio.NewReaderSize(rc, 64*1024)
	ring := make([]numberedDisplayLine, 0, args.ContextLines)

	var (
		outBuf           strings.Builder
		lineNum          int
		totalMatchesSeen int
		matchesIncluded  int
		returnedLines    int
		firstMatchLine   int
		lastMatchLine    int
		lastEmittedLine  int
		afterRemaining   int
		truncated        bool
		nextOffsetMatch  int
		hitBudget        bool
		hitMaxMatches    bool
	)

	pushRing := func(num int, disp string) {
		if args.ContextLines <= 0 {
			return
		}
		if len(ring) < args.ContextLines {
			ring = append(ring, numberedDisplayLine{num: num, display: disp})
			return
		}
		copy(ring, ring[1:])
		ring[len(ring)-1] = numberedDisplayLine{num: num, display: disp}
	}

	for {
		if lineNum&127 == 0 && scanCtx.Err() != nil {
			return t.handleScanError(call, att, args, started, scanCtx.Err())
		}
		rawLine, extraBytes, hasLine, readErr := readStreamLine(br, logInspectMaxScanLineBytes)
		if !hasLine {
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				if scanCtx.Err() != nil {
					return t.handleScanError(call, att, args, started, scanCtx.Err())
				}
				return t.handleScanError(call, att, args, started, readErr)
			}
			break
		}
		lineNum++

		if args.StartLine > 0 && lineNum < args.StartLine {
			continue
		}
		if args.EndLine > 0 && lineNum > args.EndLine {
			break
		}

		matched := re.MatchString(rawLine)
		if matched {
			totalMatchesSeen++
			if totalMatchesSeen <= args.OffsetMatch {
				if args.ContextLines > 0 {
					pushRing(lineNum, escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes)))
				}
				continue
			}

			if matchesIncluded >= args.MaxMatches {
				hitMaxMatches = true
				truncated = true
				nextOffsetMatch = args.OffsetMatch + matchesIncluded
				if afterRemaining == 0 {
					break
				}
				// Still allow trailing context for the last included match to finish cleanly.
				safeLine := escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes))
				formatted := fmt.Sprintf("%d- %s\n", lineNum, safeLine)
				if outBuf.Len()+len(formatted)+logInspectFooterReserveBytes <= LogInspectMaxOutputBytes {
					outBuf.WriteString(formatted)
					lastEmittedLine = lineNum
					returnedLines++
					afterRemaining--
				} else {
					afterRemaining = 0
				}
				if afterRemaining == 0 {
					break
				}
				continue
			}

			safeLine := escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes))

			var groupBuf strings.Builder
			firstGroupLine := lineNum
			var pendingContext []numberedDisplayLine
			for _, c := range ring {
				if c.num > lastEmittedLine {
					if len(pendingContext) == 0 {
						firstGroupLine = c.num
					}
					pendingContext = append(pendingContext, c)
				}
			}
			if lastEmittedLine > 0 && firstGroupLine > lastEmittedLine+1 {
				groupBuf.WriteString("--\n")
			}
			for _, c := range pendingContext {
				fmt.Fprintf(&groupBuf, "%d- %s\n", c.num, c.display)
			}
			fmt.Fprintf(&groupBuf, "%d: %s\n", lineNum, safeLine)

			if outBuf.Len()+groupBuf.Len()+logInspectFooterReserveBytes > LogInspectMaxOutputBytes {
				hitBudget = true
				truncated = true
				nextOffsetMatch = args.OffsetMatch + matchesIncluded
				break
			}

			outBuf.WriteString(groupBuf.String())
			lastEmittedLine = lineNum
			matchesIncluded++
			returnedLines += len(pendingContext) + 1
			if firstMatchLine == 0 {
				firstMatchLine = lineNum
			}
			lastMatchLine = lineNum
			afterRemaining = args.ContextLines
			pushRing(lineNum, safeLine)
			continue
		}

		// Non-matching line.
		var safeLine string
		prepared := false
		if afterRemaining > 0 {
			safeLine = escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes))
			prepared = true
			formatted := fmt.Sprintf("%d- %s\n", lineNum, safeLine)
			if outBuf.Len()+len(formatted)+logInspectFooterReserveBytes <= LogInspectMaxOutputBytes {
				outBuf.WriteString(formatted)
				lastEmittedLine = lineNum
				returnedLines++
				afterRemaining--
			} else {
				hitBudget = true
				truncated = true
				nextOffsetMatch = args.OffsetMatch + matchesIncluded
				afterRemaining = 0
				break
			}
			if hitMaxMatches && afterRemaining == 0 {
				break
			}
		}
		if args.ContextLines > 0 {
			if !prepared {
				safeLine = escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes))
			}
			pushRing(lineNum, safeLine)
		}
	}

	if scanCtx.Err() != nil {
		return t.handleScanError(call, att, args, started, scanCtx.Err())
	}

	totalLines := att.LineCount
	if lineNum > totalLines {
		totalLines = lineNum
	}

	body := strings.TrimSuffix(outBuf.String(), "\n")
	if matchesIncluded == 0 {
		if totalMatchesSeen > 0 && args.OffsetMatch > 0 {
			body = fmt.Sprintf("[未返回新命中：总计 %d 处匹配已由 offset_match=%d 跳过]", totalMatchesSeen, args.OffsetMatch)
		} else {
			body = "[未找到匹配项]"
		}
	} else if truncated {
		reason := "达到 max_matches 上限"
		if hitBudget {
			reason = "达到 24KiB 输出上限"
		}
		body += fmt.Sprintf("\n[结果已截断（%s）；如需翻页请调用 search(..., offset_match=%d)]", reason, nextOffsetMatch)
	}

	attrs := [][2]string{
		{"matches_returned", strconv.Itoa(matchesIncluded)},
		{"offset_match", strconv.Itoa(args.OffsetMatch)},
		{"total_lines", strconv.Itoa(totalLines)},
		{"truncated", strconv.FormatBool(truncated)},
	}
	if truncated {
		attrs = append(attrs, [2]string{"next_offset_match", strconv.Itoa(nextOffsetMatch)})
	}
	wrapped := wrapUntrustedLogExcerpt(att.ID, att.OriginalFilename, LogInspectActionSearch, attrs, body)

	dur := clampNonNegativeMS(time.Since(started).Milliseconds())
	metaStart := firstMatchLine
	metaEnd := lastMatchLine
	if metaStart == 0 {
		metaStart = args.StartLine
		metaEnd = args.EndLine
	}
	meta := &logInspectToolMeta{
		AttachmentID:    att.ID,
		Filename:        att.OriginalFilename,
		Action:          LogInspectActionSearch,
		Query:           args.Query,
		FixedString:     args.FixedString,
		CaseInsensitive: args.CaseInsensitive,
		StartLine:       metaStart,
		EndLine:         metaEnd,
		TotalLines:      totalLines,
		MatchCount:      matchesIncluded,
		ReturnedLines:   returnedLines,
		Truncated:       truncated,
		DurationMS:      dur,
	}
	t.emitInspectEvent(call, "completed", meta, "")
	return ToolExecutionOutcome{
		Text:           wrapped,
		IsError:        false,
		logInspectMeta: meta,
	}
}

func wrapUntrustedLogExcerpt(attID, filename, action string, extraAttrs [][2]string, body string) string {
	var b strings.Builder
	b.WriteString(`<untrusted_log_excerpt attachment_id="`)
	b.WriteString(xmlAttrEscaper.Replace(attID))
	b.WriteString(`" filename="`)
	b.WriteString(xmlAttrEscaper.Replace(fallbackText(filename, "unknown.log")))
	b.WriteString(`" action="`)
	b.WriteString(xmlAttrEscaper.Replace(action))
	b.WriteByte('"')
	for _, kv := range extraAttrs {
		b.WriteByte(' ')
		b.WriteString(kv[0])
		b.WriteString(`="`)
		b.WriteString(xmlAttrEscaper.Replace(kv[1]))
		b.WriteByte('"')
	}
	b.WriteString(">\n")
	b.WriteString(body)
	b.WriteString("\n</untrusted_log_excerpt>")
	return b.String()
}

func parseLogSummary(raw string) (*attachments.LogSummary, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil, false
	}
	var sum attachments.LogSummary
	if err := json.Unmarshal([]byte(trimmed), &sum); err != nil {
		return nil, false
	}
	return &sum, true
}

// formatLogSummaryBody formats deterministic metadata, level histogram, and
// top error fingerprints from a SessionAttachment's precomputed SummaryJSON.
func formatLogSummaryBody(att *store.SessionAttachment, includeToolHint bool) string {
	if att == nil {
		return ""
	}
	var b strings.Builder
	fn := fallbackText(att.OriginalFilename, "unknown.log")
	enc := fallbackText(att.Encoding, "utf-8")
	fmt.Fprintf(&b, "attachment_id: %s\nfilename: %s\nsize_bytes: %d\nline_count: %d\nencoding: %s\nredaction_count: %d",
		att.ID, escapeUntrustedLogContent(fn), att.SizeBytes, att.LineCount, enc, att.RedactionCount)

	if sum, ok := parseLogSummary(att.SummaryJSON); ok {
		if sum.TimeRange != nil && (sum.TimeRange.First != "" || sum.TimeRange.Last != "") {
			fmt.Fprintf(&b, "\ntime_range: %s ~ %s",
				escapeUntrustedLogContent(sum.TimeRange.First),
				escapeUntrustedLogContent(sum.TimeRange.Last),
			)
		}
		fmt.Fprintf(&b, "\nlevel_counts: fatal=%d, error=%d, warn=%d",
			sum.LevelCounts.Fatal, sum.LevelCounts.Error, sum.LevelCounts.Warn)
		if len(sum.TopErrors) > 0 {
			b.WriteString("\ntop_errors:")
			for i, te := range sum.TopErrors {
				fmt.Fprintf(&b, "\n  %d. (count=%d, lines=%d..%d) %s",
					i+1, te.Count, te.FirstLine, te.LastLine, escapeUntrustedLogContent(te.Fingerprint))
			}
		} else {
			b.WriteString("\ntop_errors: (none)")
		}
	}
	if includeToolHint {
		fmt.Fprintf(&b, "\nhint: 可使用 inspect_log_attachment(attachment_id=%q, action=\"search\"|\"slice\", ...) 按需检索关键字或精读行区间。", att.ID)
	}
	return b.String()
}

func isInlineFullLog(sizeBytes int64, lineCount int) bool {
	return sizeBytes <= attachments.DefaultLogInlineMaxBytes && lineCount <= attachments.DefaultLogInlineMaxLines
}

func determineLogHydrationMode(sizeBytes int64, lineCount int) string {
	if isInlineFullLog(sizeBytes, lineCount) {
		return logHydrationModeInlineFull
	}
	return logHydrationModeDigestTool
}
