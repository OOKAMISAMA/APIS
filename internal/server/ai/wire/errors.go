package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
)

const (
	maxErrorBodyBytes     = netguard.DefaultMaxErrorBodyBytes    // 64 KiB
	maxErrorMessageBytes  = netguard.DefaultMaxErrorMessageBytes // 512 B
	maxErrorMetaFieldSize = 128
)

// Sentinel error categories wrapped by *APIError via Unwrap().
// Callers should inspect error classes with errors.Is(err, wire.ErrAuth) etc.
var (
	ErrAuth               = errors.New("wire: authentication or authorization failed")
	ErrRateLimit          = errors.New("wire: rate limit or quota exceeded")
	ErrContextLength      = errors.New("wire: context length exceeded")
	ErrVisionNotSupported = errors.New("wire: model does not support vision or image input")
	ErrPayloadTooLarge    = errors.New("wire: request payload or image exceeds size limit")
	ErrInvalidRequest     = errors.New("wire: invalid request")
	ErrUpstream           = errors.New("wire: upstream provider error")
)

// APIError represents a normalized, redacted error returned by an upstream LLM API.
type APIError struct {
	StatusCode int
	Kind       error
	Type       string
	Code       string
	Message    string
	PlanType   string
	ResetsAt   int64
}

// Error implements the error interface using only redacted fields.
func (e *APIError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Code != "" {
		return fmt.Sprintf("llm api error (status=%d, code=%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Type != "" {
		return fmt.Sprintf("llm api error (status=%d, type=%s): %s", e.StatusCode, e.Type, e.Message)
	}
	return fmt.Sprintf("llm api error (status=%d): %s", e.StatusCode, e.Message)
}

// Unwrap returns the sentinel error category (ErrAuth, ErrRateLimit, ErrContextLength,
// ErrVisionNotSupported, ErrPayloadTooLarge, ErrInvalidRequest, or ErrUpstream) so
// errors.Is checks work across layers.
func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Kind
}

// NewAPIError constructs a classified, secret-redacted, length-bounded *APIError.
// Useful for both HTTP error responses and in-band SSE error events.
func NewAPIError(statusCode int, errType, errCode, message string) *APIError {
	cleanType := netguard.RedactAndTruncate(strings.TrimSpace(errType), maxErrorMetaFieldSize)
	cleanCode := netguard.RedactAndTruncate(strings.TrimSpace(errCode), maxErrorMetaFieldSize)

	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = http.StatusText(statusCode)
	}
	if msg == "" {
		msg = "upstream provider error"
	}
	cleanMsg := netguard.RedactAndTruncate(msg, maxErrorMessageBytes)
	kind := ClassifyAPIError(statusCode, cleanType, cleanCode, cleanMsg)

	return &APIError{
		StatusCode: statusCode,
		Kind:       kind,
		Type:       cleanType,
		Code:       cleanCode,
		Message:    cleanMsg,
	}
}

type rawAPIErrorObject struct {
	Message  string `json:"message"`
	Type     string `json:"type"`
	Code     any    `json:"code"`
	Status   string `json:"status"`
	PlanType string `json:"plan_type"`
	ResetsAt int64  `json:"resets_at"`
}

type rawAPIErrorEnvelope struct {
	Error   json.RawMessage `json:"error"`
	Message string          `json:"message"`
	Detail  string          `json:"detail"`
	Type    string          `json:"type"`
	Code    any             `json:"code"`
}

// ParseAPIError reads at most 64 KiB from body via io.LimitReader, extracts
// provider-specific error details (OpenAI, Anthropic, Gemini, Ollama, Codex, or
// plain text), forces netguard.RedactSecrets scrubbing, truncates the message
// safely on UTF-8 boundaries to <= 512 bytes, and classifies the error category.
func ParseAPIError(statusCode int, body io.Reader) error {
	var raw []byte
	if body != nil {
		var err error
		raw, err = io.ReadAll(io.LimitReader(body, maxErrorBodyBytes))
		if err != nil {
			return NewAPIError(statusCode, "", "", fmt.Sprintf("failed to read error response: %v", err))
		}
	}

	errType, errCode, msg, planType, resetsAt := extractUpstreamError(raw)
	apiErr := NewAPIError(statusCode, errType, errCode, msg)
	apiErr.PlanType = netguard.RedactAndTruncate(strings.TrimSpace(planType), maxErrorMetaFieldSize)
	apiErr.ResetsAt = resetsAt
	return apiErr
}

func extractUpstreamError(raw []byte) (errType, errCode, msg, planType string, resetsAt int64) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", "", "", 0
	}

	// Gemini streaming errors occasionally arrive wrapped in a 1-element JSON array.
	if trimmed[0] == '[' {
		var arr []json.RawMessage
		if json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0 {
			trimmed = bytes.TrimSpace(arr[0])
		}
	}

	if len(trimmed) > 0 && trimmed[0] == '{' {
		var env rawAPIErrorEnvelope
		if json.Unmarshal(trimmed, &env) == nil {
			errRaw := bytes.TrimSpace(env.Error)
			if len(errRaw) > 0 {
				switch errRaw[0] {
				case '"':
					// Ollama shape: {"error": "model '...' not found"}
					var s string
					if json.Unmarshal(errRaw, &s) == nil && strings.TrimSpace(s) != "" {
						return env.Type, stringifyCode(env.Code), s, "", 0
					}
				case '{':
					// OpenAI / Anthropic / Gemini / Codex shape: {"error": {"message": ..., "type": ..., "code": ...}}
					var obj rawAPIErrorObject
					if json.Unmarshal(errRaw, &obj) == nil {
						t := strings.TrimSpace(obj.Type)
						if t == "" {
							t = strings.TrimSpace(obj.Status)
						}
						if t == "" && env.Type != "error" {
							t = strings.TrimSpace(env.Type)
						}
						c := stringifyCode(obj.Code)
						if c == "" {
							c = strings.TrimSpace(obj.Status)
						}
						m := strings.TrimSpace(obj.Message)
						if m != "" || t != "" || c != "" {
							return t, c, m, obj.PlanType, obj.ResetsAt
						}
					}
				}
			}

			if m := strings.TrimSpace(env.Message); m != "" {
				return env.Type, stringifyCode(env.Code), m, "", 0
			}
			if d := strings.TrimSpace(env.Detail); d != "" {
				return env.Type, stringifyCode(env.Code), d, "", 0
			}
		}
	}

	return "", "", string(trimmed), "", 0
}

func stringifyCode(code any) string {
	if code == nil {
		return ""
	}
	switch v := code.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v))
		}
		return fmt.Sprintf("%g", v)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// ClassifyAPIError maps HTTP status codes and provider error metadata into one
// of the canonical sentinel categories.
func ClassifyAPIError(statusCode int, errType, errCode, message string) error {
	t := strings.ToLower(strings.TrimSpace(errType))
	c := strings.ToLower(strings.TrimSpace(errCode))
	m := strings.ToLower(strings.TrimSpace(message))

	// 1. Authentication / Authorization failures.
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden ||
		isAuthToken(t) || isAuthToken(c) {
		return ErrAuth
	}

	// 2. Rate limit / quota exhaustion.
	if statusCode == http.StatusTooManyRequests ||
		isRateLimitToken(t) || isRateLimitToken(c) {
		return ErrRateLimit
	}

	// 3. Vision / multimodal unsupported (must precede context length and generic 400).
	if isVisionNotSupportedError(t, c, m) {
		return ErrVisionNotSupported
	}

	// 4. Explicit image / HTTP payload size limits (must precede context length so
	// "image exceeds 5 MB maximum" or HTTP 413 payload limits are not misclassified
	// as token-window ErrContextLength).
	if isExplicitPayloadTooLargeError(t, c, m) {
		return ErrPayloadTooLarge
	}

	// 5. Context length / token window overflow (must precede generic 400 invalid_request).
	if isContextLengthError(t, c, m) {
		return ErrContextLength
	}

	// 6. Remaining HTTP 413 responses (e.g. reverse proxy or upstream body size cap)
	// classify as ErrPayloadTooLarge rather than token-window ErrContextLength.
	if statusCode == http.StatusRequestEntityTooLarge {
		return ErrPayloadTooLarge
	}

	// 7. Upstream / transient server errors (including Anthropic 529 overloaded & 408 timeout).
	if statusCode >= 500 || statusCode == http.StatusRequestTimeout {
		return ErrUpstream
	}

	// 8. Client / invalid request errors (400, 404, 422, etc.).
	if (statusCode >= 400 && statusCode < 500) || isInvalidRequestToken(t) || isInvalidRequestToken(c) {
		return ErrInvalidRequest
	}

	return ErrUpstream
}

func isAuthToken(s string) bool {
	switch s {
	case "authentication_error", "permission_error", "invalid_api_key",
		"unauthenticated", "permission_denied", "unauthorized", "forbidden":
		return true
	default:
		return false
	}
}

func isRateLimitToken(s string) bool {
	switch s {
	case "rate_limit_error", "rate_limit_exceeded", "insufficient_quota",
		"usage_limit_reached", "resource_exhausted", "too_many_requests":
		return true
	default:
		return false
	}
}

func isInvalidRequestToken(s string) bool {
	switch s {
	case "invalid_request_error", "invalid_argument", "bad_request", "not_found_error":
		return true
	default:
		return false
	}
}

func isVisionNotSupportedError(errType, errCode, msg string) bool {
	for _, token := range []string{errType, errCode} {
		if strings.Contains(token, "vision_not_supported") ||
			strings.Contains(token, "image_not_supported") ||
			strings.Contains(token, "unsupported_image") {
			return true
		}
	}

	directPhrases := []string{
		"does not support image",
		"doesn't support image",
		"do not support image",
		"not support image",
		"does not support vision",
		"doesn't support vision",
		"vision not supported",
		"vision is not supported",
		"no vision support",
		"image input is not supported",
		"image inputs are not supported",
		"images are not supported",
		"image is not supported",
		"does not support multimodal",
		"doesn't support multimodal",
		"multimodal is not supported",
		"multimodal input is not supported",
		"model is not multimodal",
		"unsupported content type: image",
		"unsupported block type: image",
		"cannot read image",
		"不支持视觉",
		"不支持图片",
		"不支持图像",
		"不支持多模态",
	}
	for _, phrase := range directPhrases {
		if strings.Contains(msg, phrase) {
			return true
		}
	}

	imageKeywords := []string{"image_url", "input_image", "inline_data", "inlinedata"}
	unsupportedHints := []string{"not support", "unsupported", "not allowed", "unknown variant", "invalid content type", "invalid type"}
	for _, kw := range imageKeywords {
		if !strings.Contains(msg, kw) {
			continue
		}
		for _, hint := range unsupportedHints {
			if strings.Contains(msg, hint) {
				return true
			}
		}
	}

	return false
}

func isExplicitPayloadTooLargeError(errType, errCode, msg string) bool {
	// If the error explicitly mentions tokens or context window, let isContextLengthError handle it.
	if strings.Contains(msg, "token") || strings.Contains(msg, "context length") || strings.Contains(msg, "context window") {
		return false
	}
	for _, token := range []string{errType, errCode} {
		if token == "request_too_large" ||
			token == "payload_too_large" ||
			token == "entity_too_large" ||
			strings.Contains(token, "image_too_large") {
			return true
		}
	}
	payloadPhrases := []string{
		"image exceeds",
		"image is too large",
		"image too large",
		"image size exceeds",
		"image data exceeds",
		"payload too large",
		"payload size exceeds",
		"request entity too large",
		"request body too large",
		"body too large",
		"file too large",
		"exceeds the maximum size",
		"request exceeds maximum size",
		"request size exceeds",
	}
	for _, phrase := range payloadPhrases {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

func isContextLengthError(errType, errCode, msg string) bool {
	for _, token := range []string{errType, errCode} {
		if strings.Contains(token, "context_length") ||
			strings.Contains(token, "max_tokens_exceeded") ||
			strings.Contains(token, "string_above_max_length") {
			return true
		}
	}
	contextPhrases := []string{
		"context length",
		"context window",
		"maximum context",
		"too many tokens",
		"prompt is too long",
		"exceeds the maximum number of tokens",
		"input token count exceeds",
		"exceeds the maximum",
		"token limit",
		"input is too long",
		"request too large",
	}
	for _, phrase := range contextPhrases {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}
