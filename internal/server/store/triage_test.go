package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTestSQLiteAtV15(t *testing.T, dbPath string) {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v15 sqlite: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}

	for _, m := range schemaMigrations {
		if m.version >= 16 {
			continue
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin v%d tx: %v", m.version, err)
		}
		for i, stmt := range m.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				t.Fatalf("exec v%d stmt %d: %v", m.version, i, err)
			}
		}
		if m.afterFn != nil {
			if err := m.afterFn(ctx, tx); err != nil {
				_ = tx.Rollback()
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
			t.Fatalf("record v%d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit v%d: %v", m.version, err)
		}
	}
}

func TestMigration016_UpgradeFromV15AndIndexesAndCheckConstraints(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v15_to_v16.db")

	openTestSQLiteAtV15(t, dbPath)

	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v15 -> v16 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	var (
		migName   string
		appliedAt int64
	)
	if err := st.db.QueryRowContext(ctx, `SELECT name, applied_at FROM schema_migrations WHERE version = 16`).Scan(&migName, &appliedAt); err != nil {
		t.Fatalf("query migration 16: %v", err)
	}
	if migName != "016_triage_runs_and_executions" {
		t.Fatalf("migration 16 name = %q, want 016_triage_runs_and_executions", migName)
	}
	if appliedAt < 1_700_000_000_000 {
		t.Fatalf("migration 16 applied_at = %d, want UTC Unix ms", appliedAt)
	}

	expectedIndexes := []string{
		"idx_triage_runs_status_created",
		"idx_triage_runs_session_created",
		"idx_triage_runs_token_created",
		"idx_triage_runs_idempotency",
		"idx_triage_exec_run_step",
		"idx_triage_exec_node_created",
		"idx_triage_exec_created",
	}
	for _, idx := range expectedIndexes {
		var name string
		if err := st.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Fatalf("expected index %q to exist: %v", idx, err)
		}
	}

	// Re-running Migrate must be strictly idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}

	// Verify CHECK constraint on triage_executions.output_truncated IN (0, 1).
	now := time.Now().UTC().UnixMilli()
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO triage_runs (
			id, origin_kind, node_ids_json, objective, status, max_steps, started_at, created_at
		) VALUES ('trg_chk', 'web_subagent', '["n1"]', 'check', 'running', 6, ?, ?)`, now, now); err != nil {
		t.Fatalf("seed triage_run for check constraint: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO triage_executions (
			id, triage_run_id, step_index, node_id, command, command_sha256,
			risk_level, status, output_truncated, created_at
		) VALUES ('tex_bad', 'trg_chk', 1, 'n1', 'uptime', 'abc', 'L1', 'running', 2, ?)`, now); err == nil {
		t.Fatalf("expected CHECK constraint failure for output_truncated=2")
	}

	// Verify ServiceTokenCapTriageDelegate is allowed by capability allowlist.
	if !IsValidServiceTokenCapability(ServiceTokenCapTriageDelegate) {
		t.Fatalf("expected %q to be a valid service token capability", ServiceTokenCapTriageDelegate)
	}
	if TriageRunIDPrefix != "trg_" || TriageExecutionIDPrefix != "tex_" {
		t.Fatalf("unexpected prefixes: run=%q exec=%q", TriageRunIDPrefix, TriageExecutionIDPrefix)
	}
}

func TestTriageRepository_RunsLifecycleCASAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	sess := &Session{
		ID:        "sess_triage_1",
		Title:     "Triage Parent Session",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := st.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}

	tok := &ServiceToken{
		ID:               "st_triage_1",
		Name:             "DSH Triage",
		ActorLabel:       "dsh-agent",
		TokenHash:        "hash_st_triage_1",
		TokenPrefix:      "apis_st_1234",
		NodeScopeJSON:    `["node_a","node_b"]`,
		MaxRiskLevel:     RiskLevelL1,
		L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["triage:delegate"]`,
		ExpiresAt:        now.Add(24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        now,
	}
	seedTestServiceToken(t, st, tok)

	// 1. Create external run with idempotency key.
	tokID := tok.ID
	extRun := &TriageRun{
		ID:             "trg_ext_001",
		OriginKind:     TriageOriginExternalMCP,
		ServiceTokenID: &tokID,
		ActorLabel:     "dsh-agent",
		IdempotencyKey: "idem-key-000000000001",
		NodeIDsJSON:    `["node_a","node_b"]`,
		SkillSlugsJSON: `["linux-high-load-oom"]`,
		Objective:      "Investigate high CPU and OOM kills on node_a and node_b",
		Status:         TriageRunStatusRunning,
		MaxSteps:       8,
		ProviderID:     "llm_1",
		ModelID:        "gpt-4o",
		StartedAt:      now,
		CreatedAt:      now,
	}
	if err := st.Triage().CreateRun(ctx, extRun); err != nil {
		t.Fatalf("CreateRun extRun: %v", err)
	}

	// Duplicate (service_token_id, idempotency_key) MUST fail with ErrIdempotencyKeyExists & ErrAlreadyExists.
	dupRun := *extRun
	dupRun.ID = "trg_ext_002"
	err = st.Triage().CreateRun(ctx, &dupRun)
	if !errors.Is(err, ErrIdempotencyKeyExists) || !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate idempotency key error = %v, want ErrIdempotencyKeyExists & ErrAlreadyExists", err)
	}

	// Empty idempotency key for same token is allowed multiple times (partial unique index).
	noIdem1 := *extRun
	noIdem1.ID = "trg_ext_noidem_1"
	noIdem1.IdempotencyKey = ""
	noIdem1.CreatedAt = now.Add(time.Second)
	noIdem1.StartedAt = now.Add(time.Second)
	if err := st.Triage().CreateRun(ctx, &noIdem1); err != nil {
		t.Fatalf("CreateRun noIdem1: %v", err)
	}
	noIdem2 := noIdem1
	noIdem2.ID = "trg_ext_noidem_2"
	noIdem2.CreatedAt = now.Add(2 * time.Second)
	noIdem2.StartedAt = now.Add(2 * time.Second)
	if err := st.Triage().CreateRun(ctx, &noIdem2); err != nil {
		t.Fatalf("CreateRun noIdem2: %v", err)
	}

	// Web subagent run with parent_session_id and NULL service_token_id.
	sessID := sess.ID
	webRun := &TriageRun{
		ID:               "trg_web_001",
		OriginKind:       TriageOriginWebSubagent,
		ParentSessionID:  &sessID,
		ParentToolCallID: "call_sub_1",
		NodeIDsJSON:      `["node_a"]`,
		SkillSlugsJSON:   `[]`,
		Objective:        "Check nginx logs on node_a",
		Status:           TriageRunStatusRunning,
		MaxSteps:         6,
		StartedAt:        now.Add(3 * time.Second),
		CreatedAt:        now.Add(3 * time.Second),
	}
	if err := st.Triage().CreateRun(ctx, webRun); err != nil {
		t.Fatalf("CreateRun webRun: %v", err)
	}

	// Lookup by idempotency key.
	byIdem, err := st.Triage().GetRunByIdempotencyKey(ctx, tok.ID, "idem-key-000000000001")
	if err != nil {
		t.Fatalf("GetRunByIdempotencyKey: %v", err)
	}
	if byIdem.ID != extRun.ID || len(byIdem.NodeIDs()) != 2 || len(byIdem.SkillSlugs()) != 1 {
		t.Fatalf("unexpected byIdem: %+v", byIdem)
	}

	// Progress update on running run succeeds.
	if err := st.Triage().UpdateRunProgress(ctx, extRun.ID, TriageRunProgressUpdate{
		StepsUsed:        3,
		PromptTokens:     500,
		CompletionTokens: 120,
		CachedTokens:     200,
		ProviderID:       "llm_1",
		ModelID:          "gpt-4o",
	}); err != nil {
		t.Fatalf("UpdateRunProgress: %v", err)
	}

	// FinishRun CAS running -> completed succeeds.
	finished, err := st.Triage().FinishRun(ctx, extRun.ID, TriageRunFinishParams{
		Status:               TriageRunStatusCompleted,
		StepsUsed:            4,
		PromptTokens:         800,
		CompletionTokens:     250,
		CachedTokens:         300,
		SummaryMarkdown:      "## Root Cause\nOOM killer terminated worker.",
		SuggestedActionsJSON: `[{"node_id":"node_a","command":"systemctl restart worker","reason":"recover service","risk_hint":"L2"}]`,
		DurationMS:           4200,
		FinishedAt:           now.Add(4200 * time.Millisecond),
	})
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if finished.Status != TriageRunStatusCompleted || finished.StepsUsed != 4 || finished.DurationMS != 4200 || finished.FinishedAt == nil {
		t.Fatalf("unexpected finished run: %+v", finished)
	}

	// Second FinishRun CAS on terminal run MUST fail with ErrConflict.
	if _, err := st.Triage().FinishRun(ctx, extRun.ID, TriageRunFinishParams{
		Status:     TriageRunStatusCanceled,
		FinishedAt: now.Add(5 * time.Second),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second FinishRun error = %v, want ErrConflict", err)
	}

	// UpdateRunProgress on terminal run MUST fail with ErrConflict.
	if err := st.Triage().UpdateRunProgress(ctx, extRun.ID, TriageRunProgressUpdate{StepsUsed: 5}); !errors.Is(err, ErrConflict) {
		t.Fatalf("UpdateRunProgress on terminal run error = %v, want ErrConflict", err)
	}

	// SetHandoffSessionID persists cleanly.
	if err := st.Triage().SetHandoffSessionID(ctx, extRun.ID, sess.ID); err != nil {
		t.Fatalf("SetHandoffSessionID: %v", err)
	}
	reloaded, err := st.Triage().GetRunByID(ctx, extRun.ID)
	if err != nil {
		t.Fatalf("GetRunByID after handoff: %v", err)
	}
	if reloaded.HandoffSessionID != sess.ID {
		t.Fatalf("HandoffSessionID = %q, want %q", reloaded.HandoffSessionID, sess.ID)
	}

	// ListRuns filters (node_id JSON membership, origin, query, pagination).
	byNodeB, totalB, err := st.Triage().ListRuns(ctx, TriageRunFilter{NodeID: "node_b"})
	if err != nil {
		t.Fatalf("ListRuns node_b: %v", err)
	}
	if totalB != 3 || len(byNodeB) != 3 {
		t.Fatalf("ListRuns node_b = (%d, %d), want (3, 3)", len(byNodeB), totalB)
	}
	byWeb, totalWeb, err := st.Triage().ListRuns(ctx, TriageRunFilter{OriginKind: TriageOriginWebSubagent})
	if err != nil {
		t.Fatalf("ListRuns web: %v", err)
	}
	if totalWeb != 1 || len(byWeb) != 1 || byWeb[0].ID != webRun.ID {
		t.Fatalf("unexpected web runs: total=%d items=%+v", totalWeb, byWeb)
	}

	// Deleting parent session sets parent_session_id = NULL without deleting triage_run.
	if err := st.Sessions().Delete(ctx, sess.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	webAfterDel, err := st.Triage().GetRunByID(ctx, webRun.ID)
	if err != nil {
		t.Fatalf("GetRunByID after parent session delete: %v", err)
	}
	if webAfterDel.ParentSessionID != nil {
		t.Fatalf("expected ParentSessionID=nil after session delete, got %q", *webAfterDel.ParentSessionID)
	}
}

func TestTriageRepository_ExecutionsAuditJoinAndOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	tok := &ServiceToken{
		ID:               "st_audit_1",
		Name:             "DSH Audit",
		ActorLabel:       "dsh-prod",
		TokenHash:        "hash_st_audit_1",
		TokenPrefix:      "apis_st_aud1",
		NodeScopeJSON:    `["node_1"]`,
		MaxRiskLevel:     RiskLevelL1,
		L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["triage:delegate"]`,
		ExpiresAt:        now.Add(24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        now,
	}
	seedTestServiceToken(t, st, tok)
	tokID := tok.ID

	runRunning := &TriageRun{
		ID:             "trg_orphan_1",
		OriginKind:     TriageOriginExternalREST,
		ServiceTokenID: &tokID,
		ActorLabel:     "dsh-prod",
		NodeIDsJSON:    `["node_1"]`,
		Objective:      "Check disk pressure",
		Status:         TriageRunStatusRunning,
		MaxSteps:       8,
		StartedAt:      now,
		CreatedAt:      now,
	}
	if err := st.Triage().CreateRun(ctx, runRunning); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Create 3 executions: 1 blocked L2, 1 running L1 -> completed, 1 running L1 orphaned.
	execBlocked := &TriageExecution{
		ID:            "tex_1",
		TriageRunID:   runRunning.ID,
		StepIndex:     1,
		NodeID:        "node_1",
		Command:       "systemctl restart nginx",
		CommandSHA256: "sha_1",
		RiskLevel:     RiskLevelL2,
		GuardRule:     "L2_COMMAND_NOT_ALLOWED",
		GuardReason:   "mutating command",
		Status:        TriageExecStatusBlocked,
		CreatedAt:     now.Add(10 * time.Millisecond),
	}
	if err := st.Triage().CreateExecution(ctx, execBlocked); err != nil {
		t.Fatalf("CreateExecution blocked: %v", err)
	}

	started2 := now.Add(20 * time.Millisecond)
	execDone := &TriageExecution{
		ID:            "tex_2",
		TriageRunID:   runRunning.ID,
		StepIndex:     2,
		NodeID:        "node_1",
		Command:       "df -h",
		CommandSHA256: "sha_2",
		RiskLevel:     RiskLevelL1,
		GuardRule:     "L1_BUILTIN_ALLOWLIST",
		Status:        TriageExecStatusRunning,
		StartedAt:     &started2,
		CreatedAt:     started2,
	}
	if err := st.Triage().CreateExecution(ctx, execDone); err != nil {
		t.Fatalf("CreateExecution done: %v", err)
	}
	exit0 := 0
	finishedExec, err := st.Triage().FinishExecution(ctx, execDone.ID, TriageExecutionFinishParams{
		Status:          TriageExecStatusCompleted,
		ExitCode:        &exit0,
		OutputText:      "Filesystem Size Used Avail Use%",
		OutputTruncated: false,
		DurationMS:      15,
		FinishedAt:      started2.Add(15 * time.Millisecond),
	})
	if err != nil {
		t.Fatalf("FinishExecution: %v", err)
	}
	if finishedExec.Status != TriageExecStatusCompleted || finishedExec.ExitCode == nil || *finishedExec.ExitCode != 0 {
		t.Fatalf("unexpected finishedExec: %+v", finishedExec)
	}
	if finishedExec.OriginKind != TriageOriginExternalREST || finishedExec.ActorLabel != "dsh-prod" {
		t.Fatalf("expected joined provenance on FinishExecution, got origin=%q actor=%q", finishedExec.OriginKind, finishedExec.ActorLabel)
	}
	// Second FinishExecution CAS MUST fail with ErrConflict.
	if _, err := st.Triage().FinishExecution(ctx, execDone.ID, TriageExecutionFinishParams{
		Status:     TriageExecStatusFailed,
		FinishedAt: started2.Add(20 * time.Millisecond),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second FinishExecution error = %v, want ErrConflict", err)
	}

	started3 := now.Add(30 * time.Millisecond)
	execOrphan := &TriageExecution{
		ID:            "tex_3",
		TriageRunID:   runRunning.ID,
		StepIndex:     3,
		NodeID:        "node_1",
		Command:       "iostat -xz 1 1",
		CommandSHA256: "sha_3",
		RiskLevel:     RiskLevelL1,
		GuardRule:     "L1_BUILTIN_ALLOWLIST",
		Status:        TriageExecStatusRunning,
		StartedAt:     &started3,
		CreatedAt:     started3,
	}
	if err := st.Triage().CreateExecution(ctx, execOrphan); err != nil {
		t.Fatalf("CreateExecution orphan: %v", err)
	}

	// GetExecutionByID projects origin_kind & actor_label via SQL JOIN.
	gotByID, err := st.Triage().GetExecutionByID(ctx, execBlocked.ID)
	if err != nil {
		t.Fatalf("GetExecutionByID: %v", err)
	}
	if gotByID.OriginKind != TriageOriginExternalREST || gotByID.ActorLabel != "dsh-prod" {
		t.Fatalf("GetExecutionByID provenance mismatch: %+v", gotByID)
	}

	// ListExecutionsByRun ordered by step_index ASC.
	byRun, err := st.Triage().ListExecutionsByRun(ctx, runRunning.ID)
	if err != nil {
		t.Fatalf("ListExecutionsByRun: %v", err)
	}
	if len(byRun) != 3 || byRun[0].ID != "tex_1" || byRun[1].ID != "tex_2" || byRun[2].ID != "tex_3" {
		t.Fatalf("unexpected ListExecutionsByRun order: %+v", byRun)
	}

	// ListExecutionsForAudit ordered by created_at DESC, id DESC with joined provenance & AuditFilter alignment.
	auditRows, err := st.Triage().ListExecutionsForAudit(ctx, TriageExecutionAuditFilter{
		NodeID: "node_1",
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("ListExecutionsForAudit: %v", err)
	}
	if len(auditRows) != 3 || auditRows[0].ID != "tex_3" || auditRows[1].ID != "tex_2" || auditRows[2].ID != "tex_1" {
		t.Fatalf("unexpected ListExecutionsForAudit order: %+v", auditRows)
	}
	for _, row := range auditRows {
		if row.OriginKind != TriageOriginExternalREST || row.ActorLabel != "dsh-prod" {
			t.Fatalf("audit row missing joined provenance: %+v", row)
		}
	}

	// CommandQuery filter.
	dfRows, err := st.Triage().ListExecutionsForAudit(ctx, TriageExecutionAuditFilter{
		CommandQuery: "df -h",
	})
	if err != nil || len(dfRows) != 1 || dfRows[0].ID != "tex_2" {
		t.Fatalf("CommandQuery filter mismatch: rows=%+v err=%v", dfRows, err)
	}

	// MarkOrphanedRunningAsFailed cleans up BOTH running triage_runs and running triage_executions (P2B-07).
	cleanupAt := now.Add(5 * time.Second)
	affected, err := st.Triage().MarkOrphanedRunningAsFailed(ctx, "server_restarted", cleanupAt)
	if err != nil {
		t.Fatalf("MarkOrphanedRunningAsFailed: %v", err)
	}
	if affected != 1 {
		t.Fatalf("MarkOrphanedRunningAsFailed affected = %d, want 1", affected)
	}

	afterRun, err := st.Triage().GetRunByID(ctx, runRunning.ID)
	if err != nil {
		t.Fatalf("GetRunByID after cleanup: %v", err)
	}
	if afterRun.Status != TriageRunStatusFailed || afterRun.ErrorMessage != "server_restarted" || afterRun.FinishedAt == nil || afterRun.DurationMS != 5000 {
		t.Fatalf("unexpected orphaned run after cleanup: %+v", afterRun)
	}

	afterExec, err := st.Triage().GetExecutionByID(ctx, execOrphan.ID)
	if err != nil {
		t.Fatalf("GetExecutionByID after cleanup: %v", err)
	}
	if afterExec.Status != TriageExecStatusFailed || afterExec.FinishedAt == nil {
		t.Fatalf("expected orphaned running execution to be marked failed, got: %+v", afterExec)
	}
	// Already completed execution must remain untouched.
	afterDoneExec, err := st.Triage().GetExecutionByID(ctx, execDone.ID)
	if err != nil || afterDoneExec.Status != TriageExecStatusCompleted {
		t.Fatalf("completed execution should remain completed, got %+v err=%v", afterDoneExec, err)
	}
}

// TestL06_MarkOrphanedRunningAsFailedDetailed_AdvancesCronFailuresAndCircuitBreaker
// verifies L-06:
//   - An orphaned running cron_triage run increments consecutive_failures (0 -> 1),
//     sets last_run_id, last_run_status="failed", last_run_at, and last_error="server_restarted".
//   - When consecutive_failures is already 4 and an orphaned running run is recovered
//     with threshold=5, the transaction atomically advances consecutive_failures=5,
//     disables the job (enabled=false, next_run_at=NULL, last_error="circuit_breaker_paused"),
//     and returns CircuitBroken=true in OrphanedCronBreakEvent.
//   - Non-cron orphaned runs do not emit cron break events and are still marked failed.
func TestL06_MarkOrphanedRunningAsFailedDetailed_AdvancesCronFailuresAndCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	nextRun := now.Add(15 * time.Minute)

	// Job A: 0 prior failures -> 1 orphaned running run -> 1 failure, still enabled.
	if err := st.CronJobs().Create(ctx, &CronTriageJob{
		ID:                  "crn_l06_single",
		Name:                "Cron Single Orphan",
		CronExpr:            "*/15 * * * *",
		Timezone:            "UTC",
		NodeIDsJSON:         `["node_a"]`,
		SkillSlugsJSON:      `[]`,
		Objective:           "Check disk health",
		MaxSteps:            6,
		TimeoutSec:          120,
		NotifyMinSeverity:   CronNotifyMinWarning,
		Enabled:             true,
		ConsecutiveFailures: 0,
		NextRunAt:           &nextRun,
		CreatedAt:           now,
		UpdatedAt:           now,
	}); err != nil {
		t.Fatalf("Create job A: %v", err)
	}

	// Job B: 4 prior failures -> 1 orphaned running run -> 5 failures, circuit broken & disabled.
	if err := st.CronJobs().Create(ctx, &CronTriageJob{
		ID:                  "crn_l06_break",
		Name:                "Cron Breaker Orphan",
		CronExpr:            "*/15 * * * *",
		Timezone:            "UTC",
		NodeIDsJSON:         `["node_b","node_c"]`,
		SkillSlugsJSON:      `[]`,
		Objective:           "Check memory pressure",
		MaxSteps:            6,
		TimeoutSec:          120,
		NotifyMinSeverity:   CronNotifyMinWarning,
		Enabled:             true,
		ConsecutiveFailures: 4,
		LastError:           "previous_llm_timeout",
		NextRunAt:           &nextRun,
		CreatedAt:           now,
		UpdatedAt:           now,
	}); err != nil {
		t.Fatalf("Create job B: %v", err)
	}

	// Seed orphaned running cron_triage runs for Job A and Job B, plus 1 web_subagent orphan.
	if err := st.Triage().CreateRun(ctx, &TriageRun{
		ID:          "trg_orphan_a",
		OriginKind:  TriageOriginCron,
		ActorLabel:  "cron:Cron Single Orphan",
		CronJobID:   "crn_l06_single",
		NodeIDsJSON: `["node_a"]`,
		Objective:   "Check disk health",
		Status:      TriageRunStatusRunning,
		MaxSteps:    6,
		StartedAt:   now,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("CreateRun trg_orphan_a: %v", err)
	}
	if err := st.Triage().CreateRun(ctx, &TriageRun{
		ID:          "trg_orphan_b",
		OriginKind:  TriageOriginCron,
		ActorLabel:  "cron:Cron Breaker Orphan",
		CronJobID:   "crn_l06_break",
		NodeIDsJSON: `["node_b","node_c"]`,
		Objective:   "Check memory pressure",
		Status:      TriageRunStatusRunning,
		MaxSteps:    6,
		StartedAt:   now.Add(time.Second),
		CreatedAt:   now.Add(time.Second),
	}); err != nil {
		t.Fatalf("CreateRun trg_orphan_b: %v", err)
	}
	if err := st.Triage().CreateRun(ctx, &TriageRun{
		ID:          "trg_orphan_web",
		OriginKind:  TriageOriginWebSubagent,
		NodeIDsJSON: `["node_a"]`,
		Objective:   "Manual subagent check",
		Status:      TriageRunStatusRunning,
		MaxSteps:    6,
		StartedAt:   now.Add(2 * time.Second),
		CreatedAt:   now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CreateRun trg_orphan_web: %v", err)
	}

	cleanupAt := now.Add(10 * time.Second)
	affected, events, err := st.Triage().MarkOrphanedRunningAsFailedDetailed(ctx, "server_restarted", cleanupAt, 5)
	if err != nil {
		t.Fatalf("MarkOrphanedRunningAsFailedDetailed: %v", err)
	}
	if affected != 3 {
		t.Fatalf("affected = %d, want 3", affected)
	}
	if len(events) != 2 {
		t.Fatalf("len(events) = %d, want 2: %+v", len(events), events)
	}

	// Verify Job A (0 -> 1, not broken).
	evA := events[0]
	if evA.JobID != "crn_l06_single" || evA.JobName != "Cron Single Orphan" ||
		evA.LastRunID != "trg_orphan_a" || evA.ConsecutiveFailures != 1 || evA.CircuitBroken {
		t.Fatalf("unexpected event A: %+v", evA)
	}
	jobA, err := st.CronJobs().GetByID(ctx, "crn_l06_single")
	if err != nil {
		t.Fatalf("GetByID job A: %v", err)
	}
	if !jobA.Enabled || jobA.ConsecutiveFailures != 1 || jobA.LastRunID != "trg_orphan_a" ||
		jobA.LastRunStatus != "failed" || jobA.LastError != "server_restarted" ||
		jobA.LastRunAt == nil || !jobA.LastRunAt.Equal(cleanupAt) {
		t.Fatalf("unexpected persisted job A: %+v", jobA)
	}

	// Verify Job B (4 -> 5, circuit broken & disabled).
	evB := events[1]
	if evB.JobID != "crn_l06_break" || evB.JobName != "Cron Breaker Orphan" ||
		evB.LastRunID != "trg_orphan_b" || evB.ConsecutiveFailures != 5 || !evB.CircuitBroken ||
		len(evB.NodeIDs) != 2 || evB.Objective != "Check memory pressure" {
		t.Fatalf("unexpected event B: %+v", evB)
	}
	jobB, err := st.CronJobs().GetByID(ctx, "crn_l06_break")
	if err != nil {
		t.Fatalf("GetByID job B: %v", err)
	}
	if jobB.Enabled || jobB.ConsecutiveFailures != 5 || jobB.LastRunID != "trg_orphan_b" ||
		jobB.LastRunStatus != "failed" || jobB.LastError != "circuit_breaker_paused" ||
		jobB.NextRunAt != nil || jobB.LastRunAt == nil || !jobB.LastRunAt.Equal(cleanupAt) {
		t.Fatalf("unexpected persisted job B: %+v", jobB)
	}

	// Idempotent second call must affect 0 rows and return 0 events.
	affected2, events2, err := st.Triage().MarkOrphanedRunningAsFailedDetailed(ctx, "server_restarted", cleanupAt.Add(time.Second), 5)
	if err != nil || affected2 != 0 || len(events2) != 0 {
		t.Fatalf("second cleanup = (%d, %+v, %v), want (0, empty, nil)", affected2, events2, err)
	}
}
