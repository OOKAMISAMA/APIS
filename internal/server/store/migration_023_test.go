package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func openTestSQLiteAtV22(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v22 sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)

	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign_keys on v22 db: %v", err)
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
		if m.version >= 23 {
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

var expectedMigration023CmdExecIndexes = []string{
	"idx_cmd_exec_session_created",
	"idx_cmd_exec_node_created",
	"idx_cmd_exec_created_at",
	"idx_cmd_exec_created_id",
}

var expectedMigration023CmdExecTriggers = []string{
	"trg_cmd_exec_search_ai",
	"trg_cmd_exec_search_au",
	"trg_cmd_exec_search_ad",
	"trg_cmd_exec_history_ai",
}

var expectedMigration023UsageIndexes = []string{
	"idx_llm_usage_events_created_at",
	"idx_llm_usage_events_session",
	"idx_llm_usage_events_triage",
	"idx_llm_usage_events_cron",
	"idx_llm_usage_events_date_dims",
}

func assertMigration023SchemaObjects(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()

	var migName string
	if err := db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 23`).Scan(&migName); err != nil {
		t.Fatalf("query migration 23: %v", err)
	}
	if migName != "023_smart_auto_mode" {
		t.Fatalf("migration 23 name = %q, want 023_smart_auto_mode", migName)
	}

	allIndexes := append(append([]string(nil), expectedMigration023CmdExecIndexes...), expectedMigration023UsageIndexes...)
	for _, idx := range allIndexes {
		var name string
		if err := db.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idx,
		).Scan(&name); err != nil {
			t.Fatalf("expected index %q to exist in sqlite_master: %v", idx, err)
		}
	}

	for _, trg := range expectedMigration023CmdExecTriggers {
		var name string
		if err := db.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type = 'trigger' AND name = ?`,
			trg,
		).Scan(&name); err != nil {
			t.Fatalf("expected trigger %q to exist in sqlite_master: %v", trg, err)
		}
	}

	var fkEnabled int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&fkEnabled); err != nil {
		t.Fatalf("query PRAGMA foreign_keys: %v", err)
	}
	if fkEnabled != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fkEnabled)
	}
	fkRows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check;`)
	if err != nil {
		t.Fatalf("query PRAGMA foreign_key_check: %v", err)
	}
	fkViolations := 0
	for fkRows.Next() {
		fkViolations++
	}
	_ = fkRows.Close()
	if fkViolations != 0 {
		t.Fatalf("PRAGMA foreign_key_check returned %d violation(s), want 0", fkViolations)
	}
}

func TestMigration023_V22UpgradePreservesDataIndexesTriggersAndConstraints(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v22_to_v23.db")

	rawDB := openTestSQLiteAtV22(t, dbPath)
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	baseMS := base.UnixMilli()

	// Seed pre-v23 rows across nodes, sessions, command_executions, and llm_usage_events.
	seedStmts := []string{
		fmt.Sprintf(`INSERT INTO nodes (id, name, secret_hash, created_at) VALUES ('node_v22', 'prod-web-01', 'hash_v22', %d)`, baseMS),
		fmt.Sprintf(`INSERT INTO sessions (id, title, title_source, created_at, updated_at) VALUES ('sess_v22', 'Legacy V22 Session', 'manual', %d, %d)`, baseMS, baseMS),
		fmt.Sprintf(`INSERT INTO command_executions (
			id, session_id, node_id, original_command, final_command, risk_level,
			trigger_type, status, exit_code, output_text, duration_ms, started_at, created_at
		) VALUES (
			'exec_v22_1', 'sess_v22', 'node_v22', 'systemctl status nginx', 'systemctl status nginx', 'L1',
			'l1_auto', 'completed', 0, 'active (running)', 42, %d, %d
		)`, baseMS, baseMS),
		fmt.Sprintf(`INSERT INTO llm_usage_events (
			id, created_at, usage_date, purpose, session_id, actor_type, provider_id, model_id,
			uncached_input_tokens, cache_read_tokens, output_tokens, total_tokens,
			usage_status, outcome, affinity_hit, latency_ms
		) VALUES (
			'usg_v22_1', %d, '2026-12-30', 'chat', 'sess_v22', 'user', 'p1', 'gpt-5',
			100, 400, 80, 580, 'exact', 'completed', 1, 210
		)`, baseMS),
	}
	for i, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v22 stmt %d: %v", i, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v22 db: %v", err)
	}

	// Upgrade v22 -> v23 via OpenSQLite.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v22 -> v23 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify all indexes, triggers, and FK integrity via sqlite_master.
	assertMigration023SchemaObjects(t, ctx, st.db)

	// Re-running Migrate must be strictly idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("repeated Migrate failed: %v", err)
	}

	// Legacy session defaults auto_mode_level to 'smart_readonly'.
	sess, err := st.Sessions().GetByID(ctx, "sess_v22")
	if err != nil {
		t.Fatalf("GetByID(sess_v22): %v", err)
	}
	if sess.AutoModeLevel != AutoModeLevelSmartReadonly {
		t.Fatalf("legacy session AutoModeLevel = %q, want %q", sess.AutoModeLevel, AutoModeLevelSmartReadonly)
	}

	// Legacy command_execution survived with default review columns.
	legacyExec, err := st.CommandExecutions().GetByID(ctx, "exec_v22_1")
	if err != nil {
		t.Fatalf("GetByID(exec_v22_1): %v", err)
	}
	if legacyExec.ReviewSource != "none" || legacyExec.ReviewDecision != "" || legacyExec.ReviewLatencyMS != 0 {
		t.Fatalf("unexpected legacy review defaults: %+v", legacyExec)
	}

	// Insert new command_execution with TriggerAutoModeLLMReview + review metadata
	// and verify triggers (FTS5 search_documents + session_node_history) fire properly.
	exitZero := 0
	newExec := &CommandExecution{
		ID:              "exec_v23_llm",
		SessionID:       "sess_v22",
		NodeID:          "node_v22",
		OriginalCommand: "curl -sS http://127.0.0.1:8080/actuator/health",
		FinalCommand:    "curl -sS http://127.0.0.1:8080/actuator/health",
		RiskLevel:       RiskLevelL2,
		TriggerType:     TriggerAutoModeLLMReview,
		Status:          "completed",
		ExitCode:        &exitZero,
		OutputText:      `{"status":"UP"}`,
		DurationMS:      15,
		CreatedAt:       base.Add(time.Minute),
		ReviewSource:    "llm_reviewer",
		ReviewDecision:  "allow",
		ReviewModel:     "gpt-4o-mini",
		ReviewReason:    "只读健康检查接口探测，无系统副作用",
		ReviewLatencyMS: 320,
	}
	if err := st.CommandExecutions().Create(ctx, newExec); err != nil {
		t.Fatalf("Create(exec_v23_llm): %v", err)
	}
	gotExec, err := st.CommandExecutions().GetByID(ctx, "exec_v23_llm")
	if err != nil {
		t.Fatalf("GetByID(exec_v23_llm): %v", err)
	}
	if gotExec.TriggerType != TriggerAutoModeLLMReview ||
		gotExec.ReviewSource != "llm_reviewer" ||
		gotExec.ReviewDecision != "allow" ||
		gotExec.ReviewModel != "gpt-4o-mini" ||
		gotExec.ReviewReason != newExec.ReviewReason ||
		gotExec.ReviewLatencyMS != 320 {
		t.Fatalf("persisted review metadata mismatch: %+v", gotExec)
	}

	// Verify trg_cmd_exec_search_ai indexed the newly inserted execution into FTS5.
	var searchDocCount int
	if err := st.db.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM search_documents WHERE entity_type = 'command' AND entity_id = 'exec_v23_llm'`,
	).Scan(&searchDocCount); err != nil {
		t.Fatalf("query search_documents for exec_v23_llm: %v", err)
	}
	if searchDocCount != 1 {
		t.Fatalf("search_documents count for exec_v23_llm = %d, want 1 (trg_cmd_exec_search_ai broken)", searchDocCount)
	}

	// Insert new llm_usage_events row with purpose = 'auto_review'.
	if err := st.TokenUsage().RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID:                  "usg_v23_auto_review",
			CreatedAt:           base.Add(2 * time.Minute),
			UsageDate:           "2026-12-30",
			Purpose:             UsagePurposeAutoReview,
			SessionID:           "sess_v22",
			ActorType:           UsageActorUser,
			ProviderID:          "p1",
			ModelID:             "gpt-4o-mini",
			UncachedInputTokens: 300,
			OutputTokens:        60,
			TotalTokens:         360,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
			LatencyMS:           280,
		},
	}); err != nil {
		t.Fatalf("RecordBatch(UsagePurposeAutoReview): %v", err)
	}

	// Verify CHECK constraints reject invalid values.
	badSQL := []struct {
		name string
		sql  string
	}{
		{
			name: "invalid_auto_mode_level",
			sql:  `UPDATE sessions SET auto_mode_level = 'god_mode' WHERE id = 'sess_v22'`,
		},
		{
			name: "invalid_trigger_type",
			sql: fmt.Sprintf(`INSERT INTO command_executions (
				id, session_id, node_id, original_command, final_command,
				risk_level, trigger_type, status, created_at
			) VALUES ('bad_trig', 'sess_v22', 'node_v22', 'ls', 'ls', 'L2', 'bypass', 'completed', %d)`, baseMS),
		},
		{
			name: "negative_review_latency",
			sql: fmt.Sprintf(`INSERT INTO command_executions (
				id, session_id, node_id, original_command, final_command,
				risk_level, trigger_type, status, created_at, review_latency_ms
			) VALUES ('bad_lat', 'sess_v22', 'node_v22', 'ls', 'ls', 'L2', 'auto_mode_llm_review', 'completed', %d, -1)`, baseMS),
		},
		{
			name: "invalid_usage_purpose",
			sql: fmt.Sprintf(`INSERT INTO llm_usage_events (
				id, created_at, usage_date, purpose, usage_status, outcome
			) VALUES ('bad_purpose', %d, '2026-12-30', 'unknown_purpose', 'exact', 'completed')`, baseMS),
		},
	}
	for _, tc := range badSQL {
		if _, err := st.db.ExecContext(ctx, tc.sql); err == nil {
			t.Errorf("CHECK constraint %s: expected error, got nil", tc.name)
		}
	}
}

func TestMigration023_SetAutoMode_ClearIfExpired_And_ForkReset(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite(:memory:) failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	assertMigration023SchemaObjects(t, ctx, st.db)

	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	if err := st.Nodes().Create(ctx, &Node{
		ID:         "node_1",
		Name:       "prod-01",
		SecretHash: "hash_1",
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("Create node: %v", err)
	}
	if err := st.Sessions().Create(ctx, &Session{
		ID:        "sess_parent",
		Title:     "Smart Auto Mode Test",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &SessionNode{
		SessionID:  "sess_parent",
		NodeID:     "node_1",
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	if err := st.Messages().Create(ctx, &Message{
		ID:        "msg_1",
		SessionID: "sess_parent",
		Role:      RoleUser,
		Content:   "排查 nginx 502",
		Seq:       1,
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("Create message: %v", err)
	}

	// 1. Reject invalid auto_mode_level.
	until := now.Add(15 * time.Minute)
	if err := st.Sessions().SetAutoMode(ctx, "sess_parent", &until, AutoModeLevel("invalid"), now); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("SetAutoMode(invalid) err = %v, want ErrInvalidInput", err)
	}

	// 2. Enable smart_ops atomically and verify persistence across GetByID & ListFiltered.
	if err := st.Sessions().SetAutoMode(ctx, "sess_parent", &until, AutoModeLevelSmartOps, now.Add(time.Second)); err != nil {
		t.Fatalf("SetAutoMode(smart_ops): %v", err)
	}
	got, err := st.Sessions().GetByID(ctx, "sess_parent")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.AutoModeUntil == nil || !got.AutoModeUntil.Equal(until) || got.AutoModeLevel != AutoModeLevelSmartOps {
		t.Fatalf("after SetAutoMode(smart_ops): until=%v level=%q", got.AutoModeUntil, got.AutoModeLevel)
	}
	rows, total, err := st.Sessions().ListFiltered(ctx, SessionFilter{Limit: 10})
	if err != nil || total != 1 || rows[0].AutoModeLevel != AutoModeLevelSmartOps {
		t.Fatalf("ListFiltered after SetAutoMode: total=%d err=%v rows=%+v", total, err, rows)
	}

	// 3. P3B-02 invariant: ForkSession MUST force auto_mode_until=NULL and auto_mode_level='smart_readonly'
	//    even when parent session has active smart_ops auto-mode.
	forkRes, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID: "sess_parent",
		UpToMessageID:   "msg_1",
		NewSession: &Session{
			ID:            "sess_forked",
			Title:         "Forked Session",
			AutoModeUntil: &until,
			AutoModeLevel: AutoModeLevelSmartOps,
			CreatedAt:     now.Add(2 * time.Second),
		},
		Messages: []*Message{
			{
				ID:        "msg_fork_1",
				SessionID: "sess_forked",
				Role:      RoleUser,
				Content:   "排查 nginx 502",
				CreatedAt: now,
			},
		},
	})
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if forkRes.Session.AutoModeUntil != nil || forkRes.Session.AutoModeLevel != AutoModeLevelSmartReadonly {
		t.Fatalf("P3B-02 VIOLATION: forked session has until=%v level=%q, want nil/smart_readonly",
			forkRes.Session.AutoModeUntil, forkRes.Session.AutoModeLevel)
	}

	// 4. ClearAutoModeIfExpired before expiry must be a no-op; after expiry must clear BOTH until and level.
	cleared, err := st.Sessions().ClearAutoModeIfExpired(ctx, "sess_parent", until.Add(-time.Second))
	if err != nil || cleared {
		t.Fatalf("ClearAutoModeIfExpired before expiry: cleared=%v err=%v, want false/nil", cleared, err)
	}
	cleared, err = st.Sessions().ClearAutoModeIfExpired(ctx, "sess_parent", until)
	if err != nil || !cleared {
		t.Fatalf("ClearAutoModeIfExpired at expiry: cleared=%v err=%v, want true/nil", cleared, err)
	}
	afterExpire, err := st.Sessions().GetByID(ctx, "sess_parent")
	if err != nil {
		t.Fatalf("GetByID after expire: %v", err)
	}
	if afterExpire.AutoModeUntil != nil || afterExpire.AutoModeLevel != AutoModeLevelSmartReadonly {
		t.Fatalf("after expire: until=%v level=%q, want nil/smart_readonly",
			afterExpire.AutoModeUntil, afterExpire.AutoModeLevel)
	}

	// 5. Re-enable smart_ops then disable via SetAutoModeUntil(nil) -> level must reset to smart_readonly.
	until2 := now.Add(30 * time.Minute)
	if err := st.Sessions().SetAutoMode(ctx, "sess_parent", &until2, AutoModeLevelSmartOps, now.Add(3*time.Second)); err != nil {
		t.Fatalf("SetAutoMode(until2): %v", err)
	}
	if err := st.Sessions().SetAutoModeUntil(ctx, "sess_parent", nil, now.Add(4*time.Second)); err != nil {
		t.Fatalf("SetAutoModeUntil(nil): %v", err)
	}
	afterDisable, err := st.Sessions().GetByID(ctx, "sess_parent")
	if err != nil {
		t.Fatalf("GetByID after disable: %v", err)
	}
	if afterDisable.AutoModeUntil != nil || afterDisable.AutoModeLevel != AutoModeLevelSmartReadonly {
		t.Fatalf("after SetAutoModeUntil(nil): until=%v level=%q, want nil/smart_readonly",
			afterDisable.AutoModeUntil, afterDisable.AutoModeLevel)
	}
}
