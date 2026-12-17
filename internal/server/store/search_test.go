package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMigrationV9BackfillAndSecurityIsolation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v8-to-v9.db")

	// Open raw SQLite and apply migrations v1..v8 only to simulate upgrading an existing database.
	dsn := buildSQLiteDSN(dbPath)
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawStore := &SQLiteStore{db: rawDB}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version >= 9 {
			continue
		}
		err := rawStore.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			for _, st := range m.stmts {
				if _, e := tx.ExecContext(ctx, st); e != nil {
					return e
				}
			}
			_, e := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, time.Now().UTC().UnixMilli())
			return e
		})
		if err != nil {
			t.Fatalf("apply legacy migration %d: %v", m.version, err)
		}
	}

	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC).UnixMilli()
	// Seed legacy v8 data including sensitive/noise columns.
	seedStmts := []string{
		fmt.Sprintf(`INSERT INTO nodes(id, name, secret_hash, status, created_at) VALUES ('node_1', 'db-01', 'secret_node_hash_999', 'online', %d)`, now),
		fmt.Sprintf(`INSERT INTO sessions(id, title, title_source, system_prompt_snapshot, rollup_summary_text, created_at, updated_at) VALUES ('sess_1', 'PostgreSQL 连接排查', 'manual', 'top_secret_prompt_snapshot_xyz', 'rollup_hidden_summary_xyz', %d, %d)`, now, now),
		fmt.Sprintf(`INSERT INTO session_nodes(session_id, node_id, color_token, added_at) VALUES ('sess_1', 'node_1', 'blue', %d)`, now),
		fmt.Sprintf(`INSERT INTO messages(id, session_id, role, content, blocks_json, created_at) VALUES ('msg_u1', 'sess_1', 'user', '数据库 5432 拒绝连接', '{"blocks":[{"type":"thinking","signature":"sig_secret_token_123"}]}', %d)`, now+1000),
		fmt.Sprintf(`INSERT INTO messages(id, session_id, role, content, blocks_json, created_at) VALUES ('msg_a1', 'sess_1', 'assistant', '请检查 pg_hba.conf 规则', '{"blocks":[{"type":"thinking","encrypted_content":"enc_secret_blob_456"}]}', %d)`, now+2000),
		fmt.Sprintf(`INSERT INTO messages(id, session_id, role, content, blocks_json, created_at) VALUES ('msg_a_blank', 'sess_1', 'assistant', '   ', '{"blocks":[{"type":"tool_use","name":"exec"}]}', %d)`, now+2500),
		fmt.Sprintf(`INSERT INTO messages(id, session_id, role, content, blocks_json, created_at) VALUES ('msg_sys', 'sess_1', 'system', '— secret_system_divider_789 —', '', %d)`, now+3000),
		fmt.Sprintf(`INSERT INTO messages(id, session_id, role, content, blocks_json, created_at) VALUES ('msg_tool', 'sess_1', 'tool', 'secret_tool_payload_000', '', %d)`, now+3500),
		fmt.Sprintf(`INSERT INTO command_executions(id, session_id, message_id, node_id, original_command, final_command, risk_level, trigger_type, status, output_text, created_at) VALUES ('exec_1', 'sess_1', 'msg_a1', 'node_1', 'systemctl status postgresql', 'systemctl status postgresql --no-pager', 'L1', 'l1_auto', 'completed', 'active output_only_marker_xyz', %d)`, now+4000),
	}
	for _, st := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, st); err != nil {
			t.Fatalf("seed v8 data (%s): %v", st, err)
		}
	}
	_ = rawDB.Close()

	// Re-open with OpenSQLite to trigger Migration v9 backfill.
	s, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite v9 upgrade error: %v", err)
	}
	defer s.Close()

	// Expect strictly 4 indexed documents: title + msg_u1 + msg_a1 + exec_1 (excluding blank assistant, system, tool).
	var docCount, ftsCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM search_documents`).Scan(&docCount); err != nil {
		t.Fatalf("count search_documents: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM search_documents_fts`).Scan(&ftsCount); err != nil {
		t.Fatalf("count search_documents_fts: %v", err)
	}
	if docCount != 4 || ftsCount != 4 {
		t.Fatalf("backfill counts = (%d, %d), want (4, 4)", docCount, ftsCount)
	}

	// Verify none of the forbidden / noise fields are searchable.
	forbidden := []string{
		"sig_secret_token_123",
		"enc_secret_blob_456",
		"secret_system_divider_789",
		"secret_tool_payload_000",
		"top_secret_prompt_snapshot_xyz",
		"rollup_hidden_summary_xyz",
		"secret_node_hash_999",
	}
	for _, needle := range forbidden {
		page, err := s.Sessions().Search(ctx, SessionSearchFilter{
			Query:           needle,
			IncludeCommands: true,
			IncludeOutput:   true,
		})
		if err != nil {
			t.Fatalf("search forbidden %q error: %v", needle, err)
		}
		if page.TotalHits != 0 || len(page.Items) != 0 {
			t.Fatalf("forbidden needle %q leaked %d hits", needle, page.TotalHits)
		}
	}

	// Allowed fields must be searchable immediately after backfill.
	page, err := s.Sessions().Search(ctx, SessionSearchFilter{
		Query:           "pg_hba.conf",
		IncludeCommands: true,
	})
	if err != nil {
		t.Fatalf("search pg_hba.conf error: %v", err)
	}
	if page.TotalHits != 1 || page.Items[0].Matches[0].MatchType != SearchMatchAssistant {
		t.Fatalf("unexpected pg_hba.conf search result: %+v", page)
	}
}

func TestSearchTriggersCascadeDeleteVacuumAndTitleRecency(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	t1 := t0.Add(48 * time.Hour)

	if err := s.Nodes().Create(ctx, &Node{ID: "n1", Name: "app-01", SecretHash: "h1", Status: NodeStatusOnline, CreatedAt: t0}); err != nil {
		t.Fatalf("create node n1: %v", err)
	}
	if err := s.Nodes().Create(ctx, &Node{ID: "n2", Name: "db-01", SecretHash: "h2", Status: NodeStatusOnline, CreatedAt: t0}); err != nil {
		t.Fatalf("create node n2: %v", err)
	}
	if err := s.Sessions().Create(ctx, &Session{ID: "s1", Title: "初始排障标题", TitleSource: SessionTitleSourceDefault, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatalf("create s1: %v", err)
	}
	if err := s.Sessions().Create(ctx, &Session{ID: "s2", Title: "保留会话 Nginx", TitleSource: SessionTitleSourceManual, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatalf("create s2: %v", err)
	}

	// Rename s1 via UpdateAutoTitle and verify old title is gone and new title hits.
	if ok, err := s.Sessions().UpdateAutoTitle(ctx, "s1", "Redis 集群超时排查", t0.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("UpdateAutoTitle error=%v ok=%v", err, ok)
	}
	// Advance s1.updated_at via UpdateCacheStats WITHOUT changing title -> Revision Patch #3:
	// title hit CreatedAt must follow joined sessions.updated_at (t1).
	if err := s.Sessions().UpdateCacheStats(ctx, "s1", `{"v":1,"requests":2}`, t1); err != nil {
		t.Fatalf("UpdateCacheStats: %v", err)
	}

	oldPage, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: "初始排障"})
	if err != nil {
		t.Fatalf("search old title: %v", err)
	}
	if oldPage.TotalHits != 0 {
		t.Fatalf("expected old title to stop matching, got %d", oldPage.TotalHits)
	}

	newPage, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: "Redis", Now: t1})
	if err != nil {
		t.Fatalf("search new title: %v", err)
	}
	if newPage.TotalHits != 1 || !newPage.Items[0].Matches[0].CreatedAt.Equal(t1) {
		t.Fatalf("title hit CreatedAt = %v, want joined sessions.updated_at %v", newPage.Items[0].Matches[0].CreatedAt, t1)
	}

	// Add message & command execution on s1, update final_command and output_text.
	if err := s.Messages().Create(ctx, &Message{ID: "m1", SessionID: "s1", Role: RoleUser, Content: "Redis 延迟突然飙升", CreatedAt: t0}); err != nil {
		t.Fatalf("create m1: %v", err)
	}
	if err := s.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "e1",
		SessionID:       "s1",
		NodeID:          "n1",
		OriginalCommand: "redis-cli info stats",
		FinalCommand:    "redis-cli info stats",
		RiskLevel:       RiskLevelL1,
		TriggerType:     TriggerL1Auto,
		Status:          "running",
		CreatedAt:       t0,
	}); err != nil {
		t.Fatalf("create e1: %v", err)
	}
	if err := s.CommandExecutions().Update(ctx, &CommandExecution{
		ID:              "e1",
		SessionID:       "s1",
		NodeID:          "n1",
		OriginalCommand: "redis-cli info stats",
		FinalCommand:    "redis-cli --latency-history",
		RiskLevel:       RiskLevelL2,
		TriggerType:     TriggerModified,
		Status:          "completed",
		OutputText:      "min=0 max=12 avg=1.4",
		CreatedAt:       t0,
	}); err != nil {
		t.Fatalf("update e1: %v", err)
	}

	// Both original_command ("stats") and final_command ("latency") must match with proper command_field.
	origHit, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: "stats", IncludeCommands: true})
	if err != nil || origHit.TotalHits != 1 || origHit.Items[0].Matches[0].CommandField != "original" {
		t.Fatalf("original command search = %+v, err=%v", origHit, err)
	}
	finalHit, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: "latency", IncludeCommands: true})
	if err != nil || finalHit.TotalHits != 1 || finalHit.Items[0].Matches[0].CommandField != "final" {
		t.Fatalf("final command search = %+v, err=%v", finalHit, err)
	}
	bothHit, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: "redis-cli", IncludeCommands: true})
	if err != nil || bothHit.TotalHits != 1 || bothHit.Items[0].Matches[0].CommandField != "both" {
		t.Fatalf("both command search = %+v, err=%v", bothHit, err)
	}

	// Cascade delete node n1 -> e1 removed from FTS.
	if err := s.Nodes().Delete(ctx, "n1"); err != nil {
		t.Fatalf("delete node n1: %v", err)
	}
	afterNodeDel, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: "latency", IncludeCommands: true})
	if err != nil || afterNodeDel.TotalHits != 0 {
		t.Fatalf("expected 0 hits after node cascade delete, got %+v err=%v", afterNodeDel, err)
	}

	// Cascade delete session s1 -> all s1 docs removed; s2 remains intact across VACUUM.
	if err := s.Sessions().Delete(ctx, "s1"); err != nil {
		t.Fatalf("delete s1: %v", err)
	}
	var remainingDocs, remainingFTS int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM search_documents`).Scan(&remainingDocs)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM search_documents_fts`).Scan(&remainingFTS)
	if remainingDocs != 1 || remainingFTS != 1 {
		t.Fatalf("remaining (docs, fts) = (%d, %d), want (1, 1)", remainingDocs, remainingFTS)
	}

	if _, err := s.db.ExecContext(ctx, `VACUUM;`); err != nil {
		t.Fatalf("VACUUM error: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO search_documents_fts(search_documents_fts) VALUES('integrity-check');`); err != nil {
		t.Fatalf("FTS integrity-check after VACUUM failed: %v", err)
	}
	afterVacuum, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: "Nginx"})
	if err != nil || afterVacuum.TotalSessions != 1 || afterVacuum.Items[0].SessionID != "s2" {
		t.Fatalf("search after VACUUM = %+v err=%v", afterVacuum, err)
	}
}

func TestSearchCJKShortTermsHybridAndCommandParity(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	_ = s.Nodes().Create(ctx, &Node{ID: "n1", Name: "app-01", SecretHash: "h", Status: NodeStatusOnline, CreatedAt: now})
	_ = s.Sessions().Create(ctx, &Session{ID: "s_disk", Title: "磁盘告警处理", TitleSource: SessionTitleSourceManual, CreatedAt: now, UpdatedAt: now})
	_ = s.Sessions().Create(ctx, &Session{ID: "s_nginx", Title: "Nginx 性能诊断", TitleSource: SessionTitleSourceManual, CreatedAt: now, UpdatedAt: now})
	_ = s.Messages().Create(ctx, &Message{ID: "m_slow", SessionID: "s_nginx", Role: RoleUser, Content: "nginx 接口响应很慢，数据库查询耗时高", CreatedAt: now})
	_ = s.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "e_mod",
		SessionID:       "s_nginx",
		NodeID:          "n1",
		OriginalCommand: "ss -tnp # old_tag",
		FinalCommand:    "ip route # new_tag",
		RiskLevel:       RiskLevelL2,
		TriggerType:     TriggerModified,
		Status:          "completed",
		CreatedAt:       now,
	})

	cases := []struct {
		name      string
		query     string
		wantSess  string
		wantCount int
		incCmd    bool
		wantField string
	}{
		{name: "1-char CJK", query: "慢", wantSess: "s_nginx", wantCount: 1},
		{name: "2-char CJK", query: "磁盘", wantSess: "s_disk", wantCount: 1},
		{name: "3-char CJK FTS5", query: "数据库", wantSess: "s_nginx", wantCount: 1},
		{name: "mixed 5-char + 1-char hybrid", query: "nginx 慢", wantSess: "s_nginx", wantCount: 1},
		{name: "dual 2-char CJK AND", query: "磁盘 告警", wantSess: "s_disk", wantCount: 1},
		{name: "dual 2-char CJK miss", query: "磁盘 很慢", wantCount: 0},
		// Revision Patch #4: <3-char LIKE fallback vs >=3-char FTS5 parity on cross-command multi-term AND
		{name: "<3-char LIKE cross-command AND", query: "ss ip", incCmd: true, wantSess: "s_nginx", wantCount: 1, wantField: "both"},
		{name: ">=3-char FTS5 cross-command AND", query: "old_tag new_tag", incCmd: true, wantSess: "s_nginx", wantCount: 1, wantField: "both"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, err := s.Sessions().Search(ctx, SessionSearchFilter{
				Query:           tc.query,
				IncludeCommands: tc.incCmd,
				Now:             now,
			})
			if err != nil {
				t.Fatalf("Search(%q) error: %v", tc.query, err)
			}
			if page.TotalSessions != tc.wantCount {
				t.Fatalf("Search(%q) TotalSessions=%d, want %d (items=%+v)", tc.query, page.TotalSessions, tc.wantCount, page.Items)
			}
			if tc.wantCount > 0 {
				if page.Items[0].SessionID != tc.wantSess {
					t.Fatalf("Search(%q) SessionID=%q, want %q", tc.query, page.Items[0].SessionID, tc.wantSess)
				}
				if tc.wantField != "" && page.Items[0].Matches[0].CommandField != tc.wantField {
					t.Fatalf("Search(%q) CommandField=%q, want %q", tc.query, page.Items[0].Matches[0].CommandField, tc.wantField)
				}
			}
		})
	}
}

func TestSearchSpecialCharsEscapingAndInjectionSafety(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	_ = s.Sessions().Create(ctx, &Session{ID: "s_lit", Title: `Literal 100% failed_check a\b`, TitleSource: SessionTitleSourceManual, CreatedAt: now, UpdatedAt: now})
	_ = s.Sessions().Create(ctx, &Session{ID: "s_decoy", Title: `Literal 1000 failedXcheck aXb`, TitleSource: SessionTitleSourceManual, CreatedAt: now, UpdatedAt: now})
	_ = s.Messages().Create(ctx, &Message{
		ID:        "m_ops",
		SessionID: "s_lit",
		Role:      RoleAssistant,
		Content:   `Command nginx -t returned NOT found on 10.0.0.10:5432 with foo* and a"b and ' OR 1=1 --`,
		CreatedAt: now,
	})

	// Test LIKE escaping in ListFiltered: "100%" and "failed_check" and `a\b` must NOT match s_decoy.
	for _, q := range []string{"100%", "failed_check", `a\b`} {
		rows, total, err := s.Sessions().ListFiltered(ctx, SessionFilter{TitleQuery: q})
		if err != nil {
			t.Fatalf("ListFiltered(%q) error: %v", q, err)
		}
		if total != 1 || len(rows) != 1 || rows[0].ID != "s_lit" {
			t.Fatalf("ListFiltered(%q) = total %d, got %+v, want only s_lit", q, total, rows)
		}
	}

	// Test FTS5 + LIKE search on special operators & symbols.
	for _, q := range []string{"100%", "failed_check", `a\b`, "nginx -t", "NOT found", "foo*", `a"b`, "10.0.0.10:5432", "' OR 1=1 --"} {
		page, err := s.Sessions().Search(ctx, SessionSearchFilter{Query: q, Now: now})
		if err != nil {
			t.Fatalf("Search(%q) error: %v", q, err)
		}
		if page.TotalSessions != 1 || page.Items[0].SessionID != "s_lit" {
			t.Fatalf("Search(%q) = %+v, want only s_lit", q, page.Items)
		}
	}
}

func TestSearchFTSCandidateOrderingBeforeLimit(t *testing.T) {
	// Revision Patch #1: High-frequency word with MaxFTSCandidates cap must sort BEFORE LIMIT
	// so newest sessions are never truncated away by rowid order.
	ctx := context.Background()
	s := openTestSQLite(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for i := 0; i < 25; i++ {
		ts := base.Add(time.Duration(i) * time.Hour)
		sid := fmt.Sprintf("sess_%02d", i)
		if err := s.Sessions().Create(ctx, &Session{
			ID:          sid,
			Title:       fmt.Sprintf("commonword incident %02d", i),
			TitleSource: SessionTitleSourceManual,
			CreatedAt:   ts,
			UpdatedAt:   ts,
		}); err != nil {
			t.Fatalf("create %s: %v", sid, err)
		}
	}

	page, err := s.Sessions().Search(ctx, SessionSearchFilter{
		Query:            "commonword",
		Sort:             SearchSortUpdatedAt,
		MaxFTSCandidates: 10,
		Limit:            10,
		Now:              base.Add(30 * time.Hour),
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if !page.CandidatesCapped {
		t.Fatalf("expected CandidatesCapped=true")
	}
	if len(page.Items) != 10 {
		t.Fatalf("len(items)=%d, want 10", len(page.Items))
	}
	if page.Items[0].SessionID != "sess_24" || page.Items[9].SessionID != "sess_15" {
		t.Fatalf("got range [%s .. %s], want [sess_24 .. sess_15]", page.Items[0].SessionID, page.Items[9].SessionID)
	}
}

func TestSearchOutputBatchedBudgetANSIAndCancel(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	base := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	_ = s.Nodes().Create(ctx, &Node{ID: "n1", Name: "db-01", SecretHash: "h", Status: NodeStatusOnline, CreatedAt: base})
	_ = s.Sessions().Create(ctx, &Session{ID: "s_out", Title: "输出预算测试", TitleSource: SessionTitleSourceManual, CreatedAt: base, UpdatedAt: base})

	// Seed 20 command outputs with ANSI codes.
	for i := 0; i < 20; i++ {
		out := fmt.Sprintf("\x1b[31mFATAL\x1b[0m: log entry %02d %s", i, strings.Repeat("x", 2048))
		if err := s.CommandExecutions().Create(ctx, &CommandExecution{
			ID:              fmt.Sprintf("exec_%02d", i),
			SessionID:       "s_out",
			NodeID:          "n1",
			OriginalCommand: "cat app.log",
			FinalCommand:    "cat app.log",
			RiskLevel:       RiskLevelL1,
			TriggerType:     TriggerL1Auto,
			Status:          "completed",
			OutputText:      out,
			CreatedAt:       base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("create exec_%02d: %v", i, err)
		}
	}

	// Searching "31m" (exists only inside ANSI escape sequence) must return 0 after StripANSI verification.
	ansiFalsePos, err := s.Sessions().Search(ctx, SessionSearchFilter{
		Query:         "31m",
		IncludeOutput: true,
		Now:           base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("search 31m error: %v", err)
	}
	if ansiFalsePos.TotalHits != 0 {
		t.Fatalf("expected ANSI escape sequence false positive to be filtered, got %d hits", ansiFalsePos.TotalHits)
	}

	// Row budget cap -> OutputScanTruncated=true, reason=row_limit, snippets contain no ANSI escapes.
	rowCap, err := s.Sessions().Search(ctx, SessionSearchFilter{
		Query:             "FATAL",
		IncludeOutput:     true,
		MaxOutputScanRows: 5,
		Now:               base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("search row cap error: %v", err)
	}
	if !rowCap.OutputScanTruncated || rowCap.OutputScanLimitReason != "row_limit" {
		t.Fatalf("row cap = (%v, %q), want (true, row_limit)", rowCap.OutputScanTruncated, rowCap.OutputScanLimitReason)
	}
	if rowCap.TotalHits != 5 {
		t.Fatalf("row cap TotalHits = %d, want 5", rowCap.TotalHits)
	}
	for _, h := range rowCap.Items[0].Matches {
		if strings.Contains(h.Snippet, "\x1b") {
			t.Fatalf("snippet leaked raw ANSI escape: %q", h.Snippet)
		}
		if len(h.SnippetSegments) == 0 {
			t.Fatalf("expected in-place SnippetSegments on output hit")
		}
	}

	// Byte budget cap -> OutputScanTruncated=true, reason=byte_limit.
	byteCap, err := s.Sessions().Search(ctx, SessionSearchFilter{
		Query:              "FATAL",
		IncludeOutput:      true,
		MaxOutputScanBytes: 4096,
		Now:                base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("search byte cap error: %v", err)
	}
	if !byteCap.OutputScanTruncated || byteCap.OutputScanLimitReason != "byte_limit" {
		t.Fatalf("byte cap = (%v, %q), want (true, byte_limit)", byteCap.OutputScanTruncated, byteCap.OutputScanLimitReason)
	}

	// Parent context cancellation returns context.Canceled cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.Sessions().Search(canceledCtx, SessionSearchFilter{
		Query:         "FATAL",
		IncludeOutput: true,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestBuildSnippetSegmentsEmojiAndXSSLiteral(t *testing.T) {
	raw := "前缀说明 🔥数据库🔥 异常 <img src=x onerror=alert(1)> 详情"
	snippet, segs := BuildSnippetSegments(raw, []string{"数据库", "alert"}, 160)
	if !utf8.ValidString(snippet) {
		t.Fatalf("snippet is invalid UTF-8: %q", snippet)
	}
	var rebuilt strings.Builder
	matchedTexts := 0
	for _, seg := range segs {
		rebuilt.WriteString(seg.Text)
		if seg.Match {
			matchedTexts++
		}
	}
	if rebuilt.String() != snippet {
		t.Fatalf("segments concat %q != snippet %q", rebuilt.String(), snippet)
	}
	if matchedTexts != 2 {
		t.Fatalf("matched segments = %d, want 2 (%+v)", matchedTexts, segs)
	}
	if !strings.Contains(snippet, "<img src=x onerror=alert(1)>") {
		t.Fatalf("expected raw text preserved without HTML encoding corruption: %q", snippet)
	}
}
