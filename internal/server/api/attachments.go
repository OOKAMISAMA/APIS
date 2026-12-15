package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const multipartOverheadBytes int64 = 256 * 1024

// AttachmentConfig configures session image attachment storage, quotas, and GC.
type AttachmentConfig struct {
	Store                attachments.AttachmentStore
	Dir                  string
	MaxBytes             int64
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
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	MIMEType  string    `json:"mime_type"`
	Filename  string    `json:"filename,omitempty"`
	SizeBytes int64     `json:"size_bytes"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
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

	if s.cfg.Attachments.VisionSupportChecker != nil {
		supported, verr := s.cfg.Attachments.VisionSupportChecker(r.Context(), sess)
		if verr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to verify model vision capability")
			return
		}
		if !supported {
			writeAPIErrorCode(w, http.StatusBadRequest, "vision_not_supported", "active model does not support image input")
			return
		}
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

	maxBytes := s.attachmentMaxBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+multipartOverheadBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "request must be multipart/form-data")
		return
	}

	var (
		validated    *attachments.ValidatedImage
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
				writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, "attachment_too_large", fmt.Sprintf("attachment exceeds maximum allowed size (%d bytes)", maxBytes))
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
		validated, err = attachments.ValidateImageReader(part, maxBytes)
		_ = part.Close()
		if err != nil {
			switch {
			case errors.Is(err, attachments.ErrTooLarge):
				writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, "attachment_too_large", fmt.Sprintf("attachment exceeds maximum allowed size (%d bytes)", maxBytes))
			case errors.Is(err, attachments.ErrDimensionsExceeded):
				writeAPIErrorCode(w, http.StatusBadRequest, "image_dimensions_exceeded", "image dimensions exceed allowed maximum (8192px edge / 33MP total)")
			case errors.Is(err, attachments.ErrUnsupportedMediaType):
				writeAPIErrorCode(w, http.StatusBadRequest, "unsupported_media_type", "only static PNG, JPEG, and WebP images are supported")
			default:
				writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "failed to read uploaded image")
			}
			return
		}
		break
	}

	if !foundFile || validated == nil {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_multipart", "multipart form must include a 'file' field")
		return
	}

	attID, err := attachments.GenerateAttachmentID()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate attachment id")
		return
	}

	blob, err := s.attachments.Save(r.Context(), sessionID, attID, validated.Extension, bytes.NewReader(validated.Data))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to store attachment")
		return
	}

	now := s.now()
	record := &store.SessionAttachment{
		ID:               attID,
		SessionID:        sessionID,
		Kind:             store.AttachmentKindImage,
		MIMEType:         validated.MIMEType,
		OriginalFilename: origFilename,
		StorageKey:       blob.StorageKey,
		SizeBytes:        blob.SizeBytes,
		Width:            validated.Width,
		Height:           validated.Height,
		SHA256:           blob.SHA256,
		CreatedAt:        now,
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

	writeAPIJSON(w, http.StatusCreated, AttachmentUploadResponse{
		ID:        record.ID,
		SessionID: record.SessionID,
		MIMEType:  record.MIMEType,
		Filename:  record.OriginalFilename,
		SizeBytes: record.SizeBytes,
		Width:     record.Width,
		Height:    record.Height,
		URL:       attachmentDownloadURL(record.SessionID, record.ID),
		CreatedAt: record.CreatedAt,
	})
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

	ext, err := attachments.CanonicalExtensionForMIME(att.MIMEType)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "corrupted attachment media type")
		return
	}

	etag := fmt.Sprintf(`"sha256-%s"`, att.SHA256)
	safeFileName := att.ID + ext

	w.Header().Set("Content-Type", att.MIMEType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, safeFileName))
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
	http.ServeContent(w, r, safeFileName, att.CreatedAt, rc)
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
