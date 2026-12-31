package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func openTestSQLite(t *testing.T) *SQLiteStore {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "apis-test.db")
	s, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite(%q) error: %v", dbPath, err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	})
	return s
}

func TestSQLiteWALPragmasAndMigrationIdempotency(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	var journalMode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode error: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	var foreignKeys int
	if err := s.db.QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys error: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}

	var busyTimeout int
	if err := s.db.QueryRowContext(ctx, `PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout error: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busyTimeout)
	}

	// Re-running Migrate must be idempotent.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() error: %v", err)
	}

	expectedTables := []string{
		"nodes",
		"sessions",
		"session_nodes",
		"messages",
		"command_executions",
		"llm_providers",
		"settings",
		"schema_migrations",
	}
	for _, table := range expectedTables {
		var name string
		err := s.db.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&name)
		if err != nil {
			t.Fatalf("expected table %q in sqlite_master: %v", table, err)
		}
	}
}

func TestSQLiteForeignKeysAndCascades(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Inserting a message for a non-existent session must fail FK check.
	err := s.Messages().Create(ctx, &Message{
		ID:        "msg_orphan",
		SessionID: "missing_session",
		Role:      RoleUser,
		Content:   "hello",
		CreatedAt: now,
	})
	if err == nil {
		t.Fatalf("expected foreign key error for orphan message")
	}

	// Create provider, relay node, downstream node, session, session_node, message, execution.
	if err := s.LLMProviders().Create(ctx, &LLMProvider{
		ID:              "prov_1",
		Name:            "DeepSeek",
		BaseURL:         "https://api.deepseek.com/v1",
		APIKeyEncrypted: "v1:cipher",
		ModelID:         "deepseek-chat",
		Temperature:     0.1,
		MaxToolSteps:    15,
		IsDefault:       true,
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}

	relayID := "node_gw01"
	if err := s.Nodes().Create(ctx, &Node{
		ID:              relayID,
		Name:            "gw-01",
		SecretHash:      HashNodeSecret("sec_gw"),
		Status:          NodeStatusOnline,
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "10.0.0.5:9443",
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("create relay node: %v", err)
	}

	if err := s.Nodes().Create(ctx, &Node{
		ID:             "node_db01",
		Name:           "db-01",
		SecretHash:     HashNodeSecret("sec_db"),
		Status:         NodeStatusOnline,
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: &relayID,
		CreatedAt:      now,
	}); err != nil {
		t.Fatalf("create downstream node: %v", err)
	}

	provID := "prov_1"
	if err := s.Sessions().Create(ctx, &Session{
		ID:            "sess_1",
		Title:         "DB trouble",
		LLMProviderID: &provID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if err := s.Sessions().AddNode(ctx, &SessionNode{
		SessionID:  "sess_1",
		NodeID:     "node_db01",
		ColorToken: "emerald",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("add session node: %v", err)
	}

	if err := s.Messages().Create(ctx, &Message{
		ID:        "msg_1",
		SessionID: "sess_1",
		Role:      RoleUser,
		Content:   "check db",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create message: %v", err)
	}

	msgID := "msg_1"
	if err := s.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "task_1",
		SessionID:       "sess_1",
		MessageID:       &msgID,
		NodeID:          "node_db01",
		OriginalCommand: "df -h",
		FinalCommand:    "df -h",
		RiskLevel:       RiskLevelL1,
		TriggerType:     TriggerL1Auto,
		Status:          "completed",
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("create command execution: %v", err)
	}

	// Deleting relay node sets downstream node's via_relay_node_id to NULL.
	if err := s.Nodes().Delete(ctx, relayID); err != nil {
		t.Fatalf("delete relay node: %v", err)
	}
	dbNode, err := s.Nodes().GetByID(ctx, "node_db01")
	if err != nil {
		t.Fatalf("get downstream node: %v", err)
	}
	if dbNode.ViaRelayNodeID != nil {
		t.Fatalf("expected ViaRelayNodeID to become nil after relay delete, got %v", *dbNode.ViaRelayNodeID)
	}

	// Deleting provider sets session's llm_provider_id to NULL.
	if err := s.LLMProviders().Delete(ctx, "prov_1"); err != nil {
		t.Fatalf("delete provider: %v", err)
	}
	sess, err := s.Sessions().GetByID(ctx, "sess_1")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.LLMProviderID != nil {
		t.Fatalf("expected LLMProviderID nil after provider delete, got %v", *sess.LLMProviderID)
	}

	// Deleting session cascades to session_nodes, messages, and command_executions.
	if err := s.Sessions().Delete(ctx, "sess_1"); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if nodes, err := s.Sessions().ListNodes(ctx, "sess_1"); err != nil || len(nodes) != 0 {
		t.Fatalf("expected 0 session nodes after cascade, got %d (err=%v)", len(nodes), err)
	}
	if msgs, err := s.Messages().ListBySession(ctx, "sess_1"); err != nil || len(msgs) != 0 {
		t.Fatalf("expected 0 messages after cascade, got %d (err=%v)", len(msgs), err)
	}
	if _, err := s.CommandExecutions().GetByID(ctx, "task_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cascaded command_execution, got %v", err)
	}
}

func TestNodeRepositoryCRUDAndRelayStatus(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	relayID := "gw_1"
	err := s.Nodes().Create(ctx, &Node{
		ID:              relayID,
		Name:            "gateway",
		SecretHash:      HashNodeSecret("gw-secret"),
		Status:          NodeStatusOnline,
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "10.0.0.5:9443",
		InternalIP:      "10.0.0.5",
		TagsJSON:        `["edge","relay"]`,
		CreatedAt:       now,
	})
	if err != nil {
		t.Fatalf("create gw: %v", err)
	}

	// Duplicate ID must fail with ErrAlreadyExists.
	err = s.Nodes().Create(ctx, &Node{
		ID:         relayID,
		Name:       "dup",
		SecretHash: HashNodeSecret("gw-secret"),
		CreatedAt:  now,
	})
	if !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate Create() err = %v, want ErrAlreadyExists", err)
	}

	for _, id := range []string{"db_1", "db_2"} {
		if err := s.Nodes().Create(ctx, &Node{
			ID:             id,
			Name:           "postgres-" + id,
			SecretHash:     HashNodeSecret("sec-" + id),
			Status:         NodeStatusOnline,
			ConnectMode:    protocol.ConnectModeRelay,
			ViaRelayNodeID: &relayID,
			InternalIP:     "10.0.1.10",
			TagsJSON:       `["db","prod"]`,
			NodeContext:    "Primary DB",
			CreatedAt:      now.Add(time.Second),
		}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}

	// Filter by tag and search.
	dbNodes, err := s.Nodes().List(ctx, NodeFilter{Tag: "db", Search: "postgres"})
	if err != nil {
		t.Fatalf("List(tag=db) error: %v", err)
	}
	if len(dbNodes) != 2 {
		t.Fatalf("expected 2 db nodes, got %d", len(dbNodes))
	}

	// UpdateHeartbeat + UpdateSecretHash + Update.
	hbAt := now.Add(15 * time.Second)
	if err := s.Nodes().UpdateHeartbeat(ctx, "db_1", NodeStatusOnline, `{"cpu_pct":12.3}`, hbAt); err != nil {
		t.Fatalf("UpdateHeartbeat() error: %v", err)
	}
	newHash := HashNodeSecret("new-secret")
	if err := s.Nodes().UpdateSecretHash(ctx, "db_1", newHash); err != nil {
		t.Fatalf("UpdateSecretHash() error: %v", err)
	}
	gotDB1, err := s.Nodes().GetByID(ctx, "db_1")
	if err != nil {
		t.Fatalf("GetByID(db_1) error: %v", err)
	}
	if gotDB1.SecretHash != newHash || gotDB1.MetricsJSON != `{"cpu_pct":12.3}` || gotDB1.LastHeartbeatAt == nil || !gotDB1.LastHeartbeatAt.Equal(hbAt) {
		t.Fatalf("unexpected updated db_1 state: %+v", gotDB1)
	}

	gotDB1.NodeContext = "Updated context"
	if err := s.Nodes().Update(ctx, gotDB1); err != nil {
		t.Fatalf("Update(db_1) error: %v", err)
	}

	// UpdateStatusByRelay cascades relay_lost to both db_1 and db_2.
	affected, err := s.Nodes().UpdateStatusByRelay(ctx, relayID, NodeStatusRelayLost)
	if err != nil {
		t.Fatalf("UpdateStatusByRelay() error: %v", err)
	}
	if affected != 2 {
		t.Fatalf("UpdateStatusByRelay() affected = %d, want 2", affected)
	}
	lostList, err := s.Nodes().List(ctx, NodeFilter{Status: NodeStatusRelayLost, ViaRelayNodeID: relayID})
	if err != nil || len(lostList) != 2 {
		t.Fatalf("List(relay_lost) = %d, err=%v", len(lostList), err)
	}

	if _, err := s.Nodes().GetByID(ctx, "nonexistent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetByID(nonexistent) err = %v, want ErrNotFound", err)
	}
}

func TestSessionMessageAndAuditRepositories(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	base := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

	for _, id := range []string{"n1", "n2"} {
		if err := s.Nodes().Create(ctx, &Node{
			ID:         id,
			Name:       "node-" + id,
			SecretHash: HashNodeSecret("sec-" + id),
			Status:     NodeStatusOnline,
			CreatedAt:  base,
		}); err != nil {
			t.Fatalf("create node %s: %v", id, err)
		}
	}

	autoUntil := base.Add(15 * time.Minute)
	sess := &Session{
		ID:            "sess_audit",
		Title:         "Initial Title",
		AutoModeUntil: &autoUntil,
		CreatedAt:     base,
		UpdatedAt:     base,
	}
	if err := s.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// ReplaceNodes atomically replaces node set.
	if err := s.Sessions().AddNode(ctx, &SessionNode{SessionID: sess.ID, NodeID: "n1", ColorToken: "blue", AddedAt: base}); err != nil {
		t.Fatalf("AddNode(n1): %v", err)
	}
	if err := s.Sessions().ReplaceNodes(ctx, sess.ID, []*SessionNode{
		{NodeID: "n2", ColorToken: "amber", AddedAt: base.Add(time.Second)},
	}); err != nil {
		t.Fatalf("ReplaceNodes(): %v", err)
	}
	snList, err := s.Sessions().ListNodes(ctx, sess.ID)
	if err != nil || len(snList) != 1 || snList[0].NodeID != "n2" {
		t.Fatalf("unexpected ReplaceNodes result: %+v, err=%v", snList, err)
	}
	if err := s.Sessions().RemoveNode(ctx, sess.ID, "n2"); err != nil {
		t.Fatalf("RemoveNode(n2): %v", err)
	}
	if err := s.Sessions().RemoveNode(ctx, sess.ID, "n2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveNode(missing) err = %v, want ErrNotFound", err)
	}

	// Update session metadata (Update must NOT touch auto_mode_until) and clear AutoModeUntil via SetAutoModeUntil.
	sess.Title = "Updated Title"
	sess.UpdatedAt = base.Add(time.Minute)
	if err := s.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("Update session: %v", err)
	}
	if err := s.Sessions().SetAutoModeUntil(ctx, sess.ID, nil, base.Add(time.Minute)); err != nil {
		t.Fatalf("SetAutoModeUntil(nil): %v", err)
	}
	sessList, err := s.Sessions().List(ctx)
	if err != nil || len(sessList) != 1 || sessList[0].Title != "Updated Title" || sessList[0].AutoModeUntil != nil {
		t.Fatalf("unexpected session list: %+v, err=%v", sessList, err)
	}

	// Messages ordering.
	if err := s.Messages().Create(ctx, &Message{ID: "m2", SessionID: sess.ID, Role: RoleAssistant, Content: "second", CreatedAt: base.Add(2 * time.Second)}); err != nil {
		t.Fatalf("create m2: %v", err)
	}
	if err := s.Messages().Create(ctx, &Message{ID: "m1", SessionID: sess.ID, Role: RoleUser, Content: "first", CreatedAt: base.Add(time.Second)}); err != nil {
		t.Fatalf("create m1: %v", err)
	}
	msgs, err := s.Messages().ListBySession(ctx, sess.ID)
	if err != nil || len(msgs) != 2 || msgs[0].ID != "m1" || msgs[1].ID != "m2" {
		t.Fatalf("unexpected message order: %+v, err=%v", msgs, err)
	}
	if gotMsg, err := s.Messages().GetByID(ctx, "m1"); err != nil || gotMsg.Content != "first" {
		t.Fatalf("GetByID(m1) = %+v, err=%v", gotMsg, err)
	}

	// CommandExecutions + ListAudit filters.
	if err := s.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "exec_1",
		SessionID:       sess.ID,
		NodeID:          "n1",
		OriginalCommand: "ps aux",
		FinalCommand:    "ps aux",
		RiskLevel:       RiskLevelL1,
		TriggerType:     TriggerL1Auto,
		Status:          "running",
		CreatedAt:       base.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("create exec_1: %v", err)
	}

	exitZero := 0
	if err := s.CommandExecutions().Update(ctx, &CommandExecution{
		ID:              "exec_1",
		OriginalCommand: "ps aux",
		FinalCommand:    "ps aux",
		RiskLevel:       RiskLevelL1,
		TriggerType:     TriggerL1Auto,
		Status:          "completed",
		ExitCode:        &exitZero,
		OutputText:      "PID TTY TIME CMD",
		Truncated:       true,
		DurationMS:      145,
	}); err != nil {
		t.Fatalf("update exec_1: %v", err)
	}

	if err := s.CommandExecutions().Create(ctx, &CommandExecution{
		ID:              "exec_2",
		SessionID:       sess.ID,
		NodeID:          "n2",
		OriginalCommand: "systemctl restart nginx",
		FinalCommand:    "systemctl reload nginx",
		RiskLevel:       RiskLevelL2,
		TriggerType:     TriggerModified,
		Status:          "completed",
		ExitCode:        &exitZero,
		DurationMS:      210,
		CreatedAt:       base.Add(20 * time.Second),
	}); err != nil {
		t.Fatalf("create exec_2: %v", err)
	}

	bySess, err := s.CommandExecutions().ListBySession(ctx, sess.ID)
	if err != nil || len(bySess) != 2 || bySess[0].ID != "exec_1" || !bySess[0].Truncated {
		t.Fatalf("ListBySession() = %+v, err=%v", bySess, err)
	}

	from := base.Add(15 * time.Second)
	audit, err := s.CommandExecutions().ListAudit(ctx, AuditFilter{
		NodeID:       "n2",
		RiskLevel:    RiskLevelL2,
		TriggerType:  TriggerModified,
		CommandQuery: "reload nginx",
		From:         &from,
		Limit:        10,
	})
	if err != nil || len(audit) != 1 || audit[0].ID != "exec_2" {
		t.Fatalf("ListAudit() = %+v, err=%v", audit, err)
	}

	if err := s.Messages().DeleteBySession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteBySession(): %v", err)
	}
	if msgs, err := s.Messages().ListBySession(ctx, sess.ID); err != nil || len(msgs) != 0 {
		t.Fatalf("expected 0 messages after DeleteBySession, got %d (err=%v)", len(msgs), err)
	}
}

func TestLLMProviderAndSettingsRepositories(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	enc, err := NewEncryptor(bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatalf("NewEncryptor() error: %v", err)
	}
	sealedKey, err := enc.Encrypt("sk-live-secret-key")
	if err != nil {
		t.Fatalf("Encrypt() error: %v", err)
	}

	if err := s.LLMProviders().Create(ctx, &LLMProvider{
		ID:              "p1",
		Name:            "OpenAI",
		BaseURL:         "https://api.openai.com/v1",
		APIKeyEncrypted: sealedKey,
		ModelID:         "gpt-4o-mini",
		Temperature:     0.1,
		MaxToolSteps:    15,
		IsDefault:       true,
	}); err != nil {
		t.Fatalf("create p1: %v", err)
	}

	if err := s.LLMProviders().Create(ctx, &LLMProvider{
		ID:              "p2",
		Name:            "DeepSeek",
		BaseURL:         "https://api.deepseek.com/v1",
		APIKeyEncrypted: sealedKey,
		ModelID:         "deepseek-chat",
		Temperature:     0.2,
		MaxToolSteps:    20,
		IsDefault:       true,
	}); err != nil {
		t.Fatalf("create p2: %v", err)
	}

	// Creating p2 with IsDefault=true must atomically unset p1.
	def, err := s.LLMProviders().GetDefault(ctx)
	if err != nil || def.ID != "p2" {
		t.Fatalf("GetDefault() = %+v, err=%v", def, err)
	}

	if err := s.LLMProviders().SetDefault(ctx, "p1"); err != nil {
		t.Fatalf("SetDefault(p1): %v", err)
	}
	def, err = s.LLMProviders().GetDefault(ctx)
	if err != nil || def.ID != "p1" {
		t.Fatalf("GetDefault() after SetDefault = %+v, err=%v", def, err)
	}

	plainKey, err := enc.Decrypt(def.APIKeyEncrypted)
	if err != nil || plainKey != "sk-live-secret-key" {
		t.Fatalf("Decrypt(stored API key) = %q, err=%v", plainKey, err)
	}

	def.ModelID = "gpt-4.1"
	if err := s.LLMProviders().Update(ctx, def); err != nil {
		t.Fatalf("Update(p1): %v", err)
	}
	list, err := s.LLMProviders().List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("List() = %d, err=%v", len(list), err)
	}

	if err := s.LLMProviders().SetDefault(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetDefault(missing) err = %v, want ErrNotFound", err)
	}

	// Settings CRUD & upsert.
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := s.Settings().Set(ctx, &Setting{
		Key:       SettingKeyGlobalContext,
		ValueJSON: `{"language":"zh-CN"}`,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Settings.Set(insert): %v", err)
	}
	if err := s.Settings().Set(ctx, &Setting{
		Key:       SettingKeyGlobalContext,
		ValueJSON: `{"language":"en-US"}`,
		UpdatedAt: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("Settings.Set(upsert): %v", err)
	}
	gotSetting, err := s.Settings().Get(ctx, SettingKeyGlobalContext)
	if err != nil || gotSetting.ValueJSON != `{"language":"en-US"}` {
		t.Fatalf("Settings.Get() = %+v, err=%v", gotSetting, err)
	}
	allSettings, err := s.Settings().List(ctx)
	if err != nil || len(allSettings) != 1 {
		t.Fatalf("Settings.List() = %d, err=%v", len(allSettings), err)
	}
	if err := s.Settings().Delete(ctx, SettingKeyGlobalContext); err != nil {
		t.Fatalf("Settings.Delete(): %v", err)
	}
	if _, err := s.Settings().Get(ctx, SettingKeyGlobalContext); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Settings.Get(deleted) err = %v, want ErrNotFound", err)
	}
}

func TestSQLiteConcurrentReadWrite(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	if err := s.Nodes().Create(ctx, &Node{
		ID:         "node_conc",
		Name:       "conc-01",
		SecretHash: HashNodeSecret("sec_conc"),
		Status:     NodeStatusOnline,
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := s.Sessions().Create(ctx, &Session{
		ID:        "sess_conc",
		Title:     "Concurrency Test",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)

	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Nodes().UpdateHeartbeat(ctx, "node_conc", NodeStatusOnline, fmt.Sprintf(`{"worker":%d}`, i), time.Now().UTC()); err != nil {
				errCh <- err
			}
			if err := s.CommandExecutions().Create(ctx, &CommandExecution{
				ID:              fmt.Sprintf("task_conc_%d", i),
				SessionID:       "sess_conc",
				NodeID:          "node_conc",
				OriginalCommand: "uptime",
				FinalCommand:    "uptime",
				RiskLevel:       RiskLevelL1,
				TriggerType:     TriggerL1Auto,
				Status:          "completed",
				CreatedAt:       time.Now().UTC(),
			}); err != nil {
				errCh <- err
			}
			if err := s.Settings().Set(ctx, &Setting{
				Key:       fmt.Sprintf("worker_%d", i),
				ValueJSON: `true`,
				UpdatedAt: time.Now().UTC(),
			}); err != nil {
				errCh <- err
			}
			if _, err := s.Nodes().List(ctx, NodeFilter{Status: NodeStatusOnline}); err != nil {
				errCh <- err
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent store error: %v", err)
	}
}

func TestMigration001To002UpgradeAndBackfill(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v1.db")

	// 1. Construct a genuine v1 (001_init_schema only) SQLite database before opening via OpenSQLite.
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("sql.Open legacy db: %v", err)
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

	m1 := schemaMigrations[0]
	if m1.version != 1 {
		_ = rawDB.Close()
		t.Fatalf("expected migration 0 to be version 1, got %d", m1.version)
	}
	for i, stmt := range m1.stmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("exec v1 stmt %d: %v", i, err)
		}
	}
	nowMS := time.Now().UTC().UnixMilli()
	if _, err := rawDB.ExecContext(
		ctx,
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
		m1.version, m1.name, nowMS,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("record v1 migration: %v", err)
	}

	// Seed two legacy llm_providers: one with API key, one without API key (e.g. legacy local Ollama).
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO llm_providers (id, name, base_url, api_key_encrypted, model_id, temperature, max_tool_steps, is_default)
		VALUES
			('legacy_with_key', 'Legacy OpenAI', 'https://api.openai.com/v1', 'v1:legacy-encrypted-key', 'gpt-4o', 0.1, 15, 1),
			('legacy_no_key', 'Legacy Local Ollama', 'http://127.0.0.1:11434/v1', '', 'llama3.3', 0.2, 10, 0);
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy providers: %v", err)
	}

	// Seed a legacy session referencing legacy_with_key and a legacy message (without blocks_json).
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO sessions (id, title, llm_provider_id, auto_mode_until, created_at, updated_at)
		VALUES ('legacy_sess', 'Legacy Session', 'legacy_with_key', NULL, ?, ?);
	`, nowMS, nowMS); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy session: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO messages (id, session_id, role, content, tool_calls_json, created_at)
		VALUES ('legacy_msg', 'legacy_sess', 'assistant', 'legacy reply', '[]', ?);
	`, nowMS); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy message: %v", err)
	}

	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw legacy db: %v", err)
	}

	// 2. Open with OpenSQLite, which must upgrade 001 -> 002 transactionally.
	s, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrade 001->002 failed: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	})

	// Re-running Migrate must be completely idempotent.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("idempotent Migrate() failed: %v", err)
	}

	var migCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version IN (1, 2)`).Scan(&migCount); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if migCount != 2 {
		t.Fatalf("schema_migrations count = %d, want 2", migCount)
	}

	// Verify legacy provider WITH key.
	withKey, err := s.LLMProviders().GetByID(ctx, "legacy_with_key")
	if err != nil {
		t.Fatalf("GetByID(legacy_with_key): %v", err)
	}
	if withKey.ProviderType != ProviderTypeOpenAI ||
		withKey.WireAPI != WireAPIOpenAIChat ||
		withKey.AuthType != AuthTypeAPIKey ||
		withKey.ExtraConfigJSON != "{}" ||
		withKey.OAuthTokensEncrypted != "" ||
		withKey.OAuthAccountID != "" ||
		withKey.OAuthExpiresAt != nil ||
		!withKey.IsDefault {
		t.Fatalf("unexpected migrated legacy_with_key: %+v", withKey)
	}

	// Verify legacy provider WITHOUT key was backfilled to auth_type='none'.
	noKey, err := s.LLMProviders().GetByID(ctx, "legacy_no_key")
	if err != nil {
		t.Fatalf("GetByID(legacy_no_key): %v", err)
	}
	if noKey.ProviderType != ProviderTypeOpenAI ||
		noKey.WireAPI != WireAPIOpenAIChat ||
		noKey.AuthType != AuthTypeNone ||
		noKey.ExtraConfigJSON != "{}" ||
		noKey.APIKeyEncrypted != "" {
		t.Fatalf("unexpected migrated legacy_no_key: %+v", noKey)
	}

	// Verify legacy message has empty blocks_json.
	legacyMsg, err := s.Messages().GetByID(ctx, "legacy_msg")
	if err != nil {
		t.Fatalf("GetByID(legacy_msg): %v", err)
	}
	if legacyMsg.Content != "legacy reply" || legacyMsg.BlocksJSON != "" {
		t.Fatalf("unexpected migrated legacy_msg: %+v", legacyMsg)
	}

	// Verify foreign key sessions.llm_provider_id survived ALTER TABLE intact.
	if err := s.LLMProviders().Delete(ctx, "legacy_with_key"); err != nil {
		t.Fatalf("Delete(legacy_with_key): %v", err)
	}
	sess, err := s.Sessions().GetByID(ctx, "legacy_sess")
	if err != nil {
		t.Fatalf("GetByID(legacy_sess): %v", err)
	}
	if sess.LLMProviderID != nil {
		t.Fatalf("expected session.LLMProviderID to be SET NULL after provider delete, got %q", *sess.LLMProviderID)
	}

	// Verify SQLite has only non-empty CHECK (no hard enum CHECK) so future provider types are not blocked at DB layer.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO llm_providers (id, name, provider_type, wire_api, auth_type, base_url, api_key_encrypted, model_id)
		VALUES ('future_p', 'Future Bedrock', 'bedrock', 'bedrock_converse', 'iam_role', 'https://bedrock.example.com', '', 'claude-future')
	`); err != nil {
		t.Fatalf("expected SQLite schema to allow future enum values without hard CHECK, got: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO llm_providers (id, name, provider_type, wire_api, auth_type, base_url, api_key_encrypted, model_id)
		VALUES ('empty_pt', 'Bad', '   ', 'openai_chat', 'api_key', 'https://api.openai.com/v1', 'v1:x', 'gpt-4o')
	`); err == nil {
		t.Fatalf("expected SQLite non-empty CHECK constraint to reject whitespace provider_type")
	}
}

func TestLLMProviderMultiProtocolCRUDAndDefaults(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	exp := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	allSeven := []*LLMProvider{
		{
			ID:              "p_openai",
			Name:            "OpenAI Responses",
			ProviderType:    ProviderTypeOpenAI,
			WireAPI:         WireAPIOpenAIResponses,
			AuthType:        AuthTypeAPIKey,
			BaseURL:         "https://api.openai.com/v1",
			APIKeyEncrypted: "v1:openai-key",
			ModelID:         "gpt-5.4",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: `{"thinking_level":"medium","reasoning_summary":"auto"}`,
			IsDefault:       true,
		},
		{
			ID:              "p_claude",
			Name:            "Anthropic Claude",
			ProviderType:    ProviderTypeClaude,
			WireAPI:         WireAPIAnthropicMessages,
			AuthType:        AuthTypeAPIKey,
			BaseURL:         "https://api.anthropic.com",
			APIKeyEncrypted: "v1:claude-key",
			ModelID:         "claude-sonnet-4-6",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: `{"max_tokens":8192,"prompt_caching":true}`,
		},
		{
			ID:              "p_gemini",
			Name:            "Google Gemini",
			ProviderType:    ProviderTypeGemini,
			WireAPI:         WireAPIGeminiGenerate,
			AuthType:        AuthTypeAPIKey,
			BaseURL:         "https://generativelanguage.googleapis.com/v1beta",
			APIKeyEncrypted: "v1:gemini-key",
			ModelID:         "gemini-2.5-pro",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: `{"thinking_budget":4096}`,
		},
		{
			ID:              "p_deepseek",
			Name:            "DeepSeek",
			ProviderType:    ProviderTypeDeepSeek,
			WireAPI:         WireAPIOpenAIChat,
			AuthType:        AuthTypeAPIKey,
			BaseURL:         "https://api.deepseek.com",
			APIKeyEncrypted: "v1:deepseek-key",
			ModelID:         "deepseek-reasoner",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: `{"thinking_level":"high"}`,
		},
		{
			ID:              "p_opencode",
			Name:            "OpenCode Go",
			ProviderType:    ProviderTypeOpenCodeGo,
			WireAPI:         WireAPIAnthropicMessages,
			AuthType:        AuthTypeAPIKey,
			BaseURL:         "https://opencode.ai/zen/go/anthropic",
			APIKeyEncrypted: "v1:opencode-key",
			ModelID:         "claude-sonnet-4-6",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: `{}`,
		},
		{
			ID:              "p_ollama",
			Name:            "Ollama Local",
			ProviderType:    ProviderTypeOllamaPro,
			WireAPI:         WireAPIOllamaChat,
			AuthType:        AuthTypeNone,
			BaseURL:         "http://127.0.0.1:11434",
			APIKeyEncrypted: "",
			ModelID:         "qwen3-coder",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: `{"num_ctx":32768}`,
		},
		{
			ID:                   "p_codex",
			Name:                 "OpenAI Codex",
			ProviderType:         ProviderTypeCodex,
			WireAPI:              WireAPIOpenAIResponses,
			AuthType:             AuthTypeOAuthCodex,
			BaseURL:              "https://chatgpt.com/backend-api",
			OAuthTokensEncrypted: "v1:codex-oauth-json",
			OAuthAccountID:       "acct_1234567890abcdef",
			OAuthExpiresAt:       &exp,
			ModelID:              "gpt-5.4",
			Temperature:          0.1,
			MaxToolSteps:         15,
			ExtraConfigJSON:      `{"thinking_level":"low"}`,
		},
	}

	for _, want := range allSeven {
		if err := s.LLMProviders().Create(ctx, want); err != nil {
			t.Fatalf("Create(%s) error: %v", want.ID, err)
		}
		got, err := s.LLMProviders().GetByID(ctx, want.ID)
		if err != nil {
			t.Fatalf("GetByID(%s) error: %v", want.ID, err)
		}
		if got.ProviderType != want.ProviderType ||
			got.WireAPI != want.WireAPI ||
			got.AuthType != want.AuthType ||
			got.OAuthTokensEncrypted != want.OAuthTokensEncrypted ||
			got.OAuthAccountID != want.OAuthAccountID ||
			got.ExtraConfigJSON != want.ExtraConfigJSON {
			t.Fatalf("provider %s mismatch:\ngot:  %+v\nwant: %+v", want.ID, got, want)
		}
		if (got.OAuthExpiresAt == nil) != (want.OAuthExpiresAt == nil) ||
			(got.OAuthExpiresAt != nil && !got.OAuthExpiresAt.Equal(*want.OAuthExpiresAt)) {
			t.Fatalf("provider %s OAuthExpiresAt = %v, want %v", want.ID, got.OAuthExpiresAt, want.OAuthExpiresAt)
		}
	}

	// Legacy callers omitting new fields must get automatic defaults.
	legacyWithKey := &LLMProvider{
		ID:              "p_legacy_key",
		Name:            "Legacy With Key",
		BaseURL:         "https://api.openai.com/v1",
		APIKeyEncrypted: "v1:abc",
		ModelID:         "gpt-4o",
		Temperature:     0.1,
		MaxToolSteps:    15,
	}
	if err := s.LLMProviders().Create(ctx, legacyWithKey); err != nil {
		t.Fatalf("Create(legacyWithKey) error: %v", err)
	}
	if legacyWithKey.ProviderType != ProviderTypeOpenAI ||
		legacyWithKey.WireAPI != WireAPIOpenAIChat ||
		legacyWithKey.AuthType != AuthTypeAPIKey ||
		legacyWithKey.ExtraConfigJSON != "{}" {
		t.Fatalf("unexpected defaults for legacyWithKey: %+v", legacyWithKey)
	}

	legacyNoKey := &LLMProvider{
		ID:           "p_legacy_nokey",
		Name:         "Legacy No Key",
		BaseURL:      "http://127.0.0.1:11434/v1",
		ModelID:      "llama3",
		Temperature:  0.1,
		MaxToolSteps: 15,
	}
	if err := s.LLMProviders().Create(ctx, legacyNoKey); err != nil {
		t.Fatalf("Create(legacyNoKey) error: %v", err)
	}
	if legacyNoKey.ProviderType != ProviderTypeOpenAI ||
		legacyNoKey.WireAPI != WireAPIOpenAIChat ||
		legacyNoKey.AuthType != AuthTypeNone ||
		legacyNoKey.ExtraConfigJSON != "{}" {
		t.Fatalf("unexpected defaults for legacyNoKey: %+v", legacyNoKey)
	}

	// Go-layer validation must reject invalid enum values and invalid combinations.
	invalidCases := []struct {
		name string
		p    *LLMProvider
	}{
		{
			name: "unknown provider type",
			p: &LLMProvider{
				ID: "bad_pt", Name: "Bad", ProviderType: "unknown", BaseURL: "https://example.com", ModelID: "m",
			},
		},
		{
			name: "incompatible wire api for codex",
			p: &LLMProvider{
				ID: "bad_wire", Name: "Bad", ProviderType: ProviderTypeCodex, WireAPI: WireAPIOpenAIChat, AuthType: AuthTypeOAuthCodex, BaseURL: "https://chatgpt.com/backend-api", ModelID: "gpt-5.4",
			},
		},
		{
			name: "incompatible auth type for claude",
			p: &LLMProvider{
				ID: "bad_auth", Name: "Bad", ProviderType: ProviderTypeClaude, WireAPI: WireAPIAnthropicMessages, AuthType: AuthTypeNone, BaseURL: "https://api.anthropic.com", ModelID: "claude-sonnet-4-6",
			},
		},
		{
			name: "invalid extra_config_json",
			p: &LLMProvider{
				ID: "bad_extra", Name: "Bad", ProviderType: ProviderTypeOpenAI, BaseURL: "https://api.openai.com/v1", ModelID: "gpt-4o", ExtraConfigJSON: "not-json",
			},
		},
	}
	for _, tc := range invalidCases {
		if err := s.LLMProviders().Create(ctx, tc.p); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: Create() err = %v, want ErrInvalidInput", tc.name, err)
		}
	}
}

func TestLLMProviderUpdateOAuthTokensAtomic(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	initialExp := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)
	if err := s.LLMProviders().Create(ctx, &LLMProvider{
		ID:                   "p_codex_atomic",
		Name:                 "Codex Prod",
		ProviderType:         ProviderTypeCodex,
		WireAPI:              WireAPIOpenAIResponses,
		AuthType:             AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api",
		APIKeyEncrypted:      "",
		OAuthTokensEncrypted: "v1:initial-oauth-blob",
		OAuthAccountID:       "acct_initial_0001",
		OAuthExpiresAt:       &initialExp,
		ModelID:              "gpt-5.4",
		Temperature:          0.3,
		MaxToolSteps:         25,
		ExtraConfigJSON:      `{"thinking_level":"medium"}`,
		IsDefault:            true,
	}); err != nil {
		t.Fatalf("Create(p_codex_atomic): %v", err)
	}

	// Atomically update OAuth tokens only; all other columns must remain untouched.
	refreshedExp := initialExp.Add(2 * time.Hour)
	if err := s.LLMProviders().UpdateOAuthTokens(ctx, "p_codex_atomic", "v1:refreshed-oauth-blob", "acct_refreshed_0002", &refreshedExp); err != nil {
		t.Fatalf("UpdateOAuthTokens(): %v", err)
	}

	got, err := s.LLMProviders().GetByID(ctx, "p_codex_atomic")
	if err != nil {
		t.Fatalf("GetByID(): %v", err)
	}
	if got.OAuthTokensEncrypted != "v1:refreshed-oauth-blob" ||
		got.OAuthAccountID != "acct_refreshed_0002" ||
		got.OAuthExpiresAt == nil || !got.OAuthExpiresAt.Equal(refreshedExp) {
		t.Fatalf("OAuth fields not updated as expected: %+v", got)
	}
	if got.Name != "Codex Prod" ||
		got.ProviderType != ProviderTypeCodex ||
		got.WireAPI != WireAPIOpenAIResponses ||
		got.AuthType != AuthTypeOAuthCodex ||
		got.BaseURL != "https://chatgpt.com/backend-api" ||
		got.ModelID != "gpt-5.4" ||
		got.Temperature != 0.3 ||
		got.MaxToolSteps != 25 ||
		got.ExtraConfigJSON != `{"thinking_level":"medium"}` ||
		!got.IsDefault {
		t.Fatalf("non-OAuth fields were unexpectedly modified: %+v", got)
	}

	// Clearing OAuth tokens via UpdateOAuthTokens("", "", nil) must work.
	if err := s.LLMProviders().UpdateOAuthTokens(ctx, "p_codex_atomic", "", "", nil); err != nil {
		t.Fatalf("UpdateOAuthTokens(clear): %v", err)
	}
	cleared, err := s.LLMProviders().GetByID(ctx, "p_codex_atomic")
	if err != nil {
		t.Fatalf("GetByID(cleared): %v", err)
	}
	if cleared.OAuthTokensEncrypted != "" || cleared.OAuthAccountID != "" || cleared.OAuthExpiresAt != nil {
		t.Fatalf("expected cleared OAuth fields, got: %+v", cleared)
	}

	if err := s.LLMProviders().UpdateOAuthTokens(ctx, "missing_id", "v1:x", "acct", &refreshedExp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateOAuthTokens(missing) err = %v, want ErrNotFound", err)
	}
	if err := s.LLMProviders().UpdateOAuthTokens(ctx, "", "v1:x", "acct", &refreshedExp); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("UpdateOAuthTokens(empty id) err = %v, want ErrInvalidInput", err)
	}
}

func TestMessageBlocksJSONReadWriteAndLegacyCompat(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	if err := s.Sessions().Create(ctx, &Session{
		ID:        "sess_blocks",
		Title:     "Blocks Test",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	blocksPayload := `{"origin":{"provider_type":"claude","wire_api":"anthropic_messages","model_id":"claude-sonnet-4-6"},"blocks":[{"type":"thinking","thinking":"checking disk","thinking_signature":"sig_123"},{"type":"text","text":"Running df -h"}]}`

	if err := s.Messages().Create(ctx, &Message{
		ID:            "msg_with_blocks",
		SessionID:     "sess_blocks",
		Role:          RoleAssistant,
		Content:       "Running df -h",
		ToolCallsJSON: "[]",
		BlocksJSON:    blocksPayload,
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("create msg_with_blocks: %v", err)
	}

	// Message with empty BlocksJSON must round-trip as "" (legacy fallback signal).
	if err := s.Messages().Create(ctx, &Message{
		ID:        "msg_without_blocks",
		SessionID: "sess_blocks",
		Role:      RoleUser,
		Content:   "check disk usage",
		CreatedAt: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("create msg_without_blocks: %v", err)
	}

	got1, err := s.Messages().GetByID(ctx, "msg_with_blocks")
	if err != nil {
		t.Fatalf("GetByID(msg_with_blocks): %v", err)
	}
	if got1.BlocksJSON != blocksPayload {
		t.Fatalf("got1.BlocksJSON = %q, want %q", got1.BlocksJSON, blocksPayload)
	}

	got2, err := s.Messages().GetByID(ctx, "msg_without_blocks")
	if err != nil {
		t.Fatalf("GetByID(msg_without_blocks): %v", err)
	}
	if got2.BlocksJSON != "" {
		t.Fatalf("got2.BlocksJSON = %q, want empty string", got2.BlocksJSON)
	}

	list, err := s.Messages().ListBySession(ctx, "sess_blocks")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListBySession() = %d, err=%v", len(list), err)
	}
	if list[0].BlocksJSON != blocksPayload || list[1].BlocksJSON != "" {
		t.Fatalf("unexpected ListBySession BlocksJSON: [0]=%q [1]=%q", list[0].BlocksJSON, list[1].BlocksJSON)
	}
}

func TestMigration003UpgradeAndConcurrentSessionUpdates(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v1-to-v3.db")

	// 1. Seed a genuine v1+v2 database (before 003_session_cache_affinity).
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("sql.Open legacy db: %v", err)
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

	nowMS := time.Now().UTC().UnixMilli()
	for _, m := range schemaMigrations[:2] {
		for i, stmt := range m.stmts {
			if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
				_ = rawDB.Close()
				t.Fatalf("exec v%d stmt %d: %v", m.version, i, err)
			}
		}
		if _, err := rawDB.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version, m.name, nowMS,
		); err != nil {
			_ = rawDB.Close()
			t.Fatalf("record v%d migration: %v", m.version, err)
		}
	}

	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO sessions (id, title, llm_provider_id, auto_mode_until, created_at, updated_at)
		VALUES ('sess_legacy_v2', 'Legacy v2 Session', NULL, NULL, ?, ?);
	`, nowMS, nowMS); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy v2 session: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw legacy db: %v", err)
	}

	// 2. Open with OpenSQLite, upgrading 001->002->003 transactionally.
	s, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrade to 003 failed: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	})

	// Re-running Migrate must be idempotent.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("idempotent Migrate() failed: %v", err)
	}

	var migCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version IN (1, 2, 3)`).Scan(&migCount); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if migCount != 3 {
		t.Fatalf("schema_migrations count = %d, want 3", migCount)
	}

	// 3. Verify legacy session has safe zero defaults.
	legacy, err := s.Sessions().GetByID(ctx, "sess_legacy_v2")
	if err != nil {
		t.Fatalf("GetByID(sess_legacy_v2): %v", err)
	}
	if legacy.SystemPromptSnapshot != "" ||
		legacy.PromptSnapshotMetaJSON != "{}" ||
		legacy.AffinityEpoch != 0 ||
		legacy.CacheStatsJSON != "{}" ||
		legacy.RollupAnchorMessageID != "" ||
		legacy.RollupSummaryText != "" {
		t.Fatalf("unexpected legacy v2 session defaults after 003 migration: %+v", legacy)
	}
	parsedZero := ParseSessionCacheStats(legacy.CacheStatsJSON)
	if parsedZero.Version != 1 || parsedZero.Requests != 0 || parsedZero.LastHitRate != 0 {
		t.Fatalf("unexpected ParseSessionCacheStats on empty JSON: %+v", parsedZero)
	}
	if parsedBad := ParseSessionCacheStats("not-json"); parsedBad.Version != 1 || parsedBad.Requests != 0 {
		t.Fatalf("unexpected ParseSessionCacheStats on malformed JSON: %+v", parsedBad)
	}

	// 4. Freeze snapshot, update meta, and verify foreground Update does NOT clobber cache/affinity/snapshot columns.
	if err := s.Sessions().FreezePromptSnapshot(ctx, legacy.ID, "FROZEN_SYS_PROMPT", `{"v":1,"global_hash":"abc"}`, time.Now().UTC()); err != nil {
		t.Fatalf("FreezePromptSnapshot: %v", err)
	}
	if err := s.Sessions().UpdatePromptSnapshotMeta(ctx, legacy.ID, `{"v":1,"global_hash":"def"}`, time.Now().UTC()); err != nil {
		t.Fatalf("UpdatePromptSnapshotMeta: %v", err)
	}

	stats := SessionCacheStats{
		Version:              1,
		Requests:             3,
		CacheHitRequests:     2,
		TotalInputTokens:     1200,
		TotalCacheReadTokens: 9000,
		LastContextTokens:    3400,
		LastHitRate:          0.88,
		AvgHitRate:           0.882,
	}
	if err := s.Sessions().UpdateCacheStats(ctx, legacy.ID, MarshalSessionCacheStats(stats), time.Now().UTC()); err != nil {
		t.Fatalf("UpdateCacheStats: %v", err)
	}

	// 5. Concurrent foreground Update (title/auto_mode_until) + background BumpAffinityEpoch & UpdateCacheStats.
	const bumpWorkers = 8
	const titleWorkers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, bumpWorkers+titleWorkers)

	for i := 0; i < bumpWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Sessions().BumpAffinityEpoch(ctx, legacy.ID, "", time.Now().UTC()); err != nil {
				errCh <- fmt.Errorf("BumpAffinityEpoch: %w", err)
			}
		}()
	}

	for i := 0; i < titleWorkers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			autoUntil := time.Now().UTC().Add(time.Duration(i+1) * time.Minute).Truncate(time.Millisecond)
			if err := s.Sessions().Update(ctx, &Session{
				ID:            legacy.ID,
				Title:         fmt.Sprintf("Title-%d", i),
				AutoModeUntil: &autoUntil,
				UpdatedAt:     time.Now().UTC(),
			}); err != nil {
				errCh <- fmt.Errorf("Update: %w", err)
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	after, err := s.Sessions().GetByID(ctx, legacy.ID)
	if err != nil {
		t.Fatalf("GetByID after concurrent updates: %v", err)
	}
	if after.AffinityEpoch != bumpWorkers {
		t.Fatalf("AffinityEpoch = %d, want %d (lost atomic increment under concurrent Update)", after.AffinityEpoch, bumpWorkers)
	}
	if after.SystemPromptSnapshot != "FROZEN_SYS_PROMPT" {
		t.Fatalf("SystemPromptSnapshot clobbered: got %q", after.SystemPromptSnapshot)
	}
	if after.PromptSnapshotMetaJSON != `{"v":1,"global_hash":"def"}` {
		t.Fatalf("PromptSnapshotMetaJSON clobbered: got %q", after.PromptSnapshotMetaJSON)
	}
	afterStats := ParseSessionCacheStats(after.CacheStatsJSON)
	if afterStats.TotalCacheReadTokens != 9000 || afterStats.Requests != 3 {
		t.Fatalf("CacheStatsJSON clobbered by Update: got %+v", afterStats)
	}

	// Verify BumpAffinityEpoch with explicit cacheStatsJSON updates both atomically.
	bumpedAt := time.Now().UTC().Truncate(time.Millisecond)
	afterStats.LastEpochBumpReason = "manual_rotate"
	afterStats.LastEpochBumpedAt = &bumpedAt
	newEpoch, err := s.Sessions().BumpAffinityEpoch(ctx, legacy.ID, MarshalSessionCacheStats(afterStats), bumpedAt)
	if err != nil {
		t.Fatalf("BumpAffinityEpoch with stats: %v", err)
	}
	if newEpoch != bumpWorkers+1 {
		t.Fatalf("newEpoch = %d, want %d", newEpoch, bumpWorkers+1)
	}
	finalSess, err := s.Sessions().GetByID(ctx, legacy.ID)
	if err != nil {
		t.Fatalf("GetByID final: %v", err)
	}
	finalStats := ParseSessionCacheStats(finalSess.CacheStatsJSON)
	if finalSess.AffinityEpoch != bumpWorkers+1 || finalStats.LastEpochBumpReason != "manual_rotate" {
		t.Fatalf("unexpected final session state: epoch=%d stats=%+v", finalSess.AffinityEpoch, finalStats)
	}

	// Verify CHECK (affinity_epoch >= 0) rejects negative inserts.
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET affinity_epoch = -1 WHERE id = ?`, legacy.ID); err == nil {
		t.Fatalf("expected CHECK constraint error for negative affinity_epoch")
	}
}

func TestUpdateRollupStateAtomicAndNonDestructive(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	sess := &Session{
		ID:    "sess_rollup_store",
		Title: "Rollup Store Test",
	}
	if err := s.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Seed historical messages that MUST remain untouched after UpdateRollupState.
	base := time.Now().UTC().Truncate(time.Millisecond)
	origMsgs := []*Message{
		{ID: "msg_r1", SessionID: sess.ID, Role: RoleUser, Content: "check disk", CreatedAt: base},
		{ID: "msg_r2", SessionID: sess.ID, Role: RoleAssistant, Content: "checking", CreatedAt: base.Add(time.Second)},
		{ID: "msg_r3", SessionID: sess.ID, Role: RoleUser, Content: "check mem", CreatedAt: base.Add(2 * time.Second)},
	}
	for _, m := range origMsgs {
		if err := s.Messages().Create(ctx, m); err != nil {
			t.Fatalf("seed message %s: %v", m.ID, err)
		}
	}

	// 1. Direct channel (BumpAffinityEpoch == false): updates anchor/summary/snapshot without bumping epoch.
	t1 := base.Add(10 * time.Second)
	stats1 := SessionCacheStats{
		Version:      1,
		Requests:     5,
		RollupCount:  1,
		LastRollupAt: &t1,
	}
	epoch1, err := s.Sessions().UpdateRollupState(ctx, RollupStateUpdate{
		SessionID:              sess.ID,
		RollupAnchorMessageID:  "msg_r3",
		RollupSummaryText:      "## 1. 排查目标\n磁盘排查",
		SystemPromptSnapshot:   "NEW_STATIC_SNAPSHOT_1",
		PromptSnapshotMetaJSON: `{"v":1,"global_context_hash":"h1","known_nodes":{}}`,
		CacheStatsJSON:         MarshalSessionCacheStats(stats1),
		BumpAffinityEpoch:      false,
		UpdatedAt:              t1,
	})
	if err != nil {
		t.Fatalf("UpdateRollupState (no bump): %v", err)
	}
	if epoch1 != 0 {
		t.Fatalf("expected affinity_epoch=0 for BumpAffinityEpoch=false, got %d", epoch1)
	}

	got1, err := s.Sessions().GetByID(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetByID after rollup 1: %v", err)
	}
	if got1.RollupAnchorMessageID != "msg_r3" || got1.RollupSummaryText != "## 1. 排查目标\n磁盘排查" {
		t.Fatalf("unexpected rollup columns: anchor=%q summary=%q", got1.RollupAnchorMessageID, got1.RollupSummaryText)
	}
	if got1.SystemPromptSnapshot != "NEW_STATIC_SNAPSHOT_1" || got1.AffinityEpoch != 0 {
		t.Fatalf("unexpected snapshot/epoch: snap=%q epoch=%d", got1.SystemPromptSnapshot, got1.AffinityEpoch)
	}
	parsed1 := ParseSessionCacheStats(got1.CacheStatsJSON)
	if parsed1.RollupCount != 1 || parsed1.LastEpochBumpReason != "" {
		t.Fatalf("unexpected cache stats after no-bump rollup: %+v", parsed1)
	}

	// 2. Affinity-capable channel (BumpAffinityEpoch == true): atomically increments affinity_epoch and records rollup_reset.
	t2 := base.Add(20 * time.Second)
	stats2 := parsed1
	stats2.RollupCount = 2
	stats2.LastRollupAt = &t2
	epoch2, err := s.Sessions().UpdateRollupState(ctx, RollupStateUpdate{
		SessionID:              sess.ID,
		RollupAnchorMessageID:  "msg_r3",
		RollupSummaryText:      "## 1. 排查目标\n磁盘+内存排查",
		SystemPromptSnapshot:   "NEW_STATIC_SNAPSHOT_2",
		PromptSnapshotMetaJSON: `{"v":1,"global_context_hash":"h2","known_nodes":{}}`,
		CacheStatsJSON:         MarshalSessionCacheStats(stats2),
		BumpAffinityEpoch:      true,
		UpdatedAt:              t2,
	})
	if err != nil {
		t.Fatalf("UpdateRollupState (with bump): %v", err)
	}
	if epoch2 != 1 {
		t.Fatalf("expected affinity_epoch=1 for BumpAffinityEpoch=true, got %d", epoch2)
	}

	got2, err := s.Sessions().GetByID(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetByID after rollup 2: %v", err)
	}
	if got2.AffinityEpoch != 1 || got2.SystemPromptSnapshot != "NEW_STATIC_SNAPSHOT_2" {
		t.Fatalf("unexpected post-bump state: epoch=%d snap=%q", got2.AffinityEpoch, got2.SystemPromptSnapshot)
	}
	parsed2 := ParseSessionCacheStats(got2.CacheStatsJSON)
	if parsed2.RollupCount != 2 || parsed2.LastEpochBumpReason != "rollup_reset" || parsed2.LastEpochBumpedAt == nil {
		t.Fatalf("expected rollup_reset metadata in cache_stats_json, got %+v", parsed2)
	}

	// 3. Concurrent readers + non-destructive verification of messages table.
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Sessions().GetByID(ctx, sess.ID); err != nil {
				errCh <- err
			}
		}()
	}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := s.Sessions().UpdateRollupState(ctx, RollupStateUpdate{
				SessionID:              sess.ID,
				RollupAnchorMessageID:  "msg_r3",
				RollupSummaryText:      fmt.Sprintf("summary-%d", idx),
				SystemPromptSnapshot:   "NEW_STATIC_SNAPSHOT_CONCURRENT",
				PromptSnapshotMetaJSON: `{"v":1}`,
				BumpAffinityEpoch:      true,
				UpdatedAt:              time.Now().UTC(),
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	afterConc, err := s.Sessions().GetByID(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetByID after concurrent rollup: %v", err)
	}
	if afterConc.AffinityEpoch != 1+6 {
		t.Fatalf("expected atomic affinity_epoch=%d, got %d", 7, afterConc.AffinityEpoch)
	}

	// Verify messages table is 100% untouched.
	msgsAfter, err := s.Messages().ListBySession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListBySession after rollup: %v", err)
	}
	if len(msgsAfter) != len(origMsgs) {
		t.Fatalf("messages count changed: got %d, want %d", len(msgsAfter), len(origMsgs))
	}
	for i := range origMsgs {
		if msgsAfter[i].ID != origMsgs[i].ID || msgsAfter[i].Content != origMsgs[i].Content {
			t.Fatalf("message[%d] modified: got %+v, want %+v", i, msgsAfter[i], origMsgs[i])
		}
	}
}

func TestSessionTitleSourceAndAtomicUpdateAutoTitle(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)

	// 1. Default placeholder title infers title_source = 'default'.
	sessDefault := &Session{
		ID:        "sess_title_default",
		Title:     DefaultSessionTitle,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.Sessions().Create(ctx, sessDefault); err != nil {
		t.Fatalf("create default session: %v", err)
	}
	if sessDefault.TitleSource != SessionTitleSourceDefault {
		t.Fatalf("inferred title_source = %q, want %q", sessDefault.TitleSource, SessionTitleSourceDefault)
	}

	// 2. Explicit custom title infers title_source = 'manual' and rejects auto-title overwrite.
	sessCustom := &Session{
		ID:        "sess_title_custom",
		Title:     "自定义数据库排障",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.Sessions().Create(ctx, sessCustom); err != nil {
		t.Fatalf("create custom session: %v", err)
	}
	if sessCustom.TitleSource != SessionTitleSourceManual {
		t.Fatalf("inferred custom title_source = %q, want %q", sessCustom.TitleSource, SessionTitleSourceManual)
	}
	updated, err := s.Sessions().UpdateAutoTitle(ctx, sessCustom.ID, "AI 不应覆盖", now.Add(time.Second))
	if err != nil {
		t.Fatalf("UpdateAutoTitle(custom): %v", err)
	}
	if updated {
		t.Fatalf("UpdateAutoTitle(custom) = true, want false")
	}

	// 3. Atomic CAS default -> auto succeeds once, second call is a no-op.
	updated, err = s.Sessions().UpdateAutoTitle(ctx, sessDefault.ID, "Nginx 502 网关排查", now.Add(2*time.Second))
	if err != nil || !updated {
		t.Fatalf("UpdateAutoTitle(default) = (%v, %v), want (true, nil)", updated, err)
	}
	updatedAgain, err := s.Sessions().UpdateAutoTitle(ctx, sessDefault.ID, "第二次自动命名", now.Add(3*time.Second))
	if err != nil || updatedAgain {
		t.Fatalf("second UpdateAutoTitle = (%v, %v), want (false, nil)", updatedAgain, err)
	}

	// 4. Stale non-manual Session.Update must NOT clobber auto title or overwrite auto_mode_until.
	autoUntil := now.Add(15 * time.Minute)
	stale := &Session{
		ID:            sessDefault.ID,
		Title:         DefaultSessionTitle,
		TitleSource:   SessionTitleSourceDefault,
		AutoModeUntil: &autoUntil,
		UpdatedAt:     now.Add(4 * time.Second),
	}
	if err := s.Sessions().Update(ctx, stale); err != nil {
		t.Fatalf("stale Update: %v", err)
	}
	got, err := s.Sessions().GetByID(ctx, sessDefault.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Title != "Nginx 502 网关排查" || got.TitleSource != SessionTitleSourceAuto || got.AutoModeUntil != nil {
		t.Fatalf("stale Update clobbered auto title or unexpectedly wrote auto_mode_until: %+v", got)
	}

	// 5. Explicit manual rename locks title_source = 'manual'.
	got.Title = "人工最终标题"
	got.TitleSource = SessionTitleSourceManual
	got.UpdatedAt = now.Add(5 * time.Second)
	if err := s.Sessions().Update(ctx, got); err != nil {
		t.Fatalf("manual rename Update: %v", err)
	}
	final, err := s.Sessions().GetByID(ctx, sessDefault.ID)
	if err != nil {
		t.Fatalf("GetByID final: %v", err)
	}
	if final.Title != "人工最终标题" || final.TitleSource != SessionTitleSourceManual {
		t.Fatalf("manual rename did not persist: %+v", final)
	}

	// 6. ForceUpdateAutoTitle optimistic lock on (title, title_source) tolerates updated_at changes
	//    but rejects stale title/source with ErrConflict and missing ID with ErrNotFound (F-02).
	if err := s.Sessions().TouchUpdatedAt(ctx, sessDefault.ID, now.Add(6*time.Second)); err != nil {
		t.Fatalf("TouchUpdatedAt: %v", err)
	}
	if err := s.Sessions().ForceUpdateAutoTitle(
		ctx,
		sessDefault.ID,
		"旧标题不匹配",
		SessionTitleSourceManual,
		"不应覆盖",
		now.Add(7*time.Second),
	); !errors.Is(err, ErrConflict) {
		t.Fatalf("ForceUpdateAutoTitle mismatched title err = %v, want ErrConflict", err)
	}
	if err := s.Sessions().ForceUpdateAutoTitle(
		ctx,
		sessDefault.ID,
		"人工最终标题",
		SessionTitleSourceAuto,
		"不应覆盖",
		now.Add(7*time.Second),
	); !errors.Is(err, ErrConflict) {
		t.Fatalf("ForceUpdateAutoTitle mismatched source err = %v, want ErrConflict", err)
	}
	if err := s.Sessions().ForceUpdateAutoTitle(
		ctx,
		sessDefault.ID,
		"人工最终标题",
		SessionTitleSourceManual,
		"显式 AI 重命名成功",
		now.Add(8*time.Second),
	); err != nil {
		t.Fatalf("ForceUpdateAutoTitle matching snapshot err = %v", err)
	}
	afterForce, err := s.Sessions().GetByID(ctx, sessDefault.ID)
	if err != nil {
		t.Fatalf("GetByID afterForce: %v", err)
	}
	if afterForce.Title != "显式 AI 重命名成功" || afterForce.TitleSource != SessionTitleSourceAuto {
		t.Fatalf("afterForce = (%q, %q), want (显式 AI 重命名成功, auto)", afterForce.Title, afterForce.TitleSource)
	}
	if err := s.Sessions().ForceUpdateAutoTitle(
		ctx,
		"sess_missing_id",
		"any",
		SessionTitleSourceDefault,
		"新标题",
		now.Add(9*time.Second),
	); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ForceUpdateAutoTitle missing session err = %v, want ErrNotFound", err)
	}
}

func TestMigration007_NodeVersionMetadataRoundtrip(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	// Confirm migrations 7 and 8 were recorded cleanly.
	var v7Name string
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 7`).Scan(&v7Name); err != nil {
		t.Fatalf("expected migration 7 in schema_migrations: %v", err)
	}
	if v7Name != "007_node_version_metadata" {
		t.Fatalf("migration 7 name = %q, want 007_node_version_metadata", v7Name)
	}
	var v8Name string
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 8`).Scan(&v8Name); err != nil {
		t.Fatalf("expected migration 8 in schema_migrations: %v", err)
	}
	if v8Name != "008_agent_upgrades" {
		t.Fatalf("migration 8 name = %q, want 008_agent_upgrades", v8Name)
	}

	// Idempotency re-run.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("re-run Migrate(): %v", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	node := &Node{
		ID:               "node_ver_01",
		Name:             "web-01",
		SecretHash:       HashNodeSecret("sec-ver-01"),
		Status:           NodeStatusOnline,
		ConnectMode:      protocol.ConnectModeDirect,
		OSInfo:           "Ubuntu 24.04 LTS",
		AgentVersion:     "1.2.0",
		AgentCommit:      "a1b2c3d",
		OSName:           "linux",
		Arch:             "amd64",
		CapabilitiesJSON: `["self_update_v1"]`,
		SelfUpdateJSON:   `{"supported":true,"runtime_mode":"systemd","verify_release_sig":"strict"}`,
		CreatedAt:        now,
	}
	if err := s.Nodes().Create(ctx, node); err != nil {
		t.Fatalf("Create node with version metadata: %v", err)
	}

	got, err := s.Nodes().GetByID(ctx, node.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.AgentVersion != "1.2.0" || got.AgentCommit != "a1b2c3d" || got.OSName != "linux" || got.Arch != "amd64" {
		t.Fatalf("unexpected version metadata after Create: %+v", got)
	}
	if got.CapabilitiesJSON != `["self_update_v1"]` || got.SelfUpdateJSON != `{"supported":true,"runtime_mode":"systemd","verify_release_sig":"strict"}` {
		t.Fatalf("unexpected capabilities/self_update JSON: caps=%s su=%s", got.CapabilitiesJSON, got.SelfUpdateJSON)
	}

	// Update metadata and verify persistence.
	got.AgentVersion = "1.3.0"
	got.AgentCommit = "deadbee"
	got.Arch = "arm64"
	got.CapabilitiesJSON = "[]"
	got.SelfUpdateJSON = "{}"
	if err := s.Nodes().Update(ctx, got); err != nil {
		t.Fatalf("Update node metadata: %v", err)
	}
	after, err := s.Nodes().GetByID(ctx, node.ID)
	if err != nil {
		t.Fatalf("GetByID after update: %v", err)
	}
	if after.AgentVersion != "1.3.0" || after.AgentCommit != "deadbee" || after.Arch != "arm64" || after.CapabilitiesJSON != "[]" || after.SelfUpdateJSON != "{}" {
		t.Fatalf("updated node metadata did not persist: %+v", after)
	}
}
