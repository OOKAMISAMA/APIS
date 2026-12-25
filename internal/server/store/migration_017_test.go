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

func openTestSQLiteAtV16(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v16 sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)

	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign_keys on v16 db: %v", err)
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

	for _, m := range schemaMigrations {
		if m.version >= 17 {
			continue
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin v%d tx: %v", m.version, err)
		}
		for i, stmt := range m.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("exec v%d stmt %d: %v", m.version, i, err)
			}
		}
		if m.afterFn != nil {
			if err := m.afterFn(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("afterFn v%d: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version,
			m.name,
			time.Now().UTC().UnixMilli(),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record v%d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit v%d: %v", m.version, err)
		}
	}
	return rawDB
}

// TestMigration017_P3A03_ZeroDataLossAndForeignKeySafety verifies P3A-03:
// upgrading a populated v16 database to v17 preserves 100% of triage_runs and
// triage_executions (no cascade deletion during table rebuild), passes
// PRAGMA foreign_key_check with 0 rows, restores PRAGMA foreign_keys = 1, and
// accepts origin_kind = 'cron_triage' with cron_job_id and severity.
func TestMigration017_P3A03_ZeroDataLossAndForeignKeySafety(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v16_to_v17.db")

	rawDB := openTestSQLiteAtV16(t, dbPath)
	now := time.Now().UTC().UnixMilli()

	// Seed parent rows (session + service_token) and 3 triage_runs with linked triage_executions.
	seedStmts := []string{
		fmt.Sprintf(`INSERT INTO sessions (id, title, created_at, updated_at) VALUES ('sess_v16', 'V16 Session', %d, %d)`, now, now),
		fmt.Sprintf(`INSERT INTO service_tokens (
			id, name, actor_label, token_hash, token_prefix, node_scope_json,
			max_risk_level, l2_approval_policy, capabilities_json, expires_at, created_by, created_at
		) VALUES (
			'st_v16', 'v16-bot', 'bot', 'hash_v16', 'apis_st_v16', '["n1"]',
			'L1', 'apis_oob', '["triage:delegate"]', %d, 'admin', %d
		)`, now+3600_000, now),
		fmt.Sprintf(`INSERT INTO triage_runs (
			id, origin_kind, parent_session_id, parent_tool_call_id, actor_label,
			node_ids_json, skill_slugs_json, objective, status, steps_used, max_steps,
			summary_markdown, started_at, finished_at, created_at
		) VALUES (
			'trg_web_1', 'web_subagent', 'sess_v16', 'tc_1', 'admin',
			'["n1"]', '["linux-basics"]', 'check cpu', 'completed', 2, 6,
			'web summary', %d, %d, %d
		)`, now-5000, now-4000, now-5000),
		fmt.Sprintf(`INSERT INTO triage_runs (
			id, origin_kind, service_token_id, actor_label, idempotency_key,
			node_ids_json, skill_slugs_json, objective, status, steps_used, max_steps,
			summary_markdown, started_at, finished_at, created_at
		) VALUES (
			'trg_mcp_1', 'external_mcp_triage', 'st_v16', 'bot', 'idem_1',
			'["n1"]', '[]', 'check disk', 'partial', 3, 6,
			'mcp summary', %d, %d, %d
		)`, now-3000, now-2000, now-3000),
		fmt.Sprintf(`INSERT INTO triage_runs (
			id, origin_kind, service_token_id, actor_label, idempotency_key,
			node_ids_json, objective, status, max_steps, started_at, created_at
		) VALUES (
			'trg_rest_1', 'external_rest_triage', 'st_v16', 'bot', 'idem_2',
			'["n1"]', 'check mem', 'failed', 4, %d, %d
		)`, now-1000, now-1000),
		fmt.Sprintf(`INSERT INTO triage_executions (
			id, triage_run_id, step_index, node_id, command, command_sha256,
			risk_level, status, output_text, created_at
		) VALUES
			('tex_1', 'trg_web_1', 1, 'n1', 'uptime', 'sha_1', 'L1', 'completed', 'load 0.1', %d),
			('tex_2', 'trg_web_1', 2, 'n1', 'free -m', 'sha_2', 'L1', 'completed', 'mem ok', %d),
			('tex_3', 'trg_mcp_1', 1, 'n1', 'df -h', 'sha_3', 'L1', 'completed', 'disk 85%%', %d),
			('tex_4', 'trg_rest_1', 1, 'n1', 'rm -rf /', 'sha_4', 'L3', 'blocked', '', %d)`,
			now-4900, now-4800, now-2900, now-900),
	}
	for i, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v16 stmt %d: %v", i, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v16 db: %v", err)
	}

	// Upgrade v16 -> v17 via OpenSQLite.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v16 -> v17 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify schema_migrations entry for v17.
	var (
		migName   string
		appliedAt int64
	)
	if err := st.db.QueryRowContext(ctx, `SELECT name, applied_at FROM schema_migrations WHERE version = 17`).Scan(&migName, &appliedAt); err != nil {
		t.Fatalf("query migration 17: %v", err)
	}
	if migName != "017_notifications_and_cron_triage" {
		t.Fatalf("migration 17 name = %q, want 017_notifications_and_cron_triage", migName)
	}
	if appliedAt < 1_700_000_000_000 {
		t.Fatalf("migration 17 applied_at = %d, want UTC Unix ms", appliedAt)
	}

	// Verify PRAGMA foreign_keys is restored to 1.
	var fkEnabled int
	if err := st.db.QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&fkEnabled); err != nil {
		t.Fatalf("query pragma foreign_keys: %v", err)
	}
	if fkEnabled != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fkEnabled)
	}

	// Verify PRAGMA foreign_key_check returns 0 rows.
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

	// Verify 100% of v16 triage_runs and triage_executions survived zero-loss.
	runs, totalRuns, err := st.Triage().ListRuns(ctx, TriageRunFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListRuns after migration: %v", err)
	}
	if totalRuns != 3 || len(runs) != 3 {
		t.Fatalf("triage_runs count = (%d, %d), want (3, 3)", len(runs), totalRuns)
	}
	for _, r := range runs {
		if r.CronJobID != "" || r.Severity != TriageSeverityNone {
			t.Fatalf("legacy run %s expected empty cron_job_id/severity, got (%q, %q)", r.ID, r.CronJobID, r.Severity)
		}
	}

	execsWeb, err := st.Triage().ListExecutionsByRun(ctx, "trg_web_1")
	if err != nil {
		t.Fatalf("ListExecutionsByRun trg_web_1: %v", err)
	}
	if len(execsWeb) != 2 {
		t.Fatalf("trg_web_1 executions = %d, want 2", len(execsWeb))
	}
	execsMCP, err := st.Triage().ListExecutionsByRun(ctx, "trg_mcp_1")
	if err != nil {
		t.Fatalf("ListExecutionsByRun trg_mcp_1: %v", err)
	}
	if len(execsMCP) != 1 {
		t.Fatalf("trg_mcp_1 executions = %d, want 1", len(execsMCP))
	}
	execsRest, err := st.Triage().ListExecutionsByRun(ctx, "trg_rest_1")
	if err != nil {
		t.Fatalf("ListExecutionsByRun trg_rest_1: %v", err)
	}
	if len(execsRest) != 1 {
		t.Fatalf("trg_rest_1 executions = %d, want 1", len(execsRest))
	}

	// Verify FK enforcement is active after migration (orphan triage_execution rejected).
	err = st.Triage().CreateExecution(ctx, &TriageExecution{
		ID:            "tex_orphan",
		TriageRunID:   "trg_does_not_exist",
		StepIndex:     1,
		NodeID:        "n1",
		Command:       "uptime",
		CommandSHA256: "sha_orphan",
		RiskLevel:     RiskLevelL1,
		Status:        TriageExecStatusRunning,
	})
	if err == nil {
		t.Fatalf("expected foreign key error inserting orphan triage_execution, got nil")
	}

	// Verify all required indexes exist.
	expectedIndexes := []string{
		"idx_triage_runs_status_created",
		"idx_triage_runs_session_created",
		"idx_triage_runs_token_created",
		"idx_triage_runs_cron_created",
		"idx_triage_runs_idempotency",
		"idx_notify_deliveries_created",
		"idx_notify_deliveries_channel_created",
		"idx_cron_jobs_enabled_next",
	}
	for _, idx := range expectedIndexes {
		var name string
		if err := st.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Fatalf("expected index %q to exist: %v", idx, err)
		}
	}

	// Verify Migrate is idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}

	// Verify writing and querying cron_triage run with severity and cron_job_id.
	cronRun := &TriageRun{
		ID:          TriageRunIDPrefix + "cron_1",
		OriginKind:  TriageOriginCron,
		CronJobID:   CronJobIDPrefix + "daily_check",
		Severity:    TriageSeverityWarning,
		NodeIDsJSON: `["n1"]`,
		Objective:   "daily disk check",
		Status:      TriageRunStatusRunning,
		MaxSteps:    6,
		StartedAt:   time.Now().UTC(),
		CreatedAt:   time.Now().UTC(),
	}
	if err := st.Triage().CreateRun(ctx, cronRun); err != nil {
		t.Fatalf("CreateRun cron_triage failed: %v", err)
	}
	finished, err := st.Triage().FinishRun(ctx, cronRun.ID, TriageRunFinishParams{
		Status:          TriageRunStatusCompleted,
		Severity:        TriageSeverityCritical,
		StepsUsed:       2,
		SummaryMarkdown: "disk 96%",
		FinishedAt:      time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("FinishRun cron_triage failed: %v", err)
	}
	if finished.OriginKind != TriageOriginCron || finished.CronJobID != cronRun.CronJobID || finished.Severity != TriageSeverityCritical {
		t.Fatalf("unexpected finished cron run: %+v", finished)
	}

	filtered, count, err := st.Triage().ListRuns(ctx, TriageRunFilter{
		OriginKind: TriageOriginCron,
		CronJobID:  cronRun.CronJobID,
		Severity:   TriageSeverityCritical,
	})
	if err != nil {
		t.Fatalf("ListRuns filter by cron_job_id & severity failed: %v", err)
	}
	if count != 1 || len(filtered) != 1 || filtered[0].ID != cronRun.ID {
		t.Fatalf("filtered cron runs = (%d, %v), want 1 (%s)", count, filtered, cronRun.ID)
	}

	// Verify invalid severity is rejected by SQLite CHECK constraint.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO triage_runs (
			id, origin_kind, cron_job_id, severity, node_ids_json, objective, status, max_steps, started_at, created_at
		) VALUES ('trg_bad_sev', 'cron_triage', 'crn_1', 'urgent', '["n1"]', 'bad', 'completed', 6, ?, ?)`,
		now, now,
	); err == nil {
		t.Fatalf("expected CHECK constraint failure for invalid severity, got nil")
	}
}

func TestPhase3A_ConstantsAndCapabilities(t *testing.T) {
	if NotificationChannelIDPrefix != "nch_" {
		t.Fatalf("NotificationChannelIDPrefix = %q, want nch_", NotificationChannelIDPrefix)
	}
	if NotificationDeliveryIDPrefix != "ndl_" {
		t.Fatalf("NotificationDeliveryIDPrefix = %q, want ndl_", NotificationDeliveryIDPrefix)
	}
	if CronJobIDPrefix != "crn_" {
		t.Fatalf("CronJobIDPrefix = %q, want crn_", CronJobIDPrefix)
	}
	if ServiceTokenCapCronRead != "cron:read" {
		t.Fatalf("ServiceTokenCapCronRead = %q, want cron:read", ServiceTokenCapCronRead)
	}
	if !IsValidServiceTokenCapability(ServiceTokenCapCronRead) {
		t.Fatalf("expected cron:read to be valid service token capability")
	}
	if !TriageOriginCron.IsValid() {
		t.Fatalf("expected cron_triage to be valid TriageOriginKind")
	}
}

func openMigration017TestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestNodeDelete_PrunesCronTriageJobsTransactionally(t *testing.T) {
	ctx := context.Background()
	st := openMigration017TestStore(t)

	for _, id := range []string{"node_a", "node_b"} {
		if err := st.Nodes().Create(ctx, &Node{
			ID:         id,
			Name:       "Server " + id,
			SecretHash: HashNodeSecret("secret-" + id),
			Status:     NodeStatusOnline,
		}); err != nil {
			t.Fatalf("create node %s: %v", id, err)
		}
	}

	now := time.Now().UTC()
	nextRun := now.Add(30 * time.Minute)

	// Job 1: enabled, references both node_a and node_b -> deleting node_a leaves node_b & stays enabled.
	if err := st.CronJobs().Create(ctx, &CronTriageJob{
		ID:                "crn_multi",
		Name:              "Multi Node",
		CronExpr:          "0 * * * *",
		Timezone:          "Asia/Shanghai",
		NodeIDsJSON:       `["node_a","node_b"]`,
		Objective:         "check load",
		MaxSteps:          6,
		TimeoutSec:        120,
		NotifyMinSeverity: CronNotifyMinWarning,
		Enabled:           true,
		NextRunAt:         &nextRun,
		CreatedAt:         now,
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("create crn_multi: %v", err)
	}

	// Job 2: enabled, references only node_a -> deleting node_a empties node_ids_json, disables job, sets last_error="all_nodes_deleted".
	if err := st.CronJobs().Create(ctx, &CronTriageJob{
		ID:                "crn_single_enabled",
		Name:              "Single Node Enabled",
		CronExpr:          "*/30 * * * *",
		Timezone:          "UTC",
		NodeIDsJSON:       `["node_a"]`,
		Objective:         "check disk",
		MaxSteps:          6,
		TimeoutSec:        120,
		NotifyMinSeverity: CronNotifyMinCritical,
		Enabled:           true,
		NextRunAt:         &nextRun,
		CreatedAt:         now,
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("create crn_single_enabled: %v", err)
	}

	// Job 3: disabled, references only node_a -> deleting node_a empties node_ids_json, keeps disabled and preserves existing last_error.
	if err := st.CronJobs().Create(ctx, &CronTriageJob{
		ID:                "crn_single_disabled",
		Name:              "Single Node Disabled",
		CronExpr:          "*/30 * * * *",
		Timezone:          "UTC",
		NodeIDsJSON:       `["node_a"]`,
		Objective:         "check net",
		MaxSteps:          6,
		TimeoutSec:        120,
		NotifyMinSeverity: CronNotifyMinNone,
		Enabled:           false,
		LastError:         "paused_by_user",
		CreatedAt:         now,
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("create crn_single_disabled: %v", err)
	}

	if err := st.Nodes().Delete(ctx, "node_a"); err != nil {
		t.Fatalf("delete node_a: %v", err)
	}

	multi, err := st.CronJobs().GetByID(ctx, "crn_multi")
	if err != nil {
		t.Fatalf("get crn_multi: %v", err)
	}
	if !multi.Enabled || len(multi.NodeIDs()) != 1 || multi.NodeIDs()[0] != "node_b" || multi.LastError != "" {
		t.Fatalf("unexpected crn_multi after node_a delete: %+v", multi)
	}

	singleEnabled, err := st.CronJobs().GetByID(ctx, "crn_single_enabled")
	if err != nil {
		t.Fatalf("get crn_single_enabled: %v", err)
	}
	if singleEnabled.Enabled || singleEnabled.NodeIDsJSON != "[]" || singleEnabled.LastError != "all_nodes_deleted" {
		t.Fatalf("unexpected crn_single_enabled after node_a delete: %+v", singleEnabled)
	}

	singleDisabled, err := st.CronJobs().GetByID(ctx, "crn_single_disabled")
	if err != nil {
		t.Fatalf("get crn_single_disabled: %v", err)
	}
	if singleDisabled.Enabled || singleDisabled.NodeIDsJSON != "[]" || singleDisabled.LastError != "paused_by_user" {
		t.Fatalf("unexpected crn_single_disabled after node_a delete: %+v", singleDisabled)
	}
}

func TestTriageRepository_PruneHealthyCronRuns(t *testing.T) {
	ctx := context.Background()
	st := openMigration017TestStore(t)

	now := time.Now().UTC()
	cutoff := now.Add(-7 * 24 * time.Hour)

	createCronRun := func(id, jobID string, sev TriageSeverity, status TriageRunStatus, handoffID string, createdAt time.Time) {
		t.Helper()
		if err := st.Triage().CreateRun(ctx, &TriageRun{
			ID:               id,
			OriginKind:       TriageOriginCron,
			CronJobID:        jobID,
			Severity:         sev,
			NodeIDsJSON:      `["n1"]`,
			Objective:        "cron check",
			Status:           status,
			MaxSteps:         6,
			HandoffSessionID: handoffID,
			StartedAt:        createdAt,
			CreatedAt:        createdAt,
		}); err != nil {
			t.Fatalf("create run %s: %v", id, err)
		}
		if err := st.Triage().CreateExecution(ctx, &TriageExecution{
			ID:            "tex_" + id,
			TriageRunID:   id,
			StepIndex:     1,
			NodeID:        "n1",
			Command:       "uptime",
			CommandSHA256: "sha_" + id,
			RiskLevel:     RiskLevelL1,
			Status:        TriageExecStatusCompleted,
			CreatedAt:     createdAt,
		}); err != nil {
			t.Fatalf("create exec for %s: %v", id, err)
		}
	}

	// Aged healthy run (should be pruned + cascaded)
	createCronRun("trg_aged_healthy", "crn_1", TriageSeverityHealthy, TriageRunStatusCompleted, "", now.Add(-10*24*time.Hour))
	// Recent healthy runs: 3 runs for crn_1, keepMax=2 -> oldest of the 3 should be pruned
	createCronRun("trg_h1", "crn_1", TriageSeverityHealthy, TriageRunStatusCompleted, "", now.Add(-3*time.Hour))
	createCronRun("trg_h2", "crn_1", TriageSeverityHealthy, TriageRunStatusCompleted, "", now.Add(-2*time.Hour))
	createCronRun("trg_h3", "crn_1", TriageSeverityHealthy, TriageRunStatusCompleted, "", now.Add(-1*time.Hour))
	// Must NEVER be pruned:
	createCronRun("trg_aged_warn", "crn_1", TriageSeverityWarning, TriageRunStatusCompleted, "", now.Add(-30*24*time.Hour))
	createCronRun("trg_aged_crit", "crn_1", TriageSeverityCritical, TriageRunStatusCompleted, "", now.Add(-30*24*time.Hour))
	createCronRun("trg_aged_handoff", "crn_1", TriageSeverityHealthy, TriageRunStatusCompleted, "sess_keep", now.Add(-30*24*time.Hour))
	createCronRun("trg_aged_running", "crn_1", TriageSeverityHealthy, TriageRunStatusRunning, "", now.Add(-30*24*time.Hour))

	deleted, err := st.Triage().PruneHealthyCronRuns(ctx, cutoff, 2)
	if err != nil {
		t.Fatalf("PruneHealthyCronRuns failed: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2 (trg_aged_healthy + trg_h1)", deleted)
	}

	for _, goneID := range []string{"trg_aged_healthy", "trg_h1"} {
		if _, err := st.Triage().GetRunByID(ctx, goneID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected %s to be pruned, got err=%v", goneID, err)
		}
		if _, err := st.Triage().GetExecutionByID(ctx, "tex_"+goneID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected execution tex_%s to cascade delete, got err=%v", goneID, err)
		}
	}
	for _, keptID := range []string{"trg_h2", "trg_h3", "trg_aged_warn", "trg_aged_crit", "trg_aged_handoff", "trg_aged_running"} {
		if _, err := st.Triage().GetRunByID(ctx, keptID); err != nil {
			t.Fatalf("expected %s to be preserved, got err=%v", keptID, err)
		}
	}
}

func TestNotificationAndCronRepositories_CRUDAndGC(t *testing.T) {
	ctx := context.Background()
	st := openMigration017TestStore(t)
	now := time.Now().UTC()

	// Notification channel CRUD
	ch := &NotificationChannel{
		ID:                  "nch_1",
		Name:                "Ops Webhook",
		ChannelType:         NotificationChannelGenericWebhook,
		TargetEncrypted:     "v1:encrypted_url",
		TargetMasked:        "https://hooks.example.com/***",
		SecretEncrypted:     "v1:encrypted_secret",
		HasSecret:           true,
		ExtraConfigJSON:     `{}`,
		EventsJSON:          `["external_approval.pending","cron_triage.alert"]`,
		AllowedPrivateCIDRs: "10.0.0.0/8",
		DebounceSec:         300,
		Enabled:             true,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := st.Notifications().CreateChannel(ctx, ch); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	matched, err := st.Notifications().ListEnabledChannelsByEvent(ctx, "cron_triage.alert")
	if err != nil || len(matched) != 1 || matched[0].ID != "nch_1" {
		t.Fatalf("ListEnabledChannelsByEvent(cron_triage.alert) = (%v, %v), want [nch_1]", matched, err)
	}
	unmatched, err := st.Notifications().ListEnabledChannelsByEvent(ctx, "node.status_alert")
	if err != nil || len(unmatched) != 0 {
		t.Fatalf("ListEnabledChannelsByEvent(node.status_alert) = (%v, %v), want []", unmatched, err)
	}

	// RecordDeliveryResult updates channel last delivery for success/failed, but not suppressed.
	if err := st.Notifications().RecordDeliveryResult(ctx, &NotificationDelivery{
		ID:          "ndl_1",
		ChannelID:   "nch_1",
		ChannelName: "Ops Webhook",
		EventType:   "cron_triage.alert",
		EntityID:    "trg_1",
		Status:      NotificationDeliverySuccess,
		Attempts:    1,
		HTTPStatus:  200,
		DurationMS:  42,
		CreatedAt:   now.Add(-20 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("RecordDeliveryResult ndl_1: %v", err)
	}
	if err := st.Notifications().RecordDeliveryResult(ctx, &NotificationDelivery{
		ID:          "ndl_2",
		ChannelID:   "nch_1",
		ChannelName: "Ops Webhook",
		EventType:   "node.status_alert",
		EntityID:    "n1",
		Status:      NotificationDeliverySuppressed,
		Attempts:    0,
		CreatedAt:   now.Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("RecordDeliveryResult ndl_2: %v", err)
	}
	gotCh, err := st.Notifications().GetChannelByID(ctx, "nch_1")
	if err != nil {
		t.Fatalf("GetChannelByID: %v", err)
	}
	if gotCh.LastDeliveryStatus != string(NotificationDeliverySuccess) || gotCh.LastDeliveryAt == nil {
		t.Fatalf("suppressed delivery should not overwrite last_delivery_status, got: %+v", gotCh)
	}

	// Add 2 more recent deliveries and test PruneDeliveries (olderThan 14d + keepMax 2).
	for i := 3; i <= 4; i++ {
		if err := st.Notifications().CreateDelivery(ctx, &NotificationDelivery{
			ID:          fmt.Sprintf("ndl_%d", i),
			ChannelID:   "nch_1",
			ChannelName: "Ops Webhook",
			EventType:   "cron_triage.alert",
			EntityID:    fmt.Sprintf("trg_%d", i),
			Status:      NotificationDeliverySuccess,
			Attempts:    1,
			HTTPStatus:  200,
			CreatedAt:   now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("CreateDelivery ndl_%d: %v", i, err)
		}
	}
	pruned, err := st.Notifications().PruneDeliveries(ctx, now.Add(-14*24*time.Hour), 2)
	if err != nil {
		t.Fatalf("PruneDeliveries: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("pruned deliveries = %d, want 2 (ndl_1 aged + ndl_2 excess)", pruned)
	}
	remaining, total, err := st.Notifications().ListDeliveries(ctx, NotificationDeliveryFilter{ChannelID: "nch_1"})
	if err != nil || total != 2 || len(remaining) != 2 {
		t.Fatalf("ListDeliveries after prune = (%d, %d, %v), want 2", len(remaining), total, err)
	}

	// Deleting channel cascades deliveries.
	if err := st.Notifications().DeleteChannel(ctx, "nch_1"); err != nil {
		t.Fatalf("DeleteChannel: %v", err)
	}
	_, totalAfterDelete, err := st.Notifications().ListDeliveries(ctx, NotificationDeliveryFilter{})
	if err != nil || totalAfterDelete != 0 {
		t.Fatalf("expected deliveries cascade-deleted with channel, got total=%d err=%v", totalAfterDelete, err)
	}

	// CronJob ListDue, UpdateRunState, SetEnabled
	dueTime := now.Add(-1 * time.Minute)
	futureTime := now.Add(30 * time.Minute)
	if err := st.CronJobs().Create(ctx, &CronTriageJob{
		ID:                "crn_due",
		Name:              "Due Job",
		CronExpr:          "*/15 * * * *",
		Timezone:          "Asia/Shanghai",
		NodeIDsJSON:       `["n1"]`,
		Objective:         "check",
		MaxSteps:          6,
		TimeoutSec:        120,
		NotifyMinSeverity: CronNotifyMinWarning,
		Enabled:           true,
		NextRunAt:         &dueTime,
		CreatedAt:         now,
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("Create crn_due: %v", err)
	}
	if err := st.CronJobs().Create(ctx, &CronTriageJob{
		ID:                "crn_future",
		Name:              "Future Job",
		CronExpr:          "0 * * * *",
		Timezone:          "Asia/Shanghai",
		NodeIDsJSON:       `["n1"]`,
		Objective:         "check",
		MaxSteps:          6,
		TimeoutSec:        120,
		NotifyMinSeverity: CronNotifyMinWarning,
		Enabled:           true,
		NextRunAt:         &futureTime,
		CreatedAt:         now,
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("Create crn_future: %v", err)
	}
	dueJobs, err := st.CronJobs().ListDue(ctx, now)
	if err != nil || len(dueJobs) != 1 || dueJobs[0].ID != "crn_due" {
		t.Fatalf("ListDue = (%v, %v), want [crn_due]", dueJobs, err)
	}
	disabled := false
	updatedJob, err := st.CronJobs().UpdateRunState(ctx, "crn_due", CronJobRunStateUpdate{
		Enabled:             &disabled,
		ConsecutiveFailures: 5,
		LastRunID:           "trg_fail",
		LastRunStatus:       "failed",
		LastError:           "circuit_breaker_paused",
		LastRunAt:           &now,
		NextRunAt:           &futureTime,
		UpdateNextRunAt:     true,
		UpdatedAt:           now,
	})
	if err != nil {
		t.Fatalf("UpdateRunState: %v", err)
	}
	if updatedJob.Enabled || updatedJob.ConsecutiveFailures != 5 || updatedJob.LastError != "circuit_breaker_paused" {
		t.Fatalf("unexpected updatedJob: %+v", updatedJob)
	}
	reenabled, err := st.CronJobs().SetEnabled(ctx, "crn_due", true, &futureTime, true, now.Add(time.Second))
	if err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if !reenabled.Enabled || reenabled.ConsecutiveFailures != 0 || reenabled.LastError != "" {
		t.Fatalf("expected re-enabled job to reset failures and last_error, got %+v", reenabled)
	}
}
