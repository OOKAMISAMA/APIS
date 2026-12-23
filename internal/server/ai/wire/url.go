package wire

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const geminiOfficialHost = "generativelanguage.googleapis.com"

var (
	// ErrInvalidEndpoint indicates a malformed, unsupported-scheme, or incomplete endpoint URL.
	ErrInvalidEndpoint = errors.New("wire: invalid endpoint url")
	// ErrUnsupportedWireAPI indicates an unrecognized wire protocol identifier.
	ErrUnsupportedWireAPI = errors.New("wire: unsupported wire api")
)

// NormalizeEndpointURL resolves the canonical inference endpoint URL for a
// given wire protocol, user-configured baseURL, modelID, and Codex mode flag,
// strictly implementing docs/designs/design-llm-providers.md Section 3.2(1).
func NormalizeEndpointURL(wireAPI store.WireAPI, baseURL, modelID string, codexMode bool) (string, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return "", fmt.Errorf("normalize endpoint url: empty base_url: %w", ErrInvalidEndpoint)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("normalize endpoint url: parse base_url: %w", ErrInvalidEndpoint)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("normalize endpoint url: unsupported scheme %q: %w", parsed.Scheme, ErrInvalidEndpoint)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", fmt.Errorf("normalize endpoint url: missing host: %w", ErrInvalidEndpoint)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("normalize endpoint url: userinfo not allowed: %w", ErrInvalidEndpoint)
	}

	switch wireAPI {
	case store.WireAPIOpenAIChat:
		base := strings.TrimRight(trimmed, "/")
		if strings.HasSuffix(base, "/chat/completions") {
			return base, nil
		}
		return base + "/chat/completions", nil

	case store.WireAPIOpenAIResponses:
		base := strings.TrimRight(trimmed, "/")
		if codexMode {
			if strings.HasSuffix(base, "/codex/responses") {
				return base, nil
			}
			if strings.HasSuffix(base, "/codex") {
				return base + "/responses", nil
			}
			return base + "/codex/responses", nil
		}
		if strings.HasSuffix(base, "/responses") {
			return base, nil
		}
		return base + "/responses", nil

	case store.WireAPIAnthropicMessages:
		base := strings.TrimRight(trimmed, "/")
		if strings.HasSuffix(base, "/messages") {
			return base, nil
		}
		if strings.HasSuffix(base, "/v1") {
			return base + "/messages", nil
		}
		return base + "/v1/messages", nil

	case store.WireAPIGeminiGenerate:
		return normalizeGeminiURL(parsed, trimmed, modelID)

	case store.WireAPIOllamaChat:
		base := strings.TrimRight(trimmed, "/")
		if strings.HasSuffix(base, "/api/chat") {
			return base, nil
		}
		if strings.HasSuffix(base, "/v1") {
			return strings.TrimSuffix(base, "/v1") + "/api/chat", nil
		}
		return base + "/api/chat", nil

	default:
		return "", fmt.Errorf("normalize endpoint url: %q: %w", wireAPI, ErrUnsupportedWireAPI)
	}
}

func normalizeGeminiURL(parsed *url.URL, rawTrimmed, modelID string) (string, error) {
	if strings.Contains(parsed.Path, ":streamGenerateContent") {
		cp := *parsed
		q := cp.Query()
		q.Set("alt", "sse")
		cp.RawQuery = q.Encode()
		return cp.String(), nil
	}

	cleanModel := strings.TrimSpace(modelID)
	cleanModel = strings.TrimPrefix(cleanModel, "models/")
	cleanModel = strings.TrimSpace(cleanModel)
	if cleanModel == "" {
		return "", fmt.Errorf("normalize gemini endpoint url: empty model_id: %w", ErrInvalidEndpoint)
	}

	// Preserve query parameters if caller passed any on baseURL, but assemble path cleanly
	// so the literal ":streamGenerateContent" suffix is never percent-encoded.
	existingQuery := parsed.Query()
	baseCopy := *parsed
	baseCopy.RawQuery = ""
	baseCopy.Fragment = ""
	base := strings.TrimRight(baseCopy.String(), "/")

	if strings.EqualFold(parsed.Hostname(), geminiOfficialHost) {
		cleanPath := strings.TrimRight(parsed.Path, "/")
		if !hasGeminiVersionSegment(cleanPath) {
			base += "/v1beta"
		}
	}

	var endpoint string
	if strings.HasSuffix(base, "/models") {
		endpoint = base + "/" + url.PathEscape(cleanModel) + ":streamGenerateContent"
	} else {
		endpoint = base + "/models/" + url.PathEscape(cleanModel) + ":streamGenerateContent"
	}

	existingQuery.Set("alt", "sse")
	return endpoint + "?" + existingQuery.Encode(), nil
}

func hasGeminiVersionSegment(cleanPath string) bool {
	if cleanPath == "/v1" || cleanPath == "/v1beta" {
		return true
	}
	if strings.HasSuffix(cleanPath, "/v1") || strings.HasSuffix(cleanPath, "/v1beta") {
		return true
	}
	if strings.Contains(cleanPath, "/v1/") || strings.Contains(cleanPath, "/v1beta/") {
		return true
	}
	return false
}
