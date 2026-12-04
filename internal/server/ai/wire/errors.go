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
	ErrAuth           = errors.New("wire: authentication or authorization failed")
	ErrRateLimit      = errors.New("wire: rate limit or quota exceeded")
	ErrContextLength  = errors.New("wire: context length exceeded")
	ErrInvalidRequest = errors.New("wire: invalid request")
	ErrUpstream       = errors.New("wire: upstream provider error")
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
// ErrInvalidRequest, or ErrUpstream) so errors.Is checks work across layers.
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
// of the 5 canonical sentinel categories.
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

	// 3. Context length overflow (must precede generic 400 invalid_request).
	if statusCode == http.StatusRequestEntityTooLarge ||
		isContextLengthError(t, c, m) {
		return ErrContextLength
	}

	// 4. Upstream / transient server errors (including Anthropic 529 overloaded & 408 timeout).
	if statusCode >= 500 || statusCode == http.StatusRequestTimeout {
		return ErrUpstream
	}

	// 5. Client / invalid request errors (400, 404, 422, etc.).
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
