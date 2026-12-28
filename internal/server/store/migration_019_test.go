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

func openTestSQLiteAtV18(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v18 sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)

	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign_keys on v18 db: %v", err)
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
		if m.version >= 19 {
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

func TestMigration019_V18ToV19UpgradeCheckConstraintsAndFork(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v18_to_v19.db")

	rawDB := openTestSQLiteAtV18(t, dbPath)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	baseMS := base.UnixMilli()

	// Seed a v18 session, message, bound image attachment, and unbound draft image attachment.
	seedStmts := []string{
		fmt.Sprintf(`INSERT INTO sessions (id, title, title_source, created_at, updated_at) VALUES ('sess_v18', 'V18 Session', 'manual', %d, %d)`, baseMS, baseMS),
		fmt.Sprintf(`INSERT INTO messages (id, session_id, role, content, seq, created_at) VALUES ('msg_v18_1', 'sess_v18', 'user', 'See screenshot', 1, %d)`, baseMS+100),
		fmt.Sprintf(`INSERT INTO session_attachments (
			id, session_id, message_id, kind, mime_type, original_filename,
			storage_key, size_bytes, width, height, sha256, created_at, bound_at
		) VALUES (
			'att_v18_img', 'sess_v18', 'msg_v18_1', 'image', 'image/png', 'error.png',
			'sess_v18/att_v18_img.png', 2048, 1280, 720, 'sha_img_1', %d, %d
		)`, baseMS+50, baseMS+100),
		fmt.Sprintf(`INSERT INTO session_attachments (
			id, session_id, message_id, kind, mime_type, original_filename,
			storage_key, size_bytes, width, height, sha256, created_at, bound_at
		) VALUES (
			'att_v18_draft', 'sess_v18', NULL, 'image', 'image/webp', 'draft.webp',
			'sess_v18/att_v18_draft.webp', 512, 64, 64, 'sha_img_2', %d, NULL
		)`, baseMS+200),
	}
	for i, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v18 stmt %d: %v", i, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v18 db: %v", err)
	}

	// Upgrade v18 -> v19 via OpenSQLite.
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v18 -> v19 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify migration 19 recorded cleanly.
	var (
		migName   string
		appliedAt int64
	)
	if err := st.db.QueryRowContext(ctx, `SELECT name, applied_at FROM schema_migrations WHERE version = 19`).Scan(&migName, &appliedAt); err != nil {
		t.Fatalf("query migration 19: %v", err)
	}
	if migName != "019_log_attachments" {
		t.Fatalf("migration 19 name = %q, want 019_log_attachments", migName)
	}
	if appliedAt < 1_700_000_000_000 {
		t.Fatalf("migration 19 applied_at = %d, want UTC Unix ms", appliedAt)
	}

	// Verify PRAGMA foreign_keys restored to 1 and PRAGMA foreign_key_check returns 0 rows.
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

	// Verify all 3 original indexes are preserved.
	expectedIndexes := []string{
		"idx_session_attachments_session",
		"idx_session_attachments_message",
		"idx_session_attachments_orphans",
	}
	for _, idx := range expectedIndexes {
		var name string
		if err := st.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Fatalf("expected index %q to exist after migration 019: %v", idx, err)
		}
	}

	// Verify Migrate is idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}

	// Verify legacy v18 image attachments survived intact with zero-value log metadata.
	gotImg, err := st.Attachments().GetByID(ctx, "att_v18_img")
	if err != nil {
		t.Fatalf("GetByID att_v18_img: %v", err)
	}
	if gotImg.Kind != AttachmentKindImage || gotImg.Width != 1280 || gotImg.Height != 720 ||
		gotImg.Encoding != "" || gotImg.LineCount != 0 || gotImg.RedactionCount != 0 || gotImg.SummaryJSON != "" ||
		gotImg.MessageID == nil || *gotImg.MessageID != "msg_v18_1" {
		t.Fatalf("legacy v18 attachment altered: %+v", gotImg)
	}

	// Verify creating and reading a text_log attachment with width=0, height=0 and full log metadata.
	logSummary := `{"version":1,"line_count":42,"size_bytes":1024,"encoding":"gb18030","redaction_count":3}`
	logAtt := &SessionAttachment{
		ID:               "att_v19_log",
		SessionID:        "sess_v18",
		Kind:             AttachmentKindTextLog,
		MIMEType:         "text/plain; charset=utf-8",
		OriginalFilename: "alert.log",
		StorageKey:       "sess_v18/att_v19_log.log",
		SizeBytes:        1024,
		Width:            0,
		Height:           0,
		Encoding:         "gb18030",
		LineCount:        42,
		RedactionCount:   3,
		SummaryJSON:      logSummary,
		SHA256:           "sha_log_1",
		CreatedAt:        base.Add(time.Second),
	}
	if err := st.Attachments().Create(ctx, logAtt); err != nil {
		t.Fatalf("Create text_log attachment failed: %v", err)
	}
	gotLog, err := st.Attachments().GetByID(ctx, "att_v19_log")
	if err != nil {
		t.Fatalf("GetByID att_v19_log: %v", err)
	}
	if gotLog.Kind != AttachmentKindTextLog || gotLog.Width != 0 || gotLog.Height != 0 ||
		gotLog.Encoding != "gb18030" || gotLog.LineCount != 42 || gotLog.RedactionCount != 3 ||
		gotLog.SummaryJSON != logSummary {
		t.Fatalf("text_log round-trip mismatch: %+v", gotLog)
	}

	// Verify repository validation rejects invalid kind/width/height combinations.
	invalidRepoCases := []struct {
		name string
		att  *SessionAttachment
	}{
		{
			name: "image_with_zero_width",
			att: &SessionAttachment{
				ID: "att_bad_1", SessionID: "sess_v18", Kind: AttachmentKindImage,
				MIMEType: "image/png", StorageKey: "sess_v18/att_bad_1.png",
				SizeBytes: 10, Width: 0, Height: 10, SHA256: "h1",
			},
		},
		{
			name: "text_log_with_nonzero_width",
			att: &SessionAttachment{
				ID: "att_bad_2", SessionID: "sess_v18", Kind: AttachmentKindTextLog,
				MIMEType: "text/plain", StorageKey: "sess_v18/att_bad_2.log",
				SizeBytes: 10, Width: 10, Height: 0, SHA256: "h2",
			},
		},
		{
			name: "unknown_kind",
			att: &SessionAttachment{
				ID: "att_bad_3", SessionID: "sess_v18", Kind: AttachmentKind("pdf"),
				MIMEType: "application/pdf", StorageKey: "sess_v18/att_bad_3.pdf",
				SizeBytes: 10, Width: 0, Height: 0, SHA256: "h3",
			},
		},
		{
			name: "negative_line_count",
			att: &SessionAttachment{
				ID: "att_bad_4", SessionID: "sess_v18", Kind: AttachmentKindTextLog,
				MIMEType: "text/plain", StorageKey: "sess_v18/att_bad_4.log",
				SizeBytes: 10, Width: 0, Height: 0, LineCount: -1, SHA256: "h4",
			},
		},
	}
	for _, tc := range invalidRepoCases {
		if err := st.Attachments().Create(ctx, tc.att); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: expected ErrInvalidInput, got %v", tc.name, err)
		}
	}

	// Verify SQLite CHECK constraints directly at the database layer.
	badSQLInserts := []struct {
		name string
		sql  string
	}{
		{
			name: "sql_check_image_zero_dims",
			sql: fmt.Sprintf(`INSERT INTO session_attachments (
				id, session_id, kind, mime_type, storage_key, size_bytes, width, height, sha256, created_at
			) VALUES ('sql_bad_1', 'sess_v18', 'image', 'image/png', 'sess_v18/sql_bad_1.png', 10, 0, 0, 'h1', %d)`, baseMS),
		},
		{
			name: "sql_check_text_log_nonzero_dims",
			sql: fmt.Sprintf(`INSERT INTO session_attachments (
				id, session_id, kind, mime_type, storage_key, size_bytes, width, height, sha256, created_at
			) VALUES ('sql_bad_2', 'sess_v18', 'text_log', 'text/plain', 'sess_v18/sql_bad_2.log', 10, 100, 100, 'h2', %d)`, baseMS),
		},
		{
			name: "sql_check_unknown_kind",
			sql: fmt.Sprintf(`INSERT INTO session_attachments (
				id, session_id, kind, mime_type, storage_key, size_bytes, width, height, sha256, created_at
			) VALUES ('sql_bad_3', 'sess_v18', 'archive', 'application/zip', 'sess_v18/sql_bad_3.zip', 10, 0, 0, 'h3', %d)`, baseMS),
		},
		{
			name: "sql_check_negative_redaction_count",
			sql: fmt.Sprintf(`INSERT INTO session_attachments (
				id, session_id, kind, mime_type, storage_key, size_bytes, width, height, redaction_count, sha256, created_at
			) VALUES ('sql_bad_4', 'sess_v18', 'text_log', 'text/plain', 'sess_v18/sql_bad_4.log', 10, 0, 0, -1, 'h4', %d)`, baseMS),
		},
		{
			name: "sql_fk_nonexistent_session",
			sql: fmt.Sprintf(`INSERT INTO session_attachments (
				id, session_id, kind, mime_type, storage_key, size_bytes, width, height, sha256, created_at
			) VALUES ('sql_bad_fk', 'sess_missing', 'text_log', 'text/plain', 'sess_missing/sql_bad_fk.log', 10, 0, 0, 'h5', %d)`, baseMS),
		},
	}
	for _, tc := range badSQLInserts {
		if _, err := st.db.ExecContext(ctx, tc.sql); err == nil {
			t.Errorf("%s: expected SQLite constraint failure, got nil", tc.name)
		}
	}

	// Verify ForkSession clones both image and text_log attachments with log metadata intact.
	newMsgID := "msg_fork_1"
	boundAt := base.Add(2 * time.Second)
	forkRes, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID:          "sess_v18",
		UpToMessageID:            "msg_v18_1",
		ExpectedMessageCount:     1,
		ExpectedSourceMessageIDs: []string{"msg_v18_1"},
		NewSession: &Session{
			ID:        "sess_v19_fork",
			Title:     "V19 Fork With Log",
			CreatedAt: base.Add(5 * time.Second),
			UpdatedAt: base.Add(5 * time.Second),
		},
		Messages: []*Message{
			{ID: newMsgID, Role: RoleUser, Content: "See screenshot and log"},
		},
		Attachments: []*SessionAttachment{
			{
				ID:               "att_fork_img",
				MessageID:        &newMsgID,
				Kind:             AttachmentKindImage,
				MIMEType:         "image/png",
				OriginalFilename: "error.png",
				StorageKey:       "sess_v19_fork/att_fork_img.png",
				SizeBytes:        2048,
				Width:            1280,
				Height:           720,
				SHA256:           "sha_img_1",
				BoundAt:          &boundAt,
			},
			{
				ID:               "att_fork_log",
				MessageID:        &newMsgID,
				Kind:             AttachmentKindTextLog,
				MIMEType:         "text/plain; charset=utf-8",
				OriginalFilename: "alert.log",
				StorageKey:       "sess_v19_fork/att_fork_log.log",
				SizeBytes:        1024,
				Width:            0,
				Height:           0,
				Encoding:         "gb18030",
				LineCount:        42,
				RedactionCount:   3,
				SummaryJSON:      logSummary,
				SHA256:           "sha_log_1",
				BoundAt:          &boundAt,
			},
		},
	})
	if err != nil {
		t.Fatalf("ForkSession with image + text_log failed: %v", err)
	}
	if forkRes.CopiedAttachmentCount != 2 {
		t.Fatalf("CopiedAttachmentCount = %d, want 2", forkRes.CopiedAttachmentCount)
	}
	clonedLog, err := st.Attachments().GetByID(ctx, "att_fork_log")
	if err != nil {
		t.Fatalf("GetByID att_fork_log: %v", err)
	}
	if clonedLog.Kind != AttachmentKindTextLog || clonedLog.Encoding != "gb18030" ||
		clonedLog.LineCount != 42 || clonedLog.RedactionCount != 3 || clonedLog.SummaryJSON != logSummary {
		t.Fatalf("cloned text_log metadata mismatch: %+v", clonedLog)
	}
}
