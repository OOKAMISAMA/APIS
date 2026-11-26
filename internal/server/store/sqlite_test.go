package store

import (
	"bytes"
	"context"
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

	// Update session clearing AutoModeUntil.
	sess.Title = "Updated Title"
	sess.AutoModeUntil = nil
	sess.UpdatedAt = base.Add(time.Minute)
	if err := s.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("Update session: %v", err)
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
