package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestMigration_V5ToV6Upgrade(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_v5.db")

	// Build a database with only migrations 1..5 applied.
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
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
		if m.version > 5 {
			continue
		}
		for _, stmt := range m.stmts {
			if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
				_ = rawDB.Close()
				t.Fatalf("apply v%d stmt: %v", m.version, err)
			}
		}
		if _, err := rawDB.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version, m.name, time.Now().UTC().UnixMilli(),
		); err != nil {
			_ = rawDB.Close()
			t.Fatalf("record v%d: %v", m.version, err)
		}
	}
	// Seed an existing v5 session to confirm zero data loss across upgrade.
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO sessions (id, title, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		"sess_v5", "Legacy Session", 1700000000000, 1700000000000,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v5 session: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// Upgrade via OpenSQLite -> should apply v6 cleanly.
	s, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrade v5->v6: %v", err)
	}
	defer s.Close()

	sess, err := s.Sessions().GetByID(ctx, "sess_v5")
	if err != nil || sess.Title != "Legacy Session" {
		t.Fatalf("v5 session damaged after v6 upgrade: sess=%+v err=%v", sess, err)
	}

	// Verify migration 6 recorded and table usable.
	var v6Count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = 6 AND name = '006_session_attachments'`).Scan(&v6Count); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if v6Count != 1 {
		t.Fatalf("expected migration v6 recorded once, got %d", v6Count)
	}

	att := &SessionAttachment{
		ID:               "att_v6_1",
		SessionID:        "sess_v5",
		Kind:             AttachmentKindImage,
		MIMEType:         "image/png",
		OriginalFilename: "screen.png",
		StorageKey:       "sess_v5/att_v6_1.png",
		SizeBytes:        1024,
		Width:            800,
		Height:           600,
		SHA256:           "abc123",
		CreatedAt:        time.Now().UTC(),
	}
	if err := s.Attachments().Create(ctx, att); err != nil {
		t.Fatalf("create attachment after v6 migration: %v", err)
	}
}

func TestAttachmentRepository_AtomicBindRollbackQuotaAndCascade(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer s.Close()

	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	for _, sid := range []string{"sess_a", "sess_b"} {
		if err := s.Sessions().Create(ctx, &Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session %s: %v", sid, err)
		}
	}

	mkAtt := func(id, sid string, size int64) *SessionAttachment {
		return &SessionAttachment{
			ID:               id,
			SessionID:        sid,
			Kind:             AttachmentKindImage,
			MIMEType:         "image/png",
			OriginalFilename: id + ".png",
			StorageKey:       sid + "/" + id + ".png",
			SizeBytes:        size,
			Width:            640,
			Height:           480,
			SHA256:           "hash_" + id,
			CreatedAt:        now,
		}
	}

	// Quota enforcement on CreateWithQuota.
	if err := s.Attachments().CreateWithQuota(ctx, mkAtt("att_1", "sess_a", 500), AttachmentQuotaLimits{
		MaxPerSession: 2,
		MaxTotalBytes: 1200,
	}); err != nil {
		t.Fatalf("create att_1: %v", err)
	}
	if err := s.Attachments().CreateWithQuota(ctx, mkAtt("att_2", "sess_a", 500), AttachmentQuotaLimits{
		MaxPerSession: 2,
		MaxTotalBytes: 1200,
	}); err != nil {
		t.Fatalf("create att_2: %v", err)
	}
	// 3rd attachment in sess_a violates MaxPerSession=2.
	if err := s.Attachments().CreateWithQuota(ctx, mkAtt("att_3", "sess_a", 100), AttachmentQuotaLimits{
		MaxPerSession: 2,
		MaxTotalBytes: 1200,
	}); !errors.Is(err, ErrSessionQuotaExceeded) {
		t.Fatalf("expected ErrSessionQuotaExceeded, got %v", err)
	}
	// Attachment in sess_b exceeding global 1200 bytes (1000 + 300 > 1200) violates MaxTotalBytes.
	if err := s.Attachments().CreateWithQuota(ctx, mkAtt("att_b_big", "sess_b", 300), AttachmentQuotaLimits{
		MaxPerSession: 5,
		MaxTotalBytes: 1200,
	}); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("expected ErrStorageQuotaExceeded, got %v", err)
	}
	// Attachment in sess_b fitting under 1200 bytes succeeds.
	if err := s.Attachments().CreateWithQuota(ctx, mkAtt("att_b_ok", "sess_b", 200), AttachmentQuotaLimits{
		MaxPerSession: 5,
		MaxTotalBytes: 1200,
	}); err != nil {
		t.Fatalf("create att_b_ok: %v", err)
	}

	cnt, sessBytes, err := s.Attachments().SessionStats(ctx, "sess_a")
	if err != nil || cnt != 2 || sessBytes != 1000 {
		t.Fatalf("SessionStats(sess_a) = (%d, %d, %v), want (2, 1000, nil)", cnt, sessBytes, err)
	}
	totalBytes, err := s.Attachments().GlobalTotalBytes(ctx)
	if err != nil || totalBytes != 1200 {
		t.Fatalf("GlobalTotalBytes = (%d, %v), want (1200, nil)", totalBytes, err)
	}

	// Atomic rollback when one attachment belongs to another session.
	failMsg := &Message{
		ID:        "msg_fail_cross",
		SessionID: "sess_a",
		Role:      RoleUser,
		Content:   "cross session attempt",
		CreatedAt: now.Add(time.Minute),
	}
	if _, err := s.Attachments().CreateMessageWithAttachments(ctx, failMsg, []string{"att_1", "att_b_ok"}, now.Add(time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-session bind got err=%v, want ErrNotFound", err)
	}
	// Verify transaction rolled back completely: msg_fail_cross must not exist, att_1 remains unbound.
	if _, err := s.Messages().GetByID(ctx, "msg_fail_cross"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rolled-back message should not exist, got err=%v", err)
	}
	if a1, err := s.Attachments().GetByID(ctx, "att_1"); err != nil || a1.MessageID != nil {
		t.Fatalf("att_1 should remain unbound after rollback: %+v, err=%v", a1, err)
	}

	// Atomic rollback on duplicate attachment IDs.
	if _, err := s.Attachments().CreateMessageWithAttachments(ctx, failMsg, []string{"att_1", "att_1"}, now.Add(time.Minute)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate bind got err=%v, want ErrInvalidInput", err)
	}

	// Successful atomic bind preserving exact requested order (att_2 before att_1).
	bindTime := now.Add(2 * time.Minute)
	okMsg := &Message{
		ID:        "msg_ok_1",
		SessionID: "sess_a",
		Role:      RoleUser,
		Content:   "",
		CreatedAt: bindTime,
	}
	bound, err := s.Attachments().CreateMessageWithAttachments(ctx, okMsg, []string{"att_2", "att_1"}, bindTime)
	if err != nil {
		t.Fatalf("CreateMessageWithAttachments: %v", err)
	}
	if len(bound) != 2 || bound[0].ID != "att_2" || bound[1].ID != "att_1" {
		t.Fatalf("unexpected bound order: %+v", bound)
	}
	if bound[0].MessageID == nil || *bound[0].MessageID != "msg_ok_1" || bound[0].BoundAt == nil {
		t.Fatalf("bound metadata not populated: %+v", bound[0])
	}

	// Re-binding already bound attachment fails with ErrAttachmentBound and does not create msg_dup.
	dupMsg := &Message{
		ID:        "msg_dup",
		SessionID: "sess_a",
		Role:      RoleUser,
		Content:   "rebind",
		CreatedAt: bindTime.Add(time.Second),
	}
	if _, err := s.Attachments().CreateMessageWithAttachments(ctx, dupMsg, []string{"att_1"}, bindTime.Add(time.Second)); !errors.Is(err, ErrAttachmentBound) {
		t.Fatalf("rebind got err=%v, want ErrAttachmentBound", err)
	}
	if _, err := s.Messages().GetByID(ctx, "msg_dup"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("msg_dup should have been rolled back")
	}

	// DeleteDraft refuses bound attachment and cross-session delete, but deletes unbound draft.
	if _, err := s.Attachments().DeleteDraft(ctx, "sess_a", "att_1"); !errors.Is(err, ErrAttachmentBound) {
		t.Fatalf("DeleteDraft bound got err=%v, want ErrAttachmentBound", err)
	}
	if _, err := s.Attachments().DeleteDraft(ctx, "sess_a", "att_b_ok"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteDraft cross-session got err=%v, want ErrNotFound", err)
	}
	deleted, err := s.Attachments().DeleteDraft(ctx, "sess_b", "att_b_ok")
	if err != nil || deleted.ID != "att_b_ok" {
		t.Fatalf("DeleteDraft unbound got (%+v, %v)", deleted, err)
	}

	// Deleting session cascades to session_attachments.
	if err := s.Sessions().Delete(ctx, "sess_a"); err != nil {
		t.Fatalf("delete sess_a: %v", err)
	}
	if _, err := s.Attachments().GetByID(ctx, "att_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("att_1 should cascade delete with sess_a, got err=%v", err)
	}
}
