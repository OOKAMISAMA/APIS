package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func seedTestNode(t *testing.T, st *SQLiteStore, id, name string) {
	t.Helper()
	if err := st.Nodes().Create(context.Background(), &Node{
		ID:         id,
		Name:       name,
		SecretHash: HashNodeSecret("secret-" + id),
		Status:     NodeStatusOnline,
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed node %s: %v", id, err)
	}
}

func seedTestServiceToken(t *testing.T, st *SQLiteStore, tok *ServiceToken) {
	t.Helper()
	if err := st.ServiceTokens().Create(context.Background(), tok); err != nil {
		t.Fatalf("seed service token %s: %v", tok.ID, err)
	}
}

func TestMigration013UpgradeFromV12AndIndexes(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade-v12-to-v13.db")

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version >= 13 {
			continue
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx for migration %d: %v", m.version, err)
		}
		for _, stmt := range m.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				t.Fatalf("exec migration %d stmt: %v", m.version, err)
			}
		}
		if m.afterFn != nil {
			if err := m.afterFn(ctx, tx); err != nil {
				_ = tx.Rollback()
				t.Fatalf("migration %d afterFn: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, 1000); err != nil {
			_ = tx.Rollback()
			t.Fatalf("record migration %d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit migration %d: %v", m.version, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrade to v13: %v", err)
	}
	defer st.Close()

	var migName string
	if err := st.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 13`).Scan(&migName); err != nil {
		t.Fatalf("query migration 13: %v", err)
	}
	if migName != "013_service_tokens_and_external_executions" {
		t.Fatalf("migration 13 name = %q, want 013_service_tokens_and_external_executions", migName)
	}

	expectedIndexes := []string{
		"idx_service_tokens_expires",
		"idx_service_tokens_revoked",
		"idx_ext_exec_status_expires",
		"idx_ext_exec_token_created",
		"idx_ext_exec_node_created",
		"idx_ext_exec_idempotency",
	}
	for _, idx := range expectedIndexes {
		var count int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&count); err != nil {
			t.Fatalf("check index %s: %v", idx, err)
		}
		if count != 1 {
			t.Fatalf("expected index %s to exist", idx)
		}
	}
}

func TestMigration013CheckConstraintsAndForeignKeys(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	nowMS := time.Now().UTC().UnixMilli()
	expMS := nowMS + int64((24 * time.Hour).Milliseconds())

	// 1. Reject max_risk_level = 'L3'
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO service_tokens (
			id, name, actor_label, token_hash, token_prefix, node_scope_json,
			max_risk_level, l2_approval_policy, capabilities_json, allowed_cidrs,
			expires_at, created_by, created_at
		) VALUES ('st_bad1', 'bad', 'dsh', 'h1', 'apis_st_123456', '["n1"]', 'L3', 'apis_oob', '["nodes:read"]', '', ?, 'admin', ?)`,
		expMS, nowMS,
	)
	if err == nil {
		t.Fatalf("expected CHECK constraint error for max_risk_level='L3'")
	}

	// 2. Reject invalid l2_approval_policy
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO service_tokens (
			id, name, actor_label, token_hash, token_prefix, node_scope_json,
			max_risk_level, l2_approval_policy, capabilities_json, allowed_cidrs,
			expires_at, created_by, created_at
		) VALUES ('st_bad2', 'bad', 'dsh', 'h2', 'apis_st_123456', '["n1"]', 'L2', 'auto', '["nodes:read"]', '', ?, 'admin', ?)`,
		expMS, nowMS,
	)
	if err == nil {
		t.Fatalf("expected CHECK constraint error for invalid l2_approval_policy")
	}

	// 3. Reject L1 + client_delegated combination
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO service_tokens (
			id, name, actor_label, token_hash, token_prefix, node_scope_json,
			max_risk_level, l2_approval_policy, capabilities_json, allowed_cidrs,
			expires_at, created_by, created_at
		) VALUES ('st_bad3', 'bad', 'dsh', 'h3', 'apis_st_123456', '["n1"]', 'L1', 'client_delegated', '["nodes:read"]', '', ?, 'admin', ?)`,
		expMS, nowMS,
	)
	if err == nil {
		t.Fatalf("expected CHECK constraint error for L1 + client_delegated")
	}

	// Insert valid token + external execution to verify FK protection and external_executions CHECKs
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO service_tokens (
			id, name, actor_label, token_hash, token_prefix, node_scope_json,
			max_risk_level, l2_approval_policy, capabilities_json, allowed_cidrs,
			expires_at, created_by, created_at
		) VALUES ('st_ok1', 'ok', 'dsh', 'hok1', 'apis_st_123456', '["n1"]', 'L2', 'apis_oob', '["nodes:read","exec:propose"]', '', ?, 'admin', ?)`,
		expMS, nowMS,
	)
	if err != nil {
		t.Fatalf("insert valid service_token: %v", err)
	}

	// Reject invalid external_executions status
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO external_executions (
			id, origin_kind, service_token_id, actor_label, tool_name, idempotency_key,
			node_id, command, command_sha256, risk_level, approval_mode, status, created_at
		) VALUES ('ext_bad1', 'external_mcp', 'st_ok1', 'dsh', 'apis_exec_mutate', '', 'n1', 'uptime', 'sha', 'L1', 'none_l1', 'bogus', ?)`,
		nowMS,
	)
	if err == nil {
		t.Fatalf("expected CHECK constraint error for invalid external_executions.status")
	}

	// Insert valid external_execution
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO external_executions (
			id, origin_kind, service_token_id, actor_label, tool_name, idempotency_key,
			node_id, command, command_sha256, risk_level, approval_mode, status, created_at
		) VALUES ('ext_ok1', 'external_mcp', 'st_ok1', 'dsh', 'apis_exec_readonly', '', 'n1', 'uptime', 'sha', 'L1', 'none_l1', 'completed', ?)`,
		nowMS,
	)
	if err != nil {
		t.Fatalf("insert valid external_execution: %v", err)
	}

	// Physical delete of referenced service_token must fail due to FK RESTRICT
	if _, err := st.db.ExecContext(ctx, `DELETE FROM service_tokens WHERE id = 'st_ok1'`); err == nil {
		t.Fatalf("expected FK constraint error when deleting referenced service_token")
	}
}

func TestExternalExecutionsIdempotencyPartialUniqueIndex(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, id := range []string{"st_idem1", "st_idem2"} {
		seedTestServiceToken(t, st, &ServiceToken{
			ID:               id,
			Name:             id,
			ActorLabel:       "dsh",
			TokenHash:        HashServiceToken("apis_st_raw_" + id),
			TokenPrefix:      "apis_st_123456",
			NodeScopeJSON:    `["n1"]`,
			MaxRiskLevel:     RiskLevelL2,
			L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
			CapabilitiesJSON: `["exec:propose"]`,
			ExpiresAt:        now.Add(24 * time.Hour),
			CreatedBy:        "admin",
			CreatedAt:        now,
		})
	}

	mkExec := func(id, tokenID, idemKey string) *ExternalExecution {
		return &ExternalExecution{
			ID:             id,
			OriginKind:     ExternalOriginMCP,
			ServiceTokenID: tokenID,
			ActorLabel:     "dsh",
			ToolName:       ExternalToolExecMutate,
			IdempotencyKey: idemKey,
			NodeID:         "n1",
			Command:        "systemctl restart nginx",
			CommandSHA256:  "abc123",
			RiskLevel:      RiskLevelL2,
			ApprovalMode:   ExternalApprovalModeAPISOOB,
			Status:         ExternalExecStatusPendingApproval,
			CreatedAt:      now,
		}
	}

	// Multiple empty idempotency_key rows for the same token are allowed.
	if err := st.ExternalExecutions().Create(ctx, mkExec("ext_empty1", "st_idem1", "")); err != nil {
		t.Fatalf("create empty key 1: %v", err)
	}
	if err := st.ExternalExecutions().Create(ctx, mkExec("ext_empty2", "st_idem1", "")); err != nil {
		t.Fatalf("create empty key 2: %v", err)
	}

	// Non-empty key succeeds once per token.
	if err := st.ExternalExecutions().Create(ctx, mkExec("ext_k1", "st_idem1", "idem-key-12345678")); err != nil {
		t.Fatalf("create idem key 1: %v", err)
	}
	// Duplicate non-empty key for same token must fail with ErrAlreadyExists.
	if err := st.ExternalExecutions().Create(ctx, mkExec("ext_k2", "st_idem1", "idem-key-12345678")); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate idempotency key err = %v, want ErrAlreadyExists", err)
	}
	// Same key for a different token is allowed.
	if err := st.ExternalExecutions().Create(ctx, mkExec("ext_k3", "st_idem2", "idem-key-12345678")); err != nil {
		t.Fatalf("same key on other token failed: %v", err)
	}

	got, err := st.ExternalExecutions().GetByIdempotencyKey(ctx, "st_idem1", "idem-key-12345678")
	if err != nil {
		t.Fatalf("GetByIdempotencyKey: %v", err)
	}
	if got.ID != "ext_k1" {
		t.Fatalf("GetByIdempotencyKey ID = %q, want ext_k1", got.ID)
	}
}

func TestServiceTokenCRUDAndRevokeCascade(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	hash1 := HashServiceToken("apis_st_token_one")
	hash2 := HashServiceToken("apis_st_token_two")

	seedTestServiceToken(t, st, &ServiceToken{
		ID:               "st_one",
		Name:             "Token One",
		ActorLabel:       "dsh:prod",
		TokenHash:        hash1,
		TokenPrefix:      "apis_st_one111",
		NodeScopeJSON:    `["n1","n2"]`,
		MaxRiskLevel:     RiskLevelL2,
		L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["exec:propose","nodes:read"]`,
		AllowedCIDRs:     "10.0.0.0/8",
		ExpiresAt:        base.Add(30 * 24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        base,
	})
	seedTestServiceToken(t, st, &ServiceToken{
		ID:               "st_two",
		Name:             "Token Two",
		ActorLabel:       "dsh:staging",
		TokenHash:        hash2,
		TokenPrefix:      "apis_st_two222",
		NodeScopeJSON:    `["n1"]`,
		MaxRiskLevel:     RiskLevelL2,
		L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["exec:propose"]`,
		ExpiresAt:        base.Add(30 * 24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        base.Add(time.Minute),
	})

	byHash, err := st.ServiceTokens().GetByHash(ctx, hash1)
	if err != nil || byHash.ID != "st_one" {
		t.Fatalf("GetByHash = (%+v, %v), want st_one", byHash, err)
	}

	list, err := st.ServiceTokens().List(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "st_two" || list[1].ID != "st_one" {
		t.Fatalf("List order unexpected: len=%d, err=%v", len(list), err)
	}

	usedAt := base.Add(5 * time.Minute)
	if err := st.ServiceTokens().TouchLastUsed(ctx, "st_one", usedAt, "10.1.2.3"); err != nil {
		t.Fatalf("TouchLastUsed: %v", err)
	}
	reloaded, err := st.ServiceTokens().GetByID(ctx, "st_one")
	if err != nil || reloaded.LastUsedAt == nil || !reloaded.LastUsedAt.Equal(usedAt) || reloaded.LastUsedIP != "10.1.2.3" {
		t.Fatalf("after TouchLastUsed got %+v, err=%v", reloaded, err)
	}

	expAt := base.Add(10 * time.Minute)
	for _, ex := range []*ExternalExecution{
		{
			ID: "ext_p1", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_one", ActorLabel: "dsh:prod",
			ToolName: ExternalToolExecMutate, NodeID: "n1", Command: "systemctl restart app", CommandSHA256: "s1",
			RiskLevel: RiskLevelL2, ApprovalMode: ExternalApprovalModeAPISOOB, Status: ExternalExecStatusPendingApproval,
			ApprovalExpiresAt: &expAt, CreatedAt: base,
		},
		{
			ID: "ext_p2", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_one", ActorLabel: "dsh:prod",
			ToolName: ExternalToolExecMutate, NodeID: "n2", Command: "systemctl reload nginx", CommandSHA256: "s2",
			RiskLevel: RiskLevelL2, ApprovalMode: ExternalApprovalModeAPISOOB, Status: ExternalExecStatusPendingApproval,
			ApprovalExpiresAt: &expAt, CreatedAt: base.Add(time.Second),
		},
		{
			ID: "ext_run", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_one", ActorLabel: "dsh:prod",
			ToolName: ExternalToolExecReadonly, NodeID: "n1", Command: "uptime", CommandSHA256: "s3",
			RiskLevel: RiskLevelL1, ApprovalMode: ExternalApprovalModeNoneL1, Status: ExternalExecStatusRunning,
			CreatedAt: base.Add(2 * time.Second),
		},
		{
			ID: "ext_other", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_two", ActorLabel: "dsh:staging",
			ToolName: ExternalToolExecMutate, NodeID: "n1", Command: "systemctl restart app", CommandSHA256: "s4",
			RiskLevel: RiskLevelL2, ApprovalMode: ExternalApprovalModeAPISOOB, Status: ExternalExecStatusPendingApproval,
			ApprovalExpiresAt: &expAt, CreatedAt: base.Add(3 * time.Second),
		},
	} {
		if err := st.ExternalExecutions().Create(ctx, ex); err != nil {
			t.Fatalf("create %s: %v", ex.ID, err)
		}
	}

	revokedAt := base.Add(6 * time.Minute)
	canceled, err := st.ServiceTokens().Revoke(ctx, "st_one", revokedAt)
	if err != nil {
		t.Fatalf("Revoke st_one: %v", err)
	}
	if canceled != 2 {
		t.Fatalf("canceled pending count = %d, want 2", canceled)
	}

	// Idempotent second revoke succeeds and cancels 0.
	canceledAgain, err := st.ServiceTokens().Revoke(ctx, "st_one", revokedAt.Add(time.Minute))
	if err != nil || canceledAgain != 0 {
		t.Fatalf("second Revoke = (%d, %v), want (0, nil)", canceledAgain, err)
	}

	// Unknown token returns ErrNotFound.
	if _, err := st.ServiceTokens().Revoke(ctx, "st_missing", revokedAt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke missing err = %v, want ErrNotFound", err)
	}

	tokOne, _ := st.ServiceTokens().GetByID(ctx, "st_one")
	if tokOne.RevokedAt == nil || !tokOne.RevokedAt.Equal(revokedAt) {
		t.Fatalf("st_one.RevokedAt = %v, want %v", tokOne.RevokedAt, revokedAt)
	}

	for _, id := range []string{"ext_p1", "ext_p2"} {
		ex, err := st.ExternalExecutions().GetByID(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if ex.Status != ExternalExecStatusCanceled || ex.RejectReason != "token_revoked" || ex.FinishedAt == nil {
			t.Fatalf("%s after revoke = (status=%s, reason=%q, finished=%v)", id, ex.Status, ex.RejectReason, ex.FinishedAt)
		}
	}
	if exRun, _ := st.ExternalExecutions().GetByID(ctx, "ext_run"); exRun.Status != ExternalExecStatusRunning {
		t.Fatalf("ext_run status = %s, want running", exRun.Status)
	}
	if exOther, _ := st.ExternalExecutions().GetByID(ctx, "ext_other"); exOther.Status != ExternalExecStatusPendingApproval {
		t.Fatalf("ext_other status = %s, want pending_approval", exOther.Status)
	}
}

func TestNodeDeleteCascadesServiceTokenScopesAndPendingExternalExecutions(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	seedTestNode(t, st, "n1", "Node 1")
	seedTestNode(t, st, "n2", "Node 2")

	now := time.Now().UTC().Truncate(time.Millisecond)
	revokedTime := now.Add(-time.Hour)
	seedTestServiceToken(t, st, &ServiceToken{
		ID: "st_a", Name: "Active Multi", ActorLabel: "dsh", TokenHash: HashServiceToken("apis_st_a"),
		TokenPrefix: "apis_st_aaaaaa", NodeScopeJSON: `["n1","n2"]`,
		MaxRiskLevel: RiskLevelL2, L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["nodes:read","exec:propose"]`, ExpiresAt: now.Add(24 * time.Hour),
		CreatedBy: "admin", CreatedAt: now,
	})
	seedTestServiceToken(t, st, &ServiceToken{
		ID: "st_b", Name: "Active Single", ActorLabel: "dsh", TokenHash: HashServiceToken("apis_st_b"),
		TokenPrefix: "apis_st_bbbbbb", NodeScopeJSON: `["n1"]`,
		MaxRiskLevel: RiskLevelL1, L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["nodes:read"]`, ExpiresAt: now.Add(24 * time.Hour),
		CreatedBy: "admin", CreatedAt: now,
	})
	seedTestServiceToken(t, st, &ServiceToken{
		ID: "st_rev", Name: "Revoked", ActorLabel: "dsh", TokenHash: HashServiceToken("apis_st_rev"),
		TokenPrefix: "apis_st_cccccc", NodeScopeJSON: `["n1","n2"]`,
		MaxRiskLevel: RiskLevelL1, L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["nodes:read"]`, ExpiresAt: now.Add(24 * time.Hour),
		RevokedAt: &revokedTime, CreatedBy: "admin", CreatedAt: now,
	})

	expAt := now.Add(10 * time.Minute)
	for _, ex := range []*ExternalExecution{
		{
			ID: "ext_n1_pending", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_a", ActorLabel: "dsh",
			ToolName: ExternalToolExecMutate, NodeID: "n1", Command: "systemctl restart nginx", CommandSHA256: "h1",
			RiskLevel: RiskLevelL2, ApprovalMode: ExternalApprovalModeAPISOOB, Status: ExternalExecStatusPendingApproval,
			ApprovalExpiresAt: &expAt, CreatedAt: now,
		},
		{
			ID: "ext_n1_done", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_a", ActorLabel: "dsh",
			ToolName: ExternalToolExecReadonly, NodeID: "n1", Command: "uptime", CommandSHA256: "h2",
			RiskLevel: RiskLevelL1, ApprovalMode: ExternalApprovalModeNoneL1, Status: ExternalExecStatusCompleted,
			CreatedAt: now,
		},
		{
			ID: "ext_n2_pending", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_a", ActorLabel: "dsh",
			ToolName: ExternalToolExecMutate, NodeID: "n2", Command: "systemctl restart nginx", CommandSHA256: "h3",
			RiskLevel: RiskLevelL2, ApprovalMode: ExternalApprovalModeAPISOOB, Status: ExternalExecStatusPendingApproval,
			ApprovalExpiresAt: &expAt, CreatedAt: now,
		},
	} {
		if err := st.ExternalExecutions().Create(ctx, ex); err != nil {
			t.Fatalf("create %s: %v", ex.ID, err)
		}
	}

	if err := st.Nodes().Delete(ctx, "n1"); err != nil {
		t.Fatalf("Delete n1: %v", err)
	}

	// Deleting missing node returns ErrNotFound.
	if err := st.Nodes().Delete(ctx, "n1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing node err = %v, want ErrNotFound", err)
	}

	tokA, _ := st.ServiceTokens().GetByID(ctx, "st_a")
	if got := tokA.NodeScopeIDs(); len(got) != 1 || got[0] != "n2" {
		t.Fatalf("st_a scope after n1 delete = %v, want [n2]", got)
	}
	tokB, _ := st.ServiceTokens().GetByID(ctx, "st_b")
	if got := tokB.NodeScopeIDs(); len(got) != 0 {
		t.Fatalf("st_b scope after n1 delete = %v, want []", got)
	}
	tokRev, _ := st.ServiceTokens().GetByID(ctx, "st_rev")
	if got := tokRev.NodeScopeIDs(); len(got) != 2 {
		t.Fatalf("revoked token scope should remain untouched, got %v", got)
	}

	exN1Pending, _ := st.ExternalExecutions().GetByID(ctx, "ext_n1_pending")
	if exN1Pending.Status != ExternalExecStatusCanceled || exN1Pending.RejectReason != "node_deleted" || exN1Pending.FinishedAt == nil {
		t.Fatalf("ext_n1_pending = (status=%s, reason=%q, finished=%v)", exN1Pending.Status, exN1Pending.RejectReason, exN1Pending.FinishedAt)
	}
	exN1Done, _ := st.ExternalExecutions().GetByID(ctx, "ext_n1_done")
	if exN1Done.Status != ExternalExecStatusCompleted {
		t.Fatalf("ext_n1_done should stay completed, got %s", exN1Done.Status)
	}
	exN2Pending, _ := st.ExternalExecutions().GetByID(ctx, "ext_n2_pending")
	if exN2Pending.Status != ExternalExecStatusPendingApproval {
		t.Fatalf("ext_n2_pending should stay pending_approval, got %s", exN2Pending.Status)
	}
}

func TestExternalExecutionLifecycleAndTOCTOUSentinels(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	seedTestServiceToken(t, st, &ServiceToken{
		ID: "st_life", Name: "Life", ActorLabel: "dsh", TokenHash: HashServiceToken("apis_st_life"),
		TokenPrefix: "apis_st_life11", NodeScopeJSON: `["n1","n2"]`,
		MaxRiskLevel: RiskLevelL2, L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["exec:propose"]`, ExpiresAt: base.Add(2 * time.Hour),
		CreatedBy: "admin", CreatedAt: base,
	})

	expSoon := base.Add(5 * time.Minute)
	expLater := base.Add(15 * time.Minute)

	createPending := func(id, nodeID string, exp time.Time) {
		t.Helper()
		if err := st.ExternalExecutions().Create(ctx, &ExternalExecution{
			ID: id, OriginKind: ExternalOriginMCP, ServiceTokenID: "st_life", ActorLabel: "dsh",
			ToolName: ExternalToolExecMutate, NodeID: nodeID, Command: "systemctl restart nginx", CommandSHA256: "sha-" + id,
			RiskLevel: RiskLevelL2, ApprovalMode: ExternalApprovalModeAPISOOB, Status: ExternalExecStatusPendingApproval,
			ApprovalExpiresAt: &exp, CreatedAt: base,
		}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}

	createPending("ext_approve_ok", "n1", expLater)
	createPending("ext_reject_ok", "n1", expLater)
	createPending("ext_cancel_pending", "n1", expLater)
	createPending("ext_expire_me", "n1", expSoon)
	createPending("ext_out_of_scope", "n9", expLater)

	// CountPendingApprovals respects now
	cnt, err := st.ExternalExecutions().CountPendingApprovals(ctx, base.Add(1*time.Minute))
	if err != nil || cnt != 5 {
		t.Fatalf("CountPendingApprovals(t+1m) = (%d, %v), want 5", cnt, err)
	}
	cntAfterSoon, err := st.ExternalExecutions().CountPendingApprovals(ctx, expSoon)
	if err != nil || cntAfterSoon != 4 {
		t.Fatalf("CountPendingApprovals(expSoon) = (%d, %v), want 4", cntAfterSoon, err)
	}

	// Out-of-scope node must return ErrScopeForbidden on approve
	if _, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_out_of_scope", "admin", base.Add(time.Minute), nil); !errors.Is(err, ErrScopeForbidden) {
		t.Fatalf("out-of-scope approve err = %v, want ErrScopeForbidden", err)
	}

	// Expired approval returns ErrApprovalExpired
	if _, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_expire_me", "admin", expSoon, nil); !errors.Is(err, ErrApprovalExpired) {
		t.Fatalf("expired approve err = %v, want ErrApprovalExpired", err)
	}

	// Custom verifyFn error aborts transaction and preserves pending_approval
	sentinelCustom := errors.New("guard_l3_recheck_failed")
	if _, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_approve_ok", "admin", base.Add(time.Minute), func(exec *ExternalExecution, token *ServiceToken) error {
		return sentinelCustom
	}); !errors.Is(err, sentinelCustom) {
		t.Fatalf("verifyFn error = %v, want %v", err, sentinelCustom)
	}
	if check, _ := st.ExternalExecutions().GetByID(ctx, "ext_approve_ok"); check.Status != ExternalExecStatusPendingApproval {
		t.Fatalf("status after verifyFn abort = %s, want pending_approval", check.Status)
	}

	// Happy path approve -> running -> MarkRunningResult completed
	approvedAt := base.Add(2 * time.Minute)
	running, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_approve_ok", "admin", approvedAt, func(exec *ExternalExecution, token *ServiceToken) error {
		if exec.CommandSHA256 != "sha-ext_approve_ok" || token.ID != "st_life" {
			return errors.New("unexpected inputs to verifyFn")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("TransitionPendingToRunning: %v", err)
	}
	if running.Status != ExternalExecStatusRunning || running.ApprovedBy != "admin" || running.ApprovedAt == nil || running.StartedAt == nil {
		t.Fatalf("unexpected running state: %+v", running)
	}

	// Second approve fails with ErrApprovalNotPending
	if _, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_approve_ok", "admin", approvedAt, nil); !errors.Is(err, ErrApprovalNotPending) {
		t.Fatalf("double approve err = %v, want ErrApprovalNotPending", err)
	}

	exitZero := 0
	done, err := st.ExternalExecutions().MarkRunningResult(ctx, "ext_approve_ok", ExternalExecutionResult{
		Status:          ExternalExecStatusCompleted,
		ExitCode:        &exitZero,
		OutputText:      "ok",
		OutputTruncated: false,
		DurationMS:      142,
		FinishedAt:      approvedAt.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("MarkRunningResult: %v", err)
	}
	if done.Status != ExternalExecStatusCompleted || done.ExitCode == nil || *done.ExitCode != 0 || done.OutputText != "ok" || done.DurationMS != 142 {
		t.Fatalf("unexpected completed state: %+v", done)
	}
	if _, err := st.ExternalExecutions().MarkRunningResult(ctx, "ext_approve_ok", ExternalExecutionResult{
		Status:     ExternalExecStatusFailed,
		FinishedAt: approvedAt.Add(2 * time.Second),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("MarkRunningResult on completed err = %v, want ErrConflict", err)
	}

	// Reject happy path + conflict on second reject
	rejected, err := st.ExternalExecutions().TransitionPendingToRejected(ctx, "ext_reject_ok", "not needed", base.Add(2*time.Minute))
	if err != nil || rejected.Status != ExternalExecStatusRejected || rejected.RejectReason != "not needed" {
		t.Fatalf("TransitionPendingToRejected = (%+v, %v)", rejected, err)
	}
	if _, err := st.ExternalExecutions().TransitionPendingToRejected(ctx, "ext_reject_ok", "again", base.Add(3*time.Minute)); !errors.Is(err, ErrApprovalNotPending) {
		t.Fatalf("second reject err = %v, want ErrApprovalNotPending", err)
	}

	// Cancel from pending_approval
	canceled, prevStatus, err := st.ExternalExecutions().TransitionToCanceled(ctx, "ext_cancel_pending", "user_canceled", base.Add(2*time.Minute))
	if err != nil || canceled.Status != ExternalExecStatusCanceled || prevStatus != ExternalExecStatusPendingApproval {
		t.Fatalf("TransitionToCanceled(pending) = (%+v, %s, %v)", canceled, prevStatus, err)
	}
	if _, _, err := st.ExternalExecutions().TransitionToCanceled(ctx, "ext_cancel_pending", "again", base.Add(3*time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("second cancel err = %v, want ErrConflict", err)
	}

	// Cancel from running returns prevStatus=running
	createPending("ext_cancel_running", "n1", expLater)
	if _, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_cancel_running", "admin", base.Add(2*time.Minute), nil); err != nil {
		t.Fatalf("approve ext_cancel_running: %v", err)
	}
	canceledRun, prevRunStatus, err := st.ExternalExecutions().TransitionToCanceled(ctx, "ext_cancel_running", "timeout_cancel", base.Add(3*time.Minute))
	if err != nil || canceledRun.Status != ExternalExecStatusCanceled || prevRunStatus != ExternalExecStatusRunning {
		t.Fatalf("TransitionToCanceled(running) = (%+v, %s, %v)", canceledRun, prevRunStatus, err)
	}

	// ExpirePendingBefore expires ext_expire_me
	expiredCount, err := st.ExternalExecutions().ExpirePendingBefore(ctx, expSoon)
	if err != nil || expiredCount != 1 {
		t.Fatalf("ExpirePendingBefore = (%d, %v), want 1", expiredCount, err)
	}
	expRow, _ := st.ExternalExecutions().GetByID(ctx, "ext_expire_me")
	if expRow.Status != ExternalExecStatusExpired || expRow.RejectReason != "approval_expired" {
		t.Fatalf("expired row = (%s, %q)", expRow.Status, expRow.RejectReason)
	}

	// Token expired & token revoked TOCTOU checks on TransitionPendingToRunning
	createPending("ext_tok_expired", "n1", base.Add(5*time.Hour))
	if _, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_tok_expired", "admin", base.Add(3*time.Hour), nil); !errors.Is(err, ErrServiceTokenExpired) {
		t.Fatalf("expired token approve err = %v, want ErrServiceTokenExpired", err)
	}

	createPending("ext_tok_revoked", "n1", expLater)
	// Simulate raw revoked_at set on service_tokens to exercise TransitionPendingToRunning TOCTOU check directly
	if _, err := st.db.ExecContext(ctx, `UPDATE service_tokens SET revoked_at = ? WHERE id = 'st_life'`, base.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatalf("raw revoke token: %v", err)
	}
	if _, err := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_tok_revoked", "admin", base.Add(2*time.Minute), nil); !errors.Is(err, ErrServiceTokenRevoked) {
		t.Fatalf("revoked token approve err = %v, want ErrServiceTokenRevoked", err)
	}

	// List filtering
	items, total, err := st.ExternalExecutions().List(ctx, ExternalExecutionFilter{
		ServiceTokenID: "st_life",
		Statuses:       []ExternalExecutionStatus{ExternalExecStatusCompleted, ExternalExecStatusRejected},
		CommandQuery:   "nginx",
		Limit:          10,
	})
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("List filtered = (len=%d, total=%d, err=%v), want 2", len(items), total, err)
	}
}

func TestExternalExecutionConcurrentApprovalRace(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Millisecond)
	seedTestServiceToken(t, st, &ServiceToken{
		ID: "st_race", Name: "Race", ActorLabel: "dsh", TokenHash: HashServiceToken("apis_st_race"),
		TokenPrefix: "apis_st_race11", NodeScopeJSON: `["n1"]`,
		MaxRiskLevel: RiskLevelL2, L2ApprovalPolicy: L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["exec:propose"]`, ExpiresAt: now.Add(time.Hour),
		CreatedBy: "admin", CreatedAt: now,
	})
	exp := now.Add(10 * time.Minute)
	if err := st.ExternalExecutions().Create(ctx, &ExternalExecution{
		ID: "ext_race_1", OriginKind: ExternalOriginMCP, ServiceTokenID: "st_race", ActorLabel: "dsh",
		ToolName: ExternalToolExecMutate, NodeID: "n1", Command: "systemctl restart app", CommandSHA256: "sha-race",
		RiskLevel: RiskLevelL2, ApprovalMode: ExternalApprovalModeAPISOOB, Status: ExternalExecStatusPendingApproval,
		ApprovalExpiresAt: &exp, CreatedAt: now,
	}); err != nil {
		t.Fatalf("create ext_race_1: %v", err)
	}

	var (
		wg               sync.WaitGroup
		pendingWinners   atomic.Int32
		approveWinners   atomic.Int32
		cancelRunWinners atomic.Int32
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 3 {
			case 0:
				if _, txErr := st.ExternalExecutions().TransitionPendingToRunning(ctx, "ext_race_1", fmt.Sprintf("admin-%d", idx), now.Add(time.Second), nil); txErr == nil {
					pendingWinners.Add(1)
					approveWinners.Add(1)
				}
			case 1:
				if _, txErr := st.ExternalExecutions().TransitionPendingToRejected(ctx, "ext_race_1", "nope", now.Add(time.Second)); txErr == nil {
					pendingWinners.Add(1)
				}
			case 2:
				if _, prevStatus, txErr := st.ExternalExecutions().TransitionToCanceled(ctx, "ext_race_1", "cancel", now.Add(time.Second)); txErr == nil {
					if prevStatus == ExternalExecStatusPendingApproval {
						pendingWinners.Add(1)
					} else if prevStatus == ExternalExecStatusRunning {
						cancelRunWinners.Add(1)
					}
				}
			}
		}(i)
	}
	wg.Wait()

	if got := pendingWinners.Load(); got != 1 {
		t.Fatalf("expected exactly 1 winning transition out of pending_approval, got %d", got)
	}
	if got := approveWinners.Load(); got > 1 {
		t.Fatalf("expected at most 1 approval winner, got %d", got)
	}
	if got := cancelRunWinners.Load(); got > approveWinners.Load() {
		t.Fatalf("cancel-from-running (%d) cannot exceed approve winners (%d)", got, approveWinners.Load())
	}
}
