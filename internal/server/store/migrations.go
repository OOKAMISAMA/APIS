package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type migration struct {
	version int
	name    string
	stmts   []string
}

var schemaMigrations = []migration{
	{
		version: 1,
		name:    "001_init_schema",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS llm_providers (
				id                TEXT PRIMARY KEY,
				name              TEXT NOT NULL,
				base_url          TEXT NOT NULL,
				api_key_encrypted TEXT NOT NULL,
				model_id          TEXT NOT NULL,
				temperature       REAL NOT NULL DEFAULT 0.1,
				max_tool_steps    INTEGER NOT NULL DEFAULT 15,
				is_default        INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1))
			);`,
			`CREATE TABLE IF NOT EXISTS nodes (
				id                TEXT PRIMARY KEY,
				name              TEXT NOT NULL,
				secret_hash       TEXT NOT NULL,
				status            TEXT NOT NULL DEFAULT 'offline' CHECK (status IN ('online', 'offline', 'relay_lost')),
				connect_mode      TEXT NOT NULL DEFAULT 'direct' CHECK (connect_mode IN ('direct', 'proxy', 'relay')),
				via_relay_node_id TEXT REFERENCES nodes(id) ON DELETE SET NULL,
				relay_listen_addr TEXT NOT NULL DEFAULT '',
				internal_ip       TEXT NOT NULL DEFAULT '',
				public_ip         TEXT NOT NULL DEFAULT '',
				os_info           TEXT NOT NULL DEFAULT '',
				tags_json         TEXT NOT NULL DEFAULT '[]',
				node_context      TEXT NOT NULL DEFAULT '',
				metrics_json      TEXT NOT NULL DEFAULT '{}',
				last_heartbeat_at INTEGER,
				created_at        INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_nodes_status ON nodes(status);`,
			`CREATE INDEX IF NOT EXISTS idx_nodes_via_relay ON nodes(via_relay_node_id);`,
			`CREATE TABLE IF NOT EXISTS sessions (
				id              TEXT PRIMARY KEY,
				title           TEXT NOT NULL,
				llm_provider_id TEXT REFERENCES llm_providers(id) ON DELETE SET NULL,
				auto_mode_until INTEGER,
				created_at      INTEGER NOT NULL,
				updated_at      INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_updated_at ON sessions(updated_at DESC);`,
			`CREATE TABLE IF NOT EXISTS session_nodes (
				session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				node_id     TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
				color_token TEXT NOT NULL,
				added_at    INTEGER NOT NULL,
				PRIMARY KEY (session_id, node_id)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_session_nodes_node_id ON session_nodes(node_id);`,
			`CREATE TABLE IF NOT EXISTS messages (
				id              TEXT PRIMARY KEY,
				session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				role            TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'tool', 'system')),
				content         TEXT NOT NULL DEFAULT '',
				tool_calls_json TEXT NOT NULL DEFAULT '[]',
				created_at      INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_messages_session_created ON messages(session_id, created_at ASC);`,
			`CREATE TABLE IF NOT EXISTS command_executions (
				id               TEXT PRIMARY KEY,
				session_id       TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				message_id       TEXT REFERENCES messages(id) ON DELETE SET NULL,
				node_id          TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
				original_command TEXT NOT NULL,
				final_command    TEXT NOT NULL,
				risk_level       TEXT NOT NULL CHECK (risk_level IN ('L1', 'L2', 'L3')),
				trigger_type     TEXT NOT NULL CHECK (trigger_type IN ('l1_auto', 'approved', 'modified', 'auto_mode', 'rejected')),
				reject_reason    TEXT NOT NULL DEFAULT '',
				status           TEXT NOT NULL,
				exit_code        INTEGER,
				output_text      TEXT NOT NULL DEFAULT '',
				truncated        INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
				duration_ms      INTEGER NOT NULL DEFAULT 0,
				created_at       INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_session_created ON command_executions(session_id, created_at ASC);`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_node_created ON command_executions(node_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_created_at ON command_executions(created_at DESC);`,
			`CREATE TABLE IF NOT EXISTS settings (
				key        TEXT PRIMARY KEY,
				value_json TEXT NOT NULL,
				updated_at INTEGER NOT NULL
			);`,
		},
	},
	{
		version: 2,
		name:    "002_llm_providers_multi_protocol",
		stmts: []string{
			`ALTER TABLE llm_providers ADD COLUMN provider_type TEXT NOT NULL DEFAULT 'openai' CHECK (length(trim(provider_type)) > 0);`,
			`ALTER TABLE llm_providers ADD COLUMN wire_api TEXT NOT NULL DEFAULT 'openai_chat' CHECK (length(trim(wire_api)) > 0);`,
			`ALTER TABLE llm_providers ADD COLUMN auth_type TEXT NOT NULL DEFAULT 'api_key' CHECK (length(trim(auth_type)) > 0);`,
			`ALTER TABLE llm_providers ADD COLUMN oauth_tokens_encrypted TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE llm_providers ADD COLUMN oauth_account_id TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE llm_providers ADD COLUMN oauth_expires_at INTEGER;`,
			`ALTER TABLE llm_providers ADD COLUMN extra_config_json TEXT NOT NULL DEFAULT '{}';`,
			`UPDATE llm_providers SET auth_type = 'none' WHERE TRIM(api_key_encrypted) = '' AND auth_type = 'api_key';`,
			`ALTER TABLE messages ADD COLUMN blocks_json TEXT NOT NULL DEFAULT '';`,
		},
	},
	{
		version: 3,
		name:    "003_session_cache_affinity",
		stmts: []string{
			`ALTER TABLE sessions ADD COLUMN system_prompt_snapshot TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE sessions ADD COLUMN prompt_snapshot_meta_json TEXT NOT NULL DEFAULT '{}';`,
			`ALTER TABLE sessions ADD COLUMN affinity_epoch INTEGER NOT NULL DEFAULT 0 CHECK (affinity_epoch >= 0);`,
			`ALTER TABLE sessions ADD COLUMN cache_stats_json TEXT NOT NULL DEFAULT '{}';`,
			`ALTER TABLE sessions ADD COLUMN rollup_anchor_message_id TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE sessions ADD COLUMN rollup_summary_text TEXT NOT NULL DEFAULT '';`,
		},
	},
	{
		version: 4,
		name:    "004_command_execution_started_at",
		stmts: []string{
			`ALTER TABLE command_executions ADD COLUMN started_at INTEGER;`,
		},
	},
	{
		version: 5,
		name:    "005_session_title_source",
		stmts: []string{
			`ALTER TABLE sessions ADD COLUMN title_source TEXT NOT NULL DEFAULT 'default' CHECK (title_source IN ('default', 'auto', 'manual'));`,
			`UPDATE sessions SET title_source = 'manual' WHERE TRIM(title) != '' AND title != '新排障会话';`,
		},
	},
	{
		version: 6,
		name:    "006_session_attachments",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS session_attachments (
				id                TEXT PRIMARY KEY,
				session_id        TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				message_id        TEXT REFERENCES messages(id) ON DELETE CASCADE,
				kind              TEXT NOT NULL DEFAULT 'image',
				mime_type         TEXT NOT NULL,
				original_filename TEXT NOT NULL DEFAULT '',
				storage_key       TEXT NOT NULL UNIQUE,
				size_bytes        INTEGER NOT NULL CHECK (size_bytes >= 0),
				width             INTEGER NOT NULL CHECK (width > 0),
				height            INTEGER NOT NULL CHECK (height > 0),
				sha256            TEXT NOT NULL,
				created_at        INTEGER NOT NULL,
				bound_at          INTEGER
			);`,
			`CREATE INDEX IF NOT EXISTS idx_session_attachments_session ON session_attachments(session_id, created_at);`,
			`CREATE INDEX IF NOT EXISTS idx_session_attachments_message ON session_attachments(message_id) WHERE message_id IS NOT NULL;`,
			`CREATE INDEX IF NOT EXISTS idx_session_attachments_orphans ON session_attachments(created_at) WHERE message_id IS NULL;`,
		},
	},
}

// Migrate applies all pending schema migrations in version order inside explicit transactions.
func (s *SQLiteStore) Migrate(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("migrate: %w", ErrInvalidInput)
	}

	const createMigrationsTable = `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		);`
	if _, err := s.db.ExecContext(ctx, createMigrationsTable); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}

	for _, m := range schemaMigrations {
		var exists int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, m.version).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check migration %d (%s): %w", m.version, m.name, err)
		}
		if exists > 0 {
			continue
		}

		err = s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			for i, stmt := range m.stmts {
				if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
					return fmt.Errorf("execute statement %d: %w", i, execErr)
				}
			}
			_, insertErr := tx.ExecContext(
				ctx,
				`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
				m.version,
				m.name,
				time.Now().UTC().UnixMilli(),
			)
			if insertErr != nil {
				return fmt.Errorf("record migration %d: %w", m.version, insertErr)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
		}
	}

	return nil
}
