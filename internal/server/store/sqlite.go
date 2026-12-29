package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SQLiteStore implements Store backed by SQLite in WAL mode via modernc.org/sqlite.
type SQLiteStore struct {
	db                *sql.DB
	nodes             *sqliteNodeRepo
	sessions          *sqliteSessionRepo
	messages          *sqliteMessageRepo
	attachments       *sqliteAttachmentRepo
	commandExecutions *sqliteCommandExecutionRepo
	llmProviders      *sqliteLLMProviderRepo
	settings          *sqliteSettingRepo
	agentUpgrades      *sqliteAgentUpgradeRepo
	revokedTokens      *sqliteRevokedTokenRepo
	serviceTokens      *sqliteServiceTokenRepo
	externalExecutions *sqliteExternalExecutionRepo
	skills             *sqliteSkillRepo
	triage             *sqliteTriageRepo
	notifications      *sqliteNotificationRepo
	cronJobs           *sqliteCronJobRepo
	tokenUsage         *sqliteTokenUsageRepo

	toolUsageP95MaxEvents int64
	toolUsageP95Timeout   time.Duration
}

var _ Store = (*SQLiteStore)(nil)

// OpenSQLite opens (or creates) a SQLite database at path, enforces WAL mode,
// foreign keys, and busy_timeout, and applies all pending schema migrations.
func OpenSQLite(ctx context.Context, path string) (*SQLiteStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("open sqlite: empty path: %w", ErrInvalidInput)
	}

	dsn := buildSQLiteDSN(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}

	// SQLite allows one concurrent writer; keeping a single pooled connection
	// guarantees consistent PRAGMA state (and keeps :memory: DBs intact) without SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %q: %w", path, err)
	}

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA synchronous=NORMAL;",
	}
	for _, pragma := range pragmas {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply %q: %w", pragma, err)
		}
	}

	s := &SQLiteStore{db: db}
	s.nodes = &sqliteNodeRepo{store: s}
	s.sessions = &sqliteSessionRepo{store: s}
	s.messages = &sqliteMessageRepo{store: s}
	s.attachments = &sqliteAttachmentRepo{store: s}
	s.commandExecutions = &sqliteCommandExecutionRepo{store: s}
	s.llmProviders = &sqliteLLMProviderRepo{store: s}
	s.settings = &sqliteSettingRepo{store: s}
	s.agentUpgrades = &sqliteAgentUpgradeRepo{store: s}
	s.revokedTokens = &sqliteRevokedTokenRepo{store: s}
	s.serviceTokens = &sqliteServiceTokenRepo{store: s}
	s.externalExecutions = &sqliteExternalExecutionRepo{store: s}
	s.skills = &sqliteSkillRepo{store: s}
	s.triage = &sqliteTriageRepo{store: s}
	s.notifications = &sqliteNotificationRepo{store: s}
	s.cronJobs = &sqliteCronJobRepo{store: s}
	s.tokenUsage = &sqliteTokenUsageRepo{store: s}

	if err := s.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	return s, nil
}

func buildSQLiteDSN(path string) string {
	base := path
	if path == ":memory:" {
		base = "file::memory:"
	} else if !strings.HasPrefix(path, "file:") {
		base = filepath.ToSlash(path)
	}

	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
}

// Close closes the underlying SQLite database handle.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close sqlite: %w", err)
	}
	return nil
}

// Nodes returns the NodeRepository.
func (s *SQLiteStore) Nodes() NodeRepository { return s.nodes }

// Sessions returns the SessionRepository.
func (s *SQLiteStore) Sessions() SessionRepository { return s.sessions }

// Messages returns the MessageRepository.
func (s *SQLiteStore) Messages() MessageRepository { return s.messages }

// Attachments returns the AttachmentRepository.
func (s *SQLiteStore) Attachments() AttachmentRepository { return s.attachments }

// CommandExecutions returns the CommandExecutionRepository.
func (s *SQLiteStore) CommandExecutions() CommandExecutionRepository { return s.commandExecutions }

// LLMProviders returns the LLMProviderRepository.
func (s *SQLiteStore) LLMProviders() LLMProviderRepository { return s.llmProviders }

// Settings returns the SettingRepository.
func (s *SQLiteStore) Settings() SettingRepository { return s.settings }

// AgentUpgrades returns the AgentUpgradeRepository.
func (s *SQLiteStore) AgentUpgrades() AgentUpgradeRepository { return s.agentUpgrades }

// RevokedTokens returns the RevokedTokenRepository.
func (s *SQLiteStore) RevokedTokens() RevokedTokenRepository { return s.revokedTokens }

// ServiceTokens returns the ServiceTokenRepository.
func (s *SQLiteStore) ServiceTokens() ServiceTokenRepository { return s.serviceTokens }

// ExternalExecutions returns the ExternalExecutionRepository.
func (s *SQLiteStore) ExternalExecutions() ExternalExecutionRepository { return s.externalExecutions }

// Skills returns the SkillRepository.
func (s *SQLiteStore) Skills() SkillRepository { return s.skills }

// Triage returns the TriageRepository.
func (s *SQLiteStore) Triage() TriageRepository { return s.triage }

// Notifications returns the NotificationRepository.
func (s *SQLiteStore) Notifications() NotificationRepository { return s.notifications }

// CronJobs returns the CronJobRepository.
func (s *SQLiteStore) CronJobs() CronJobRepository { return s.cronJobs }

// TokenUsage returns the TokenUsageRepository.
func (s *SQLiteStore) TokenUsage() TokenUsageRepository { return s.tokenUsage }

// WithTx executes fn inside an explicit database transaction, rolling back on
// any error or panic before Commit succeeds.
func (s *SQLiteStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

type readTxCtxKey struct{}

type dbQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// WithReadTx executes fn inside a single read-only SQLite snapshot transaction
// so multi-table queries (e.g. unified 3-table audit merge) observe a consistent
// point-in-time view without cross-table duplicate or missing rows (L-03).
func (s *SQLiteStore) WithReadTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if fn == nil {
		return nil
	}
	// Re-enter cleanly if caller already holds a read snapshot on ctx.
	if _, ok := ctx.Value(readTxCtxKey{}).(*sql.Tx); ok {
		return fn(ctx)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin read tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()
	txCtx := context.WithValue(ctx, readTxCtxKey{}, tx)
	return fn(txCtx)
}

func (s *SQLiteStore) queryer(ctx context.Context) dbQueryer {
	if ctx != nil {
		if tx, ok := ctx.Value(readTxCtxKey{}).(*sql.Tx); ok && tx != nil {
			return tx
		}
	}
	return s.db
}

func mapSQLiteErr(action string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", action, ErrNotFound)
	}
	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed") {
		return fmt.Errorf("%s: %w (%v)", action, ErrAlreadyExists, err)
	}
	return fmt.Errorf("%s: %w", action, err)
}

func ensureRowsAffected(res sql.Result, action string) error {
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s rows affected: %w", action, err)
	}
	if affected == 0 {
		return fmt.Errorf("%s: %w", action, ErrNotFound)
	}
	return nil
}
