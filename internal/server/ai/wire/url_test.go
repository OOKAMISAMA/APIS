package wire

import (
	"errors"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestNormalizeEndpointURL(t *testing.T) {
	tests := []struct {
		name      string
		wireAPI   store.WireAPI
		baseURL   string
		modelID   string
		codexMode bool
		want      string
	}{
		// openai_chat
		{
			name:    "openai_chat standard v1",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "https://api.openai.com/v1",
			want:    "https://api.openai.com/v1/chat/completions",
		},
		{
			name:    "openai_chat trailing slash",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "https://api.openai.com/v1/",
			want:    "https://api.openai.com/v1/chat/completions",
		},
		{
			name:    "openai_chat deepseek root",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "https://api.deepseek.com",
			want:    "https://api.deepseek.com/chat/completions",
		},
		{
			name:    "openai_chat already full endpoint",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "https://proxy.lan/openai/v1/chat/completions",
			want:    "https://proxy.lan/openai/v1/chat/completions",
		},

		// openai_responses (standard)
		{
			name:    "openai_responses standard v1",
			wireAPI: store.WireAPIOpenAIResponses,
			baseURL: "https://api.openai.com/v1",
			want:    "https://api.openai.com/v1/responses",
		},
		{
			name:    "openai_responses already full endpoint",
			wireAPI: store.WireAPIOpenAIResponses,
			baseURL: "https://opencode.ai/zen/go/v1/responses",
			want:    "https://opencode.ai/zen/go/v1/responses",
		},

		// openai_responses (Codex 3 branches)
		{
			name:      "codex branch 3 root backend-api",
			wireAPI:   store.WireAPIOpenAIResponses,
			baseURL:   "https://chatgpt.com/backend-api",
			codexMode: true,
			want:      "https://chatgpt.com/backend-api/codex/responses",
		},
		{
			name:      "codex branch 2 trailing /codex",
			wireAPI:   store.WireAPIOpenAIResponses,
			baseURL:   "https://chatgpt.com/backend-api/codex",
			codexMode: true,
			want:      "https://chatgpt.com/backend-api/codex/responses",
		},
		{
			name:      "codex branch 2 trailing /codex/",
			wireAPI:   store.WireAPIOpenAIResponses,
			baseURL:   "https://chatgpt.com/backend-api/codex/",
			codexMode: true,
			want:      "https://chatgpt.com/backend-api/codex/responses",
		},
		{
			name:      "codex branch 1 already /codex/responses",
			wireAPI:   store.WireAPIOpenAIResponses,
			baseURL:   "https://chatgpt.com/backend-api/codex/responses",
			codexMode: true,
			want:      "https://chatgpt.com/backend-api/codex/responses",
		},

		// anthropic_messages (strictly prevent /v1/v1/messages)
		{
			name:    "anthropic root",
			wireAPI: store.WireAPIAnthropicMessages,
			baseURL: "https://api.anthropic.com",
			want:    "https://api.anthropic.com/v1/messages",
		},
		{
			name:    "anthropic with /v1 does not duplicate v1",
			wireAPI: store.WireAPIAnthropicMessages,
			baseURL: "https://api.anthropic.com/v1",
			want:    "https://api.anthropic.com/v1/messages",
		},
		{
			name:    "anthropic with /v1/ trailing slash",
			wireAPI: store.WireAPIAnthropicMessages,
			baseURL: "https://api.anthropic.com/v1/",
			want:    "https://api.anthropic.com/v1/messages",
		},
		{
			name:    "anthropic opencode subpath without v1",
			wireAPI: store.WireAPIAnthropicMessages,
			baseURL: "https://opencode.ai/zen/go/anthropic",
			want:    "https://opencode.ai/zen/go/anthropic/v1/messages",
		},
		{
			name:    "anthropic opencode subpath with v1",
			wireAPI: store.WireAPIAnthropicMessages,
			baseURL: "https://opencode.ai/zen/go/anthropic/v1",
			want:    "https://opencode.ai/zen/go/anthropic/v1/messages",
		},
		{
			name:    "anthropic already /messages",
			wireAPI: store.WireAPIAnthropicMessages,
			baseURL: "https://proxy.lan/v1/messages",
			want:    "https://proxy.lan/v1/messages",
		},

		// gemini_generate
		{
			name:    "gemini official with v1beta",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://generativelanguage.googleapis.com/v1beta",
			modelID: "gemini-2.5-pro",
			want:    "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name:    "gemini official root auto-appends v1beta",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://generativelanguage.googleapis.com",
			modelID: "gemini-2.5-pro",
			want:    "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name:    "gemini official v1 with models/ prefix deduped",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://generativelanguage.googleapis.com/v1",
			modelID: "models/gemini-2.5-pro",
			want:    "https://generativelanguage.googleapis.com/v1/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name:    "gemini opencode custom proxy with models/ prefix",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://opencode.ai/zen/go/google/v1beta",
			modelID: "models/gemini-3-flash-preview",
			want:    "https://opencode.ai/zen/go/google/v1beta/models/gemini-3-flash-preview:streamGenerateContent?alt=sse",
		},
		{
			name:    "gemini already has streamGenerateContent adds alt=sse",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent",
			modelID: "",
			want:    "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name:    "gemini already has streamGenerateContent and alt=sse",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
			modelID: "gemini-2.5-pro",
			want:    "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name:    "gemini base ends with /models avoids double /models",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://generativelanguage.googleapis.com/v1beta/models",
			modelID: "models/gemini-2.5-pro",
			want:    "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},

		// ollama_chat
		{
			name:    "ollama cloud root",
			wireAPI: store.WireAPIOllamaChat,
			baseURL: "https://ollama.com",
			want:    "https://ollama.com/api/chat",
		},
		{
			name:    "ollama local root",
			wireAPI: store.WireAPIOllamaChat,
			baseURL: "http://127.0.0.1:11434",
			want:    "http://127.0.0.1:11434/api/chat",
		},
		{
			name:    "ollama local strips /v1",
			wireAPI: store.WireAPIOllamaChat,
			baseURL: "http://127.0.0.1:11434/v1",
			want:    "http://127.0.0.1:11434/api/chat",
		},
		{
			name:    "ollama local strips /v1/ with trailing slash",
			wireAPI: store.WireAPIOllamaChat,
			baseURL: "http://127.0.0.1:11434/v1/",
			want:    "http://127.0.0.1:11434/api/chat",
		},
		{
			name:    "ollama already /api/chat",
			wireAPI: store.WireAPIOllamaChat,
			baseURL: "http://127.0.0.1:11434/api/chat",
			want:    "http://127.0.0.1:11434/api/chat",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeEndpointURL(tc.wireAPI, tc.baseURL, tc.modelID, tc.codexMode)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeEndpointURL(%q, %q, %q, %v)\n got: %q\nwant: %q",
					tc.wireAPI, tc.baseURL, tc.modelID, tc.codexMode, got, tc.want)
			}
		})
	}
}

func TestNormalizeEndpointURL_Errors(t *testing.T) {
	tests := []struct {
		name    string
		wireAPI store.WireAPI
		baseURL string
		modelID string
		wantErr error
	}{
		{
			name:    "empty base_url",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "   ",
			wantErr: ErrInvalidEndpoint,
		},
		{
			name:    "unsupported scheme",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "file:///etc/passwd",
			wantErr: ErrInvalidEndpoint,
		},
		{
			name:    "missing host",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "https:///v1",
			wantErr: ErrInvalidEndpoint,
		},
		{
			name:    "userinfo rejected",
			wireAPI: store.WireAPIOpenAIChat,
			baseURL: "https://user:pass@api.openai.com/v1",
			wantErr: ErrInvalidEndpoint,
		},
		{
			name:    "gemini missing model_id",
			wireAPI: store.WireAPIGeminiGenerate,
			baseURL: "https://generativelanguage.googleapis.com/v1beta",
			modelID: "models/",
			wantErr: ErrInvalidEndpoint,
		},
		{
			name:    "unsupported wire api",
			wireAPI: store.WireAPI("unknown_proto"),
			baseURL: "https://api.example.com/v1",
			wantErr: ErrUnsupportedWireAPI,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeEndpointURL(tc.wireAPI, tc.baseURL, tc.modelID, false)
			if err == nil {
				t.Fatalf("expected error %v, got nil", tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error wrapping %v, got %v", tc.wantErr, err)
			}
		})
	}
}
