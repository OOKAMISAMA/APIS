package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestSQLiteAtV20(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v20 sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)

	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign_keys on v20 db: %v", err)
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
		if m.version >= 21 {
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

var expectedMigration021Indexes = []string{
	"idx_tool_usage_events_day_origin",
	"idx_tool_usage_events_occurred_at",
	"idx_tool_usage_events_session",
	"idx_tool_usage_events_cmd_status",
	"idx_tool_usage_events_day_duration",
	"idx_tool_usage_daily_day_cat",
	"idx_tool_usage_daily_node",
}

func TestMigration021_FreshDBSchemaIndexesAndIdempotency(t *testing.T) {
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
		`SELECT name, applied_at FROM schema_migrations WHERE version = 21`,
	).Scan(&migName, &appliedAt); err != nil {
		t.Fatalf("query migration 21: %v", err)
	}
	if migName != "021_tool_usage_analytics" {
		t.Fatalf("migration 21 name = %q, want 021_tool_usage_analytics", migName)
	}
	if appliedAt < 1_700_000_000_000 {
		t.Fatalf("migration 21 applied_at = %d, want UTC Unix ms", appliedAt)
	}

	for _, table := range []string{"tool_usage_events", "tool_usage_daily"} {
		var name, ddl string
		if err := st.db.QueryRowContext(
			ctx,
			`SELECT name, sql FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&name, &ddl); err != nil {
			t.Fatalf("expected table %q to exist: %v", table, err)
		}
		if table == "tool_usage_daily" && !strings.Contains(strings.ToUpper(ddl), "WITHOUT ROWID") {
			t.Fatalf("tool_usage_daily DDL missing WITHOUT ROWID: %s", ddl)
		}
	}

	for _, idx := range expectedMigration021Indexes {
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

func TestMigration021_V20ToV21UpgradeAndCheckConstraints(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v20_to_v21.db")

	rawDB := openTestSQLiteAtV20(t, dbPath)
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	baseMS := base.UnixMilli()

	// Seed existing v20 session, node, and token usage ledger rows.
	seedStmts := []string{
		fmt.Sprintf(`INSERT INTO nodes (id, name, secret_hash, created_at) VALUES ('node_v20', 'prod-api-01', 'hash_v20', %d)`, baseMS),
		fmt.Sprintf(`INSERT INTO sessions (id, title, title_source, created_at, updated_at) VALUES ('sess_v20', 'Legacy V20 Session', 'manual', %d, %d)`, baseMS, baseMS),
		fmt.Sprintf(`INSERT INTO llm_usage_events (
			id, created_at, usage_date, purpose, session_id, actor_type, provider_id, model_id,
			uncached_input_tokens, cache_read_tokens, output_tokens, total_tokens,
			usage_status, outcome, affinity_hit, latency_ms
		) VALUES (
			'usg_v20_1', %d, '2026-12-28', 'chat', 'sess_v20', 'user', 'p1', 'gpt-5',
			200, 800, 100, 1100, 'exact', 'completed', 1, 350
		)`, baseMS),
	}
	for i, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v20 stmt %d: %v", i, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v20 db: %v", err)
	}

	// Upgrade v20 -> v21 via OpenSQLite.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v20 -> v21 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify migration 21 recorded and all 6 indexes exist.
	var migName string
	if err := st.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 21`).Scan(&migName); err != nil {
		t.Fatalf("query migration 21: %v", err)
	}
	if migName != "021_tool_usage_analytics" {
		t.Fatalf("migration 21 name = %q, want 021_tool_usage_analytics", migName)
	}
	for _, idx := range expectedMigration021Indexes {
		var name string
		if err := st.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Fatalf("expected index %q after v20->v21 upgrade: %v", idx, err)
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

	// Verify existing v20 data survived intact.
	page, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{SessionID: "sess_v20"})
	if err != nil {
		t.Fatalf("ListEvents after v20->v21 upgrade: %v", err)
	}
	if page.Total != 1 || page.Items[0].ID != "usg_v20_1" {
		t.Fatalf("existing v20 token usage event altered: %+v", page)
	}

	// Verify new tool usage tables accept normal writes and reads after upgrade.
	exitZero := 0
	if err := st.ToolUsage().RecordToolUsageBatch(ctx, []ToolUsageEvent{
		{
			OccurredAt:   baseMS,
			DayUTC:       "2026-12-28",
			SessionID:    "sess_v20",
			NodeID:       "node_v20",
			Origin:       ToolUsageOriginWeb,
			ToolCategory: ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "docker ps",
			GuardTier:    ToolGuardTierL1,
			Decision:     ToolDecisionAutoAllow,
			Status:       ToolStatusOK,
			ExitCode:     &exitZero,
			DurationMS:   120,
		},
	}); err != nil {
		t.Fatalf("RecordToolUsageBatch after upgrade failed: %v", err)
	}

	nodes, err := st.ToolUsage().GetToolTopNodes(ctx, ToolUsageFilter{FromDay: "2026-12-28", ToDay: "2026-12-28"}, 10)
	if err != nil {
		t.Fatalf("GetToolTopNodes after upgrade failed: %v", err)
	}
	if len(nodes) != 1 || nodes[0].NodeID != "node_v20" || nodes[0].NodeName != "prod-api-01" || nodes[0].CallCount != 1 {
		t.Fatalf("unexpected top nodes after upgrade: %+v", nodes)
	}

	// Verify database-level CHECK constraints directly via SQL.
	badSQLInserts := []struct {
		name string
		sql  string
	}{
		{
			name: "events_invalid_origin",
			sql: fmt.Sprintf(`INSERT INTO tool_usage_events (
				occurred_at, day_utc, origin, tool_category, tool_name, status
			) VALUES (%d, '2026-12-28', 'slack', 'exec', 'run_command', 'ok')`, baseMS),
		},
		{
			name: "events_invalid_category",
			sql: fmt.Sprintf(`INSERT INTO tool_usage_events (
				occurred_at, day_utc, origin, tool_category, tool_name, status
			) VALUES (%d, '2026-12-28', 'web', 'invalid_cat', 'run_command', 'ok')`, baseMS),
		},
		{
			name: "events_invalid_guard_tier",
			sql: fmt.Sprintf(`INSERT INTO tool_usage_events (
				occurred_at, day_utc, origin, tool_category, tool_name, guard_tier, status
			) VALUES (%d, '2026-12-28', 'web', 'exec', 'run_command', 'l9', 'ok')`, baseMS),
		},
		{
			name: "events_invalid_decision",
			sql: fmt.Sprintf(`INSERT INTO tool_usage_events (
				occurred_at, day_utc, origin, tool_category, tool_name, decision, status
			) VALUES (%d, '2026-12-28', 'web', 'exec', 'run_command', 'bypassed', 'ok')`, baseMS),
		},
		{
			name: "events_invalid_status",
			sql: fmt.Sprintf(`INSERT INTO tool_usage_events (
				occurred_at, day_utc, origin, tool_category, tool_name, status
			) VALUES (%d, '2026-12-28', 'web', 'exec', 'run_command', 'crashed')`, baseMS),
		},
		{
			name: "events_negative_duration",
			sql: fmt.Sprintf(`INSERT INTO tool_usage_events (
				occurred_at, day_utc, origin, tool_category, tool_name, status, duration_ms
			) VALUES (%d, '2026-12-28', 'web', 'exec', 'run_command', 'ok', -1)`, baseMS),
		},
		{
			name: "events_negative_approval_wait",
			sql: fmt.Sprintf(`INSERT INTO tool_usage_events (
				occurred_at, day_utc, origin, tool_category, tool_name, status, approval_wait_ms
			) VALUES (%d, '2026-12-28', 'web', 'exec', 'run_command', 'ok', -5)`, baseMS),
		},
		{
			name: "daily_negative_call_count",
			sql: `INSERT INTO tool_usage_daily (
				day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status, call_count
			) VALUES ('2026-12-28', 'web', 'exec', 'run_command', 'df', 'n1', 'auto_allow', 'ok', -1)`,
		},
		{
			name: "daily_negative_total_duration",
			sql: `INSERT INTO tool_usage_daily (
				day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status, total_duration_ms
			) VALUES ('2026-12-28', 'web', 'exec', 'run_command', 'df', 'n1', 'auto_allow', 'ok', -10)`,
		},
	}

	for _, tc := range badSQLInserts {
		if _, err := st.db.ExecContext(ctx, tc.sql); err == nil {
			t.Errorf("CHECK constraint %s: expected SQLite error, got nil", tc.name)
		}
	}
}

func TestMigration021_V21ToV22UpgradeAddsP95CoveringIndex(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v21_to_v22.db")

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v21 sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)
	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign_keys: %v", err)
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
		if m.version >= 22 {
			continue
		}
		if m.disableForeignKeys {
			if err := tmpStore.applyMigrationWithoutForeignKeys(ctx, m); err != nil {
				_ = rawDB.Close()
				t.Fatalf("apply v%d (%s): %v", m.version, m.name, err)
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
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close v21 db: %v", err)
	}

	// Upgrade v21 -> v22 via OpenSQLite.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v21 -> v22 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	var migName string
	if err := st.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 22`).Scan(&migName); err != nil {
		t.Fatalf("query migration 22: %v", err)
	}
	if migName != "022_tool_usage_p95_index" {
		t.Fatalf("migration 22 name = %q, want 022_tool_usage_p95_index", migName)
	}
	var idxName string
	if err := st.db.QueryRowContext(
		ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_tool_usage_events_day_duration'`,
	).Scan(&idxName); err != nil {
		t.Fatalf("expected idx_tool_usage_events_day_duration after v21->v22 upgrade: %v", err)
	}
}
