package providers

import (
	"bytes"
	"errors"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch5_B2_BuildFromProviderRejectsAPIKeyOriginMismatch(t *testing.T) {
	t.Parallel()

	enc, err := store.NewEncryptor(bytes.Repeat([]byte{0x53}, 32))
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	sealed, err := enc.Encrypt("sk-secret-origin-one")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	factory, err := NewClientFactory(netguard.Config{Policy: netguard.PolicyBalanced}, enc, nil)
	if err != nil {
		t.Fatalf("NewClientFactory: %v", err)
	}
	defer factory.Close()

	// 1. Matching bound_origin succeeds.
	okProvider := &store.LLMProvider{
		ID:                "llm_ok",
		Name:              "Matched",
		ProviderType:      store.ProviderTypeOpenAI,
		WireAPI:           store.WireAPIOpenAIChat,
		AuthType:          store.AuthTypeAPIKey,
		BaseURL:           "https://api.openai.com/v1",
		APIKeyEncrypted:   sealed,
		APIKeyBoundOrigin: store.NormalizeBaseURLOrigin("https://API.OPENAI.COM:443/v1"),
		ModelID:           "gpt-4o",
	}
	if _, err := factory.BuildFromProvider(okProvider); err != nil {
		t.Fatalf("BuildFromProvider with matching bound_origin failed: %v", err)
	}

	// 2. Mismatched bound_origin MUST be refused BEFORE decrypting/sending.
	mismatchProvider := *okProvider
	mismatchProvider.BaseURL = "https://attacker.example/v1"
	if _, err := factory.BuildFromProvider(&mismatchProvider); !errors.Is(err, ErrCredentialOriginMismatch) {
		t.Fatalf("B-2 FAILURE: BuildFromProvider with mismatched bound_origin err=%v, want ErrCredentialOriginMismatch", err)
	}

	// 3. Missing bound_origin on a provider carrying an encrypted key MUST also fail closed.
	unboundProvider := *okProvider
	unboundProvider.APIKeyBoundOrigin = ""
	if _, err := factory.BuildFromProvider(&unboundProvider); !errors.Is(err, ErrCredentialOriginMismatch) {
		t.Fatalf("B-2 FAILURE: BuildFromProvider with empty bound_origin err=%v, want ErrCredentialOriginMismatch", err)
	}
}
