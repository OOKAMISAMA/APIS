package wire

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseAPIError_ClassificationsAcrossProviders(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantKind   error
		wantSubstr string
	}{
		{
			name:       "openai 401 auth",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`,
			wantKind:   ErrAuth,
			wantSubstr: "Incorrect API key provided",
		},
		{
			name:       "anthropic 403 auth",
			statusCode: http.StatusForbidden,
			body:       `{"type":"error","error":{"type":"permission_error","message":"forbidden workspace"}}`,
			wantKind:   ErrAuth,
			wantSubstr: "forbidden workspace",
		},
		{
			name:       "codex 429 rate limit with plan metadata",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"message":"Usage limit reached","type":"usage_limit_reached","plan_type":"plus","resets_at":1733300000}}`,
			wantKind:   ErrRateLimit,
			wantSubstr: "Usage limit reached",
		},
		{
			name:       "gemini array-wrapped resource exhausted",
			statusCode: http.StatusTooManyRequests,
			body:       `[{"error":{"code":429,"message":"Quota exceeded for model","status":"RESOURCE_EXHAUSTED"}}]`,
			wantKind:   ErrRateLimit,
			wantSubstr: "Quota exceeded for model",
		},
		{
			name:       "openai 400 context length exceeded",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"This model's maximum context length is 128000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			wantKind:   ErrContextLength,
			wantSubstr: "maximum context length",
		},
		{
			name:       "anthropic 400 prompt too long",
			statusCode: http.StatusBadRequest,
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
			wantKind:   ErrContextLength,
			wantSubstr: "prompt is too long",
		},
		{
			name:       "ollama string error 404 invalid request",
			statusCode: http.StatusNotFound,
			body:       `{"error":"model 'qwen3-coder' not found"}`,
			wantKind:   ErrInvalidRequest,
			wantSubstr: "model 'qwen3-coder' not found",
		},
		{
			name:       "anthropic 529 overloaded upstream",
			statusCode: 529,
			body:       `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			wantKind:   ErrUpstream,
			wantSubstr: "Overloaded",
		},
		{
			name:       "empty body falls back to HTTP status text",
			statusCode: http.StatusBadGateway,
			body:       "",
			wantKind:   ErrUpstream,
			wantSubstr: "Bad Gateway",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ParseAPIError(tc.statusCode, strings.NewReader(tc.body))
			if err == nil {
				t.Fatalf("expected non-nil error")
			}
			if !errors.Is(err, tc.wantKind) {
				t.Fatalf("expected errors.Is(err, %v) to be true, got %v", tc.wantKind, err)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError via errors.As, got %T", err)
			}
			if apiErr.StatusCode != tc.statusCode {
				t.Fatalf("expected status %d, got %d", tc.statusCode, apiErr.StatusCode)
			}
			if !strings.Contains(apiErr.Message, tc.wantSubstr) {
				t.Fatalf("expected message containing %q, got %q", tc.wantSubstr, apiErr.Message)
			}
		})
	}
}

func TestParseAPIError_RedactsSecretsAndTruncatesTo512Bytes(t *testing.T) {
	fakeOpenAIKey := "sk-test-fake-0000111122223333"
	fakeAnthropicKey := "sk-ant-test-fake-444455556666"
	fakeGoogleKey := "AIzaTestFakeKey0000111122223333"
	fakeJWT := "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ0ZXN0In0.fakesig123456"
	fakeBearer := "Bearer fake-bearer-token-9999"

	body := `{"error":{"message":"upstream echoed ` +
		fakeOpenAIKey + ` and ` +
		fakeAnthropicKey + ` and ` +
		fakeGoogleKey + ` and ` +
		fakeJWT + ` and ` +
		fakeBearer + ` ` +
		strings.Repeat("中文日志截断测试", 100) +
		`","type":"authentication_error","code":"invalid_api_key"}}`

	err := ParseAPIError(http.StatusUnauthorized, strings.NewReader(body))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T", err)
	}
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}

	// Verify all fake secrets were scrubbed.
	for _, secret := range []string{fakeOpenAIKey, fakeAnthropicKey, fakeGoogleKey, fakeJWT, "fake-bearer-token-9999"} {
		if strings.Contains(apiErr.Message, secret) || strings.Contains(apiErr.Error(), secret) {
			t.Fatalf("secret %q leaked in parsed APIError: %q", secret, apiErr.Error())
		}
	}
	if !strings.Contains(apiErr.Message, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in message, got %q", apiErr.Message)
	}

	// Verify UTF-8-safe truncation to <= 512 bytes.
	if len(apiErr.Message) > 512 {
		t.Fatalf("expected message <= 512 bytes, got %d bytes", len(apiErr.Message))
	}
	if !utf8.ValidString(apiErr.Message) {
		t.Fatalf("truncated message is not valid UTF-8: %q", apiErr.Message)
	}
	if !strings.HasSuffix(apiErr.Message, "...") {
		t.Fatalf("expected truncated message to end with ellipsis, got %q", apiErr.Message)
	}
}

func TestParseAPIError_LimitsBodyReadTo64KiB(t *testing.T) {
	// Construct a > 128 KiB body with a unique marker past 64 KiB to prove LimitReader stops at 64 KiB.
	hugeBody := strings.Repeat("A", 70*1024) + "SHOULD_NEVER_BE_READ"
	err := ParseAPIError(http.StatusInternalServerError, strings.NewReader(hugeBody))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T", err)
	}
	if !errors.Is(err, ErrUpstream) {
		t.Fatalf("expected ErrUpstream, got %v", err)
	}
	if strings.Contains(apiErr.Message, "SHOULD_NEVER_BE_READ") {
		t.Fatalf("reader exceeded 64 KiB limit")
	}
	if len(apiErr.Message) > 512 {
		t.Fatalf("expected message <= 512 bytes, got %d", len(apiErr.Message))
	}
}

func TestParseAPIError_CodexRateLimitMetadata(t *testing.T) {
	body := `{"error":{"message":"You've hit your usage limit.","type":"usage_limit_reached","plan_type":"pro","resets_at":1764840000}}`
	err := ParseAPIError(http.StatusTooManyRequests, strings.NewReader(body))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T", err)
	}
	if !errors.Is(err, ErrRateLimit) {
		t.Fatalf("expected ErrRateLimit, got %v", err)
	}
	if apiErr.PlanType != "pro" || apiErr.ResetsAt != 1764840000 {
		t.Fatalf("unexpected codex rate limit metadata: plan=%q resets_at=%d", apiErr.PlanType, apiErr.ResetsAt)
	}
}
