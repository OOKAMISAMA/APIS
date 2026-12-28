package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func openTestSQLiteAtV19(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v19 sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)

	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign_keys on v19 db: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}

	tmpStore := &SQLiteStore{db: rawDB}
	for _, m := range schemaMigrations {
		if m.version >= 20 {
			continue
		}
		if m.disableForeignKeys {
			if err := tmpStore.applyMigrationWithoutForeignKeys(ctx, m); err != nil {
				_ = rawDB.Close()
				t.Fatalf("apply v%d (%s) without fk: %v", m.version, m.name, err)
			}
			continue
		}
		if err := tmpStore.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			return execMigrationTx(ctx, tx, m)
		}); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply v%d (%s): %v", m.version, m.name, err)
		}
	}
	return rawDB
}

var expectedMigration020Indexes = []string{
	"idx_llm_usage_events_created_at",
	"idx_llm_usage_events_session",
	"idx_llm_usage_events_triage",
	"idx_llm_usage_events_cron",
	"idx_llm_usage_events_date_dims",
	"idx_llm_usage_daily_provider",
	"idx_llm_usage_daily_purpose",
}

func TestMigration020_FreshDBSchemaIndexesAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite(:memory:) failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	var (
		migName   string
		appliedAt int64
	)
	if err := st.db.QueryRowContext(
		ctx,
		`SELECT name, applied_at FROM schema_migrations WHERE version = 20`,
	).Scan(&migName, &appliedAt); err != nil {
		t.Fatalf("query migration 20: %v", err)
	}
	if migName != "020_token_usage_ledger" {
		t.Fatalf("migration 20 name = %q, want 020_token_usage_ledger", migName)
	}
	if appliedAt < 1_700_000_000_000 {
		t.Fatalf("migration 20 applied_at = %d, want UTC Unix ms", appliedAt)
	}

	for _, table := range []string{"llm_usage_events", "llm_usage_daily"} {
		var name string
		if err := st.db.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&name); err != nil {
			t.Fatalf("expected table %q to exist: %v", table, err)
		}
	}

	for _, idx := range expectedMigration020Indexes {
		var name string
		if err := st.db.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idx,
		).Scan(&name); err != nil {
			t.Fatalf("expected index %q to exist: %v", idx, err)
		}
	}

	// Re-running Migrate multiple times must be strictly idempotent.
	for i := 0; i < 2; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("repeated Migrate call %d failed: %v", i+1, err)
		}
	}
}

func TestMigration020_V19ToV20UpgradeAndCheckConstraints(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v19_to_v20.db")

	rawDB := openTestSQLiteAtV19(t, dbPath)
	base := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	baseMS := base.UnixMilli()

	// Seed existing v19 session, message, and both image & text_log attachments.
	seedStmts := []string{
		fmt.Sprintf(`INSERT INTO sessions (id, title, title_source, created_at, updated_at) VALUES ('sess_v19', 'Legacy V19 Session', 'manual', %d, %d)`, baseMS, baseMS),
		fmt.Sprintf(`INSERT INTO messages (id, session_id, role, content, seq, created_at) VALUES ('msg_v19_1', 'sess_v19', 'user', 'Check nginx logs', 1, %d)`, baseMS+100),
		fmt.Sprintf(`INSERT INTO session_attachments (
			id, session_id, message_id, kind, mime_type, original_filename,
			storage_key, size_bytes, width, height, encoding, line_count, redaction_count, summary_json, sha256, created_at, bound_at
		) VALUES (
			'att_v19_log', 'sess_v19', 'msg_v19_1', 'text_log', 'text/plain', 'nginx.log',
			'sess_v19/att_v19_log.log', 4096, 0, 0, 'utf-8', 120, 2, '{"lines":120}', 'sha_log_v19', %d, %d
		)`, baseMS+50, baseMS+100),
	}
	for i, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v19 stmt %d: %v", i, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v19 db: %v", err)
	}

	// Upgrade v19 -> v20 via OpenSQLite.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v19 -> v20 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify migration 20 recorded and all 7 indexes exist.
	var migName string
	if err := st.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 20`).Scan(&migName); err != nil {
		t.Fatalf("query migration 20: %v", err)
	}
	if migName != "020_token_usage_ledger" {
		t.Fatalf("migration 20 name = %q, want 020_token_usage_ledger", migName)
	}
	for _, idx := range expectedMigration020Indexes {
		var name string
		if err := st.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Fatalf("expected index %q after v19->v20 upgrade: %v", idx, err)
		}
	}

	// Verify foreign keys remain enabled and healthy.
	var fkEnabled int
	if err := st.db.QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&fkEnabled); err != nil {
		t.Fatalf("query pragma foreign_keys: %v", err)
	}
	if fkEnabled != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fkEnabled)
	}
	fkRows, err := st.db.QueryContext(ctx, `PRAGMA foreign_key_check;`)
	if err != nil {
		t.Fatalf("query pragma foreign_key_check: %v", err)
	}
	fkViolations := 0
	for fkRows.Next() {
		fkViolations++
	}
	_ = fkRows.Close()
	if fkViolations != 0 {
		t.Fatalf("PRAGMA foreign_key_check returned %d rows, want 0", fkViolations)
	}

	// Verify existing v19 session and attachment data survived intact.
	sess, err := st.Sessions().GetByID(ctx, "sess_v19")
	if err != nil {
		t.Fatalf("GetByID sess_v19: %v", err)
	}
	if sess.Title != "Legacy V19 Session" {
		t.Fatalf("legacy session title = %q, want Legacy V19 Session", sess.Title)
	}
	att, err := st.Attachments().GetByID(ctx, "att_v19_log")
	if err != nil {
		t.Fatalf("GetByID att_v19_log: %v", err)
	}
	if att.Kind != AttachmentKindTextLog || att.LineCount != 120 || att.RedactionCount != 2 {
		t.Fatalf("legacy v19 attachment altered: %+v", att)
	}

	// Verify new ledger tables accept normal reads/writes after upgrade.
	if err := st.TokenUsage().RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID:                  "usg_upgrade_ok",
			CreatedAt:           base,
			Purpose:             UsagePurposeChat,
			SessionID:           "sess_v19",
			ActorType:           UsageActorUser,
			ProviderID:          "prov_1",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-5",
			UncachedInputTokens: 300,
			CacheReadTokens:     700,
			OutputTokens:        200,
			ReasoningTokens:     50,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
			LatencyMS:           450,
		},
	}); err != nil {
		t.Fatalf("RecordBatch after v19->v20 upgrade failed: %v", err)
	}
	page, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{SessionID: "sess_v19"})
	if err != nil {
		t.Fatalf("ListEvents after upgrade failed: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].TotalTokens != 1200 {
		t.Fatalf("unexpected events after upgrade: total=%d items=%+v", page.Total, page.Items)
	}

	// Verify database-level CHECK constraints directly via SQL.
	badSQLInserts := []struct {
		name string
		sql  string
	}{
		{
			name: "invalid_purpose",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, usage_status, outcome
			) VALUES ('chk_purpose', %d, '2026-12-28', 'marketing', 'exact', 'completed')`, baseMS),
		},
		{
			name: "invalid_usage_status",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, usage_status, outcome
			) VALUES ('chk_status', %d, '2026-12-28', 'chat', 'estimated', 'completed')`, baseMS),
		},
		{
			name: "invalid_outcome",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, usage_status, outcome
			) VALUES ('chk_outcome', %d, '2026-12-28', 'chat', 'exact', 'timeout')`, baseMS),
		},
		{
			name: "invalid_actor_type",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, actor_type, usage_status, outcome
			) VALUES ('chk_actor', %d, '2026-12-28', 'chat', 'anonymous', 'exact', 'completed')`, baseMS),
		},
		{
			name: "negative_uncached_input",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, uncached_input_tokens, usage_status, outcome
			) VALUES ('chk_neg_in', %d, '2026-12-28', 'chat', -1, 'exact', 'completed')`, baseMS),
		},
		{
			name: "negative_cache_read",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, cache_read_tokens, usage_status, outcome
			) VALUES ('chk_neg_cr', %d, '2026-12-28', 'chat', -5, 'exact', 'completed')`, baseMS),
		},
		{
			name: "negative_cache_write",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, cache_write_tokens, usage_status, outcome
			) VALUES ('chk_neg_cw', %d, '2026-12-28', 'chat', -2, 'exact', 'completed')`, baseMS),
		},
		{
			name: "negative_output",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, output_tokens, usage_status, outcome
			) VALUES ('chk_neg_out', %d, '2026-12-28', 'chat', -10, 'exact', 'completed')`, baseMS),
		},
		{
			name: "negative_total",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, total_tokens, usage_status, outcome
			) VALUES ('chk_neg_tot', %d, '2026-12-28', 'chat', -1, 'exact', 'completed')`, baseMS),
		},
		{
			name: "reasoning_exceeds_output",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, output_tokens, reasoning_tokens, usage_status, outcome
			) VALUES ('chk_reason_gt_out', %d, '2026-12-28', 'chat', 100, 101, 'exact', 'completed')`, baseMS),
		},
		{
			name: "invalid_affinity_hit",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, affinity_hit, usage_status, outcome
			) VALUES ('chk_affinity', %d, '2026-12-28', 'chat', 2, 'exact', 'completed')`, baseMS),
		},
		{
			name: "negative_latency",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, latency_ms, usage_status, outcome
			) VALUES ('chk_latency', %d, '2026-12-28', 'chat', -10, 'exact', 'completed')`, baseMS),
		},
		{
			name: "daily_negative_request_count",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_daily (
				usage_date, provider_id, model_id, purpose, request_count, updated_at
			) VALUES ('2026-12-28', 'p1', 'm1', 'chat', -1, %d)`, baseMS),
		},
		{
			name: "daily_negative_total_tokens",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_daily (
				usage_date, provider_id, model_id, purpose, total_tokens, updated_at
			) VALUES ('2026-12-28', 'p1', 'm1', 'chat', -5, %d)`, baseMS),
		},
	}

	for _, tc := range badSQLInserts {
		if _, err := st.db.ExecContext(ctx, tc.sql); err == nil {
			t.Errorf("CHECK constraint %s: expected SQLite error, got nil", tc.name)
		}
	}
}
