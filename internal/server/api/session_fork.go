package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// MaxForkAttachments caps the maximum number of image attachments cloned in a single session fork.
	MaxForkAttachments = 50
	// MaxForkAttachmentTotalBytes caps the total raw attachment bytes cloned in a single session fork (100 MiB).
	MaxForkAttachmentTotalBytes int64 = 100 * 1024 * 1024

	maxForkTitleRunes      = 120
	forkDefaultTitleSuffix = " (分支)"

	errCodeInvalidRequest                   = "INVALID_REQUEST"
	errCodeNotFound                         = "NOT_FOUND"
	errCodeSessionPendingApprovalCannotFork = "SESSION_PENDING_APPROVAL_CANNOT_FORK"
	errCodeSessionRunningCannotFork         = "SESSION_RUNNING_CANNOT_FORK"
	errCodeInvalidForkBoundary              = "INVALID_FORK_BOUNDARY"
	errCodeForkAttachmentLimitExceeded      = "FORK_ATTACHMENT_LIMIT_EXCEEDED"
	errCodeInvalidAttachmentPath            = "INVALID_ATTACHMENT_PATH"
)

var (
	errUnsafeAttachmentPath    = errors.New("api: unsafe source attachment path")
	errSourceAttachmentMissing = errors.New("api: source attachment file missing")
)

type forkSessionRequest struct {
	UpToMessageID string  `json:"up_to_message_id"`
	Title         *string `json:"title,omitempty"`
}

// ForkSessionResponse is returned with HTTP 201 Created by POST /api/v1/sessions/{id}/fork.
type ForkSessionResponse struct {
	Session                SessionResponse `json:"session"`
	RedirectURL            string          `json:"redirect_url"`
	CopiedMessageCount     int             `json:"copied_message_count"`
	CopiedAttachmentCount  int             `json:"copied_attachment_count"`
	OmittedAttachmentCount int             `json:"omitted_attachment_count"`
	RetainedNodeIDs        []string        `json:"retained_node_ids"`
	DroppedNodeIDs         []string        `json:"dropped_node_ids"`
	RollupPreserved        bool            `json:"rollup_preserved"`
}

func containsForbiddenTitleChar(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if r == 0 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validateForkTitle(raw string) (string, error) {
	if containsForbiddenTitleChar(raw) {
		return "", errors.New("title contains invalid control characters")
	}
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n < 1 || n > maxForkTitleRunes {
		return "", fmt.Errorf("title length must be between 1 and %d characters", maxForkTitleRunes)
	}
	return trimmed, nil
}

func sanitizeControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 0 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func truncateRunesSafe(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

func buildDefaultForkTitle(sourceTitle string) string {
	base := strings.TrimSpace(sanitizeControlChars(sourceTitle))
	if base == "" {
		base = DefaultSessionTitle
	}
	suffixRunes := utf8.RuneCountInString(forkDefaultTitleSuffix)
	maxBaseRunes := maxForkTitleRunes - suffixRunes
	if utf8.RuneCountInString(base) > maxBaseRunes {
		base = strings.TrimSpace(truncateRunesSafe(base, maxBaseRunes))
	}
	if base == "" {
		base = DefaultSessionTitle
	}
	return base + forkDefaultTitleSuffix
}

func (s *Server) hasForkPendingApproval(ctx context.Context, sessionID string) (bool, error) {
	if s.orchestrator != nil && len(s.orchestrator.ListPendingApprovals(sessionID)) > 0 {
		return true, nil
	}
	execs, listErr := s.store.CommandExecutions().ListBySession(ctx, sessionID)
	if listErr != nil {
		return false, fmt.Errorf("check pending approval executions: %w", listErr)
	}
	for _, ex := range execs {
		if ex != nil && strings.EqualFold(strings.TrimSpace(ex.Status), "pending_approval") {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) checkForkRuntimeConflict(ctx context.Context, sessionID string) (status int, code, msg string, conflict bool, err error) {
	// Strictly check pending approvals BEFORE running state so both 409 error
	// codes are deterministically distinguishable (Design §9.3).
	hasPending, perr := s.hasForkPendingApproval(ctx, sessionID)
	if perr != nil {
		return 0, "", "", false, perr
	}
	if hasPending {
		return http.StatusConflict, errCodeSessionPendingApprovalCannotFork,
			"session has pending approval command(s) and cannot be forked", true, nil
	}

	if s.isAsyncSessionRunning(sessionID) {
		return http.StatusConflict, errCodeSessionRunningCannotFork,
			"session is currently running and cannot be forked", true, nil
	}

	return 0, "", "", false, nil
}

func collectReferencedAttachmentIDs(slice []store.Message, oldToNewMsgID map[string]string) ([]string, map[string]string) {
	seen := make(map[string]struct{})
	ordered := make([]string, 0)
	firstNewMsgByAtt := make(map[string]string)

	for i := range slice {
		raw := strings.TrimSpace(slice[i].BlocksJSON)
		if raw == "" {
			continue
		}
		var env wire.MessageBlocksEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil || len(env.Blocks) == 0 {
			continue
		}
		newMsgID := oldToNewMsgID[slice[i].ID]
		for _, blk := range env.Blocks {
			if blk.Type != wire.BlockTypeImage && blk.Type != wire.BlockTypeLogAttachment {
				continue
			}
			attID := strings.TrimSpace(blk.AttachmentID)
			if attID == "" {
				continue
			}
			if _, ok := seen[attID]; !ok {
				seen[attID] = struct{}{}
				ordered = append(ordered, attID)
				firstNewMsgByAtt[attID] = newMsgID
			}
		}
	}
	return ordered, firstNewMsgByAtt
}

func validateStorageKeySyntax(storageKey string) error {
	if storageKey == "" || strings.ContainsAny(storageKey, "\\\x00") || strings.HasPrefix(storageKey, "/") || filepath.IsAbs(storageKey) {
		return fmt.Errorf("storage key %q has forbidden path syntax: %w", storageKey, errUnsafeAttachmentPath)
	}
	parts := strings.Split(storageKey, "/")
	if len(parts) != 2 {
		return fmt.Errorf("storage key %q must be session/file: %w", storageKey, errUnsafeAttachmentPath)
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return fmt.Errorf("storage key %q contains traversal segment: %w", storageKey, errUnsafeAttachmentPath)
		}
	}
	if err := attachments.ValidateIDSegment(parts[0]); err != nil {
		return fmt.Errorf("storage key %q invalid session segment: %w", storageKey, errUnsafeAttachmentPath)
	}
	ext := filepath.Ext(parts[1])
	if err := attachments.ValidateExtension(ext); err != nil {
		return fmt.Errorf("storage key %q invalid extension: %w", storageKey, errUnsafeAttachmentPath)
	}
	attID := strings.TrimSuffix(parts[1], ext)
	if err := attachments.ValidateIDSegment(attID); err != nil {
		return fmt.Errorf("storage key %q invalid attachment segment: %w", storageKey, errUnsafeAttachmentPath)
	}
	return nil
}

func isStrictlyContained(rootDir, targetPath string) bool {
	rel, err := filepath.Rel(rootDir, targetPath)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// openSafeLocalSourceAttachment enforces kernel-confined path containment via
// os.OpenRoot, rejects symlinks at every segment, and verifies inode identity
// via os.SameFile(lstatInfo, fstatInfo) to close symlink-swap TOCTOU windows (L-02).
func openSafeLocalSourceAttachment(local *attachments.LocalStore, storageKey string) (*os.File, int64, error) {
	if local == nil || strings.TrimSpace(local.RootDir()) == "" {
		return nil, 0, fmt.Errorf("uninitialized local attachment store: %w", errUnsafeAttachmentPath)
	}
	if err := validateStorageKeySyntax(storageKey); err != nil {
		return nil, 0, err
	}

	absBaseDir, err := filepath.Abs(filepath.Clean(local.RootDir()))
	if err != nil {
		return nil, 0, fmt.Errorf("resolve attachment root path: %w", errUnsafeAttachmentPath)
	}
	candidate := filepath.Clean(filepath.Join(absBaseDir, filepath.FromSlash(storageKey)))
	if !isStrictlyContained(absBaseDir, candidate) {
		return nil, 0, fmt.Errorf("attachment path escapes root: %w", errUnsafeAttachmentPath)
	}

	realRoot, err := filepath.EvalSymlinks(absBaseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, errSourceAttachmentMissing
		}
		return nil, 0, fmt.Errorf("resolve attachment root symlinks: %w", err)
	}
	realRoot = filepath.Clean(realRoot)

	root, err := os.OpenRoot(realRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, errSourceAttachmentMissing
		}
		return nil, 0, fmt.Errorf("open attachment root: %w", err)
	}
	defer func() { _ = root.Close() }()

	parts := strings.Split(storageKey, "/")
	sessionSeg := parts[0]
	relPath := filepath.FromSlash(storageKey)

	// Verify session directory segment via root.Lstat (never follows symlinks).
	dirInfo, lerr := root.Lstat(sessionSeg)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil, 0, errSourceAttachmentMissing
		}
		if strings.Contains(lerr.Error(), "escapes from parent") {
			return nil, 0, fmt.Errorf("attachment session directory escapes root: %w", errUnsafeAttachmentPath)
		}
		return nil, 0, fmt.Errorf("lstat source attachment directory: %w", lerr)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, 0, fmt.Errorf("symlink detected in attachment directory: %w", errUnsafeAttachmentPath)
	}
	if !dirInfo.IsDir() {
		return nil, 0, fmt.Errorf("non-directory intermediate path component: %w", errUnsafeAttachmentPath)
	}

	// Verify target file segment via root.Lstat before opening within root.
	lstatInfo, lerr := root.Lstat(relPath)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil, 0, errSourceAttachmentMissing
		}
		if strings.Contains(lerr.Error(), "escapes from parent") {
			return nil, 0, fmt.Errorf("attachment path escapes root: %w", errUnsafeAttachmentPath)
		}
		return nil, 0, fmt.Errorf("lstat source attachment file: %w", lerr)
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 {
		return nil, 0, fmt.Errorf("symlink detected in attachment file: %w", errUnsafeAttachmentPath)
	}
	if !lstatInfo.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("non-regular attachment file: %w", errUnsafeAttachmentPath)
	}

	// Open strictly relative to the confined root directory handle.
	f, err := root.Open(relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, errSourceAttachmentMissing
		}
		if strings.Contains(err.Error(), "escapes from parent") {
			return nil, 0, fmt.Errorf("attachment open escaped root: %w", errUnsafeAttachmentPath)
		}
		return nil, 0, fmt.Errorf("open source attachment: %w", err)
	}
	fstatInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat opened source attachment: %w", err)
	}
	if !fstatInfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("opened attachment is not a regular file: %w", errUnsafeAttachmentPath)
	}
	if !os.SameFile(lstatInfo, fstatInfo) {
		_ = f.Close()
		return nil, 0, fmt.Errorf("source attachment changed concurrently during open: %w", errUnsafeAttachmentPath)
	}
	return f, fstatInfo.Size(), nil
}

func formatMissingAttachmentPlaceholder(filename, attachmentID string) string {
	label := strings.TrimSpace(filename)
	if label == "" {
		label = strings.TrimSpace(attachmentID)
	}
	if label == "" {
		return "[原会话图片附件已缺失，未复制到分支]"
	}
	return fmt.Sprintf("[原会话图片附件已缺失，未复制到分支：%s]", label)
}

func formatMissingLogAttachmentPlaceholder(filename, attachmentID string) string {
	label := strings.TrimSpace(filename)
	if label == "" {
		label = strings.TrimSpace(attachmentID)
	}
	if label == "" {
		return "[原会话日志附件已缺失，未复制到分支]"
	}
	return fmt.Sprintf("[原会话日志附件已缺失，未复制到分支：%s]", label)
}

func rewriteInspectLogArgsJSON(rawArgs string, oldToNewAttID map[string]string) (string, bool) {
	if len(oldToNewAttID) == 0 || strings.TrimSpace(rawArgs) == "" {
		return rawArgs, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawArgs), &obj); err != nil || obj == nil {
		return rawArgs, false
	}
	rawID, exists := obj["attachment_id"]
	if !exists {
		return rawArgs, false
	}
	var oldID string
	if err := json.Unmarshal(rawID, &oldID); err != nil {
		return rawArgs, false
	}
	newID, ok := oldToNewAttID[strings.TrimSpace(oldID)]
	if !ok || newID == "" || newID == oldID {
		return rawArgs, false
	}
	encodedNewID, err := json.Marshal(newID)
	if err != nil {
		return rawArgs, false
	}
	obj["attachment_id"] = encodedNewID
	rewritten, err := json.Marshal(obj)
	if err != nil {
		return rawArgs, false
	}
	return string(rewritten), true
}

func rewriteAssistantToolCallsJSON(raw string, oldToNewAttID map[string]string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(oldToNewAttID) == 0 || trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return raw, false
	}
	var calls []ai.ToolCall
	if err := json.Unmarshal([]byte(trimmed), &calls); err != nil || len(calls) == 0 {
		return raw, false
	}
	changed := false
	for i := range calls {
		if calls[i].Function.Name != ai.InspectLogAttachmentToolName {
			continue
		}
		if updated, ok := rewriteInspectLogArgsJSON(calls[i].Function.Arguments, oldToNewAttID); ok {
			calls[i].Function.Arguments = updated
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	encoded, err := json.Marshal(calls)
	if err != nil {
		return raw, false
	}
	return string(encoded), true
}

func rewriteToolMessageMetaJSON(raw string, oldToNewAttID map[string]string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(oldToNewAttID) == 0 || trimmed == "" || trimmed == "{}" || trimmed == "[]" || trimmed == "null" {
		return raw, false
	}
	var metaObj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &metaObj); err != nil || metaObj == nil {
		return raw, false
	}
	changed := false

	if rawLogInspect, exists := metaObj["log_inspect"]; exists {
		var logObj map[string]json.RawMessage
		if err := json.Unmarshal(rawLogInspect, &logObj); err == nil && logObj != nil {
			if rawID, hasID := logObj["attachment_id"]; hasID {
				var oldID string
				if err := json.Unmarshal(rawID, &oldID); err == nil {
					if newID, ok := oldToNewAttID[strings.TrimSpace(oldID)]; ok && newID != "" && newID != oldID {
						if encodedID, merr := json.Marshal(newID); merr == nil {
							logObj["attachment_id"] = encodedID
							if encodedLog, lerr := json.Marshal(logObj); lerr == nil {
								metaObj["log_inspect"] = encodedLog
								changed = true
							}
						}
					}
				}
			}
		}
	}

	if rawTopID, hasTopID := metaObj["attachment_id"]; hasTopID {
		var oldID string
		if err := json.Unmarshal(rawTopID, &oldID); err == nil {
			if newID, ok := oldToNewAttID[strings.TrimSpace(oldID)]; ok && newID != "" && newID != oldID {
				if encodedID, merr := json.Marshal(newID); merr == nil {
					metaObj["attachment_id"] = encodedID
					changed = true
				}
			}
		}
	}

	if !changed {
		return raw, false
	}
	encoded, err := json.Marshal(metaObj)
	if err != nil {
		return raw, false
	}
	return string(encoded), true
}

func buildAttachmentIDReplacer(oldToNewAttID map[string]string) *strings.Replacer {
	if len(oldToNewAttID) == 0 {
		return nil
	}
	keys := make([]string, 0, len(oldToNewAttID))
	for oldID := range oldToNewAttID {
		if oldID != "" {
			keys = append(keys, oldID)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	pairs := make([]string, 0, len(keys)*2)
	for _, oldID := range keys {
		pairs = append(pairs, oldID, oldToNewAttID[oldID])
	}
	return strings.NewReplacer(pairs...)
}

func buildClonedForkMessages(
	slice []store.Message,
	newSessionID string,
	oldToNewMsgID map[string]string,
	oldToNewAttID map[string]string,
	clonedSizeByNewAttID map[string]int64,
) ([]*store.Message, error) {
	attIDReplacer := buildAttachmentIDReplacer(oldToNewAttID)
	out := make([]*store.Message, 0, len(slice))
	for i := range slice {
		orig := slice[i]
		cloned := &store.Message{
			ID:            oldToNewMsgID[orig.ID],
			SessionID:     newSessionID,
			Role:          orig.Role,
			Content:       orig.Content,
			ToolCallsJSON: orig.ToolCallsJSON,
			BlocksJSON:    orig.BlocksJSON,
			Seq:           int64(i + 1),
			CreatedAt:     orig.CreatedAt,
		}

		if len(oldToNewAttID) > 0 {
			switch orig.Role {
			case store.RoleAssistant:
				if updated, ok := rewriteAssistantToolCallsJSON(orig.ToolCallsJSON, oldToNewAttID); ok {
					cloned.ToolCallsJSON = updated
				}
			case store.RoleTool:
				if updated, ok := rewriteToolMessageMetaJSON(orig.ToolCallsJSON, oldToNewAttID); ok {
					cloned.ToolCallsJSON = updated
				}
				// L-01: Remap parent attachment IDs embedded inside RoleTool text content.
				if attIDReplacer != nil && cloned.Content != "" {
					cloned.Content = attIDReplacer.Replace(cloned.Content)
				}
			}
		}

		rawBlocks := strings.TrimSpace(orig.BlocksJSON)
		if rawBlocks != "" {
			var env wire.MessageBlocksEnvelope
			if err := json.Unmarshal([]byte(rawBlocks), &env); err == nil && len(env.Blocks) > 0 {
				changed := false
				var degradedPlaceholders []string
				for j := range env.Blocks {
					blk := &env.Blocks[j]
					switch blk.Type {
					case wire.BlockTypeImage:
						oldAttID := strings.TrimSpace(blk.AttachmentID)
						if oldAttID == "" {
							continue
						}
						if newAttID, ok := oldToNewAttID[oldAttID]; ok {
							blk.AttachmentID = newAttID
							if sz, okSz := clonedSizeByNewAttID[newAttID]; okSz && sz > 0 {
								blk.SizeBytes = sz
							}
							changed = true
						} else {
							placeholder := formatMissingAttachmentPlaceholder(blk.Filename, oldAttID)
							env.Blocks[j] = wire.ContentBlock{
								Type: wire.BlockTypeText,
								Text: placeholder,
							}
							degradedPlaceholders = append(degradedPlaceholders, placeholder)
							changed = true
						}
					case wire.BlockTypeLogAttachment:
						oldAttID := strings.TrimSpace(blk.AttachmentID)
						if oldAttID == "" {
							continue
						}
						if newAttID, ok := oldToNewAttID[oldAttID]; ok {
							blk.AttachmentID = newAttID
							if sz, okSz := clonedSizeByNewAttID[newAttID]; okSz && sz > 0 {
								blk.SizeBytes = sz
							}
							changed = true
						} else {
							placeholder := formatMissingLogAttachmentPlaceholder(blk.Filename, oldAttID)
							env.Blocks[j] = wire.ContentBlock{
								Type: wire.BlockTypeText,
								Text: placeholder,
							}
							degradedPlaceholders = append(degradedPlaceholders, placeholder)
							changed = true
						}
					case wire.BlockTypeToolCall:
						if blk.ToolName == ai.InspectLogAttachmentToolName && len(oldToNewAttID) > 0 {
							if updated, ok := rewriteInspectLogArgsJSON(blk.Arguments, oldToNewAttID); ok {
								blk.Arguments = updated
								changed = true
							}
						}
					case wire.BlockTypeToolResult:
						if orig.Role == store.RoleTool && attIDReplacer != nil {
							if blk.ToolResultText != "" {
								replaced := attIDReplacer.Replace(blk.ToolResultText)
								if replaced != blk.ToolResultText {
									blk.ToolResultText = replaced
									changed = true
								}
							}
							if blk.Text != "" {
								replaced := attIDReplacer.Replace(blk.Text)
								if replaced != blk.Text {
									blk.Text = replaced
									changed = true
								}
							}
						}
					}
				}
				if changed {
					marshaled, merr := json.Marshal(env)
					if merr != nil {
						return nil, fmt.Errorf("marshal cloned blocks_json for message %q: %w", orig.ID, merr)
					}
					cloned.BlocksJSON = string(marshaled)
				}
				if len(degradedPlaceholders) > 0 && strings.TrimSpace(cloned.Content) == "" {
					cloned.Content = strings.Join(degradedPlaceholders, "\n")
				}
			}
		}

		out = append(out, cloned)
	}
	return out, nil
}

func (s *Server) handleForkSession(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	ctx := r.Context()
	sourceSessionID := strings.TrimSpace(r.PathValue("id"))
	if sourceSessionID == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "session id is required")
		return
	}

	var req forkSessionRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid request body")
		return
	}

	upToMessageID := strings.TrimSpace(req.UpToMessageID)
	if upToMessageID == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "up_to_message_id is required")
		return
	}

	var explicitTitle string
	hasExplicitTitle := false
	if req.Title != nil {
		validated, err := validateForkTitle(*req.Title)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, err.Error())
			return
		}
		explicitTitle = validated
		hasExplicitTitle = true
	}

	srcSess, err := s.store.Sessions().GetByID(ctx, sourceSessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load source session")
		return
	}

	// Stage 0: Runtime conflict guard (pending approvals FIRST, running SECOND).
	if status, code, msg, conflict, cerr := s.checkForkRuntimeConflict(ctx, sourceSessionID); cerr != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to verify session runtime state")
		return
	} else if conflict {
		writeAPIErrorCode(w, status, code, msg)
		return
	}

	// Stage 1: Load source messages and validate atomic Turn boundary.
	srcMsgPtrs, err := s.store.Messages().ListBySession(ctx, sourceSessionID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load source session messages")
		return
	}
	srcMsgs := make([]store.Message, 0, len(srcMsgPtrs))
	for _, m := range srcMsgPtrs {
		if m != nil {
			srcMsgs = append(srcMsgs, *m)
		}
	}

	plan, err := ai.ValidateForkBoundary(srcMsgs, upToMessageID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotFound, "boundary message not found")
		case errors.Is(err, ai.ErrInvalidForkBoundary):
			writeAPIErrorCode(w, http.StatusConflict, errCodeInvalidForkBoundary, "cannot fork inside an incomplete tool call turn")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to validate fork boundary")
		}
		return
	}

	newSessionID, err := generateResourceID("sess")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate forked session id")
		return
	}

	oldToNewMsgID := make(map[string]string, len(plan.Slice))
	expectedSourceMsgIDs := make([]string, 0, len(plan.Slice))
	for i := range plan.Slice {
		newMsgID, idErr := generateResourceID("msg")
		if idErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to generate forked message id")
			return
		}
		oldToNewMsgID[plan.Slice[i].ID] = newMsgID
		expectedSourceMsgIDs = append(expectedSourceMsgIDs, plan.Slice[i].ID)
	}

	snapshotState := ai.ComputeForkSnapshotState(srcSess, plan.Slice, oldToNewMsgID)

	title := explicitTitle
	if !hasExplicitTitle {
		title = buildDefaultForkTitle(srcSess.Title)
	}

	// Stage A (Outside SQLite tx): Pre-check and securely clone referenced attachments.
	referencedAttIDs, firstNewMsgByAtt := collectReferencedAttachmentIDs(plan.Slice, oldToNewMsgID)
	if len(referencedAttIDs) > MaxForkAttachments {
		writeAPIErrorCode(
			w,
			http.StatusUnprocessableEntity,
			errCodeForkAttachmentLimitExceeded,
			fmt.Sprintf("fork attachment count (%d) exceeds maximum allowed (%d)", len(referencedAttIDs), MaxForkAttachments),
		)
		return
	}

	now := s.now()
	committed := false
	createdAttachmentFiles := false
	defer func() {
		if !committed && createdAttachmentFiles && s.attachments != nil {
			if rmErr := s.attachments.DeleteSessionDir(context.Background(), newSessionID); rmErr != nil {
				slog.Warn("fork session cleanup of cloned attachment directory failed",
					"source_session_id", sourceSessionID,
					"new_session_id", newSessionID,
					"err", rmErr,
				)
			}
		}
	}()

	oldToNewAttID := make(map[string]string, len(referencedAttIDs))
	clonedSizeByNewAttID := make(map[string]int64, len(referencedAttIDs))
	clonedAttachments := make([]*store.SessionAttachment, 0, len(referencedAttIDs))
	omittedAttachmentCount := 0

	if len(referencedAttIDs) > 0 {
		srcAtts, listErr := s.store.Attachments().ListByIDs(ctx, sourceSessionID, referencedAttIDs)
		if listErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to load source session attachments")
			return
		}
		attByID := make(map[string]*store.SessionAttachment, len(srcAtts))
		for _, att := range srcAtts {
			if att != nil {
				attByID[att.ID] = att
			}
		}

		var clonedTotalBytes int64
		for _, oldAttID := range referencedAttIDs {
			att, exists := attByID[oldAttID]
			if !exists || att == nil {
				omittedAttachmentCount++
				continue
			}
			if s.attachments == nil {
				omittedAttachmentCount++
				continue
			}

			ext, extErr := attachments.CanonicalExtensionForMIME(att.MIMEType)
			if extErr != nil {
				fallbackExt := filepath.Ext(att.StorageKey)
				if vErr := attachments.ValidateExtension(fallbackExt); vErr != nil {
					writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidAttachmentPath, "source attachment has unsupported media type or extension")
					return
				}
				ext = fallbackExt
			}

			var (
				srcReader io.ReadCloser
				knownSize int64 = -1
			)

			if localStore, ok := s.attachments.(*attachments.LocalStore); ok {
				f, fileSize, openErr := openSafeLocalSourceAttachment(localStore, att.StorageKey)
				if openErr != nil {
					switch {
					case errors.Is(openErr, errSourceAttachmentMissing):
						omittedAttachmentCount++
						continue
					case errors.Is(openErr, errUnsafeAttachmentPath):
						writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidAttachmentPath, "source attachment path failed security validation")
						return
					default:
						writeAPIError(w, http.StatusInternalServerError, "failed to inspect source attachment")
						return
					}
				}
				srcReader = f
				knownSize = fileSize
			} else {
				if syntaxErr := validateStorageKeySyntax(att.StorageKey); syntaxErr != nil {
					writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidAttachmentPath, "source attachment path failed security validation")
					return
				}
				rc, openErr := s.attachments.Open(ctx, att.StorageKey)
				if openErr != nil {
					switch {
					case errors.Is(openErr, attachments.ErrNotFound), errors.Is(openErr, os.ErrNotExist):
						omittedAttachmentCount++
						continue
					case errors.Is(openErr, attachments.ErrInvalidPath):
						writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidAttachmentPath, "source attachment path failed security validation")
						return
					default:
						writeAPIError(w, http.StatusInternalServerError, "failed to open source attachment")
						return
					}
				}
				srcReader = rc
			}

			remaining := MaxForkAttachmentTotalBytes - clonedTotalBytes
			if remaining < 0 || (knownSize >= 0 && knownSize > remaining) {
				_ = srcReader.Close()
				writeAPIErrorCode(
					w,
					http.StatusUnprocessableEntity,
					errCodeForkAttachmentLimitExceeded,
					fmt.Sprintf("fork attachment total size exceeds maximum allowed (%d bytes)", MaxForkAttachmentTotalBytes),
				)
				return
			}

			newAttID, idErr := attachments.GenerateAttachmentID()
			if idErr != nil {
				_ = srcReader.Close()
				writeAPIError(w, http.StatusInternalServerError, "failed to generate cloned attachment id")
				return
			}

			createdAttachmentFiles = true
			blob, saveErr := s.attachments.Save(ctx, newSessionID, newAttID, ext, io.LimitReader(srcReader, remaining+1))
			_ = srcReader.Close()
			if saveErr != nil {
				writeAPIError(w, http.StatusInternalServerError, "failed to clone attachment file")
				return
			}
			if blob.SizeBytes > remaining {
				writeAPIErrorCode(
					w,
					http.StatusUnprocessableEntity,
					errCodeForkAttachmentLimitExceeded,
					fmt.Sprintf("fork attachment total size exceeds maximum allowed (%d bytes)", MaxForkAttachmentTotalBytes),
				)
				return
			}

			clonedTotalBytes += blob.SizeBytes
			oldToNewAttID[att.ID] = newAttID
			clonedSizeByNewAttID[newAttID] = blob.SizeBytes

			var boundMsgID *string
			if newMsgID := strings.TrimSpace(firstNewMsgByAtt[att.ID]); newMsgID != "" {
				mID := newMsgID
				boundMsgID = &mID
			}
			boundAt := now
			kind := att.Kind
			if kind == "" {
				kind = store.AttachmentKindImage
			}

			clonedAttachments = append(clonedAttachments, &store.SessionAttachment{
				ID:               newAttID,
				SessionID:        newSessionID,
				MessageID:        boundMsgID,
				Kind:             kind,
				MIMEType:         att.MIMEType,
				OriginalFilename: att.OriginalFilename,
				StorageKey:       blob.StorageKey,
				SizeBytes:        blob.SizeBytes,
				Width:            att.Width,
				Height:           att.Height,
				Encoding:         att.Encoding,
				LineCount:        att.LineCount,
				RedactionCount:   att.RedactionCount,
				SummaryJSON:      att.SummaryJSON,
				SHA256:           blob.SHA256,
				CreatedAt:        now,
				BoundAt:          &boundAt,
			})
		}
	}

	clonedMessages, err := buildClonedForkMessages(plan.Slice, newSessionID, oldToNewMsgID, oldToNewAttID, clonedSizeByNewAttID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to prepare cloned session messages")
		return
	}

	// Acquire dual-layer atomic session fork barrier AFTER disk attachment
	// cloning and BEFORE DB pending re-check + ForkSession commit so no
	// concurrent RunTurn / ReserveSessionRun can enter the commit window (H-02).
	releaseAPIFence, fenceErr := s.acquireSessionForkFence(sourceSessionID)
	if fenceErr != nil {
		if errors.Is(fenceErr, ai.ErrAborted) {
			writeAPIError(w, http.StatusServiceUnavailable, "server is shutting down")
			return
		}
		// Preserve pending-approval priority over running state (Design §9.3).
		if hasPending, perr := s.hasForkPendingApproval(ctx, sourceSessionID); perr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to re-verify session runtime state")
			return
		} else if hasPending {
			writeAPIErrorCode(w, http.StatusConflict, errCodeSessionPendingApprovalCannotFork, "session has pending approval command(s) and cannot be forked")
			return
		}
		writeAPIErrorCode(w, http.StatusConflict, errCodeSessionRunningCannotFork, "session is currently running and cannot be forked")
		return
	}
	defer releaseAPIFence()

	if s.orchestrator != nil {
		releaseOrchGuard, guardErr := s.orchestrator.AcquireForkGuard(sourceSessionID)
		if guardErr != nil {
			switch {
			case errors.Is(guardErr, ai.ErrAborted):
				writeAPIError(w, http.StatusServiceUnavailable, "server is shutting down")
			case errors.Is(guardErr, ai.ErrSessionPendingApproval):
				writeAPIErrorCode(w, http.StatusConflict, errCodeSessionPendingApprovalCannotFork, "session has pending approval command(s) and cannot be forked")
			case errors.Is(guardErr, ai.ErrSessionRunning):
				if hasPending, perr := s.hasForkPendingApproval(ctx, sourceSessionID); perr != nil {
					writeAPIError(w, http.StatusInternalServerError, "failed to re-verify session runtime state")
					return
				} else if hasPending {
					writeAPIErrorCode(w, http.StatusConflict, errCodeSessionPendingApprovalCannotFork, "session has pending approval command(s) and cannot be forked")
					return
				}
				writeAPIErrorCode(w, http.StatusConflict, errCodeSessionRunningCannotFork, "session is currently running and cannot be forked")
			default:
				writeAPIError(w, http.StatusInternalServerError, "failed to acquire session fork guard")
			}
			return
		}
		defer releaseOrchGuard()
	}

	// Re-verify DB pending_approval while holding both fork fences.
	if hasPending, perr := s.hasForkPendingApproval(ctx, sourceSessionID); perr != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to re-verify session runtime state")
		return
	} else if hasPending {
		writeAPIErrorCode(w, http.StatusConflict, errCodeSessionPendingApprovalCannotFork, "session has pending approval command(s) and cannot be forked")
		return
	}

	// Stage B: Atomic single-transaction DB commit (zero AI inference triggered).
	forkRes, err := s.store.Sessions().ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID:          sourceSessionID,
		UpToMessageID:            upToMessageID,
		ExpectedMessageCount:     len(plan.Slice),
		ExpectedSourceMessageIDs: expectedSourceMsgIDs,
		NewSession: &store.Session{
			ID:                     newSessionID,
			Title:                  title,
			TitleSource:            store.SessionTitleSourceManual,
			LLMProviderID:          srcSess.LLMProviderID,
			SystemPromptSnapshot:   snapshotState.SystemPromptSnapshot,
			PromptSnapshotMetaJSON: snapshotState.PromptSnapshotMetaJSON,
			RollupAnchorMessageID:  snapshotState.RollupAnchorMessageID,
			RollupSummaryText:      snapshotState.RollupSummaryText,
			ForkedFromSessionID:    sourceSessionID,
			ForkedFromMessageID:    upToMessageID,
			ForkedFromTitle:        srcSess.Title,
			CreatedAt:              now,
			UpdatedAt:              now,
		},
		Messages:                 clonedMessages,
		Attachments:              clonedAttachments,
		MaxAttachmentsPerSession: s.attachmentMaxPerSession(),
		MaxAttachmentTotalBytes:  s.attachmentMaxTotalBytes(),
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrStorageQuotaExceeded):
			writeAPIErrorCode(w, http.StatusInsufficientStorage, "storage_quota_exceeded", "global attachment storage quota reached")
		case errors.Is(err, store.ErrSessionQuotaExceeded):
			writeAPIErrorCode(w, http.StatusTooManyRequests, "session_quota_exceeded", "session attachment limit reached")
		case errors.Is(err, store.ErrSessionPendingApproval):
			writeAPIErrorCode(w, http.StatusConflict, errCodeSessionPendingApprovalCannotFork, "session has pending approval command(s) and cannot be forked")
		case errors.Is(err, store.ErrNotFound):
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotFound, "source session or boundary message not found")
		case errors.Is(err, store.ErrConflict):
			writeAPIErrorCode(w, http.StatusConflict, errCodeInvalidForkBoundary, "source session changed concurrently during fork")
		case errors.Is(err, store.ErrInvalidInput):
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid fork session parameters")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to persist forked session")
		}
		return
	}

	committed = true

	sessResp, err := s.buildSessionResponse(ctx, forkRes.Session)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to build forked session response")
		return
	}

	retainedNodeIDs := forkRes.RetainedNodeIDs
	if retainedNodeIDs == nil {
		retainedNodeIDs = []string{}
	}
	droppedNodeIDs := forkRes.DroppedNodeIDs
	if droppedNodeIDs == nil {
		droppedNodeIDs = []string{}
	}

	writeAPIJSON(w, http.StatusCreated, ForkSessionResponse{
		Session:                sessResp,
		RedirectURL:            "/workbench?session=" + url.QueryEscape(forkRes.Session.ID),
		CopiedMessageCount:     forkRes.CopiedMessageCount,
		CopiedAttachmentCount:  forkRes.CopiedAttachmentCount,
		OmittedAttachmentCount: omittedAttachmentCount,
		RetainedNodeIDs:        retainedNodeIDs,
		DroppedNodeIDs:         droppedNodeIDs,
		RollupPreserved:        snapshotState.RollupPreserved,
	})
}
