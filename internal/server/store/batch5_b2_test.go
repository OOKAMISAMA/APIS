package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestBatch5_B2_APIKeyBoundOriginMigrationBackfillAndStoreGuards(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_v160.db")

	// Simulate an existing v1.6.0 database migrated only up to version 11 (without api_key_bound_origin).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	// Run migrations 1..11 manually.
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version >= 12 {
			continue
		}
		for i, stmt := range m.stmts {
			if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("apply legacy migration %d stmt %d: %v", m.version, i, err)
			}
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, 1)`, m.version, m.name); err != nil {
			t.Fatalf("record legacy migration %d: %v", m.version, err)
		}
	}
	// Seed one legacy provider WITH an encrypted key and one WITHOUT a key.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO llm_providers (
			id, name, provider_type, wire_api, auth_type, base_url, api_key_encrypted,
			oauth_tokens_encrypted, oauth_account_id, oauth_expires_at, oauth_version,
			model_id, temperature, max_tool_steps, extra_config_json, is_default
		) VALUES
			('llm_legacy_key', 'Legacy Keyed', 'openai', 'openai_chat', 'api_key', 'https://API.Example.COM./v1', 'v1:legacy-cipher', '', '', NULL, 0, 'gpt-4o', 0.1, 15, '{}', 1),
			('llm_legacy_nokey', 'Legacy NoKey', 'ollama_pro', 'ollama_chat', 'none', 'http://127.0.0.1:11434', '', '', '', NULL, 0, 'llama3', 0.1, 15, '{}', 0)
	`); err != nil {
		t.Fatalf("seed legacy providers: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	// Re-open through OpenSQLite -> runs migration 12 and backfills api_key_bound_origin.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrade: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	keyed, err := st.LLMProviders().GetByID(ctx, "llm_legacy_key")
	if err != nil {
		t.Fatalf("GetByID llm_legacy_key: %v", err)
	}
	wantOrigin := "https://api.example.com:443"
	if keyed.APIKeyBoundOrigin != wantOrigin {
		t.Fatalf("B-2 FAILURE: migration v12 backfilled api_key_bound_origin=%q, want %q", keyed.APIKeyBoundOrigin, wantOrigin)
	}

	noKey, err := st.LLMProviders().GetByID(ctx, "llm_legacy_nokey")
	if err != nil {
		t.Fatalf("GetByID llm_legacy_nokey: %v", err)
	}
	if noKey.APIKeyBoundOrigin != "" {
		t.Fatalf("expected empty api_key_bound_origin for keyless provider, got %q", noKey.APIKeyBoundOrigin)
	}

	// Verify store-level invariant: cross-origin UpdateBaseURL=true with UpdateAPIKey=false MUST fail with ErrConflict.
	cross := *keyed
	cross.BaseURL = "https://other.example/v1"
	if err := st.LLMProviders().UpdateConfigAndOAuth(ctx, ProviderConfigUpdateParams{
		Provider:      &cross,
		UpdateBaseURL: true,
		UpdateAPIKey:  false,
		OAuthMutation: ProviderOAuthKeep,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("B-2 FAILURE: cross-origin UpdateBaseURL without UpdateAPIKey err=%v, want ErrConflict", err)
	}

	// Verify metadata-only update (UpdateBaseURL=false, UpdateAPIKey=false) leaves api_key_encrypted & api_key_bound_origin intact.
	meta := *keyed
	meta.Name = "Renamed Safely"
	meta.APIKeyEncrypted = "v1:stale-should-not-be-written"
	if err := st.LLMProviders().UpdateConfigAndOAuth(ctx, ProviderConfigUpdateParams{
		Provider:      &meta,
		UpdateBaseURL: false,
		UpdateAPIKey:  false,
		OAuthMutation: ProviderOAuthKeep,
	}); err != nil {
		t.Fatalf("metadata-only UpdateConfigAndOAuth failed: %v", err)
	}
	afterMeta, err := st.LLMProviders().GetByID(ctx, "llm_legacy_key")
	if err != nil {
		t.Fatalf("GetByID afterMeta: %v", err)
	}
	if afterMeta.Name != "Renamed Safely" || afterMeta.APIKeyEncrypted != "v1:legacy-cipher" || afterMeta.APIKeyBoundOrigin != wantOrigin {
		t.Fatalf("metadata-only edit mutated key columns: %+v", afterMeta)
	}
}
