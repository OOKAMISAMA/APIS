package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSEC07_LLMProvider_UpdateConfigPreservesOAuth_And_UpdateOAuthTokensCAS(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	exp1 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	p := &LLMProvider{
		ID:                   "llm_cas_1",
		Name:                 "Codex Initial",
		ProviderType:         ProviderTypeCodex,
		WireAPI:              WireAPIOpenAIResponses,
		AuthType:             AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api/codex",
		OAuthTokensEncrypted: "v1:tok-initial",
		OAuthAccountID:       "acct_initial_0001",
		OAuthExpiresAt:       &exp1,
		ModelID:              "gpt-5-codex",
		Temperature:          0.1,
		MaxToolSteps:         15,
		ExtraConfigJSON:      "{}",
	}
	if err := s.LLMProviders().Create(ctx, p); err != nil {
		t.Fatalf("Create provider: %v", err)
	}

	// Simulate editing provider metadata from an old snapshot while OAuth tokens were revoked/refreshed concurrently.
	staleSnapshot, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}

	// Concurrent revoke clears OAuth tokens and bumps oauth_version.
	if err := s.LLMProviders().UpdateOAuthTokens(ctx, p.ID, "", "", nil); err != nil {
		t.Fatalf("UpdateOAuthTokens revoke: %v", err)
	}

	// Editing name/model via UpdateConfig with staleSnapshot MUST NOT write back old OAuth tokens.
	staleSnapshot.Name = "Codex Renamed"
	staleSnapshot.ModelID = "gpt-5.1-codex"
	if err := s.LLMProviders().UpdateConfig(ctx, staleSnapshot); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	afterConfig, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID after UpdateConfig: %v", err)
	}
	if afterConfig.Name != "Codex Renamed" || afterConfig.ModelID != "gpt-5.1-codex" {
		t.Fatalf("UpdateConfig did not update metadata: %+v", afterConfig)
	}
	if afterConfig.OAuthTokensEncrypted != "" || afterConfig.OAuthAccountID != "" || afterConfig.OAuthExpiresAt != nil {
		t.Fatalf("UpdateConfig clobbered revoked OAuth state: %+v", afterConfig)
	}
	if afterConfig.OAuthVersion != 1 {
		t.Fatalf("expected OAuthVersion=1 after revoke, got %d", afterConfig.OAuthVersion)
	}

	// CAS refresh with stale version=0 and stale ciphertext MUST fail with ErrConflict.
	exp2 := exp1.Add(time.Hour)
	if _, err := s.LLMProviders().UpdateOAuthTokensCAS(ctx, p.ID, 0, "v1:tok-initial", "v1:resurrected", "acct_initial_0001", &exp2); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale CAS err = %v, want ErrConflict", err)
	}

	// Re-connect OAuth, then CAS with matching version & ciphertext succeeds.
	if err := s.LLMProviders().UpdateOAuthTokens(ctx, p.ID, "v1:tok-v2", "acct_v2_0002", &exp1); err != nil {
		t.Fatalf("UpdateOAuthTokens v2: %v", err)
	}
	cur, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID v2: %v", err)
	}
	newVer, err := s.LLMProviders().UpdateOAuthTokensCAS(ctx, p.ID, cur.OAuthVersion, cur.OAuthTokensEncrypted, "v1:tok-v3", "acct_v2_0002", &exp2)
	if err != nil {
		t.Fatalf("matching CAS failed: %v", err)
	}
	if newVer != cur.OAuthVersion+1 {
		t.Fatalf("newVer = %d, want %d", newVer, cur.OAuthVersion+1)
	}
}

func TestBUG03_SessionUpdateDoesNotOverwriteDisabledAutoMode(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	future := now.Add(30 * time.Minute)
	sess := &Session{
		ID:            "sess_bug03",
		Title:         "Auto Mode Race",
		TitleSource:   SessionTitleSourceManual,
		AutoModeUntil: &future,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("Create session: %v", err)
	}

	// Simulate PATCH request reading a stale session snapshot while auto_mode_until is active.
	staleSnap, err := s.Sessions().GetByID(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetByID stale: %v", err)
	}

	// Meanwhile, user disables auto mode in DB.
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET auto_mode_until = NULL, updated_at = ? WHERE id = ?`, now.Add(time.Second).UnixMilli(), sess.ID); err != nil {
		t.Fatalf("disable auto mode in DB: %v", err)
	}

	// Stale PATCH finishes Update(staleSnap) with a new title.
	staleSnap.Title = "Renamed Session"
	staleSnap.TitleSource = SessionTitleSourceManual
	staleSnap.UpdatedAt = now.Add(2 * time.Second)
	if err := s.Sessions().Update(ctx, staleSnap); err != nil {
		t.Fatalf("Update(staleSnap): %v", err)
	}

	got, err := s.Sessions().GetByID(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetByID after Update: %v", err)
	}
	if got.Title != "Renamed Session" {
		t.Fatalf("expected title updated to Renamed Session, got %q", got.Title)
	}
	if got.AutoModeUntil != nil {
		t.Fatalf("BUG-03 reproduced: stale Session.Update resurrected disabled auto_mode_until=%v", *got.AutoModeUntil)
	}
}

func TestBUG01_SameMillisecondMessageOrderPreservesInsertionSeq(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	sameMs := time.Date(2026, 12, 22, 10, 0, 0, 123000000, time.UTC)
	sess := &Session{
		ID:        "sess_bug01",
		Title:     "Same MS Order",
		CreatedAt: sameMs,
		UpdatedAt: sameMs,
	}
	if err := s.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("Create session: %v", err)
	}

	// Deliberately assign lexicographically LARGER ID to assistant than tool at the exact same millisecond.
	assistantMsg := &Message{
		ID:            "msg_ffff_assistant",
		SessionID:     sess.ID,
		Role:          RoleAssistant,
		Content:       "",
		ToolCallsJSON: `[{"id":"tc_1","type":"function","function":{"name":"execute_command","arguments":"{}"}}]`,
		CreatedAt:     sameMs,
	}
	toolMsg := &Message{
		ID:            "msg_0000_tool",
		SessionID:     sess.ID,
		Role:          RoleTool,
		Content:       "fast fail: node offline",
		ToolCallsJSON: `{"tool_call_id":"tc_1","name":"execute_command"}`,
		CreatedAt:     sameMs,
	}

	if err := s.Messages().Create(ctx, assistantMsg); err != nil {
		t.Fatalf("Create assistantMsg: %v", err)
	}
	if err := s.Messages().Create(ctx, toolMsg); err != nil {
		t.Fatalf("Create toolMsg: %v", err)
	}

	msgs, err := s.Messages().ListBySession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	if msgs[0].ID != assistantMsg.ID || msgs[1].ID != toolMsg.ID {
		t.Fatalf("BUG-01 reproduced: same-ms ordering inverted! got [%s (%s), %s (%s)], want [%s, %s]",
			msgs[0].ID, msgs[0].Role, msgs[1].ID, msgs[1].Role, assistantMsg.ID, toolMsg.ID)
	}
	if msgs[0].Seq <= 0 || msgs[1].Seq <= msgs[0].Seq {
		t.Fatalf("expected strictly increasing positive Seq, got [%d, %d]", msgs[0].Seq, msgs[1].Seq)
	}
}

func TestMigration010_UpgradeFromSchemaV9PreservesDataAndBackfillsSeq(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_v9.db")

	// Open raw SQLite and apply only migrations 1..9 to simulate an existing v1.6.0 database.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		t.Fatalf("pragma foreign_keys: %v", err)
	}
	legacyStore := &SQLiteStore{db: db}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version >= 10 {
			continue
		}
		for _, stmt := range m.stmts {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("apply v%d stmt: %v", m.version, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, 1000); err != nil {
			t.Fatalf("record v%d: %v", m.version, err)
		}
	}

	// Seed pre-v10 rows: provider, session, and two same-ms messages where assistant has larger ID than tool.
	sameMS := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := db.ExecContext(ctx, `INSERT INTO llm_providers(id, name, base_url, api_key_encrypted, model_id) VALUES ('p_legacy', 'Legacy', 'https://api.openai.com/v1', 'v1:enc', 'gpt-4o')`); err != nil {
		t.Fatalf("seed legacy provider: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions(id, title, created_at, updated_at) VALUES ('s_legacy', 'Legacy Session', ?, ?)`, sameMS, sameMS); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(id, session_id, role, content, created_at) VALUES ('msg_zzzz_asst', 's_legacy', 'assistant', 'calling tool', ?)`, sameMS); err != nil {
		t.Fatalf("seed legacy assistant msg: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(id, session_id, role, content, created_at) VALUES ('msg_aaaa_tool', 's_legacy', 'tool', 'tool result', ?)`, sameMS); err != nil {
		t.Fatalf("seed legacy tool msg: %v", err)
	}
	_ = legacyStore.Close()

	// Re-open with OpenSQLite which runs pending migration 010 automatically.
	upgraded, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrade v9->v10: %v", err)
	}
	defer upgraded.Close()

	// Verify provider upgraded cleanly with oauth_version=0.
	p, err := upgraded.LLMProviders().GetByID(ctx, "p_legacy")
	if err != nil {
		t.Fatalf("GetByID legacy provider: %v", err)
	}
	if p.OAuthVersion != 0 || p.Name != "Legacy" {
		t.Fatalf("unexpected upgraded provider: %+v", p)
	}

	// Verify session upgraded cleanly with scope_generation=0.
	sess, err := upgraded.Sessions().GetByID(ctx, "s_legacy")
	if err != nil {
		t.Fatalf("GetByID legacy session: %v", err)
	}
	if sess.ScopeGeneration != 0 || sess.Title != "Legacy Session" {
		t.Fatalf("unexpected upgraded session: %+v", sess)
	}

	// Verify backfilled seq preserves original insertion order even at the same millisecond.
	msgs, err := upgraded.Messages().ListBySession(ctx, "s_legacy")
	if err != nil {
		t.Fatalf("ListBySession legacy: %v", err)
	}
	if len(msgs) != 2 || msgs[0].ID != "msg_zzzz_asst" || msgs[1].ID != "msg_aaaa_tool" {
		t.Fatalf("unexpected upgraded message order: %+v", msgs)
	}
	if msgs[0].Seq != 1 || msgs[1].Seq != 2 {
		t.Fatalf("unexpected backfilled seqs: [%d, %d]", msgs[0].Seq, msgs[1].Seq)
	}
}
