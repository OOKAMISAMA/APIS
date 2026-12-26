package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func openTestSQLiteAtV17(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v17 sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)

	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign_keys on v17 db: %v", err)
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
		if m.version >= 18 {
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

func openMigration018TestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "phase3b_test.db")
	st, err := OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// TestMigration018_P3B05_UpgradeLineageDeleteAndFTS5 verifies P3B-05:
//   - Upgrading a populated v17 database to v18 preserves 100% of sessions & messages.
//   - Deleting a parent session triggers ON DELETE SET NULL on forked_from_session_id
//     while retaining forked_from_title & forked_from_message_id.
//   - All session read paths (GetByID, List, ListFiltered) project forked_from_*.
//   - FTS5 search hits newly forked session title & cloned messages via existing triggers.
func TestMigration018_P3B05_UpgradeLineageDeleteAndFTS5(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v17_to_v18.db")

	rawDB := openTestSQLiteAtV17(t, dbPath)
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	baseMS := base.UnixMilli()

	seedStmts := []string{
		fmt.Sprintf(`INSERT INTO nodes (id, name, secret_hash, status, created_at) VALUES ('node_v17', 'v17-node', 'hash_v17', 'online', %d)`, baseMS),
		fmt.Sprintf(`INSERT INTO sessions (id, title, title_source, created_at, updated_at) VALUES ('sess_v17_a', 'Legacy Nginx Outage', 'manual', %d, %d)`, baseMS, baseMS+1000),
		fmt.Sprintf(`INSERT INTO sessions (id, title, title_source, created_at, updated_at) VALUES ('sess_v17_b', 'Legacy Redis Latency', 'manual', %d, %d)`, baseMS+2000, baseMS+3000),
		fmt.Sprintf(`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES ('sess_v17_a', 'node_v17', 'blue', %d)`, baseMS),
		fmt.Sprintf(`INSERT INTO messages (id, session_id, role, content, seq, created_at) VALUES ('msg_v17_1', 'sess_v17_a', 'user', 'Check nginx upstream 502 error', 1, %d)`, baseMS+100),
		fmt.Sprintf(`INSERT INTO messages (id, session_id, role, content, seq, created_at) VALUES ('msg_v17_2', 'sess_v17_a', 'assistant', 'Found php-fpm socket backlog exhaustion', 2, %d)`, baseMS+200),
		fmt.Sprintf(`INSERT INTO messages (id, session_id, role, content, seq, created_at) VALUES ('msg_v17_3', 'sess_v17_b', 'user', 'Check redis slowlog spikes', 1, %d)`, baseMS+2100),
	}
	for i, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v17 stmt %d: %v", i, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v17 db: %v", err)
	}

	// Upgrade v17 -> v18 via OpenSQLite.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v17 -> v18 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify schema_migrations entry for v18.
	var (
		migName   string
		appliedAt int64
	)
	if err := st.db.QueryRowContext(ctx, `SELECT name, applied_at FROM schema_migrations WHERE version = 18`).Scan(&migName, &appliedAt); err != nil {
		t.Fatalf("query migration 18: %v", err)
	}
	if migName != "018_session_fork_lineage" {
		t.Fatalf("migration 18 name = %q, want 018_session_fork_lineage", migName)
	}
	if appliedAt < 1_700_000_000_000 {
		t.Fatalf("migration 18 applied_at = %d, want UTC Unix ms", appliedAt)
	}

	// Verify PRAGMA foreign_keys = 1 and 0 foreign_key_check violations.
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

	// Verify idx_sessions_forked_from index exists.
	var idxName string
	if err := st.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_forked_from'`).Scan(&idxName); err != nil {
		t.Fatalf("expected index idx_sessions_forked_from to exist: %v", err)
	}

	// Verify Migrate is idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}

	// Verify 100% zero data loss for legacy v17 sessions & messages.
	allSess, err := st.Sessions().List(ctx)
	if err != nil {
		t.Fatalf("List sessions after v18 upgrade: %v", err)
	}
	if len(allSess) != 2 {
		t.Fatalf("sessions count = %d, want 2", len(allSess))
	}
	sessA, err := st.Sessions().GetByID(ctx, "sess_v17_a")
	if err != nil {
		t.Fatalf("GetByID sess_v17_a: %v", err)
	}
	if sessA.ForkedFromSessionID != "" || sessA.ForkedFromMessageID != "" || sessA.ForkedFromTitle != "" {
		t.Fatalf("legacy session expected empty fork lineage, got (%q, %q, %q)", sessA.ForkedFromSessionID, sessA.ForkedFromMessageID, sessA.ForkedFromTitle)
	}
	msgsA, err := st.Messages().ListBySession(ctx, "sess_v17_a")
	if err != nil {
		t.Fatalf("ListBySession sess_v17_a: %v", err)
	}
	if len(msgsA) != 2 {
		t.Fatalf("sess_v17_a messages count = %d, want 2", len(msgsA))
	}

	// Verify creating a brand-new root session with empty ForkedFromSessionID stores SQL NULL (not "").
	if err := st.Sessions().Create(ctx, &Session{
		ID:        "sess_root_new",
		Title:     "Root Session",
		CreatedAt: base.Add(10 * time.Second),
		UpdatedAt: base.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("Create root session failed: %v", err)
	}
	var rawForkParent sql.NullString
	if err := st.db.QueryRowContext(ctx, `SELECT forked_from_session_id FROM sessions WHERE id = 'sess_root_new'`).Scan(&rawForkParent); err != nil {
		t.Fatalf("select raw forked_from_session_id: %v", err)
	}
	if rawForkParent.Valid {
		t.Fatalf("expected SQL NULL for empty ForkedFromSessionID, got %q", rawForkParent.String)
	}

	// Fork sess_v17_a at msg_v17_2.
	forkRes, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID:          "sess_v17_a",
		UpToMessageID:            "msg_v17_2",
		ExpectedMessageCount:     2,
		ExpectedSourceMessageIDs: []string{"msg_v17_1", "msg_v17_2"},
		NewSession: &Session{
			ID:        "sess_fork_1",
			Title:     "Nginx Fork Alternate Path",
			CreatedAt: base.Add(20 * time.Second),
			UpdatedAt: base.Add(20 * time.Second),
		},
		Messages: []*Message{
			{ID: "msg_f1_1", Role: RoleUser, Content: "Check nginx upstream 502 error", CreatedAt: msgsA[0].CreatedAt},
			{ID: "msg_f1_2", Role: RoleAssistant, Content: "Found php-fpm socket backlog exhaustion unique_fork_token_991", CreatedAt: msgsA[1].CreatedAt},
		},
	})
	if err != nil {
		t.Fatalf("ForkSession failed: %v", err)
	}
	if forkRes.Session.ForkedFromSessionID != "sess_v17_a" ||
		forkRes.Session.ForkedFromMessageID != "msg_v17_2" ||
		forkRes.Session.ForkedFromTitle != "Legacy Nginx Outage" {
		t.Fatalf("unexpected fork lineage: %+v", forkRes.Session)
	}

	// Verify GetByID, List, and ListFiltered all project forked_from_* columns.
	gotFork, err := st.Sessions().GetByID(ctx, "sess_fork_1")
	if err != nil {
		t.Fatalf("GetByID sess_fork_1: %v", err)
	}
	if gotFork.ForkedFromSessionID != "sess_v17_a" || gotFork.ForkedFromMessageID != "msg_v17_2" || gotFork.ForkedFromTitle != "Legacy Nginx Outage" {
		t.Fatalf("GetByID missing fork lineage: %+v", gotFork)
	}

	listed, err := st.Sessions().List(ctx)
	if err != nil {
		t.Fatalf("List sessions: %v", err)
	}
	foundInList := false
	for _, s := range listed {
		if s.ID == "sess_fork_1" {
			foundInList = true
			if s.ForkedFromSessionID != "sess_v17_a" || s.ForkedFromMessageID != "msg_v17_2" || s.ForkedFromTitle != "Legacy Nginx Outage" {
				t.Fatalf("List missing fork lineage: %+v", s)
			}
		}
	}
	if !foundInList {
		t.Fatalf("sess_fork_1 not found in List")
	}

	filteredRows, totalFiltered, err := st.Sessions().ListFiltered(ctx, SessionFilter{
		TitleQuery: "Alternate Path",
		Limit:      10,
	})
	if err != nil {
		t.Fatalf("ListFiltered: %v", err)
	}
	if totalFiltered != 1 || len(filteredRows) != 1 {
		t.Fatalf("ListFiltered count = (%d, %d), want (1, 1)", len(filteredRows), totalFiltered)
	}
	if filteredRows[0].ForkedFromSessionID != "sess_v17_a" ||
		filteredRows[0].ForkedFromMessageID != "msg_v17_2" ||
		filteredRows[0].ForkedFromTitle != "Legacy Nginx Outage" {
		t.Fatalf("ListFiltered missing fork lineage: %+v", filteredRows[0].Session)
	}

	// Verify FTS5 search hits newly forked session message (populated by trigger, not manual insert).
	searchPage, err := st.Sessions().Search(ctx, SessionSearchFilter{
		Query: "unique_fork_token_991",
		Sort:  SearchSortRelevance,
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("FTS5 Search on forked message failed: %v", err)
	}
	if searchPage.TotalSessions != 1 || len(searchPage.Items) != 1 || searchPage.Items[0].SessionID != "sess_fork_1" {
		t.Fatalf("expected FTS5 search to hit sess_fork_1, got %+v", searchPage)
	}

	// Verify FTS5 search hits newly forked session title.
	titlePage, err := st.Sessions().Search(ctx, SessionSearchFilter{
		Query: "Alternate Path",
		Sort:  SearchSortRelevance,
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("FTS5 Search on forked title failed: %v", err)
	}
	if titlePage.TotalSessions != 1 || titlePage.Items[0].SessionID != "sess_fork_1" {
		t.Fatalf("expected FTS5 title search to hit sess_fork_1, got %+v", titlePage)
	}

	// Delete parent session -> verify ON DELETE SET NULL clears forked_from_session_id
	// while preserving forked_from_title & forked_from_message_id and keeping child readable.
	if err := st.Sessions().Delete(ctx, "sess_v17_a"); err != nil {
		t.Fatalf("Delete parent session sess_v17_a: %v", err)
	}
	var nullAfterDel sql.NullString
	if err := st.db.QueryRowContext(ctx, `SELECT forked_from_session_id FROM sessions WHERE id = 'sess_fork_1'`).Scan(&nullAfterDel); err != nil {
		t.Fatalf("query forked_from_session_id after parent delete: %v", err)
	}
	if nullAfterDel.Valid {
		t.Fatalf("expected forked_from_session_id to be NULL after parent delete, got %q", nullAfterDel.String)
	}

	afterDel, err := st.Sessions().GetByID(ctx, "sess_fork_1")
	if err != nil {
		t.Fatalf("GetByID child after parent delete: %v", err)
	}
	if afterDel.ForkedFromSessionID != "" {
		t.Fatalf("ForkedFromSessionID = %q, want empty", afterDel.ForkedFromSessionID)
	}
	if afterDel.ForkedFromTitle != "Legacy Nginx Outage" || afterDel.ForkedFromMessageID != "msg_v17_2" {
		t.Fatalf("expected forked_from_title and forked_from_message_id preserved, got (%q, %q)", afterDel.ForkedFromTitle, afterDel.ForkedFromMessageID)
	}
	childMsgs, err := st.Messages().ListBySession(ctx, "sess_fork_1")
	if err != nil || len(childMsgs) != 2 {
		t.Fatalf("child messages after parent delete = (%d, %v), want 2", len(childMsgs), err)
	}
}

// TestForkSession_P3B02_SecurityInvariantsAndAtomicity verifies P3B-02 store invariants:
//   - auto_mode_until == nil, scope_generation == 0, affinity_epoch == 0,
//     cache_stats_json == '{}', title_source == 'manual', node_history_complete == true.
//   - Deleted nodes are excluded from session_nodes and reported in DroppedNodeIDs;
//     unbound live nodes are neither retained nor dropped.
//   - Zero records copied into command_executions, external_executions, triage_runs, triage_executions.
//   - Cloned messages retain source created_at and receive contiguous seq 1..N.
//   - Cloned attachments persist independent storage_key and survive parent deletion.
//   - Pending approval & concurrent message drift fail closed inside WithTx with zero writes.
func TestForkSession_P3B02_SecurityInvariantsAndAtomicity(t *testing.T) {
	ctx := context.Background()
	st := openMigration018TestStore(t)

	for _, id := range []string{"node_live", "node_deleted", "node_unbound"} {
		if err := st.Nodes().Create(ctx, &Node{
			ID:         id,
			Name:       "Host " + id,
			SecretHash: HashNodeSecret("sec-" + id),
			Status:     NodeStatusOnline,
		}); err != nil {
			t.Fatalf("create node %s: %v", id, err)
		}
	}

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	autoUntil := now.Add(30 * time.Minute)
	srcID := "sess_src_p3b02"

	if err := st.Sessions().Create(ctx, &Session{
		ID:                     srcID,
		Title:                  "Production Incident",
		TitleSource:            SessionTitleSourceAuto,
		AutoModeUntil:          &autoUntil,
		SystemPromptSnapshot:   "frozen L0 snapshot text",
		PromptSnapshotMetaJSON: `{"v":1,"skills_tool_enabled":true}`,
		AffinityEpoch:          4,
		CacheStatsJSON:         `{"v":1,"requests":7,"total_input_tokens":5000}`,
		RollupAnchorMessageID:  "src_m1",
		RollupSummaryText:      "Summary of turn 1",
		CreatedAt:              now,
		UpdatedAt:              now,
	}); err != nil {
		t.Fatalf("create source session: %v", err)
	}

	// Bind live, deleted, and unbound nodes; unbind node_unbound; delete node_deleted.
	for i, nid := range []string{"node_live", "node_deleted", "node_unbound"} {
		if err := st.Sessions().AddNode(ctx, &SessionNode{
			SessionID:  srcID,
			NodeID:     nid,
			ColorToken: fmt.Sprintf("color_%d", i),
			AddedAt:    now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("AddNode %s: %v", nid, err)
		}
	}
	if err := st.Sessions().RemoveNode(ctx, srcID, "node_unbound"); err != nil {
		t.Fatalf("RemoveNode node_unbound: %v", err)
	}
	if err := st.Nodes().Delete(ctx, "node_deleted"); err != nil {
		t.Fatalf("Delete node_deleted: %v", err)
	}

	// Create 3 source messages (with identical created_at on two to exercise seq/rowid order).
	m1Time := now.Add(1 * time.Second)
	m2Time := now.Add(1 * time.Second)
	m3Time := now.Add(2 * time.Second)
	for _, m := range []*Message{
		{ID: "src_m1", SessionID: srcID, Role: RoleUser, Content: "msg one", CreatedAt: m1Time},
		{ID: "src_m2", SessionID: srcID, Role: RoleAssistant, Content: "msg two", CreatedAt: m2Time},
		{ID: "src_m3", SessionID: srcID, Role: RoleUser, Content: "msg three", CreatedAt: m3Time},
	} {
		if err := st.Messages().Create(ctx, m); err != nil {
			t.Fatalf("create message %s: %v", m.ID, err)
		}
	}

	// Seed source attachment, command_execution, triage_run, triage_execution.
	m1Ref := "src_m1"
	boundAt := now.Add(1 * time.Second)
	if err := st.Attachments().Create(ctx, &SessionAttachment{
		ID:               "att_src_1",
		SessionID:        srcID,
		MessageID:        &m1Ref,
		Kind:             AttachmentKindImage,
		MIMEType:         "image/png",
		OriginalFilename: "screen.png",
		StorageKey:       srcID + "/att_src_1.png",
		SizeBytes:        1024,
		Width:            640,
		Height:           480,
		SHA256:           "abc123",
		CreatedAt:        m1Time,
		BoundAt:          &boundAt,
	}); err != nil {
		t.Fatalf("create source attachment: %v", err)
	}

	if err := st.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "exec_src_1",
		SessionID:       srcID,
		NodeID:          "node_live",
		OriginalCommand: "uptime",
		FinalCommand:    "uptime",
		RiskLevel:       RiskLevelL1,
		TriggerType:     TriggerL1Auto,
		Status:          "completed",
		DurationMS:      120,
		CreatedAt:       now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("create command_execution: %v", err)
	}

	if err := st.Triage().CreateRun(ctx, &TriageRun{
		ID:              "trg_src_1",
		OriginKind:      TriageOriginWebSubagent,
		ParentSessionID: &srcID,
		NodeIDsJSON:     `["node_live"]`,
		Objective:       "inspect cpu",
		Status:          TriageRunStatusCompleted,
		StepsUsed:       2,
		MaxSteps:        6,
		StartedAt:       now,
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("create triage_run: %v", err)
	}
	if err := st.Triage().CreateExecution(ctx, &TriageExecution{
		ID:            "tex_src_1",
		TriageRunID:   "trg_src_1",
		StepIndex:     1,
		NodeID:        "node_live",
		Command:       "top -bn1",
		CommandSHA256: "sha_top",
		RiskLevel:     RiskLevelL1,
		Status:        TriageExecStatusCompleted,
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("create triage_execution: %v", err)
	}

	// Negative check 1: ExpectedMessageCount drift -> ErrConflict, zero writes.
	_, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID:      srcID,
		UpToMessageID:        "src_m2",
		ExpectedMessageCount: 3, // actual prefix up to src_m2 is 2
		NewSession: &Session{
			ID:    "sess_drift_fail",
			Title: "Drift Fail",
		},
		Messages: []*Message{
			{ID: "df_1", Role: RoleUser, Content: "msg one"},
			{ID: "df_2", Role: RoleAssistant, Content: "msg two"},
		},
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on count drift, got %v", err)
	}
	if _, getErr := st.Sessions().GetByID(ctx, "sess_drift_fail"); !errors.Is(getErr, ErrNotFound) {
		t.Fatalf("failed drift fork must not persist session, got %v", getErr)
	}

	// Negative check 2: pending_approval command on source session -> ErrSessionPendingApproval & ErrConflict.
	if err := st.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "exec_pending_1",
		SessionID:       srcID,
		NodeID:          "node_live",
		OriginalCommand: "systemctl restart nginx",
		FinalCommand:    "systemctl restart nginx",
		RiskLevel:       RiskLevelL2,
		TriggerType:     TriggerApproved,
		Status:          "pending_approval",
		CreatedAt:       now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("create pending command_execution: %v", err)
	}
	_, err = st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID:      srcID,
		UpToMessageID:        "src_m2",
		ExpectedMessageCount: 2,
		NewSession: &Session{
			ID:    "sess_pending_fail",
			Title: "Pending Fail",
		},
		Messages: []*Message{
			{ID: "pf_1", Role: RoleUser, Content: "msg one"},
			{ID: "pf_2", Role: RoleAssistant, Content: "msg two"},
		},
	})
	if !errors.Is(err, ErrSessionPendingApproval) || !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrSessionPendingApproval & ErrConflict, got %v", err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE command_executions SET status = 'rejected' WHERE id = 'exec_pending_1'`); err != nil {
		t.Fatalf("resolve pending command: %v", err)
	}

	// Perform valid fork at src_m2, deliberately passing dirty security fields in NewSession
	// to prove ForkSession unconditionally enforces reset invariants.
	deletedProviderID := "prov_deleted_race"
	dirtyAuto := now.Add(2 * time.Hour)
	newSessID := "sess_fork_p3b02"
	newM1Ref := "fork_m1"

	res, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID:          srcID,
		UpToMessageID:            "src_m2",
		ExpectedMessageCount:     2,
		ExpectedSourceMessageIDs: []string{"src_m1", "src_m2"},
		NewSession: &Session{
			ID:                     newSessID,
			Title:                  "Alternative Investigation",
			TitleSource:            SessionTitleSourceDefault, // must be forced to manual
			LLMProviderID:          &deletedProviderID,        // must safely fall back to nil
			AutoModeUntil:          &dirtyAuto,                // must be forced to nil
			SystemPromptSnapshot:   "frozen L0 snapshot text",
			PromptSnapshotMetaJSON: `{"v":1,"skills_tool_enabled":true,"rollup_cutoff_message_id":"fork_m1"}`,
			AffinityEpoch:          9,                         // must be forced to 0
			CacheStatsJSON:         `{"v":1,"requests":99}`,   // must be forced to '{}'
			RollupAnchorMessageID:  "fork_m1",
			RollupSummaryText:      "Summary of turn 1",
			ScopeGeneration:        7, // must be forced to 0
			CreatedAt:              now.Add(10 * time.Second),
			UpdatedAt:              now.Add(10 * time.Second),
		},
		Messages: []*Message{
			{ID: "fork_m1", Role: RoleUser, Content: "msg one"}, // zero CreatedAt -> inherits src_m1.CreatedAt
			{ID: "fork_m2", Role: RoleAssistant, Content: "msg two", CreatedAt: m2Time},
		},
		Attachments: []*SessionAttachment{
			{
				ID:               "att_fork_1",
				MessageID:        &newM1Ref,
				Kind:             AttachmentKindImage,
				MIMEType:         "image/png",
				OriginalFilename: "screen.png",
				StorageKey:       newSessID + "/att_fork_1.png",
				SizeBytes:        1024,
				Width:            640,
				Height:           480,
				SHA256:           "abc123",
				CreatedAt:        now.Add(10 * time.Second),
				BoundAt:          &boundAt,
			},
		},
	})
	if err != nil {
		t.Fatalf("ForkSession failed: %v", err)
	}

	// Assert forced security & accounting invariants.
	fs := res.Session
	if fs.AutoModeUntil != nil {
		t.Fatalf("AutoModeUntil = %v, want nil", fs.AutoModeUntil)
	}
	if fs.ScopeGeneration != 0 {
		t.Fatalf("ScopeGeneration = %d, want 0", fs.ScopeGeneration)
	}
	if fs.AffinityEpoch != 0 {
		t.Fatalf("AffinityEpoch = %d, want 0", fs.AffinityEpoch)
	}
	if fs.CacheStatsJSON != "{}" {
		t.Fatalf("CacheStatsJSON = %q, want '{}'", fs.CacheStatsJSON)
	}
	if fs.TitleSource != SessionTitleSourceManual {
		t.Fatalf("TitleSource = %q, want manual", fs.TitleSource)
	}
	if !fs.NodeHistoryComplete {
		t.Fatalf("NodeHistoryComplete = false, want true")
	}
	if fs.LLMProviderID != nil {
		t.Fatalf("LLMProviderID = %v, want nil for deleted provider", *fs.LLMProviderID)
	}
	if fs.ForkedFromSessionID != srcID || fs.ForkedFromMessageID != "src_m2" || fs.ForkedFromTitle != "Production Incident" {
		t.Fatalf("unexpected fork lineage: (%q, %q, %q)", fs.ForkedFromSessionID, fs.ForkedFromMessageID, fs.ForkedFromTitle)
	}
	if fs.SystemPromptSnapshot != "frozen L0 snapshot text" || fs.RollupAnchorMessageID != "fork_m1" || fs.RollupSummaryText != "Summary of turn 1" {
		t.Fatalf("L0 snapshot/rollup not preserved: %+v", fs)
	}

	// Assert node filtering: node_live retained, node_deleted dropped, node_unbound neither.
	if !slices.Equal(res.RetainedNodeIDs, []string{"node_live"}) {
		t.Fatalf("RetainedNodeIDs = %v, want [node_live]", res.RetainedNodeIDs)
	}
	if !slices.Equal(res.DroppedNodeIDs, []string{"node_deleted"}) {
		t.Fatalf("DroppedNodeIDs = %v, want [node_deleted]", res.DroppedNodeIDs)
	}
	boundNodes, err := st.Sessions().ListNodes(ctx, newSessID)
	if err != nil || len(boundNodes) != 1 || boundNodes[0].NodeID != "node_live" {
		t.Fatalf("new session bound nodes = (%+v, %v), want [node_live]", boundNodes, err)
	}
	histMap, err := st.Sessions().ListHistoricalNodeIDsBySessionIDs(ctx, []string{newSessID})
	if err != nil {
		t.Fatalf("ListHistoricalNodeIDsBySessionIDs: %v", err)
	}
	if !histMap[newSessID].Complete || !slices.Equal(histMap[newSessID].NodeIDs, []string{"node_live"}) {
		t.Fatalf("new session node history = %+v, want Complete=true NodeIDs=[node_live]", histMap[newSessID])
	}

	// Assert cloned messages have contiguous seq 1..N and preserve source created_at.
	forkMsgs, err := st.Messages().ListBySession(ctx, newSessID)
	if err != nil {
		t.Fatalf("ListBySession forked: %v", err)
	}
	if len(forkMsgs) != 2 || res.CopiedMessageCount != 2 {
		t.Fatalf("forked messages len = %d (copied=%d), want 2", len(forkMsgs), res.CopiedMessageCount)
	}
	if forkMsgs[0].ID != "fork_m1" || forkMsgs[0].Seq != 1 || !forkMsgs[0].CreatedAt.Equal(m1Time) {
		t.Fatalf("fork_m1 mismatch: %+v", forkMsgs[0])
	}
	if forkMsgs[1].ID != "fork_m2" || forkMsgs[1].Seq != 2 || !forkMsgs[1].CreatedAt.Equal(m2Time) {
		t.Fatalf("fork_m2 mismatch: %+v", forkMsgs[1])
	}

	// Assert cloned attachments have independent storage_key.
	forkAtts, err := st.Attachments().ListBySession(ctx, newSessID)
	if err != nil || len(forkAtts) != 1 || res.CopiedAttachmentCount != 1 {
		t.Fatalf("forked attachments = (%+v, copied=%d, err=%v), want 1", forkAtts, res.CopiedAttachmentCount, err)
	}
	if forkAtts[0].StorageKey != newSessID+"/att_fork_1.png" || forkAtts[0].MessageID == nil || *forkAtts[0].MessageID != "fork_m1" {
		t.Fatalf("unexpected cloned attachment: %+v", forkAtts[0])
	}

	// Assert ZERO audit ledger duplication for the forked session.
	forkExecs, err := st.CommandExecutions().ListBySession(ctx, newSessID)
	if err != nil || len(forkExecs) != 0 {
		t.Fatalf("forked session command_executions = (%d, %v), want 0", len(forkExecs), err)
	}
	forkTriages, totalForkTriages, err := st.Triage().ListRuns(ctx, TriageRunFilter{ParentSessionID: newSessID})
	if err != nil || totalForkTriages != 0 || len(forkTriages) != 0 {
		t.Fatalf("forked session triage_runs = (%d, %d, %v), want 0", len(forkTriages), totalForkTriages, err)
	}
	var totalExecs, totalExtExecs, totalTriageRuns, totalTriageExecs int
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM command_executions`).Scan(&totalExecs)
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM external_executions`).Scan(&totalExtExecs)
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM triage_runs`).Scan(&totalTriageRuns)
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM triage_executions`).Scan(&totalTriageExecs)
	if totalExecs != 2 || totalExtExecs != 0 || totalTriageRuns != 1 || totalTriageExecs != 1 {
		t.Fatalf("audit ledger counts mutated: cmd=%d ext=%d triage_runs=%d triage_execs=%d", totalExecs, totalExtExecs, totalTriageRuns, totalTriageExecs)
	}
}

// TestSessionDiagnostics_P3B06_SingleSnapshotAggregation verifies P3B-06:
//   - Single WithReadTx snapshot accurately aggregates cache hit rate, prompt meta,
//     command risk/status/avg/P95/Top-10 slowest, subagent runs/tokens/recent-20,
//     and all 3 parent lineage states (none, active, deleted) + recent-20 child forks.
//   - Zero writes occur during GetSessionDiagnostics.
func TestSessionDiagnostics_P3B06_SingleSnapshotAggregation(t *testing.T) {
	ctx := context.Background()
	st := openMigration018TestStore(t)

	if err := st.Nodes().Create(ctx, &Node{
		ID:         "node_diag",
		Name:       "Diag Node",
		SecretHash: HashNodeSecret("sec-diag"),
		Status:     NodeStatusOnline,
	}); err != nil {
		t.Fatalf("create node_diag: %v", err)
	}

	base := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	rootID := "sess_diag_root"
	otherID := "sess_diag_other"

	cacheJSON := MarshalSessionCacheStats(SessionCacheStats{
		Version:               1,
		Requests:              5,
		CacheHitRequests:      4,
		TotalInputTokens:      2000,
		TotalCacheReadTokens:  6000,
		TotalCacheWriteTokens: 2000,
		TotalOutputTokens:     750,
		LastInputTokens:       400,
		LastCacheReadTokens:   1500,
		LastCacheWriteTokens:  100,
		LastContextTokens:     2000,
		LastHitRate:           0.75,
		AvgHitRate:            0.60,
		LastProviderType:      "claude",
		LastModelID:           "claude-sonnet",
		RollupCount:           1,
		WarmingCount:          2,
	})

	if err := st.Sessions().Create(ctx, &Session{
		ID:                     rootID,
		Title:                  "Root Diagnostics Session",
		TitleSource:            SessionTitleSourceManual,
		SystemPromptSnapshot:   "frozen snapshot",
		PromptSnapshotMetaJSON: `{"v":1,"known_nodes":{"node_diag":"h1","node_2":"h2"},"skills_tool_enabled":true,"subagent_tool_enabled":true,"rollup_cutoff_message_id":"m_root_2"}`,
		AffinityEpoch:          2,
		CacheStatsJSON:         cacheJSON,
		RollupAnchorMessageID:  "m_root_1",
		RollupSummaryText:      "rolled up summary",
		CreatedAt:              base,
		UpdatedAt:              base.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("create root session: %v", err)
	}
	if err := st.Sessions().Create(ctx, &Session{
		ID:        otherID,
		Title:     "Unrelated Session",
		CreatedAt: base,
		UpdatedAt: base,
	}); err != nil {
		t.Fatalf("create other session: %v", err)
	}

	// Add 3 messages to root session.
	for i := 1; i <= 3; i++ {
		if err := st.Messages().Create(ctx, &Message{
			ID:        fmt.Sprintf("m_root_%d", i),
			SessionID: rootID,
			Role:      RoleUser,
			Content:   fmt.Sprintf("message %d", i),
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("create message %d: %v", i, err)
		}
	}

	// Seed 12 command executions on rootID:
	// - 10 finished commands with durations: 100, 200, 300, 400, 500, 600, 700, 800, 900, 1000
	//   plus 1 tied at 1000ms (later created_at -> must rank #1)
	//   Wait: let's seed 11 finished + 1 rejected (0ms) + 1 running (0ms) = 13 total!
	//   Finished durations (11): [100, 200, 300, 400, 500, 600, 700, 800, 900, 1000, 1000]
	//   TotalDurationMS = 6500, AvgDurationMS = round(6500/11) = 591,
	//   P95 index = ceil(0.95*11)-1 = ceil(10.45)-1 = 11-1 = 10 -> 1000.
	//   Let's make it 20 finished commands (100..2000 step 100) so P95 is cleanly 1900 (19th of 20)!
	//   Plus 1 rejected L3 (0ms) and 1 running L2 (0ms) = 22 total commands.
	exitZero := 0
	exitOne := 1
	for i := 1; i <= 20; i++ {
		risk := RiskLevelL1
		status := "completed"
		ec := &exitZero
		if i%5 == 0 {
			risk = RiskLevelL2
			status = "failed"
			ec = &exitOne
		}
		if err := st.CommandExecutions().Create(ctx, &CommandExecution{
			ID:              fmt.Sprintf("cmd_%02d", i),
			SessionID:       rootID,
			NodeID:          "node_diag",
			OriginalCommand: fmt.Sprintf("cmd %d", i),
			FinalCommand:    fmt.Sprintf("cmd %d", i),
			RiskLevel:       risk,
			TriggerType:     TriggerL1Auto,
			Status:          status,
			ExitCode:        ec,
			DurationMS:      int64(i * 100),
			CreatedAt:       base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("create cmd_%02d: %v", i, err)
		}
	}
	// Add 1 rejected L3 and 1 running L2 (should be counted in totals/risk/status, excluded from finished avg/P95).
	if err := st.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "cmd_l3_rejected",
		SessionID:       rootID,
		NodeID:          "node_diag",
		OriginalCommand: "rm -rf /",
		FinalCommand:    "rm -rf /",
		RiskLevel:       RiskLevelL3,
		TriggerType:     TriggerRejected,
		Status:          "rejected",
		DurationMS:      0,
		CreatedAt:       base.Add(21 * time.Second),
	}); err != nil {
		t.Fatalf("create cmd_l3_rejected: %v", err)
	}
	if err := st.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "cmd_l2_running",
		SessionID:       rootID,
		NodeID:          "node_diag",
		OriginalCommand: "tail -f /var/log/syslog",
		FinalCommand:    "tail -f /var/log/syslog",
		RiskLevel:       RiskLevelL2,
		TriggerType:     TriggerApproved,
		Status:          "running",
		DurationMS:      0,
		CreatedAt:       base.Add(22 * time.Second),
	}); err != nil {
		t.Fatalf("create cmd_l2_running: %v", err)
	}
	// Add an unrelated command on otherID to verify session isolation.
	if err := st.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "cmd_other",
		SessionID:       otherID,
		NodeID:          "node_diag",
		OriginalCommand: "sleep 99",
		FinalCommand:    "sleep 99",
		RiskLevel:       RiskLevelL1,
		TriggerType:     TriggerL1Auto,
		Status:          "completed",
		DurationMS:      99999,
		CreatedAt:       base.Add(30 * time.Second),
	}); err != nil {
		t.Fatalf("create cmd_other: %v", err)
	}

	// Seed 22 subagent triage_runs on rootID (+ 1 on otherID) to test aggregation + RecentRuns limit 20.
	for i := 1; i <= 22; i++ {
		stVal := TriageRunStatusCompleted
		if i%4 == 0 {
			stVal = TriageRunStatusPartial
		}
		if i == 22 {
			stVal = TriageRunStatusFailed
		}
		created := base.Add(time.Duration(100+i) * time.Second)
		finished := created.Add(5 * time.Second)
		if err := st.Triage().CreateRun(ctx, &TriageRun{
			ID:               fmt.Sprintf("trg_diag_%02d", i),
			OriginKind:       TriageOriginWebSubagent,
			ParentSessionID:  &rootID,
			NodeIDsJSON:      `["node_diag"]`,
			Objective:        fmt.Sprintf("subagent task %d", i),
			Status:           stVal,
			StepsUsed:        2,
			MaxSteps:         6,
			ModelID:          "claude-haiku",
			PromptTokens:     1000,
			CompletionTokens: 200,
			CachedTokens:     400,
			DurationMS:       1500,
			StartedAt:        created,
			FinishedAt:       &finished,
			CreatedAt:        created,
		}); err != nil {
			t.Fatalf("create triage run %d: %v", i, err)
		}
	}
	if err := st.Triage().CreateRun(ctx, &TriageRun{
		ID:              "trg_other_sess",
		OriginKind:      TriageOriginWebSubagent,
		ParentSessionID: &otherID,
		NodeIDsJSON:     `["node_diag"]`,
		Objective:       "unrelated",
		Status:          TriageRunStatusCompleted,
		StepsUsed:       10,
		MaxSteps:        10,
		PromptTokens:    99999,
		DurationMS:      99999,
		StartedAt:       base,
		CreatedAt:       base,
	}); err != nil {
		t.Fatalf("create unrelated triage run: %v", err)
	}

	// Create 22 child forks of rootID to verify ListChildForks & lineage limit 20 + total 22.
	for i := 1; i <= 22; i++ {
		forkTime := base.Add(time.Duration(200+i) * time.Second)
		_, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
			SourceSessionID:      rootID,
			UpToMessageID:        "m_root_1",
			ExpectedMessageCount: 1,
			NewSession: &Session{
				ID:        fmt.Sprintf("sess_child_%02d", i),
				Title:     fmt.Sprintf("Child Fork %02d", i),
				CreatedAt: forkTime,
				UpdatedAt: forkTime,
			},
			Messages: []*Message{
				{ID: fmt.Sprintf("cm_%02d_1", i), Role: RoleUser, Content: "message 1"},
			},
		})
		if err != nil {
			t.Fatalf("create child fork %d: %v", i, err)
		}
	}

	// Verify ListChildForks direct API (limit 5 of 22, newest first).
	top5Forks, totalForks, err := st.Sessions().ListChildForks(ctx, rootID, 5)
	if err != nil {
		t.Fatalf("ListChildForks: %v", err)
	}
	if totalForks != 22 || len(top5Forks) != 5 {
		t.Fatalf("ListChildForks = (%d, %d), want (5, 22)", len(top5Forks), totalForks)
	}
	if top5Forks[0].ID != "sess_child_22" || top5Forks[4].ID != "sess_child_18" {
		t.Fatalf("ListChildForks order unexpected: first=%s last=%s", top5Forks[0].ID, top5Forks[4].ID)
	}

	// Snapshot updated_at before GetSessionDiagnostics to verify zero writes.
	beforeSess, err := st.Sessions().GetByID(ctx, rootID)
	if err != nil {
		t.Fatalf("GetByID before diagnostics: %v", err)
	}

	diag, err := st.Sessions().GetSessionDiagnostics(ctx, rootID)
	if err != nil {
		t.Fatalf("GetSessionDiagnostics(rootID): %v", err)
	}

	afterSess, err := st.Sessions().GetByID(ctx, rootID)
	if err != nil {
		t.Fatalf("GetByID after diagnostics: %v", err)
	}
	if !beforeSess.UpdatedAt.Equal(afterSess.UpdatedAt) {
		t.Fatalf("GetSessionDiagnostics mutated updated_at: %v -> %v", beforeSess.UpdatedAt, afterSess.UpdatedAt)
	}

	// Assert base metadata & cache/context.
	if diag.SessionID != rootID || diag.Title != "Root Diagnostics Session" || diag.MessageCount != 3 {
		t.Fatalf("unexpected diagnostics header: id=%s title=%s msgs=%d", diag.SessionID, diag.Title, diag.MessageCount)
	}
	cc := diag.CacheAndContext
	if !cc.PromptFrozen || cc.AffinityEpoch != 2 || !cc.RollupActive ||
		cc.RollupAnchorMessageID != "m_root_1" || cc.RollupCutoffMessageID != "m_root_2" ||
		!cc.SkillsToolEnabled || !cc.SubagentToolEnabled || cc.KnownNodeCount != 2 {
		t.Fatalf("unexpected CacheAndContext flags: %+v", cc)
	}
	if cc.TotalPromptTokens != 10000 || math.Abs(cc.AvgHitRate-0.60) > 1e-9 || cc.CacheStats.TotalOutputTokens != 750 {
		t.Fatalf("unexpected cache totals: totalPrompt=%d avgHit=%f stats=%+v", cc.TotalPromptTokens, cc.AvgHitRate, cc.CacheStats)
	}

	// Assert command aggregation (22 total: 16 L1, 5 L2 (4 failed + 1 running), 1 L3 rejected).
	// Finished: 20 commands (100..2000 step 100) -> sum = 21000, avg = 1050, P95 = 1900.
	cmd := diag.Commands
	if cmd.TotalCount != 22 || cmd.L1Count != 16 || cmd.L2Count != 5 || cmd.L3Count != 1 {
		t.Fatalf("unexpected command counts: total=%d L1=%d L2=%d L3=%d", cmd.TotalCount, cmd.L1Count, cmd.L2Count, cmd.L3Count)
	}
	if cmd.ByStatus["completed"] != 16 || cmd.ByStatus["failed"] != 4 || cmd.ByStatus["rejected"] != 1 || cmd.ByStatus["running"] != 1 {
		t.Fatalf("unexpected command status distribution: %+v", cmd.ByStatus)
	}
	if cmd.FinishedCount != 20 || cmd.TotalDurationMS != 21000 || cmd.AvgDurationMS != 1050 || cmd.P95DurationMS != 1900 {
		t.Fatalf("unexpected command timings: finished=%d total=%d avg=%d p95=%d", cmd.FinishedCount, cmd.TotalDurationMS, cmd.AvgDurationMS, cmd.P95DurationMS)
	}
	if len(cmd.SlowestCommands) != 10 {
		t.Fatalf("SlowestCommands len = %d, want 10", len(cmd.SlowestCommands))
	}
	if cmd.SlowestCommands[0].ID != "cmd_20" || cmd.SlowestCommands[0].DurationMS != 2000 ||
		cmd.SlowestCommands[9].ID != "cmd_11" || cmd.SlowestCommands[9].DurationMS != 1100 {
		t.Fatalf("unexpected Top 10 slowest ordering: first=%+v last=%+v", cmd.SlowestCommands[0], cmd.SlowestCommands[9])
	}

	// Assert subagent aggregation (22 runs: 16 completed, 5 partial, 1 failed; steps=44; dur=33000; prompt=22000; comp=4400; cached=8800).
	sub := diag.Subagents
	if sub.TotalRuns != 22 || sub.TotalSteps != 44 || sub.TotalDurationMS != 33000 ||
		sub.TotalPromptTokens != 22000 || sub.TotalCompletionTokens != 4400 || sub.TotalCachedTokens != 8800 {
		t.Fatalf("unexpected subagent totals: %+v", sub)
	}
	if sub.ByStatus["completed"] != 16 || sub.ByStatus["partial"] != 5 || sub.ByStatus["failed"] != 1 {
		t.Fatalf("unexpected subagent statuses: %+v", sub.ByStatus)
	}
	if len(sub.RecentRuns) != 20 || sub.RecentRuns[0].ID != "trg_diag_22" || sub.RecentRuns[19].ID != "trg_diag_03" {
		t.Fatalf("unexpected recent subagents: len=%d first=%s last=%s", len(sub.RecentRuns), sub.RecentRuns[0].ID, sub.RecentRuns[len(sub.RecentRuns)-1].ID)
	}

	// Assert root lineage (no parent + 20 of 22 child forks).
	lin := diag.Lineage
	if lin.HasParent || lin.ParentExists || lin.ParentDeleted {
		t.Fatalf("root session should have no parent: %+v", lin)
	}
	if lin.TotalChildForks != 22 || len(lin.ChildForks) != 20 || lin.ChildForks[0].ID != "sess_child_22" {
		t.Fatalf("unexpected root child forks: total=%d len=%d", lin.TotalChildForks, len(lin.ChildForks))
	}

	// Assert child lineage while parent exists.
	childDiag, err := st.Sessions().GetSessionDiagnostics(ctx, "sess_child_01")
	if err != nil {
		t.Fatalf("GetSessionDiagnostics(sess_child_01): %v", err)
	}
	if !childDiag.Lineage.HasParent || !childDiag.Lineage.ParentExists || childDiag.Lineage.ParentDeleted ||
		childDiag.Lineage.ParentSessionID != rootID || childDiag.Lineage.ParentTitle != "Root Diagnostics Session" ||
		childDiag.Lineage.ForkedFromTitle != "Root Diagnostics Session" || childDiag.Lineage.ForkedFromMessageID != "m_root_1" {
		t.Fatalf("unexpected active parent lineage: %+v", childDiag.Lineage)
	}

	// Delete parent -> assert child lineage switches to deleted parent state while preserving title.
	if err := st.Sessions().Delete(ctx, rootID); err != nil {
		t.Fatalf("delete root session: %v", err)
	}
	orphanedDiag, err := st.Sessions().GetSessionDiagnostics(ctx, "sess_child_01")
	if err != nil {
		t.Fatalf("GetSessionDiagnostics(sess_child_01 after parent delete): %v", err)
	}
	if !orphanedDiag.Lineage.HasParent || orphanedDiag.Lineage.ParentExists || !orphanedDiag.Lineage.ParentDeleted ||
		orphanedDiag.Lineage.ParentSessionID != "" ||
		orphanedDiag.Lineage.ParentTitle != "Root Diagnostics Session" ||
		orphanedDiag.Lineage.ForkedFromTitle != "Root Diagnostics Session" ||
		orphanedDiag.Lineage.ForkedFromMessageID != "m_root_1" {
		t.Fatalf("unexpected deleted parent lineage: %+v", orphanedDiag.Lineage)
	}

	// Nonexistent session returns ErrNotFound.
	if _, err := st.Sessions().GetSessionDiagnostics(ctx, "sess_does_not_exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for nonexistent session, got %v", err)
	}
}
