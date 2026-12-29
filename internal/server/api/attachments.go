package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	multipartOverheadBytes int64 = 256 * 1024

	logHydrationModeInlineFull = "inline_full"
	logHydrationModeDigestTool = "digest_tool"

	defaultLogPreviewLimit         = 200
	maxLogPreviewLimit             = 500
	logPreviewMaxResponseBytes     = 128 * 1024
	logPreviewEnvelopeReserveBytes = 1024
	logPreviewLineTruncatedSuffix  = "[...line truncated]"
)

// AttachmentConfig configures session image & log attachment storage, quotas, and GC.
type AttachmentConfig struct {
	Store                attachments.AttachmentStore
	Dir                  string
	MaxBytes             int64
	MaxLogBytes          int64
	MaxPerMessage        int
	MaxPerSession        int
	MaxTotalBytes        int64
	MaxTotalBytesSet     bool
	DraftTTL             time.Duration
	GCInterval           time.Duration
	GCStartupDelay       time.Duration
	DisableBackgroundGC  bool
	MaxUploadConcurrency int

	// VisionSupportChecker reports whether the session's active LLM provider accepts
	// image attachments. When nil, NewServer wires defaultSessionVisionSupport backed
	// by providers.ResolveSupportsVision.
	VisionSupportChecker func(ctx context.Context, sess *store.Session) (bool, error)
}

// AttachmentUploadResponse is returned by POST /api/v1/sessions/{id}/attachments.
type AttachmentUploadResponse struct {
	ID             string               `json:"id"`
	SessionID      string               `json:"session_id"`
	Kind           store.AttachmentKind `json:"kind"`
	MIMEType       string               `json:"mime_type"`
	Filename       string               `json:"filename,omitempty"`
	SizeBytes      int64                `json:"size_bytes"`
	Width          int                  `json:"width"`
	Height         int                  `json:"height"`
	Encoding       string               `json:"encoding,omitempty"`
	LineCount      int                  `json:"line_count,omitempty"`
	RedactionCount int                  `json:"redaction_count,omitempty"`
	HydrationMode  string               `json:"hydration_mode,omitempty"`
	URL            string               `json:"url"`
	CreatedAt      time.Time            `json:"created_at"`
}

// LogPreviewLine represents one 1-based line returned by the log attachment preview API.
type LogPreviewLine struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
}

// LogAttachmentPreviewResponse is returned by GET /api/v1/sessions/{id}/attachments/{attachmentId}/preview.
type LogAttachmentPreviewResponse struct {
	AttachmentID   string                  `json:"attachment_id"`
	SessionID      string                  `json:"session_id"`
	Filename       string                  `json:"filename,omitempty"`
	Encoding       string                  `json:"encoding,omitempty"`
	SizeBytes      int64                   `json:"size_bytes"`
	TotalLines     int                     `json:"total_lines"`
	RedactionCount int                     `json:"redaction_count"`
	HydrationMode  string                  `json:"hydration_mode,omitempty"`
	StartLine      int                     `json:"start_line"`
	EndLine        int                     `json:"end_line"`
	ReturnedLines  int                     `json:"returned_lines"`
	Truncated      bool                    `json:"truncated"`
	NextStartLine  int                     `json:"next_start_line,omitempty"`
	Summary        *attachments.LogSummary `json:"summary,omitempty"`
	Lines          []LogPreviewLine        `json:"lines"`
}

func computeLogHydrationMode(sizeBytes int64, lineCount int) string {
	if sizeBytes <= attachments.DefaultLogInlineMaxBytes && lineCount <= attachments.DefaultLogInlineMaxLines {
		return logHydrationModeInlineFull
	}
	return logHydrationModeDigestTool
}

// isImageUploadCandidate determines whether an uploaded file must be routed
// through the image validation + vision gate pipeline rather than text_log.
// In addition to magic-byte sniffing, uploads declaring an image/* MIME type
// or an image filename extension are routed here so spoofed SVG/HTML/XML files
// disguised as .png/.jpg are rejected rather than silently stored as text_log.
func isImageUploadCandidate(sniffedMIME, declaredContentType, sanitizedFilename string) bool {
	switch sniffedMIME {
	case "image/png", "image/jpeg", "image/webp":
		return true
	}
	if strings.HasPrefix(declaredContentType, "image/") {
		return true
	}
	if dot := strings.LastIndexByte(sanitizedFilename, '.'); dot >= 0 {
		switch strings.ToLower(sanitizedFilename[dot:]) {
		case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".bmp", ".ico", ".avif", ".heic", ".heif", ".tif", ".tiff":
			return true
		}
	}
	return false
}

func writeAPIErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeAPIJSON(w, status, map[string]string{
		"error": msg,
		"code":  code,
	})
}

func attachmentDownloadURL(sessionID, attachmentID string) string {
	return "/api/v1/sessions/" + sessionID + "/attachments/" + attachmentID
}

func (s *Server) attachmentMaxBytes() int64 {
	if s.cfg.Attachments.MaxBytes > 0 {
		return s.cfg.Attachments.MaxBytes
	}
	return attachments.DefaultMaxBytes
}

func (s *Server) attachmentMaxLogBytes() int64 {
	if s.cfg.Attachments.MaxLogBytes > 0 {
		return s.cfg.Attachments.MaxLogBytes
	}
	return attachments.DefaultMaxLogBytes
}

func (s *Server) attachmentMaxPerMessage() int {
	if s.cfg.Attachments.MaxPerMessage > 0 {
		return s.cfg.Attachments.MaxPerMessage
	}
	return attachments.DefaultMaxPerMessage
}

func (s *Server) attachmentMaxPerSession() int {
	if s.cfg.Attachments.MaxPerSession > 0 {
		return s.cfg.Attachments.MaxPerSession
	}
	return attachments.DefaultMaxPerSession
}

func (s *Server) attachmentMaxTotalBytes() int64 {
	if s.cfg.Attachments.MaxTotalBytesSet {
		if s.cfg.Attachments.MaxTotalBytes < 0 {
			return 0
		}
		return s.cfg.Attachments.MaxTotalBytes
	}
	if s.cfg.Attachments.MaxTotalBytes > 0 {
		return s.cfg.Attachments.MaxTotalBytes
	}
	return attachments.DefaultMaxTotalBytes
}

func (s *Server) handleUploadSessionAttachment(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if s.attachments == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, "attachments_unavailable", "attachment storage is not configured")
		return
	}

	sessionID := strings.TrimSpace(r.PathValue("id"))
	if err := attachments.ValidateIDSegment(sessionID); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_session_id", "invalid session id")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, "session_not_found", "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	// Bound concurrent upload payload reads/validations to protect server memory.
	if s.uploadSem != nil {
		select {
		case s.uploadSem <- struct{}{}:
			defer func() { <-s.uploadSem }()
		case <-r.Context().Done():
			writeAPIErrorCode(w, http.StatusRequestTimeout, "request_cancelled", "upload request cancelled")
			return
		}
	}

	maxPerSession := s.attachmentMaxPerSession()
	maxTotalBytes := s.attachmentMaxTotalBytes()

	// Fast pre-check before reading multipart body to short-circuit obvious quota violations.
	if maxPerSession > 0 {
		count, _, statsErr := s.store.Attachments().SessionStats(r.Context(), sessionID)
		if statsErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to check session attachment quota")
			return
		}
		if count >= maxPerSession {
			writeAPIErrorCode(w, http.StatusTooManyRequests, "session_quota_exceeded", fmt.Sprintf("session attachment limit reached (%d)", maxPerSession))
			return
		}
	}
	if maxTotalBytes > 0 {
		globalBytes, statsErr := s.store.Attachments().GlobalTotalBytes(r.Context())
		if statsErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to check global storage quota")
			return
		}
		if globalBytes >= maxTotalBytes {
			writeAPIErrorCode(w, http.StatusInsufficientStorage, "storage_quota_exceeded", "global attachment storage quota reached")
			return
		}
	}

	imageMaxBytes := s.attachmentMaxBytes()
	logMaxBytes := s.attachmentMaxLogBytes()
	bodyMaxBytes := imageMaxBytes
	if logMaxBytes > bodyMaxBytes {
		bodyMaxBytes = logMaxBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, bodyMaxBytes+multipartOverheadBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "request must be multipart/form-data")
		return
	}

	var (
		validatedImg *attachments.ValidatedImage
		validatedLog *attachments.ValidatedLog
		origFilename string
		foundFile    bool
	)
	for {
		part, partErr := mr.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		if partErr != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(partErr, &maxBytesErr) {
				writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, "attachment_too_large", fmt.Sprintf("attachment exceeds maximum allowed size (%d bytes)", bodyMaxBytes))
				return
			}
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "failed to read multipart upload")
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}

		foundFile = true
		origFilename = attachments.SanitizeFilename(part.FileName())

		// Sniff first 512 bytes to classify image vs text_log before applying
		// vision capability gating or media-specific size limits.
		headBuf := make([]byte, 512)
		n, headErr := io.ReadFull(part, headBuf)
		if headErr != nil && !errors.Is(headErr, io.EOF) && !errors.Is(headErr, io.ErrUnexpectedEOF) {
			_ = part.Close()
			var maxBytesErr *http.MaxBytesError
			if errors.As(headErr, &maxBytesErr) {
				writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, "attachment_too_large", fmt.Sprintf("attachment exceeds maximum allowed size (%d bytes)", bodyMaxBytes))
				return
			}
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "failed to read uploaded file")
			return
		}
		head := headBuf[:n]
		if len(head) == 0 {
			_ = part.Close()
			writeAPIErrorCode(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "uploaded file is empty")
			return
		}

		sniffedMIME := http.DetectContentType(head)
		declaredCT := strings.ToLower(strings.TrimSpace(part.Header.Get("Content-Type")))
		isImage := isImageUploadCandidate(sniffedMIME, declaredCT, origFilename)
		combined := io.MultiReader(bytes.NewReader(head), part)

		if isImage {
			if s.cfg.Attachments.VisionSupportChecker != nil {
				supported, verr := s.cfg.Attachments.VisionSupportChecker(r.Context(), sess)
				if verr != nil {
					_ = part.Close()
					writeAPIError(w, http.StatusInternalServerError, "failed to verify model vision capability")
					return
				}
				if !supported {
					_ = part.Close()
					writeAPIErrorCode(w, http.StatusBadRequest, "vision_not_supported", "active model does not support image input")
					return
				}
			}

			validatedImg, err = attachments.ValidateImageReader(combined, imageMaxBytes)
			_ = part.Close()
			if err != nil {
				switch {
				case errors.Is(err, attachments.ErrTooLarge):
					writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, "attachment_too_large", fmt.Sprintf("attachment exceeds maximum allowed size (%d bytes)", imageMaxBytes))
				case errors.Is(err, attachments.ErrDimensionsExceeded):
					writeAPIErrorCode(w, http.StatusBadRequest, "image_dimensions_exceeded", "image dimensions exceed allowed maximum (8192px edge / 33MP total)")
				case errors.Is(err, attachments.ErrUnsupportedMediaType):
					writeAPIErrorCode(w, http.StatusBadRequest, "unsupported_media_type", "only static PNG, JPEG, and WebP images are supported")
				default:
					writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "failed to read uploaded image")
				}
				return
			}
		} else {
			// M-03: Reject log uploads on frozen legacy sessions (v1.11.1 and earlier) where
			// LogInspectToolEnabled is false, preventing untrusted log hydration without the
			// system-level untrusted-data security instruction while preserving KV-Cache prefix.
			if strings.TrimSpace(sess.SystemPromptSnapshot) != "" &&
				!ai.ParsePromptSnapshotMeta(sess.PromptSnapshotMetaJSON).LogInspectToolEnabled {
				_ = part.Close()
				writeAPIErrorCode(w, http.StatusConflict, "legacy_session_log_unsupported", "历史会话不支持日志附件，请新建或 Fork 会话")
				return
			}
			validatedLog, err = attachments.ValidateLogReader(combined, logMaxBytes)
			_ = part.Close()
			if err != nil {
				switch {
				case errors.Is(err, attachments.ErrTooLarge):
					writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, "attachment_too_large", fmt.Sprintf("log attachment exceeds maximum allowed size (%d bytes)", logMaxBytes))
				case errors.Is(err, attachments.ErrUnsupportedMediaType):
					writeAPIErrorCode(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "unsupported file type; only static PNG/JPEG/WebP images or UTF-8/UTF-16/GB18030 plain text logs are supported")
				default:
					writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "failed to read uploaded log")
				}
				return
			}
		}
		break
	}

	if !foundFile || (validatedImg == nil && validatedLog == nil) {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "multipart form must include a 'file' field")
		return
	}

	attID, err := attachments.GenerateAttachmentID()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate attachment id")
		return
	}

	var (
		saveExt  string
		saveData []byte
	)
	if validatedImg != nil {
		saveExt = validatedImg.Extension
		saveData = validatedImg.Data
	} else {
		saveExt = validatedLog.Extension
		saveData = validatedLog.Data
	}

	blob, err := s.attachments.Save(r.Context(), sessionID, attID, saveExt, bytes.NewReader(saveData))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to store attachment")
		return
	}

	now := s.now()
	var record *store.SessionAttachment
	if validatedImg != nil {
		record = &store.SessionAttachment{
			ID:               attID,
			SessionID:        sessionID,
			Kind:             store.AttachmentKindImage,
			MIMEType:         validatedImg.MIMEType,
			OriginalFilename: origFilename,
			StorageKey:       blob.StorageKey,
			SizeBytes:        blob.SizeBytes,
			Width:            validatedImg.Width,
			Height:           validatedImg.Height,
			SHA256:           blob.SHA256,
			CreatedAt:        now,
		}
	} else {
		record = &store.SessionAttachment{
			ID:               attID,
			SessionID:        sessionID,
			Kind:             store.AttachmentKindTextLog,
			MIMEType:         validatedLog.MIMEType,
			OriginalFilename: origFilename,
			StorageKey:       blob.StorageKey,
			SizeBytes:        blob.SizeBytes,
			Width:            0,
			Height:           0,
			Encoding:         validatedLog.Encoding,
			LineCount:        validatedLog.LineCount,
			RedactionCount:   validatedLog.RedactionCount,
			SummaryJSON:      validatedLog.SummaryJSON,
			SHA256:           blob.SHA256,
			CreatedAt:        now,
		}
	}

	err = s.store.Attachments().CreateWithQuota(r.Context(), record, store.AttachmentQuotaLimits{
		MaxPerSession: maxPerSession,
		MaxTotalBytes: maxTotalBytes,
	})
	if err != nil {
		if rmErr := s.attachments.Delete(context.Background(), blob.StorageKey); rmErr != nil {
			slog.Warn("failed to roll back stored attachment blob after db error",
				"session_id", sessionID,
				"attachment_id", attID,
				"storage_key", blob.StorageKey,
				"err", rmErr,
			)
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIErrorCode(w, http.StatusNotFound, "session_not_found", "session not found")
		case errors.Is(err, store.ErrSessionQuotaExceeded):
			writeAPIErrorCode(w, http.StatusTooManyRequests, "session_quota_exceeded", fmt.Sprintf("session attachment limit reached (%d)", maxPerSession))
		case errors.Is(err, store.ErrStorageQuotaExceeded):
			writeAPIErrorCode(w, http.StatusInsufficientStorage, "storage_quota_exceeded", "global attachment storage quota exceeded")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to persist attachment metadata")
		}
		return
	}

	resp := AttachmentUploadResponse{
		ID:        record.ID,
		SessionID: record.SessionID,
		Kind:      record.Kind,
		MIMEType:  record.MIMEType,
		Filename:  record.OriginalFilename,
		SizeBytes: record.SizeBytes,
		Width:     record.Width,
		Height:    record.Height,
		URL:       attachmentDownloadURL(record.SessionID, record.ID),
		CreatedAt: record.CreatedAt,
	}
	if record.Kind == store.AttachmentKindTextLog {
		resp.Encoding = record.Encoding
		resp.LineCount = record.LineCount
		resp.RedactionCount = record.RedactionCount
		resp.HydrationMode = computeLogHydrationMode(record.SizeBytes, record.LineCount)
	}
	writeAPIJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleGetSessionAttachment(w http.ResponseWriter, r *http.Request) {
	if s.attachments == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, "attachments_unavailable", "attachment storage is not configured")
		return
	}

	sessionID := strings.TrimSpace(r.PathValue("id"))
	attachmentID := strings.TrimSpace(r.PathValue("attachmentId"))
	if err := attachments.ValidateIDSegment(sessionID); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_session_id", "invalid session id")
		return
	}
	if err := attachments.ValidateIDSegment(attachmentID); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_attachment_id", "invalid attachment id")
		return
	}

	att, err := s.store.Attachments().GetByID(r.Context(), attachmentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, "attachment_not_found", "attachment not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load attachment")
		return
	}
	// Strictly verify session ownership; return uniform 404 to avoid IDOR existence leaks.
	if att.SessionID != sessionID {
		writeAPIErrorCode(w, http.StatusNotFound, "attachment_not_found", "attachment not found")
		return
	}

	etag := fmt.Sprintf(`"sha256-%s"`, att.SHA256)
	var (
		contentType        string
		contentDisposition string
		serveName          string
	)
	if att.Kind == store.AttachmentKindTextLog {
		contentType = "text/plain; charset=utf-8"
		contentDisposition, serveName = safeLogDownloadDisposition(att.ID, att.OriginalFilename)
	} else {
		ext, extErr := attachments.CanonicalExtensionForMIME(att.MIMEType)
		if extErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "corrupted attachment media type")
			return
		}
		contentType = att.MIMEType
		serveName = att.ID + ext
		contentDisposition = fmt.Sprintf(`inline; filename="%s"`, serveName)
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Disposition", contentDisposition)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("ETag", etag)

	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	rc, err := s.attachments.Open(r.Context(), att.StorageKey)
	if err != nil {
		if errors.Is(err, attachments.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, "attachment_file_missing", "attachment file is missing")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to open attachment")
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Length", strconv.FormatInt(att.SizeBytes, 10))
	http.ServeContent(w, r, serveName, att.CreatedAt, rc)
}

func (s *Server) handlePreviewSessionAttachment(w http.ResponseWriter, r *http.Request) {
	if s.attachments == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, "attachments_unavailable", "attachment storage is not configured")
		return
	}

	sessionID := strings.TrimSpace(r.PathValue("id"))
	attachmentID := strings.TrimSpace(r.PathValue("attachmentId"))
	if err := attachments.ValidateIDSegment(sessionID); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_session_id", "invalid session id")
		return
	}
	if err := attachments.ValidateIDSegment(attachmentID); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_attachment_id", "invalid attachment id")
		return
	}

	startLine := 1
	if rawStart := strings.TrimSpace(r.URL.Query().Get("start_line")); rawStart != "" {
		v, parseErr := strconv.Atoi(rawStart)
		if parseErr != nil || v < 1 {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_preview_params", "start_line must be an integer >= 1")
			return
		}
		startLine = v
	}

	limit := defaultLogPreviewLimit
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		v, parseErr := strconv.Atoi(rawLimit)
		if parseErr != nil || v < 1 || v > maxLogPreviewLimit {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_preview_params", fmt.Sprintf("limit must be an integer between 1 and %d", maxLogPreviewLimit))
			return
		}
		limit = v
	}

	att, err := s.store.Attachments().GetByID(r.Context(), attachmentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, "attachment_not_found", "attachment not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load attachment")
		return
	}
	// Uniform 404 for cross-session access to prevent IDOR existence oracle.
	if att.SessionID != sessionID {
		writeAPIErrorCode(w, http.StatusNotFound, "attachment_not_found", "attachment not found")
		return
	}
	if att.Kind != store.AttachmentKindTextLog {
		writeAPIErrorCode(w, http.StatusBadRequest, "unsupported_attachment_kind", "preview is only supported for text_log attachments")
		return
	}

	rc, err := s.attachments.Open(r.Context(), att.StorageKey)
	if err != nil {
		if errors.Is(err, attachments.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			writeAPIErrorCode(w, http.StatusNotFound, "attachment_file_missing", "attachment file is missing")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to open attachment")
		return
	}
	defer rc.Close()

	var (
		summaryPtr   *attachments.LogSummary
		summaryBytes int
	)
	if trimmedSum := strings.TrimSpace(att.SummaryJSON); trimmedSum != "" && trimmedSum != "{}" && trimmedSum != "null" {
		var parsed attachments.LogSummary
		if unmarshalErr := json.Unmarshal([]byte(trimmedSum), &parsed); unmarshalErr == nil {
			summaryPtr = &parsed
			if rawSum, marshalErr := json.Marshal(summaryPtr); marshalErr == nil {
				summaryBytes = len(rawSum)
			}
		}
	}

	lineBudget := logPreviewMaxResponseBytes - summaryBytes - logPreviewEnvelopeReserveBytes
	if lineBudget < 64*1024 {
		lineBudget = 64 * 1024
	}

	endLimit := startLine + limit - 1
	br := bufio.NewReaderSize(rc, 64*1024)
	lines := make([]LogPreviewLine, 0, min(limit, 64))
	var (
		lineNum       int
		actualEnd     int
		usedBytes     int
		truncated     bool
		hasMoreAfter  bool
		nextStartLine int
	)

	for {
		if err := r.Context().Err(); err != nil {
			writeAPIErrorCode(w, http.StatusRequestTimeout, "request_cancelled", "preview request cancelled")
			return
		}
		lineText, hasLine, readErr := readPreviewStreamLine(br, attachments.MaxLogLineBytes)
		if !hasLine {
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				writeAPIError(w, http.StatusInternalServerError, "failed to read log attachment")
				return
			}
			break
		}
		lineNum++

		if lineNum < startLine {
			continue
		}
		if lineNum > endLimit {
			hasMoreAfter = true
			break
		}

		entry := LogPreviewLine{
			Number: lineNum,
			Text:   lineText,
		}
		rawEntry, marshalErr := json.Marshal(entry)
		if marshalErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode log preview line")
			return
		}
		entryCost := len(rawEntry) + 1
		if len(lines) > 0 && usedBytes+entryCost > lineBudget {
			truncated = true
			nextStartLine = lineNum
			break
		}
		lines = append(lines, entry)
		usedBytes += entryCost
		actualEnd = lineNum
	}

	totalLines := att.LineCount
	if lineNum > totalLines {
		totalLines = lineNum
	}
	if !truncated && hasMoreAfter && actualEnd > 0 {
		nextStartLine = actualEnd + 1
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	writeAPIJSON(w, http.StatusOK, LogAttachmentPreviewResponse{
		AttachmentID:   att.ID,
		SessionID:      att.SessionID,
		Filename:       att.OriginalFilename,
		Encoding:       att.Encoding,
		SizeBytes:      att.SizeBytes,
		TotalLines:     totalLines,
		RedactionCount: att.RedactionCount,
		HydrationMode:  computeLogHydrationMode(att.SizeBytes, totalLines),
		StartLine:      startLine,
		EndLine:        actualEnd,
		ReturnedLines:  len(lines),
		Truncated:      truncated,
		NextStartLine:  nextStartLine,
		Summary:        summaryPtr,
		Lines:          lines,
	})
}

// safeLogDownloadDisposition constructs a strict RFC 6266 Content-Disposition
// attachment header safe against CRLF/quote/semicolon header injection, and
// returns a canonical .log serveName for http.ServeContent.
func safeLogDownloadDisposition(attID, originalFilename string) (disposition string, serveName string) {
	serveName = attID + ".log"

	cleaned := attachments.SanitizeFilename(originalFilename)
	var cleanBuf strings.Builder
	cleanBuf.Grow(len(cleaned))
	for _, r := range cleaned {
		switch r {
		case '"', ';', '\\', '\r', '\n', 0:
			continue
		default:
			cleanBuf.WriteRune(r)
		}
	}
	cleaned = strings.TrimSpace(cleanBuf.String())
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = serveName
	}

	var asciiBuf strings.Builder
	asciiBuf.Grow(len(cleaned))
	hasAlnum := false
	for _, r := range cleaned {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';' && r != '/' && r != '%' {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				hasAlnum = true
			}
			asciiBuf.WriteRune(r)
		} else {
			asciiBuf.WriteByte('_')
		}
	}
	asciiName := strings.TrimSpace(asciiBuf.String())
	if !hasAlnum || asciiName == "" || asciiName == "." || asciiName == ".." {
		asciiName = serveName
	}

	if cleaned != asciiName {
		return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, asciiName, url.PathEscape(cleaned)), serveName
	}
	return fmt.Sprintf(`attachment; filename="%s"`, asciiName), serveName
}

func readPreviewStreamLine(br *bufio.Reader, maxCapture int) (string, bool, error) {
	if maxCapture <= len(logPreviewLineTruncatedSuffix) {
		maxCapture = attachments.MaxLogLineBytes
	}
	var (
		buf      []byte
		hasLine  bool
		overflow bool
	)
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
					overflow = true
				}
			} else {
				overflow = true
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
		return "", hasLine, readErr
	}

	if !hasLine {
		return "", false, io.EOF
	}

	if !overflow {
		if n := len(buf); n > 0 && buf[n-1] == '\n' {
			buf = buf[:n-1]
		}
		if n := len(buf); n > 0 && buf[n-1] == '\r' {
			buf = buf[:n-1]
		}
		return string(buf), true, nil
	}

	limit := maxCapture - len(logPreviewLineTruncatedSuffix)
	if limit > len(buf) {
		limit = len(buf)
	}
	for limit > 0 && !utf8.RuneStart(buf[limit]) {
		limit--
	}
	return string(buf[:limit]) + logPreviewLineTruncatedSuffix, true, nil
}

func (s *Server) handleDeleteSessionAttachment(w http.ResponseWriter, r *http.Request) {
	if s.attachments == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, "attachments_unavailable", "attachment storage is not configured")
		return
	}

	sessionID := strings.TrimSpace(r.PathValue("id"))
	attachmentID := strings.TrimSpace(r.PathValue("attachmentId"))
	if err := attachments.ValidateIDSegment(sessionID); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_session_id", "invalid session id")
		return
	}
	if err := attachments.ValidateIDSegment(attachmentID); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_attachment_id", "invalid attachment id")
		return
	}

	deleted, err := s.store.Attachments().DeleteDraft(r.Context(), sessionID, attachmentID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIErrorCode(w, http.StatusNotFound, "attachment_not_found", "attachment not found")
		case errors.Is(err, store.ErrAttachmentBound):
			writeAPIErrorCode(w, http.StatusConflict, "attachment_already_bound", "bound attachment cannot be deleted")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to delete attachment")
		}
		return
	}

	if rmErr := s.attachments.Delete(context.Background(), deleted.StorageKey); rmErr != nil {
		slog.Warn("failed to remove deleted draft attachment blob; background gc will reconcile",
			"session_id", sessionID,
			"attachment_id", attachmentID,
			"storage_key", deleted.StorageKey,
			"err", rmErr,
		)
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": attachmentID,
	})
}

func (s *Server) defaultSessionVisionSupport(ctx context.Context, sess *store.Session) (bool, error) {
	var provider *store.LLMProvider
	if sess != nil && sess.LLMProviderID != nil && strings.TrimSpace(*sess.LLMProviderID) != "" {
		p, err := s.store.LLMProviders().GetByID(ctx, strings.TrimSpace(*sess.LLMProviderID))
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
		} else {
			provider = p
		}
	}
	if provider == nil {
		p, err := s.store.LLMProviders().GetDefault(ctx)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
		} else {
			provider = p
		}
	}
	if provider == nil {
		return false, nil
	}
	return providers.SupportsVisionForProvider(provider), nil
}

func ifNoneMatchMatches(headerVal, etag string) bool {
	if strings.TrimSpace(headerVal) == "" {
		return false
	}
	for _, token := range strings.Split(headerVal, ",") {
		t := strings.TrimSpace(token)
		if t == "*" || t == etag || strings.TrimPrefix(t, "W/") == etag {
			return true
		}
	}
	return false
}
