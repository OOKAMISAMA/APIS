package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func openLegacyV13SQLiteForTest(t *testing.T, ctx context.Context, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("sql.Open v13 db: %v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = db.Close()
		t.Fatalf("pragma foreign_keys: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		);`); err != nil {
		_ = db.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version >= 14 {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			_ = db.Close()
			t.Fatalf("begin tx for v%d: %v", m.version, err)
		}
		for i, stmt := range m.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				_ = db.Close()
				t.Fatalf("apply v%d stmt %d: %v", m.version, i, err)
			}
		}
		if m.afterFn != nil {
			if err := m.afterFn(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = db.Close()
				t.Fatalf("afterFn v%d: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version,
			m.name,
			int64(1700000000000+m.version),
		); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			t.Fatalf("record v%d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			_ = db.Close()
			t.Fatalf("commit v%d: %v", m.version, err)
		}
	}
	return db
}

func TestMigration014_SessionNodeHistoryTriggersBackfillAndDeletePersistence(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	// 1. Fresh DB: triggers capture session_nodes & command_executions and survive RemoveNode and Node.Delete.
	t.Run("triggers_unbind_delete_and_session_cascade", func(t *testing.T) {
		st, err := OpenSQLite(ctx, filepath.Join(t.TempDir(), "fresh.db"))
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer st.Close()

		for _, id := range []string{"node_a", "node_b", "node_c"} {
			if err := st.Nodes().Create(ctx, &Node{
				ID:         id,
				Name:       "srv-" + id,
				SecretHash: HashNodeSecret("sec-" + id),
				Status:     NodeStatusOnline,
				CreatedAt:  now,
			}); err != nil {
				t.Fatalf("create node %s: %v", id, err)
			}
		}

		for _, sid := range []string{"sess_mix", "sess_cmd", "sess_pure_a"} {
			if err := st.Sessions().Create(ctx, &Session{
				ID:        sid,
				Title:     "title-" + sid,
				CreatedAt: now,
				UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create session %s: %v", sid, err)
			}
		}

		// Bind node_a and node_b to sess_mix, and node_a to sess_pure_a.
		for _, sn := range []*SessionNode{
			{SessionID: "sess_mix", NodeID: "node_a", ColorToken: "blue", AddedAt: now},
			{SessionID: "sess_mix", NodeID: "node_b", ColorToken: "amber", AddedAt: now},
			{SessionID: "sess_pure_a", NodeID: "node_a", ColorToken: "blue", AddedAt: now},
		} {
			if err := st.Sessions().AddNode(ctx, sn); err != nil {
				t.Fatalf("AddNode(%s, %s): %v", sn.SessionID, sn.NodeID, err)
			}
		}

		// Command execution on node_c without session_nodes binding triggers trg_cmd_exec_history_ai.
		if err := st.CommandExecutions().Create(ctx, &CommandExecution{
			ID:              "cmd_hist_c",
			SessionID:       "sess_cmd",
			NodeID:          "node_c",
			OriginalCommand: "uptime",
			FinalCommand:    "uptime",
			RiskLevel:       RiskLevelL1,
			TriggerType:     TriggerL1Auto,
			Status:          "completed",
			CreatedAt:       now,
		}); err != nil {
			t.Fatalf("create command execution: %v", err)
		}

		// Unbind node_b from sess_mix -> historical set must STILL include node_b.
		if err := st.Sessions().RemoveNode(ctx, "sess_mix", "node_b"); err != nil {
			t.Fatalf("RemoveNode: %v", err)
		}
		got, err := st.Sessions().ListHistoricalNodeIDsBySessionIDs(ctx, []string{"sess_mix", "sess_cmd", "sess_pure_a"})
		if err != nil {
			t.Fatalf("ListHistoricalNodeIDsBySessionIDs after unbind: %v", err)
		}
		if !got["sess_mix"].Complete || !reflect.DeepEqual(got["sess_mix"].NodeIDs, []string{"node_a", "node_b"}) {
			t.Fatalf("sess_mix historical snapshot after unbind = %+v, want Complete=true NodeIDs=[node_a node_b]", got["sess_mix"])
		}
		if !got["sess_cmd"].Complete || !reflect.DeepEqual(got["sess_cmd"].NodeIDs, []string{"node_c"}) {
			t.Fatalf("sess_cmd historical snapshot = %+v, want Complete=true NodeIDs=[node_c]", got["sess_cmd"])
		}
		if !got["sess_pure_a"].Complete || !reflect.DeepEqual(got["sess_pure_a"].NodeIDs, []string{"node_a"}) {
			t.Fatalf("sess_pure_a historical snapshot = %+v, want Complete=true NodeIDs=[node_a]", got["sess_pure_a"])
		}

		// Delete node_b and node_c (triggers ON DELETE CASCADE on session_nodes and command_executions) ->
		// session_node_history MUST permanently preserve node_b and node_c.
		if err := st.Nodes().Delete(ctx, "node_b"); err != nil {
			t.Fatalf("delete node_b: %v", err)
		}
		if err := st.Nodes().Delete(ctx, "node_c"); err != nil {
			t.Fatalf("delete node_c: %v", err)
		}

		gotAfterDelete, err := st.Sessions().ListHistoricalNodeIDsBySessionIDs(ctx, []string{"sess_mix", "sess_cmd", "sess_pure_a"})
		if err != nil {
			t.Fatalf("ListHistoricalNodeIDsBySessionIDs after node delete: %v", err)
		}
		if !gotAfterDelete["sess_mix"].Complete || !reflect.DeepEqual(gotAfterDelete["sess_mix"].NodeIDs, []string{"node_a", "node_b"}) {
			t.Fatalf("sess_mix historical snapshot after node_b delete = %+v, want Complete=true NodeIDs=[node_a node_b]", gotAfterDelete["sess_mix"])
		}
		if !gotAfterDelete["sess_cmd"].Complete || !reflect.DeepEqual(gotAfterDelete["sess_cmd"].NodeIDs, []string{"node_c"}) {
			t.Fatalf("sess_cmd historical snapshot after node_c delete = %+v, want Complete=true NodeIDs=[node_c]", gotAfterDelete["sess_cmd"])
		}

		// Deleting the session itself cascades cleanly to session_node_history.
		if err := st.Sessions().Delete(ctx, "sess_mix"); err != nil {
			t.Fatalf("delete sess_mix: %v", err)
		}
		var remaining int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM session_node_history WHERE session_id = 'sess_mix'`).Scan(&remaining); err != nil {
			t.Fatalf("count session_node_history: %v", err)
		}
		if remaining != 0 {
			t.Fatalf("expected session delete to cascade session_node_history, remaining=%d", remaining)
		}
	})

	// 2. Upgrade backfill: simulate a genuine v13 database, apply migration 014, verify backfill survives node deletion
	// and legacy sessions are marked node_history_complete = 0.
	t.Run("migration_014_backfill_from_v13", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "upgrade_v13.db")
		rawDB := openLegacyV13SQLiteForTest(t, ctx, dbPath)
		nowMS := now.UnixMilli()

		// Seed legacy v13 rows directly (no migration 014 column/table/triggers exist).
		for _, id := range []string{"node_old_a", "node_old_b"} {
			if _, err := rawDB.ExecContext(
				ctx,
				`INSERT INTO nodes (id, name, secret_hash, status, created_at) VALUES (?, ?, ?, 'online', ?)`,
				id, id, HashNodeSecret("sec-"+id), nowMS,
			); err != nil {
				t.Fatalf("seed legacy node %s: %v", id, err)
			}
		}
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO sessions (id, title, title_source, created_at, updated_at) VALUES ('sess_legacy', 'Legacy Session', 'manual', ?, ?)`,
			nowMS, nowMS,
		); err != nil {
			t.Fatalf("seed legacy session: %v", err)
		}
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES ('sess_legacy', 'node_old_a', 'blue', ?)`,
			nowMS,
		); err != nil {
			t.Fatalf("seed legacy session_node: %v", err)
		}
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO command_executions (id, session_id, node_id, original_command, final_command, risk_level, trigger_type, status, created_at)
			 VALUES ('cmd_legacy_b', 'sess_legacy', 'node_old_b', 'df -h', 'df -h', 'L1', 'l1_auto', 'completed', ?)`,
			nowMS,
		); err != nil {
			t.Fatalf("seed legacy command execution: %v", err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close v13 db: %v", err)
		}

		// Re-open with OpenSQLite to run Migration 014 backfill and completeness marking.
		st2, err := OpenSQLite(ctx, dbPath)
		if err != nil {
			t.Fatalf("re-open for migration 014: %v", err)
		}
		defer st2.Close()

		// Delete node_old_b (cascades command_executions) -> backfill in session_node_history must retain it.
		if err := st2.Nodes().Delete(ctx, "node_old_b"); err != nil {
			t.Fatalf("delete node_old_b: %v", err)
		}

		hist, err := st2.Sessions().ListHistoricalNodeIDsBySessionIDs(ctx, []string{"sess_legacy"})
		if err != nil {
			t.Fatalf("ListHistoricalNodeIDsBySessionIDs after backfill: %v", err)
		}
		if hist["sess_legacy"].Complete {
			t.Fatalf("expected pre-014 sess_legacy Complete=false, got true")
		}
		if !reflect.DeepEqual(hist["sess_legacy"].NodeIDs, []string{"node_old_a", "node_old_b"}) {
			t.Fatalf("backfilled historical nodes = %v, want [node_old_a node_old_b]", hist["sess_legacy"].NodeIDs)
		}

		// Verify version 14 is recorded in schema_migrations with INTEGER millisecond timestamp.
		var appliedAt int64
		if err := st2.db.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 14`).Scan(&appliedAt); err != nil {
			if err == sql.ErrNoRows {
				t.Fatalf("migration 14 not recorded in schema_migrations")
			}
			t.Fatalf("query migration 14: %v", err)
		}
		if appliedAt <= 0 {
			t.Fatalf("invalid applied_at = %d", appliedAt)
		}
	})

	// 3. H-02-R1 regression: genuine v13 -> 014 upgrade with pre-014 unbind and pre-014 node delete.
	t.Run("h02_r1_upgrade_v13_to_014_marks_legacy_sessions_incomplete_and_filters_search", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "upgrade_v13_h02r1.db")
		rawDB := openLegacyV13SQLiteForTest(t, ctx, dbPath)
		nowMS := now.UnixMilli()

		for _, id := range []string{"node_a", "node_b"} {
			if _, err := rawDB.ExecContext(
				ctx,
				`INSERT INTO nodes (id, name, secret_hash, status, created_at) VALUES (?, ?, ?, 'online', ?)`,
				id, "srv-"+id, HashNodeSecret("sec-"+id), nowMS,
			); err != nil {
				t.Fatalf("seed node %s: %v", id, err)
			}
		}

		// Seed sess_legacy_unbind: bind node_a & node_b, write messages, then unbind node_b BEFORE 014.
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO sessions (id, title, title_source, created_at, updated_at)
			 VALUES ('sess_legacy_unbind', 'Legacy Unbind h02r1_shared_kw zx', 'manual', ?, ?)`,
			nowMS, nowMS,
		); err != nil {
			t.Fatalf("seed sess_legacy_unbind: %v", err)
		}
		for _, nid := range []string{"node_a", "node_b"} {
			if _, err := rawDB.ExecContext(
				ctx,
				`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES ('sess_legacy_unbind', ?, 'blue', ?)`,
				nid, nowMS,
			); err != nil {
				t.Fatalf("bind %s to sess_legacy_unbind: %v", nid, err)
			}
		}
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO messages (id, session_id, role, content, seq, created_at)
			 VALUES ('msg_lu_asst', 'sess_legacy_unbind', 'assistant', 'legacy unbind finding h02r1_shared_kw h02r1_unbind_only zx', 1, ?)`,
			nowMS+1000,
		); err != nil {
			t.Fatalf("seed msg for sess_legacy_unbind: %v", err)
		}
		if _, err := rawDB.ExecContext(
			ctx,
			`DELETE FROM session_nodes WHERE session_id = 'sess_legacy_unbind' AND node_id = 'node_b'`,
		); err != nil {
			t.Fatalf("pre-014 unbind node_b: %v", err)
		}

		// Seed sess_legacy_delete: bind node_a & node_b, write messages, then delete node_b BEFORE 014.
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO sessions (id, title, title_source, created_at, updated_at)
			 VALUES ('sess_legacy_delete', 'Legacy Delete h02r1_shared_kw zx', 'manual', ?, ?)`,
			nowMS+2000, nowMS+2000,
		); err != nil {
			t.Fatalf("seed sess_legacy_delete: %v", err)
		}
		for _, nid := range []string{"node_a", "node_b"} {
			if _, err := rawDB.ExecContext(
				ctx,
				`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES ('sess_legacy_delete', ?, 'amber', ?)`,
				nid, nowMS+2000,
			); err != nil {
				t.Fatalf("bind %s to sess_legacy_delete: %v", nid, err)
			}
		}
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO messages (id, session_id, role, content, seq, created_at)
			 VALUES ('msg_ld_asst', 'sess_legacy_delete', 'assistant', 'legacy delete finding h02r1_shared_kw h02r1_delete_only zx', 1, ?)`,
			nowMS+3000,
		); err != nil {
			t.Fatalf("seed msg for sess_legacy_delete: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `DELETE FROM nodes WHERE id = 'node_b'`); err != nil {
			t.Fatalf("pre-014 delete node_b: %v", err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close v13 db: %v", err)
		}

		// Upgrade v13 -> 014 via OpenSQLite (calls Migrate()).
		st, err := OpenSQLite(ctx, dbPath)
		if err != nil {
			t.Fatalf("OpenSQLite upgrade v13->014: %v", err)
		}
		defer st.Close()

		// Create post-014 session bound to node_a.
		if err := st.Sessions().Create(ctx, &Session{
			ID:        "sess_post_014",
			Title:     "Post 014 h02r1_shared_kw zx",
			CreatedAt: now.Add(10 * time.Second),
			UpdatedAt: now.Add(10 * time.Second),
		}); err != nil {
			t.Fatalf("create sess_post_014: %v", err)
		}
		if err := st.Sessions().AddNode(ctx, &SessionNode{
			SessionID:  "sess_post_014",
			NodeID:     "node_a",
			ColorToken: "green",
			AddedAt:    now.Add(10 * time.Second),
		}); err != nil {
			t.Fatalf("bind node_a to sess_post_014: %v", err)
		}
		if err := st.Messages().Create(ctx, &Message{
			ID:        "msg_post_asst",
			SessionID: "sess_post_014",
			Role:      RoleAssistant,
			Content:   "post 014 content h02r1_shared_kw zx",
			CreatedAt: now.Add(11 * time.Second),
		}); err != nil {
			t.Fatalf("seed msg for sess_post_014: %v", err)
		}

		// Assert node_history_complete flags via SQL column, GetByID, and batch snapshot.
		for _, tc := range []struct {
			sid          string
			wantComplete bool
		}{
			{"sess_legacy_unbind", false},
			{"sess_legacy_delete", false},
			{"sess_post_014", true},
		} {
			var rawFlag int
			if err := st.db.QueryRowContext(ctx, `SELECT node_history_complete FROM sessions WHERE id = ?`, tc.sid).Scan(&rawFlag); err != nil {
				t.Fatalf("query node_history_complete for %s: %v", tc.sid, err)
			}
			if (rawFlag != 0) != tc.wantComplete {
				t.Fatalf("SQL node_history_complete(%s) = %d, wantComplete=%v", tc.sid, rawFlag, tc.wantComplete)
			}
			sess, err := st.Sessions().GetByID(ctx, tc.sid)
			if err != nil {
				t.Fatalf("GetByID(%s): %v", tc.sid, err)
			}
			if sess.NodeHistoryComplete != tc.wantComplete {
				t.Fatalf("GetByID(%s).NodeHistoryComplete = %v, want %v", tc.sid, sess.NodeHistoryComplete, tc.wantComplete)
			}
		}

		snaps, err := st.Sessions().ListHistoricalNodeIDsBySessionIDs(ctx, []string{"sess_legacy_unbind", "sess_legacy_delete", "sess_post_014"})
		if err != nil {
			t.Fatalf("ListHistoricalNodeIDsBySessionIDs: %v", err)
		}
		if snaps["sess_legacy_unbind"].Complete || snaps["sess_legacy_delete"].Complete {
			t.Fatalf("expected legacy snapshots Complete=false, got unbind=%+v delete=%+v", snaps["sess_legacy_unbind"], snaps["sess_legacy_delete"])
		}
		if !snaps["sess_post_014"].Complete || !reflect.DeepEqual(snaps["sess_post_014"].NodeIDs, []string{"node_a"}) {
			t.Fatalf("unexpected sess_post_014 snapshot: %+v", snaps["sess_post_014"])
		}

		// Search with OnlyCompleteNodeHistory=false (Web admin mode) returns all 3 sessions (both FTS5 and <3-char LIKE).
		for _, q := range []string{"h02r1_shared_kw", "zx"} {
			adminPage, err := st.Sessions().Search(ctx, SessionSearchFilter{
				Query:                   q,
				IncludeCommands:         true,
				OnlyCompleteNodeHistory: false,
				Now:                     now.Add(20 * time.Second),
			})
			if err != nil {
				t.Fatalf("admin Search(%q): %v", q, err)
			}
			if adminPage.TotalSessions != 3 {
				t.Fatalf("admin Search(%q) TotalSessions = %d, want 3 (items=%+v)", q, adminPage.TotalSessions, adminPage.Items)
			}

			// Search with OnlyCompleteNodeHistory=true excludes both legacy sessions and returns ONLY sess_post_014.
			strictPage, err := st.Sessions().Search(ctx, SessionSearchFilter{
				Query:                   q,
				IncludeCommands:         true,
				OnlyCompleteNodeHistory: true,
				Now:                     now.Add(20 * time.Second),
			})
			if err != nil {
				t.Fatalf("strict Search(%q): %v", q, err)
			}
			if strictPage.TotalSessions != 1 || len(strictPage.Items) != 1 || strictPage.Items[0].SessionID != "sess_post_014" {
				t.Fatalf("strict Search(%q) = total=%d items=%+v, want strictly [sess_post_014]", q, strictPage.TotalSessions, strictPage.Items)
			}
		}

		// Legacy-only keywords return strictly 0 results under OnlyCompleteNodeHistory=true.
		for _, legacyOnly := range []string{"h02r1_unbind_only", "h02r1_delete_only"} {
			strictPage, err := st.Sessions().Search(ctx, SessionSearchFilter{
				Query:                   legacyOnly,
				IncludeCommands:         true,
				OnlyCompleteNodeHistory: true,
				Now:                     now.Add(20 * time.Second),
			})
			if err != nil {
				t.Fatalf("strict Search(%q): %v", legacyOnly, err)
			}
			if strictPage.TotalSessions != 0 || strictPage.TotalHits != 0 || len(strictPage.Items) != 0 {
				t.Fatalf("strict Search(%q) leaked legacy session: %+v", legacyOnly, strictPage)
			}
		}
	})
}
