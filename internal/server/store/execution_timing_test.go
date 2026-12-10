package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func TestMigration004_CommandExecutionStartedAtAndStaleRecovery(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v3.db")

	// 1. Seed a legacy v3 database (no `started_at` column on command_executions).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	legacyDDL := []string{
		`PRAGMA foreign_keys = ON;`,
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`,
		`CREATE TABLE llm_providers (id TEXT PRIMARY KEY, name TEXT NOT NULL, base_url TEXT NOT NULL, api_key_encrypted TEXT NOT NULL, model_id TEXT NOT NULL, temperature REAL NOT NULL DEFAULT 0.1, max_tool_steps INTEGER NOT NULL DEFAULT 15, is_default INTEGER NOT NULL DEFAULT 0, provider_type TEXT NOT NULL DEFAULT 'openai', wire_api TEXT NOT NULL DEFAULT 'openai_chat', auth_type TEXT NOT NULL DEFAULT 'api_key', oauth_tokens_encrypted TEXT NOT NULL DEFAULT '', oauth_account_id TEXT NOT NULL DEFAULT '', oauth_expires_at INTEGER, extra_config_json TEXT NOT NULL DEFAULT '{}');`,
		`CREATE TABLE nodes (id TEXT PRIMARY KEY, name TEXT NOT NULL, secret_hash TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'offline', connect_mode TEXT NOT NULL DEFAULT 'direct', via_relay_node_id TEXT, relay_listen_addr TEXT NOT NULL DEFAULT '', internal_ip TEXT NOT NULL DEFAULT '', public_ip TEXT NOT NULL DEFAULT '', os_info TEXT NOT NULL DEFAULT '', tags_json TEXT NOT NULL DEFAULT '[]', node_context TEXT NOT NULL DEFAULT '', metrics_json TEXT NOT NULL DEFAULT '{}', last_heartbeat_at INTEGER, created_at INTEGER NOT NULL);`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT NOT NULL, llm_provider_id TEXT, auto_mode_until INTEGER, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, system_prompt_snapshot TEXT NOT NULL DEFAULT '', prompt_snapshot_meta_json TEXT NOT NULL DEFAULT '{}', affinity_epoch INTEGER NOT NULL DEFAULT 0, cache_stats_json TEXT NOT NULL DEFAULT '{}', rollup_anchor_message_id TEXT NOT NULL DEFAULT '', rollup_summary_text TEXT NOT NULL DEFAULT '');`,
		`CREATE TABLE session_nodes (session_id TEXT NOT NULL, node_id TEXT NOT NULL, color_token TEXT NOT NULL, added_at INTEGER NOT NULL, PRIMARY KEY (session_id, node_id));`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT NOT NULL DEFAULT '', tool_calls_json TEXT NOT NULL DEFAULT '[]', created_at INTEGER NOT NULL, blocks_json TEXT NOT NULL DEFAULT '');`,
		`CREATE TABLE command_executions (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, message_id TEXT, node_id TEXT NOT NULL, original_command TEXT NOT NULL, final_command TEXT NOT NULL, risk_level TEXT NOT NULL, trigger_type TEXT NOT NULL, reject_reason TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, exit_code INTEGER, output_text TEXT NOT NULL DEFAULT '', truncated INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);`,
		`CREATE TABLE settings (key TEXT PRIMARY KEY, value_json TEXT NOT NULL, updated_at INTEGER NOT NULL);`,
	}
	for _, stmt := range legacyDDL {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("exec legacy ddl %q: %v", stmt, err)
		}
	}
	baseTime := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	for _, m := range []struct {
		v int
		n string
	}{{1, "001_init_schema"}, {2, "002_llm_providers_multi_protocol"}, {3, "003_session_cache_affinity"}} {
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`, m.v, m.n, baseTime.UnixMilli()); err != nil {
			t.Fatalf("insert migration %d: %v", m.v, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO nodes (id, name, secret_hash, status, connect_mode, created_at) VALUES ('n1', 'app-01', 'h', 'online', 'direct', ?)`, baseTime.UnixMilli()); err != nil {
		t.Fatalf("insert node: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sessions (id, title, created_at, updated_at) VALUES ('s1', 'legacy', ?, ?)`, baseTime.UnixMilli(), baseTime.UnixMilli()); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	// Legacy running row (no started_at column yet).
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO command_executions (id, session_id, node_id, original_command, final_command, risk_level, trigger_type, status, duration_ms, created_at) VALUES ('exec_legacy_running', 's1', 'n1', 'tail -f /var/log/syslog', 'tail -f /var/log/syslog', 'L1', 'l1_auto', 'running', 0, ?)`, baseTime.UnixMilli()); err != nil {
		t.Fatalf("insert legacy running exec: %v", err)
	}
	// Completed row must remain untouched by startup recovery.
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO command_executions (id, session_id, node_id, original_command, final_command, risk_level, trigger_type, status, exit_code, duration_ms, created_at) VALUES ('exec_completed', 's1', 'n1', 'uptime', 'uptime', 'L1', 'l1_auto', 'completed', 0, 120, ?)`, baseTime.UnixMilli()); err != nil {
		t.Fatalf("insert legacy completed exec: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// 2. Open with OpenSQLite -> applies migration 004.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrade to v4: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Legacy row has StartedAt == nil and EffectiveStartedAt() falls back to CreatedAt.
	legacyRunning, err := st.CommandExecutions().GetByID(ctx, "exec_legacy_running")
	if err != nil {
		t.Fatalf("GetByID(exec_legacy_running): %v", err)
	}
	if legacyRunning.StartedAt != nil {
		t.Fatalf("expected nil StartedAt for legacy record, got %v", legacyRunning.StartedAt)
	}
	if !legacyRunning.EffectiveStartedAt().Equal(baseTime) {
		t.Fatalf("EffectiveStartedAt() = %v, want %v", legacyRunning.EffectiveStartedAt(), baseTime)
	}

	// 3. Insert an L2 approved running row with distinct created_at (baseTime) and started_at (baseTime+20s).
	l2Started := baseTime.Add(20 * time.Second)
	if err := st.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "exec_l2_running",
		SessionID:       "s1",
		NodeID:          "n1",
		OriginalCommand: "systemctl reload nginx",
		FinalCommand:    "systemctl reload nginx",
		RiskLevel:       RiskLevelL2,
		TriggerType:     TriggerApproved,
		Status:          "running",
		StartedAt:       &l2Started,
		CreatedAt:       baseTime,
	}); err != nil {
		t.Fatalf("Create(exec_l2_running): %v", err)
	}

	// Insert a running row with future started_at to verify non-negative clamping on recovery.
	futureStart := baseTime.Add(5 * time.Minute)
	if err := st.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "exec_future_running",
		SessionID:       "s1",
		NodeID:          "n1",
		OriginalCommand: "sleep 10",
		FinalCommand:    "sleep 10",
		RiskLevel:       RiskLevelL1,
		TriggerType:     TriggerL1Auto,
		Status:          "running",
		StartedAt:       &futureStart,
		CreatedAt:       baseTime,
	}); err != nil {
		t.Fatalf("Create(exec_future_running): %v", err)
	}

	// 4. Run startup recovery at baseTime + 27s.
	recoverAt := baseTime.Add(27 * time.Second)
	affected, err := st.CommandExecutions().MarkStaleRunningInterrupted(ctx, recoverAt)
	if err != nil {
		t.Fatalf("MarkStaleRunningInterrupted: %v", err)
	}
	if affected != 3 {
		t.Fatalf("recovered rows = %d, want 3", affected)
	}

	// Legacy row (no started_at) falls back to created_at -> 27000ms.
	gotLegacy, _ := st.CommandExecutions().GetByID(ctx, "exec_legacy_running")
	if gotLegacy.Status != protocol.TaskStatusConnectionLost || gotLegacy.DurationMS != 27_000 {
		t.Fatalf("legacy recovered = {status:%s duration_ms:%d}, want {connection_lost 27000}", gotLegacy.Status, gotLegacy.DurationMS)
	}

	// L2 row uses started_at (NOT created_at) -> 7000ms (excludes 20s approval wait).
	gotL2, _ := st.CommandExecutions().GetByID(ctx, "exec_l2_running")
	if gotL2.Status != protocol.TaskStatusConnectionLost || gotL2.DurationMS != 7_000 {
		t.Fatalf("l2 recovered = {status:%s duration_ms:%d}, want {connection_lost 7000}", gotL2.Status, gotL2.DurationMS)
	}

	// Future started_at row clamps duration_ms to 0 (non-negative).
	gotFuture, _ := st.CommandExecutions().GetByID(ctx, "exec_future_running")
	if gotFuture.Status != protocol.TaskStatusConnectionLost || gotFuture.DurationMS != 0 {
		t.Fatalf("future recovered = {status:%s duration_ms:%d}, want {connection_lost 0}", gotFuture.Status, gotFuture.DurationMS)
	}

	// Completed row stays completed with original duration_ms.
	gotDone, _ := st.CommandExecutions().GetByID(ctx, "exec_completed")
	if gotDone.Status != "completed" || gotDone.DurationMS != 120 {
		t.Fatalf("completed row mutated: %+v", gotDone)
	}
}
