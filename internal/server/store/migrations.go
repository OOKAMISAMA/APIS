package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/skills"
)

type migration struct {
	version            int
	name               string
	disableForeignKeys bool
	stmts              []string
	afterFn            func(ctx context.Context, tx *sql.Tx) error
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
	{
		version: 7,
		name:    "007_node_version_metadata",
		stmts: []string{
			`ALTER TABLE nodes ADD COLUMN agent_version TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE nodes ADD COLUMN agent_commit TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE nodes ADD COLUMN os_name TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE nodes ADD COLUMN arch TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE nodes ADD COLUMN capabilities_json TEXT NOT NULL DEFAULT '[]';`,
			`ALTER TABLE nodes ADD COLUMN self_update_json TEXT NOT NULL DEFAULT '{}';`,
		},
	},
	{
		version: 8,
		name:    "008_agent_upgrades",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS agent_upgrade_batches (
				id              TEXT PRIMARY KEY,
				target_version  TEXT NOT NULL,
				max_concurrency INTEGER NOT NULL DEFAULT 3 CHECK (max_concurrency >= 1 AND max_concurrency <= 10),
				failure_policy  TEXT NOT NULL DEFAULT 'continue' CHECK (failure_policy IN ('continue', 'pause_on_error')),
				busy_policy     TEXT NOT NULL DEFAULT 'reject' CHECK (busy_policy IN ('reject', 'drain')),
				allow_downgrade INTEGER NOT NULL DEFAULT 0 CHECK (allow_downgrade IN (0, 1)),
				status          TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'completed', 'partial_failed', 'paused', 'canceled')),
				total_count     INTEGER NOT NULL DEFAULT 0,
				succeeded_count INTEGER NOT NULL DEFAULT 0,
				failed_count    INTEGER NOT NULL DEFAULT 0,
				canceled_count  INTEGER NOT NULL DEFAULT 0,
				initiated_by    TEXT NOT NULL DEFAULT 'admin',
				client_ip       TEXT NOT NULL DEFAULT '',
				created_at      INTEGER NOT NULL,
				finished_at     INTEGER
			);`,
			`CREATE INDEX IF NOT EXISTS idx_upgrade_batches_created ON agent_upgrade_batches(created_at DESC);`,
			`CREATE TABLE IF NOT EXISTS agent_upgrades (
				id                  TEXT PRIMARY KEY,
				batch_id            TEXT REFERENCES agent_upgrade_batches(id) ON DELETE SET NULL,
				node_id             TEXT REFERENCES nodes(id) ON DELETE SET NULL,
				node_name_snapshot  TEXT NOT NULL DEFAULT '',
				is_relay            INTEGER NOT NULL DEFAULT 0 CHECK (is_relay IN (0, 1)),
				wave                INTEGER NOT NULL DEFAULT 1 CHECK (wave IN (1, 2)),
				from_version        TEXT NOT NULL DEFAULT '',
				target_version      TEXT NOT NULL,
				target_os           TEXT NOT NULL,
				target_arch         TEXT NOT NULL,
				target_sha256       TEXT NOT NULL,
				file_size           INTEGER NOT NULL CHECK (file_size > 0),
				busy_policy         TEXT NOT NULL DEFAULT 'reject' CHECK (busy_policy IN ('reject', 'drain')),
				allow_downgrade     INTEGER NOT NULL DEFAULT 0 CHECK (allow_downgrade IN (0, 1)),
				status              TEXT NOT NULL CHECK (status IN (
					'pending', 'dispatched', 'downloading', 'verifying',
					'applying', 'restarting', 'canceling',
					'succeeded', 'failed', 'rolled_back', 'timeout', 'canceled'
				)),
				progress_pct        INTEGER NOT NULL DEFAULT 0 CHECK (progress_pct >= 0 AND progress_pct <= 100),
				error_code          TEXT NOT NULL DEFAULT '',
				error_message       TEXT NOT NULL DEFAULT '',
				stage_history_json  TEXT NOT NULL DEFAULT '[]',
				initiated_by        TEXT NOT NULL DEFAULT 'admin',
				client_ip           TEXT NOT NULL DEFAULT '',
				expires_at          INTEGER NOT NULL,
				created_at          INTEGER NOT NULL,
				started_at          INTEGER,
				finished_at         INTEGER
			);`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_upgrades_active_node
				ON agent_upgrades(node_id)
				WHERE node_id IS NOT NULL AND status IN (
					'pending', 'dispatched', 'downloading', 'verifying',
					'applying', 'restarting', 'canceling'
				);`,
			`CREATE INDEX IF NOT EXISTS idx_agent_upgrades_node_created ON agent_upgrades(node_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_agent_upgrades_batch ON agent_upgrades(batch_id, wave ASC, created_at ASC) WHERE batch_id IS NOT NULL;`,
			`CREATE INDEX IF NOT EXISTS idx_agent_upgrades_status ON agent_upgrades(status, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_agent_upgrades_created ON agent_upgrades(created_at DESC);`,
		},
	},
	{
		version: 9,
		name:    "009_session_search_index",
		stmts: []string{
			`CREATE INDEX IF NOT EXISTS idx_session_nodes_node_session ON session_nodes(node_id, session_id);`,
			`CREATE INDEX IF NOT EXISTS idx_messages_role_created ON messages(role, created_at DESC, id DESC) WHERE role IN ('user', 'assistant');`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_created_id ON command_executions(created_at DESC, id DESC);`,
			`CREATE TABLE IF NOT EXISTS search_documents (
				doc_id      INTEGER PRIMARY KEY AUTOINCREMENT,
				entity_type TEXT NOT NULL CHECK (entity_type IN ('title', 'user', 'assistant', 'command')),
				entity_id   TEXT NOT NULL,
				session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				node_id     TEXT NOT NULL DEFAULT '',
				created_at  INTEGER NOT NULL,
				UNIQUE(entity_type, entity_id)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_search_documents_session ON search_documents(session_id);`,
			`CREATE INDEX IF NOT EXISTS idx_search_documents_type_created ON search_documents(entity_type, created_at DESC);`,
			`CREATE VIRTUAL TABLE IF NOT EXISTS search_documents_fts USING fts5(
				body,
				tokenize='trigram case_sensitive 0'
			);`,
			`CREATE TRIGGER IF NOT EXISTS trg_search_documents_ad
			AFTER DELETE ON search_documents BEGIN
				DELETE FROM search_documents_fts WHERE rowid = old.doc_id;
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_sessions_search_ai
			AFTER INSERT ON sessions BEGIN
				INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
				VALUES ('title', new.id, new.id, '', new.updated_at);
				INSERT INTO search_documents_fts(rowid, body)
				VALUES (last_insert_rowid(), new.title);
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_sessions_search_au
			AFTER UPDATE OF title ON sessions
			WHEN old.title IS NOT new.title BEGIN
				UPDATE search_documents
					SET created_at = new.updated_at
					WHERE entity_type = 'title' AND entity_id = new.id;
				DELETE FROM search_documents_fts
					WHERE rowid = (
						SELECT doc_id FROM search_documents
						WHERE entity_type = 'title' AND entity_id = new.id
					);
				INSERT INTO search_documents_fts(rowid, body)
					SELECT doc_id, new.title
					FROM search_documents
					WHERE entity_type = 'title' AND entity_id = new.id;
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_messages_search_ai
			AFTER INSERT ON messages
			WHEN new.role IN ('user', 'assistant') AND TRIM(new.content) != '' BEGIN
				INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
				VALUES (new.role, new.id, new.session_id, '', new.created_at);
				INSERT INTO search_documents_fts(rowid, body)
				VALUES (last_insert_rowid(), new.content);
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_messages_search_au
			AFTER UPDATE OF content, role ON messages
			WHEN old.content IS NOT new.content OR old.role IS NOT new.role BEGIN
				DELETE FROM search_documents
					WHERE entity_type IN ('user', 'assistant') AND entity_id = old.id;
				INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
					SELECT new.role, new.id, new.session_id, '', new.created_at
					WHERE new.role IN ('user', 'assistant') AND TRIM(new.content) != '';
				INSERT INTO search_documents_fts(rowid, body)
					SELECT doc_id, new.content
					FROM search_documents
					WHERE entity_type = new.role AND entity_id = new.id
					  AND new.role IN ('user', 'assistant') AND TRIM(new.content) != '';
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_messages_search_ad
			AFTER DELETE ON messages BEGIN
				DELETE FROM search_documents
					WHERE entity_type IN ('user', 'assistant') AND entity_id = old.id;
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_ai
			AFTER INSERT ON command_executions BEGIN
				INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
				VALUES ('command', new.id, new.session_id, new.node_id, new.created_at);
				INSERT INTO search_documents_fts(rowid, body)
				VALUES (
					last_insert_rowid(),
					CASE
						WHEN new.final_command != '' AND new.final_command != new.original_command
						THEN new.original_command || char(10) || new.final_command
						ELSE COALESCE(NULLIF(new.final_command, ''), new.original_command)
					END
				);
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_au
			AFTER UPDATE OF original_command, final_command ON command_executions
			WHEN old.original_command IS NOT new.original_command
			  OR old.final_command IS NOT new.final_command BEGIN
				DELETE FROM search_documents_fts
					WHERE rowid = (
						SELECT doc_id FROM search_documents
						WHERE entity_type = 'command' AND entity_id = new.id
					);
				INSERT INTO search_documents_fts(rowid, body)
					SELECT doc_id,
						CASE
							WHEN new.final_command != '' AND new.final_command != new.original_command
							THEN new.original_command || char(10) || new.final_command
							ELSE COALESCE(NULLIF(new.final_command, ''), new.original_command)
						END
					FROM search_documents
					WHERE entity_type = 'command' AND entity_id = new.id;
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_ad
			AFTER DELETE ON command_executions BEGIN
				DELETE FROM search_documents
					WHERE entity_type = 'command' AND entity_id = old.id;
			END;`,
			`INSERT OR IGNORE INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
				SELECT 'title', id, id, '', updated_at FROM sessions;`,
			`INSERT OR IGNORE INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
				SELECT role, id, session_id, '', created_at
				FROM messages
				WHERE role IN ('user', 'assistant') AND TRIM(content) != '';`,
			`INSERT OR IGNORE INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
				SELECT 'command', id, session_id, node_id, created_at FROM command_executions;`,
			`INSERT INTO search_documents_fts(rowid, body)
				SELECT d.doc_id, s.title
				FROM search_documents d
				JOIN sessions s ON d.entity_type = 'title' AND d.entity_id = s.id
				WHERE NOT EXISTS (SELECT 1 FROM search_documents_fts f WHERE f.rowid = d.doc_id);`,
			`INSERT INTO search_documents_fts(rowid, body)
				SELECT d.doc_id, m.content
				FROM search_documents d
				JOIN messages m ON d.entity_type IN ('user', 'assistant') AND d.entity_id = m.id
				WHERE NOT EXISTS (SELECT 1 FROM search_documents_fts f WHERE f.rowid = d.doc_id);`,
			`INSERT INTO search_documents_fts(rowid, body)
				SELECT d.doc_id,
					CASE
						WHEN c.final_command != '' AND c.final_command != c.original_command
						THEN c.original_command || char(10) || c.final_command
						ELSE COALESCE(NULLIF(c.final_command, ''), c.original_command)
					END
				FROM search_documents d
				JOIN command_executions c ON d.entity_type = 'command' AND d.entity_id = c.id
				WHERE NOT EXISTS (SELECT 1 FROM search_documents_fts f WHERE f.rowid = d.doc_id);`,
		},
	},
	{
		version: 10,
		name:    "010_batch2_consistency",
		stmts: []string{
			`ALTER TABLE llm_providers ADD COLUMN oauth_version INTEGER NOT NULL DEFAULT 0 CHECK (oauth_version >= 0);`,
			`ALTER TABLE sessions ADD COLUMN scope_generation INTEGER NOT NULL DEFAULT 0 CHECK (scope_generation >= 0);`,
			`ALTER TABLE messages ADD COLUMN seq INTEGER NOT NULL DEFAULT 0;`,
			`UPDATE messages
				SET seq = (
					SELECT rn FROM (
						SELECT rowid AS rid, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY created_at ASC, rowid ASC) AS rn
						FROM messages
					) ordered
					WHERE ordered.rid = messages.rowid
				);`,
			`CREATE INDEX IF NOT EXISTS idx_messages_session_created_seq ON messages(session_id, created_at ASC, seq ASC);`,
		},
	},
	{
		version: 11,
		name:    "011_revoked_jtis",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS revoked_jtis (
				jti        TEXT PRIMARY KEY,
				expires_at INTEGER NOT NULL,
				revoked_at INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_revoked_jtis_expires_at ON revoked_jtis(expires_at);`,
		},
	},
	{
		version: 12,
		name:    "012_api_key_bound_origin",
		stmts: []string{
			`ALTER TABLE llm_providers ADD COLUMN api_key_bound_origin TEXT;`,
		},
		afterFn: func(ctx context.Context, tx *sql.Tx) error {
			rows, err := tx.QueryContext(
				ctx,
				`SELECT id, base_url FROM llm_providers
				 WHERE TRIM(api_key_encrypted) != ''
				   AND (api_key_bound_origin IS NULL OR TRIM(api_key_bound_origin) = '')`,
			)
			if err != nil {
				return fmt.Errorf("select legacy api key providers for bound_origin backfill: %w", err)
			}
			type rowData struct {
				id      string
				baseURL string
			}
			var pending []rowData
			for rows.Next() {
				var r rowData
				if scanErr := rows.Scan(&r.id, &r.baseURL); scanErr != nil {
					_ = rows.Close()
					return fmt.Errorf("scan legacy provider for bound_origin backfill: %w", scanErr)
				}
				pending = append(pending, r)
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate legacy providers for bound_origin backfill: %w", rowsErr)
			}
			_ = rows.Close()

			for _, r := range pending {
				origin := NormalizeBaseURLOrigin(strings.TrimSpace(r.baseURL))
				if origin == "" {
					continue
				}
				if _, execErr := tx.ExecContext(
					ctx,
					`UPDATE llm_providers SET api_key_bound_origin = ? WHERE id = ?`,
					origin,
					r.id,
				); execErr != nil {
					return fmt.Errorf("backfill api_key_bound_origin for provider %q: %w", r.id, execErr)
				}
			}
			return nil
		},
	},
	{
		version: 13,
		name:    "013_service_tokens_and_external_executions",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS service_tokens (
				id                 TEXT PRIMARY KEY,
				name               TEXT NOT NULL,
				actor_label        TEXT NOT NULL,
				token_hash         TEXT NOT NULL UNIQUE,
				token_prefix       TEXT NOT NULL,
				node_scope_json    TEXT NOT NULL,
				max_risk_level     TEXT NOT NULL CHECK (max_risk_level IN ('L1', 'L2')),
				l2_approval_policy TEXT NOT NULL DEFAULT 'apis_oob'
				                   CHECK (l2_approval_policy IN ('apis_oob', 'client_delegated')),
				capabilities_json  TEXT NOT NULL,
				allowed_cidrs      TEXT NOT NULL DEFAULT '',
				expires_at         INTEGER NOT NULL,
				revoked_at         INTEGER,
				last_used_at       INTEGER,
				last_used_ip       TEXT NOT NULL DEFAULT '',
				created_by         TEXT NOT NULL,
				created_at         INTEGER NOT NULL,
				CHECK (max_risk_level = 'L2' OR l2_approval_policy = 'apis_oob')
			);`,
			`CREATE INDEX IF NOT EXISTS idx_service_tokens_expires ON service_tokens(expires_at);`,
			`CREATE INDEX IF NOT EXISTS idx_service_tokens_revoked ON service_tokens(revoked_at);`,
			`CREATE TABLE IF NOT EXISTS external_executions (
				id                  TEXT PRIMARY KEY,
				origin_kind         TEXT NOT NULL CHECK (origin_kind IN ('external_mcp', 'external_rest')),
				service_token_id    TEXT NOT NULL REFERENCES service_tokens(id),
				actor_label         TEXT NOT NULL,
				tool_name           TEXT NOT NULL CHECK (tool_name IN ('apis_exec_readonly', 'apis_exec_mutate', 'rest')),
				idempotency_key     TEXT NOT NULL DEFAULT '',
				node_id             TEXT NOT NULL,
				command             TEXT NOT NULL,
				command_sha256      TEXT NOT NULL,
				reason              TEXT NOT NULL DEFAULT '',
				risk_level          TEXT NOT NULL CHECK (risk_level IN ('L1', 'L2', 'L3')),
				guard_rule          TEXT NOT NULL DEFAULT '',
				guard_reason        TEXT NOT NULL DEFAULT '',
				approval_mode       TEXT NOT NULL CHECK (approval_mode IN ('none_l1', 'apis_oob', 'client_delegated', 'blocked')),
				status              TEXT NOT NULL CHECK (status IN (
				                        'blocked', 'pending_approval', 'running',
				                        'completed', 'failed', 'rejected', 'expired', 'canceled'
				                    )),
				approval_expires_at INTEGER,
				approved_by         TEXT NOT NULL DEFAULT '',
				approved_at         INTEGER,
				reject_reason       TEXT NOT NULL DEFAULT '',
				exit_code           INTEGER,
				output_text         TEXT NOT NULL DEFAULT '',
				output_truncated    INTEGER NOT NULL DEFAULT 0 CHECK (output_truncated IN (0, 1)),
				duration_ms         INTEGER NOT NULL DEFAULT 0,
				started_at          INTEGER,
				finished_at         INTEGER,
				created_at          INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_ext_exec_status_expires
				ON external_executions(status, approval_expires_at);`,
			`CREATE INDEX IF NOT EXISTS idx_ext_exec_token_created
				ON external_executions(service_token_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_ext_exec_node_created
				ON external_executions(node_id, created_at DESC);`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_ext_exec_idempotency
				ON external_executions(service_token_id, idempotency_key)
				WHERE idempotency_key != '';`,
		},
	},
	{
		version: 14,
		name:    "014_session_node_history",
		stmts: []string{
			`ALTER TABLE sessions ADD COLUMN node_history_complete INTEGER NOT NULL DEFAULT 1 CHECK (node_history_complete IN (0, 1));`,
			`UPDATE sessions SET node_history_complete = 0;`,
			`CREATE TABLE IF NOT EXISTS session_node_history (
				session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				node_id        TEXT NOT NULL,
				first_bound_at INTEGER NOT NULL,
				PRIMARY KEY (session_id, node_id)
			);`,
			`CREATE TRIGGER IF NOT EXISTS trg_session_nodes_history_ai
			AFTER INSERT ON session_nodes BEGIN
				INSERT OR IGNORE INTO session_node_history(session_id, node_id, first_bound_at)
				VALUES (new.session_id, new.node_id, new.added_at);
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_history_ai
			AFTER INSERT ON command_executions
			WHEN new.node_id != '' BEGIN
				INSERT OR IGNORE INTO session_node_history(session_id, node_id, first_bound_at)
				VALUES (new.session_id, new.node_id, new.created_at);
			END;`,
			`INSERT OR IGNORE INTO session_node_history(session_id, node_id, first_bound_at)
				SELECT session_id, node_id, added_at FROM session_nodes
				WHERE node_id != '';`,
			`INSERT OR IGNORE INTO session_node_history(session_id, node_id, first_bound_at)
				SELECT session_id, node_id, MIN(created_at) FROM command_executions
				WHERE node_id != ''
				GROUP BY session_id, node_id;`,
		},
	},
	{
		version: 15,
		name:    "015_ops_skills",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS ops_skills (
				id             TEXT PRIMARY KEY,
				slug           TEXT NOT NULL UNIQUE,
				name           TEXT NOT NULL,
				description    TEXT NOT NULL,
				tags_json      TEXT NOT NULL DEFAULT '[]',
				body_markdown  TEXT NOT NULL,
				source         TEXT NOT NULL CHECK (source IN ('builtin', 'custom', 'imported')),
				enabled        INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
				content_sha256 TEXT NOT NULL,
				created_at     INTEGER NOT NULL,
				updated_at     INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_ops_skills_enabled_slug ON ops_skills(enabled, slug);`,
		},
		afterFn: seedBuiltinSkillsTx,
	},
	{
		version: 16,
		name:    "016_triage_runs_and_executions",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS triage_runs (
				id                     TEXT PRIMARY KEY,
				origin_kind            TEXT NOT NULL CHECK (origin_kind IN (
				                           'web_subagent', 'external_mcp_triage', 'external_rest_triage'
				                       )),
				parent_session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
				parent_tool_call_id    TEXT NOT NULL DEFAULT '',
				service_token_id       TEXT REFERENCES service_tokens(id),
				actor_label            TEXT NOT NULL DEFAULT '',
				idempotency_key        TEXT NOT NULL DEFAULT '',
				node_ids_json          TEXT NOT NULL,
				skill_slugs_json       TEXT NOT NULL DEFAULT '[]',
				objective              TEXT NOT NULL,
				status                 TEXT NOT NULL CHECK (status IN (
				                           'running', 'completed', 'partial', 'failed', 'canceled'
				                       )),
				steps_used             INTEGER NOT NULL DEFAULT 0,
				max_steps              INTEGER NOT NULL,
				provider_id            TEXT NOT NULL DEFAULT '',
				model_id               TEXT NOT NULL DEFAULT '',
				prompt_tokens          INTEGER NOT NULL DEFAULT 0,
				completion_tokens      INTEGER NOT NULL DEFAULT 0,
				cached_tokens          INTEGER NOT NULL DEFAULT 0,
				summary_markdown       TEXT NOT NULL DEFAULT '',
				suggested_actions_json TEXT NOT NULL DEFAULT '[]',
				error_message          TEXT NOT NULL DEFAULT '',
				handoff_session_id     TEXT NOT NULL DEFAULT '',
				duration_ms            INTEGER NOT NULL DEFAULT 0,
				started_at             INTEGER NOT NULL,
				finished_at            INTEGER,
				created_at             INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_runs_status_created
				ON triage_runs(status, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_runs_session_created
				ON triage_runs(parent_session_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_runs_token_created
				ON triage_runs(service_token_id, created_at DESC);`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_triage_runs_idempotency
				ON triage_runs(service_token_id, idempotency_key)
				WHERE service_token_id IS NOT NULL AND idempotency_key != '';`,
			`CREATE TABLE IF NOT EXISTS triage_executions (
				id               TEXT PRIMARY KEY,
				triage_run_id    TEXT NOT NULL REFERENCES triage_runs(id) ON DELETE CASCADE,
				step_index       INTEGER NOT NULL,
				node_id          TEXT NOT NULL,
				command          TEXT NOT NULL,
				command_sha256   TEXT NOT NULL,
				risk_level       TEXT NOT NULL CHECK (risk_level IN ('L1', 'L2', 'L3')),
				guard_rule       TEXT NOT NULL DEFAULT '',
				guard_reason     TEXT NOT NULL DEFAULT '',
				status           TEXT NOT NULL CHECK (status IN (
				                     'blocked', 'running', 'completed', 'failed', 'canceled'
				                 )),
				exit_code        INTEGER,
				output_text      TEXT NOT NULL DEFAULT '',
				output_truncated INTEGER NOT NULL DEFAULT 0 CHECK (output_truncated IN (0, 1)),
				duration_ms      INTEGER NOT NULL DEFAULT 0,
				started_at       INTEGER,
				finished_at      INTEGER,
				created_at       INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_exec_run_step
				ON triage_executions(triage_run_id, step_index ASC, created_at ASC);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_exec_node_created
				ON triage_executions(node_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_exec_created
				ON triage_executions(created_at DESC);`,
		},
	},
	{
		version:            17,
		name:               "017_notifications_and_cron_triage",
		disableForeignKeys: true,
		stmts: []string{
			`CREATE TABLE triage_runs_new (
				id                     TEXT PRIMARY KEY,
				origin_kind            TEXT NOT NULL CHECK (origin_kind IN (
				                           'web_subagent', 'external_mcp_triage', 'external_rest_triage', 'cron_triage'
				                       )),
				parent_session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
				parent_tool_call_id    TEXT NOT NULL DEFAULT '',
				service_token_id       TEXT REFERENCES service_tokens(id),
				actor_label            TEXT NOT NULL DEFAULT '',
				idempotency_key        TEXT NOT NULL DEFAULT '',
				cron_job_id            TEXT NOT NULL DEFAULT '',
				severity               TEXT NOT NULL DEFAULT '' CHECK (severity IN ('', 'healthy', 'warning', 'critical')),
				node_ids_json          TEXT NOT NULL,
				skill_slugs_json       TEXT NOT NULL DEFAULT '[]',
				objective              TEXT NOT NULL,
				status                 TEXT NOT NULL CHECK (status IN (
				                           'running', 'completed', 'partial', 'failed', 'canceled'
				                       )),
				steps_used             INTEGER NOT NULL DEFAULT 0,
				max_steps              INTEGER NOT NULL,
				provider_id            TEXT NOT NULL DEFAULT '',
				model_id               TEXT NOT NULL DEFAULT '',
				prompt_tokens          INTEGER NOT NULL DEFAULT 0,
				completion_tokens      INTEGER NOT NULL DEFAULT 0,
				cached_tokens          INTEGER NOT NULL DEFAULT 0,
				summary_markdown       TEXT NOT NULL DEFAULT '',
				suggested_actions_json TEXT NOT NULL DEFAULT '[]',
				error_message          TEXT NOT NULL DEFAULT '',
				handoff_session_id     TEXT NOT NULL DEFAULT '',
				duration_ms            INTEGER NOT NULL DEFAULT 0,
				started_at             INTEGER NOT NULL,
				finished_at            INTEGER,
				created_at             INTEGER NOT NULL
			);`,
			`INSERT INTO triage_runs_new (
				id, origin_kind, parent_session_id, parent_tool_call_id, service_token_id,
				actor_label, idempotency_key, cron_job_id, severity,
				node_ids_json, skill_slugs_json, objective, status, steps_used, max_steps,
				provider_id, model_id, prompt_tokens, completion_tokens, cached_tokens,
				summary_markdown, suggested_actions_json, error_message, handoff_session_id,
				duration_ms, started_at, finished_at, created_at
			)
			SELECT
				id, origin_kind, parent_session_id, parent_tool_call_id, service_token_id,
				actor_label, idempotency_key, '', '',
				node_ids_json, skill_slugs_json, objective, status, steps_used, max_steps,
				provider_id, model_id, prompt_tokens, completion_tokens, cached_tokens,
				summary_markdown, suggested_actions_json, error_message, handoff_session_id,
				duration_ms, started_at, finished_at, created_at
			FROM triage_runs;`,
			`DROP TABLE triage_runs;`,
			`ALTER TABLE triage_runs_new RENAME TO triage_runs;`,
			`CREATE INDEX IF NOT EXISTS idx_triage_runs_status_created
				ON triage_runs(status, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_runs_session_created
				ON triage_runs(parent_session_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_runs_token_created
				ON triage_runs(service_token_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_triage_runs_cron_created
				ON triage_runs(cron_job_id, created_at DESC)
				WHERE cron_job_id != '';`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_triage_runs_idempotency
				ON triage_runs(service_token_id, idempotency_key)
				WHERE service_token_id IS NOT NULL AND idempotency_key != '';`,
			`CREATE TABLE IF NOT EXISTS notification_channels (
				id                    TEXT PRIMARY KEY,
				name                  TEXT NOT NULL,
				channel_type          TEXT NOT NULL CHECK (channel_type IN (
				                          'generic_webhook', 'bark', 'feishu', 'dingtalk', 'telegram'
				                      )),
				target_encrypted      TEXT NOT NULL,
				target_masked         TEXT NOT NULL DEFAULT '',
				secret_encrypted      TEXT NOT NULL DEFAULT '',
				has_secret            INTEGER NOT NULL DEFAULT 0 CHECK (has_secret IN (0, 1)),
				extra_config_json     TEXT NOT NULL DEFAULT '{}',
				events_json           TEXT NOT NULL DEFAULT '[]',
				allowed_private_cidrs TEXT NOT NULL DEFAULT '',
				debounce_sec          INTEGER NOT NULL DEFAULT 300 CHECK (debounce_sec >= 0),
				enabled               INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
				last_delivery_status  TEXT NOT NULL DEFAULT '',
				last_delivery_at      INTEGER,
				last_delivery_error   TEXT NOT NULL DEFAULT '',
				created_at            INTEGER NOT NULL,
				updated_at            INTEGER NOT NULL
			);`,
			`CREATE TABLE IF NOT EXISTS notification_deliveries (
				id            TEXT PRIMARY KEY,
				channel_id    TEXT NOT NULL REFERENCES notification_channels(id) ON DELETE CASCADE,
				channel_name  TEXT NOT NULL DEFAULT '',
				event_type    TEXT NOT NULL,
				entity_id     TEXT NOT NULL DEFAULT '',
				status        TEXT NOT NULL CHECK (status IN ('success', 'failed', 'suppressed')),
				attempts      INTEGER NOT NULL DEFAULT 1,
				http_status   INTEGER NOT NULL DEFAULT 0,
				error_message TEXT NOT NULL DEFAULT '',
				duration_ms   INTEGER NOT NULL DEFAULT 0,
				created_at    INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_notify_deliveries_created
				ON notification_deliveries(created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_notify_deliveries_channel_created
				ON notification_deliveries(channel_id, created_at DESC);`,
			`CREATE TABLE IF NOT EXISTS cron_triage_jobs (
				id                       TEXT PRIMARY KEY,
				name                     TEXT NOT NULL,
				cron_expr                TEXT NOT NULL,
				timezone                 TEXT NOT NULL DEFAULT 'Asia/Shanghai',
				node_ids_json            TEXT NOT NULL,
				skill_slugs_json         TEXT NOT NULL DEFAULT '[]',
				objective                TEXT NOT NULL,
				max_steps                INTEGER NOT NULL DEFAULT 6 CHECK (max_steps BETWEEN 1 AND 10),
				timeout_sec              INTEGER NOT NULL DEFAULT 120 CHECK (timeout_sec BETWEEN 15 AND 180),
				notify_min_severity      TEXT NOT NULL DEFAULT 'warning' CHECK (notify_min_severity IN ('warning', 'critical', 'none')),
				auto_handoff_on_critical INTEGER NOT NULL DEFAULT 0 CHECK (auto_handoff_on_critical IN (0, 1)),
				enabled                  INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
				consecutive_failures     INTEGER NOT NULL DEFAULT 0,
				last_run_id              TEXT NOT NULL DEFAULT '',
				last_run_status          TEXT NOT NULL DEFAULT '',
				last_severity            TEXT NOT NULL DEFAULT '',
				last_error               TEXT NOT NULL DEFAULT '',
				last_run_at              INTEGER,
				next_run_at              INTEGER,
				created_at               INTEGER NOT NULL,
				updated_at               INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_cron_jobs_enabled_next
				ON cron_triage_jobs(enabled, next_run_at);`,
		},
	},
	{
		version: 18,
		name:    "018_session_fork_lineage",
		afterFn: ensureSessionForkLineageSchemaTx,
	},
	{
		version:            19,
		name:               "019_log_attachments",
		disableForeignKeys: true,
		stmts: []string{
			`CREATE TABLE session_attachments_v19 (
				id                TEXT PRIMARY KEY,
				session_id        TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				message_id        TEXT REFERENCES messages(id) ON DELETE CASCADE,
				kind              TEXT NOT NULL DEFAULT 'image' CHECK (kind IN ('image', 'text_log')),
				mime_type         TEXT NOT NULL,
				original_filename TEXT NOT NULL DEFAULT '',
				storage_key       TEXT NOT NULL UNIQUE,
				size_bytes        INTEGER NOT NULL CHECK (size_bytes >= 0),
				width             INTEGER NOT NULL DEFAULT 0 CHECK (width >= 0),
				height            INTEGER NOT NULL DEFAULT 0 CHECK (height >= 0),
				encoding          TEXT NOT NULL DEFAULT '',
				line_count        INTEGER NOT NULL DEFAULT 0 CHECK (line_count >= 0),
				redaction_count   INTEGER NOT NULL DEFAULT 0 CHECK (redaction_count >= 0),
				summary_json      TEXT NOT NULL DEFAULT '',
				sha256            TEXT NOT NULL,
				created_at        INTEGER NOT NULL,
				bound_at          INTEGER,
				CHECK (
					(kind = 'image' AND width > 0 AND height > 0)
					OR
					(kind = 'text_log' AND width = 0 AND height = 0)
				)
			);`,
			`INSERT INTO session_attachments_v19 (
				id, session_id, message_id, kind, mime_type, original_filename,
				storage_key, size_bytes, width, height, sha256, created_at, bound_at
			)
			SELECT
				id, session_id, message_id, kind, mime_type, original_filename,
				storage_key, size_bytes, width, height, sha256, created_at, bound_at
			FROM session_attachments;`,
			`DROP TABLE session_attachments;`,
			`ALTER TABLE session_attachments_v19 RENAME TO session_attachments;`,
			`CREATE INDEX IF NOT EXISTS idx_session_attachments_session ON session_attachments(session_id, created_at);`,
			`CREATE INDEX IF NOT EXISTS idx_session_attachments_message ON session_attachments(message_id) WHERE message_id IS NOT NULL;`,
			`CREATE INDEX IF NOT EXISTS idx_session_attachments_orphans ON session_attachments(created_at) WHERE message_id IS NULL;`,
		},
	},
	{
		version: 20,
		name:    "020_token_usage_ledger",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS llm_usage_events (
				id                    TEXT    PRIMARY KEY,
				created_at            INTEGER NOT NULL,
				usage_date            TEXT    NOT NULL,

				purpose               TEXT    NOT NULL CHECK (purpose IN (
				                          'chat', 'rollup', 'title', 'warmer',
				                          'triage_subagent', 'triage_external', 'cron',
				                          'connection_test', 'unknown'
				                      )),
				session_id            TEXT    NOT NULL DEFAULT '',
				triage_run_id         TEXT    NOT NULL DEFAULT '',
				cron_job_id           TEXT    NOT NULL DEFAULT '',
				actor_type            TEXT    NOT NULL DEFAULT 'system' CHECK (actor_type IN (
				                          'user', 'service_token', 'cron', 'system'
				                      )),
				actor_id              TEXT    NOT NULL DEFAULT '',

				provider_id           TEXT    NOT NULL DEFAULT '',
				provider_name         TEXT    NOT NULL DEFAULT '',
				provider_type         TEXT    NOT NULL DEFAULT '',
				wire_api              TEXT    NOT NULL DEFAULT '',
				model_id              TEXT    NOT NULL DEFAULT '',

				uncached_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (uncached_input_tokens >= 0),
				cache_read_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
				cache_write_tokens    INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
				output_tokens         INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
				reasoning_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0 AND reasoning_tokens <= output_tokens),
				total_tokens          INTEGER NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),

				usage_status          TEXT    NOT NULL CHECK (usage_status IN ('exact', 'partial', 'unavailable')),
				outcome               TEXT    NOT NULL CHECK (outcome IN ('completed', 'cancelled', 'error')),
				stop_reason           TEXT    NOT NULL DEFAULT '',
				affinity_hit          INTEGER NOT NULL DEFAULT 0 CHECK (affinity_hit IN (0, 1)),
				latency_ms            INTEGER NOT NULL DEFAULT 0 CHECK (latency_ms >= 0)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_created_at
				ON llm_usage_events(created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_session
				ON llm_usage_events(session_id, created_at DESC)
				WHERE session_id != '';`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_triage
				ON llm_usage_events(triage_run_id)
				WHERE triage_run_id != '';`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_cron
				ON llm_usage_events(cron_job_id, created_at DESC)
				WHERE cron_job_id != '';`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_date_dims
				ON llm_usage_events(usage_date, provider_id, model_id, purpose);`,
			`CREATE TABLE IF NOT EXISTS llm_usage_daily (
				usage_date            TEXT    NOT NULL,
				provider_id           TEXT    NOT NULL DEFAULT '',
				provider_name         TEXT    NOT NULL DEFAULT '',
				provider_type         TEXT    NOT NULL DEFAULT '',
				model_id              TEXT    NOT NULL DEFAULT '',
				purpose               TEXT    NOT NULL,

				request_count         INTEGER NOT NULL DEFAULT 0 CHECK (request_count >= 0),
				exact_usage_count     INTEGER NOT NULL DEFAULT 0 CHECK (exact_usage_count >= 0),
				partial_usage_count   INTEGER NOT NULL DEFAULT 0 CHECK (partial_usage_count >= 0),
				unavailable_count     INTEGER NOT NULL DEFAULT 0 CHECK (unavailable_count >= 0),
				cache_hit_requests    INTEGER NOT NULL DEFAULT 0 CHECK (cache_hit_requests >= 0),
				error_count           INTEGER NOT NULL DEFAULT 0 CHECK (error_count >= 0),

				uncached_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (uncached_input_tokens >= 0),
				cache_read_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
				cache_write_tokens    INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
				output_tokens         INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
				reasoning_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
				total_tokens          INTEGER NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),
				total_latency_ms      INTEGER NOT NULL DEFAULT 0 CHECK (total_latency_ms >= 0),

				updated_at            INTEGER NOT NULL,
				PRIMARY KEY (usage_date, provider_id, model_id, purpose)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_daily_provider
				ON llm_usage_daily(provider_id, usage_date);`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_daily_purpose
				ON llm_usage_daily(purpose, usage_date);`,
		},
	},
	{
		version: 21,
		name:    "021_tool_usage_analytics",
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS tool_usage_events (
				id                INTEGER PRIMARY KEY AUTOINCREMENT,
				occurred_at       INTEGER NOT NULL,
				day_utc           TEXT    NOT NULL,
				session_id        TEXT    NOT NULL DEFAULT '',
				node_id           TEXT    NOT NULL DEFAULT '',
				origin            TEXT    NOT NULL DEFAULT 'web' CHECK (origin IN ('web', 'mcp', 'cron', 'triage')),
				tool_category     TEXT    NOT NULL CHECK (tool_category IN ('exec', 'log_inspect', 'skill', 'subagent', 'mcp', 'other')),
				tool_name         TEXT    NOT NULL,
				command_key       TEXT    NOT NULL DEFAULT '',
				guard_tier        TEXT    NOT NULL DEFAULT 'none' CHECK (guard_tier IN ('none', 'l1', 'l2', 'l3')),
				decision          TEXT    NOT NULL DEFAULT 'direct' CHECK (decision IN ('direct', 'auto_allow', 'approved', 'rejected', 'expired', 'blocked')),
				status            TEXT    NOT NULL CHECK (status IN ('ok', 'error', 'timeout', 'canceled', 'blocked')),
				error_code        TEXT    NOT NULL DEFAULT '',
				exit_code         INTEGER,
				duration_ms       INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
				approval_wait_ms  INTEGER NOT NULL DEFAULT 0 CHECK (approval_wait_ms >= 0)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_tool_usage_events_day_origin
				ON tool_usage_events(day_utc, origin);`,
			`CREATE INDEX IF NOT EXISTS idx_tool_usage_events_occurred_at
				ON tool_usage_events(occurred_at);`,
			`CREATE INDEX IF NOT EXISTS idx_tool_usage_events_session
				ON tool_usage_events(session_id, occurred_at)
				WHERE session_id != '';`,
			`CREATE INDEX IF NOT EXISTS idx_tool_usage_events_cmd_status
				ON tool_usage_events(day_utc, tool_category, command_key, status);`,
			`CREATE TABLE IF NOT EXISTS tool_usage_daily (
				day_utc                TEXT    NOT NULL,
				origin                 TEXT    NOT NULL CHECK (origin IN ('web', 'mcp', 'cron', 'triage')),
				tool_category          TEXT    NOT NULL CHECK (tool_category IN ('exec', 'log_inspect', 'skill', 'subagent', 'mcp', 'other')),
				tool_name              TEXT    NOT NULL,
				command_key            TEXT    NOT NULL DEFAULT '',
				node_id                TEXT    NOT NULL DEFAULT '',
				decision               TEXT    NOT NULL DEFAULT 'direct' CHECK (decision IN ('direct', 'auto_allow', 'approved', 'rejected', 'expired', 'blocked')),
				status                 TEXT    NOT NULL CHECK (status IN ('ok', 'error', 'timeout', 'canceled', 'blocked')),
				call_count             INTEGER NOT NULL DEFAULT 0 CHECK (call_count >= 0),
				error_count            INTEGER NOT NULL DEFAULT 0 CHECK (error_count >= 0),
				total_duration_ms      INTEGER NOT NULL DEFAULT 0 CHECK (total_duration_ms >= 0),
				max_duration_ms        INTEGER NOT NULL DEFAULT 0 CHECK (max_duration_ms >= 0),
				total_approval_wait_ms INTEGER NOT NULL DEFAULT 0 CHECK (total_approval_wait_ms >= 0),
				approval_wait_count    INTEGER NOT NULL DEFAULT 0 CHECK (approval_wait_count >= 0),
				PRIMARY KEY (day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status)
			) WITHOUT ROWID;`,
			`CREATE INDEX IF NOT EXISTS idx_tool_usage_daily_day_cat
				ON tool_usage_daily(day_utc, tool_category);`,
			`CREATE INDEX IF NOT EXISTS idx_tool_usage_daily_node
				ON tool_usage_daily(day_utc, node_id)
				WHERE node_id != '';`,
		},
	},
	{
		version: 22,
		name:    "022_tool_usage_p95_index",
		stmts: []string{
			`CREATE INDEX IF NOT EXISTS idx_tool_usage_events_day_duration
				ON tool_usage_events(day_utc, duration_ms);`,
		},
	},
	{
		version:            23,
		name:               "023_smart_auto_mode",
		disableForeignKeys: true,
		stmts: []string{
			// 1. Add auto_mode_level tier column to sessions (backwards-compatible default).
			`ALTER TABLE sessions
				ADD COLUMN auto_mode_level TEXT NOT NULL DEFAULT 'smart_readonly'
				CHECK (auto_mode_level IN ('smart_readonly', 'smart_ops'));`,

			// 2. Rebuild command_executions to add 'auto_mode_llm_review' to trigger_type CHECK
			//    and append review provenance columns while preserving all v001..v022 indexes & triggers.
			`CREATE TABLE command_executions_v23 (
				id                TEXT PRIMARY KEY,
				session_id        TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				message_id        TEXT REFERENCES messages(id) ON DELETE SET NULL,
				node_id           TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
				original_command  TEXT NOT NULL,
				final_command     TEXT NOT NULL,
				risk_level        TEXT NOT NULL CHECK (risk_level IN ('L1', 'L2', 'L3')),
				trigger_type      TEXT NOT NULL CHECK (trigger_type IN (
				                      'l1_auto', 'approved', 'modified', 'auto_mode', 'auto_mode_llm_review', 'rejected'
				                  )),
				reject_reason     TEXT NOT NULL DEFAULT '',
				status            TEXT NOT NULL,
				exit_code         INTEGER,
				output_text       TEXT NOT NULL DEFAULT '',
				truncated         INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
				duration_ms       INTEGER NOT NULL DEFAULT 0,
				started_at        INTEGER,
				created_at        INTEGER NOT NULL,
				review_source     TEXT NOT NULL DEFAULT 'none',
				review_decision   TEXT NOT NULL DEFAULT '',
				review_model      TEXT NOT NULL DEFAULT '',
				review_reason     TEXT NOT NULL DEFAULT '',
				review_latency_ms INTEGER NOT NULL DEFAULT 0 CHECK (review_latency_ms >= 0)
			);`,
			`INSERT INTO command_executions_v23 (
				id, session_id, message_id, node_id, original_command, final_command,
				risk_level, trigger_type, reject_reason, status, exit_code, output_text,
				truncated, duration_ms, started_at, created_at,
				review_source, review_decision, review_model, review_reason, review_latency_ms
			)
			SELECT
				id, session_id, message_id, node_id, original_command, final_command,
				risk_level, trigger_type, reject_reason, status, exit_code, output_text,
				truncated, duration_ms, started_at, created_at,
				'none', '', '', '', 0
			FROM command_executions;`,
			`DROP TABLE command_executions;`,
			`ALTER TABLE command_executions_v23 RENAME TO command_executions;`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_session_created ON command_executions(session_id, created_at ASC);`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_node_created ON command_executions(node_id, created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_created_at ON command_executions(created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_cmd_exec_created_id ON command_executions(created_at DESC, id DESC);`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_ai
			AFTER INSERT ON command_executions BEGIN
				INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
				VALUES ('command', new.id, new.session_id, new.node_id, new.created_at);
				INSERT INTO search_documents_fts(rowid, body)
				VALUES (
					last_insert_rowid(),
					CASE
						WHEN new.final_command != '' AND new.final_command != new.original_command
						THEN new.original_command || char(10) || new.final_command
						ELSE COALESCE(NULLIF(new.final_command, ''), new.original_command)
					END
				);
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_au
			AFTER UPDATE OF original_command, final_command ON command_executions
			WHEN old.original_command IS NOT new.original_command
			  OR old.final_command IS NOT new.final_command BEGIN
				DELETE FROM search_documents_fts
					WHERE rowid = (
						SELECT doc_id FROM search_documents
						WHERE entity_type = 'command' AND entity_id = new.id
					);
				INSERT INTO search_documents_fts(rowid, body)
					SELECT doc_id,
						CASE
							WHEN new.final_command != '' AND new.final_command != new.original_command
							THEN new.original_command || char(10) || new.final_command
							ELSE COALESCE(NULLIF(new.final_command, ''), new.original_command)
						END
					FROM search_documents
					WHERE entity_type = 'command' AND entity_id = new.id;
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_ad
			AFTER DELETE ON command_executions BEGIN
				DELETE FROM search_documents
					WHERE entity_type = 'command' AND entity_id = old.id;
			END;`,
			`CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_history_ai
			AFTER INSERT ON command_executions
			WHEN new.node_id != '' BEGIN
				INSERT OR IGNORE INTO session_node_history(session_id, node_id, first_bound_at)
				VALUES (new.session_id, new.node_id, new.created_at);
			END;`,

			// 3. Rebuild llm_usage_events to add 'auto_review' to purpose CHECK
			//    while preserving all v020 indexes.
			`CREATE TABLE llm_usage_events_v23 (
				id                    TEXT    PRIMARY KEY,
				created_at            INTEGER NOT NULL,
				usage_date            TEXT    NOT NULL,

				purpose               TEXT    NOT NULL CHECK (purpose IN (
				                          'chat', 'rollup', 'title', 'warmer',
				                          'triage_subagent', 'triage_external', 'cron',
				                          'connection_test', 'auto_review', 'unknown'
				                      )),
				session_id            TEXT    NOT NULL DEFAULT '',
				triage_run_id         TEXT    NOT NULL DEFAULT '',
				cron_job_id           TEXT    NOT NULL DEFAULT '',
				actor_type            TEXT    NOT NULL DEFAULT 'system' CHECK (actor_type IN (
				                          'user', 'service_token', 'cron', 'system'
				                      )),
				actor_id              TEXT    NOT NULL DEFAULT '',

				provider_id           TEXT    NOT NULL DEFAULT '',
				provider_name         TEXT    NOT NULL DEFAULT '',
				provider_type         TEXT    NOT NULL DEFAULT '',
				wire_api              TEXT    NOT NULL DEFAULT '',
				model_id              TEXT    NOT NULL DEFAULT '',

				uncached_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (uncached_input_tokens >= 0),
				cache_read_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
				cache_write_tokens    INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
				output_tokens         INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
				reasoning_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0 AND reasoning_tokens <= output_tokens),
				total_tokens          INTEGER NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),

				usage_status          TEXT    NOT NULL CHECK (usage_status IN ('exact', 'partial', 'unavailable')),
				outcome               TEXT    NOT NULL CHECK (outcome IN ('completed', 'cancelled', 'error')),
				stop_reason           TEXT    NOT NULL DEFAULT '',
				affinity_hit          INTEGER NOT NULL DEFAULT 0 CHECK (affinity_hit IN (0, 1)),
				latency_ms            INTEGER NOT NULL DEFAULT 0 CHECK (latency_ms >= 0)
			);`,
			`INSERT INTO llm_usage_events_v23 (
				id, created_at, usage_date, purpose, session_id, triage_run_id, cron_job_id,
				actor_type, actor_id, provider_id, provider_name, provider_type, wire_api, model_id,
				uncached_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens,
				reasoning_tokens, total_tokens, usage_status, outcome, stop_reason, affinity_hit, latency_ms
			)
			SELECT
				id, created_at, usage_date, purpose, session_id, triage_run_id, cron_job_id,
				actor_type, actor_id, provider_id, provider_name, provider_type, wire_api, model_id,
				uncached_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens,
				reasoning_tokens, total_tokens, usage_status, outcome, stop_reason, affinity_hit, latency_ms
			FROM llm_usage_events;`,
			`DROP TABLE llm_usage_events;`,
			`ALTER TABLE llm_usage_events_v23 RENAME TO llm_usage_events;`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_created_at
				ON llm_usage_events(created_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_session
				ON llm_usage_events(session_id, created_at DESC)
				WHERE session_id != '';`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_triage
				ON llm_usage_events(triage_run_id)
				WHERE triage_run_id != '';`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_cron
				ON llm_usage_events(cron_job_id, created_at DESC)
				WHERE cron_job_id != '';`,
			`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_date_dims
				ON llm_usage_events(usage_date, provider_id, model_id, purpose);`,
		},
	},
}

func ensureSessionForkLineageSchemaTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(sessions);`)
	if err != nil {
		return fmt.Errorf("inspect sessions table_info: %w", err)
	}
	existingCols := make(map[string]struct{})
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan sessions table_info: %w", scanErr)
		}
		existingCols[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate sessions table_info: %w", rowsErr)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return fmt.Errorf("close sessions table_info: %w", closeErr)
	}

	columns := []struct {
		name string
		stmt string
	}{
		{
			name: "forked_from_session_id",
			stmt: `ALTER TABLE sessions ADD COLUMN forked_from_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL;`,
		},
		{
			name: "forked_from_message_id",
			stmt: `ALTER TABLE sessions ADD COLUMN forked_from_message_id TEXT NOT NULL DEFAULT '';`,
		},
		{
			name: "forked_from_title",
			stmt: `ALTER TABLE sessions ADD COLUMN forked_from_title TEXT NOT NULL DEFAULT '';`,
		},
	}
	for _, col := range columns {
		if _, exists := existingCols[col.name]; exists {
			continue
		}
		if _, execErr := tx.ExecContext(ctx, col.stmt); execErr != nil {
			return fmt.Errorf("add sessions.%s column: %w", col.name, execErr)
		}
	}

	if _, execErr := tx.ExecContext(
		ctx,
		`CREATE INDEX IF NOT EXISTS idx_sessions_forked_from
			ON sessions(forked_from_session_id, created_at DESC)
			WHERE forked_from_session_id IS NOT NULL;`,
	); execErr != nil {
		return fmt.Errorf("create idx_sessions_forked_from: %w", execErr)
	}
	return nil
}

func seedBuiltinSkillsTx(ctx context.Context, tx *sql.Tx) error {
	builtins := skills.Builtins()
	if len(builtins) == 0 {
		return nil
	}
	nowMS := time.Now().UTC().UnixMilli()
	placeholders := make([]string, 0, len(builtins))
	args := make([]any, 0, len(builtins)*10)
	for _, b := range builtins {
		tagsRaw, err := json.Marshal(b.Tags)
		if err != nil {
			return fmt.Errorf("marshal builtin skill %q tags: %w", b.Slug, err)
		}
		placeholders = append(placeholders, "(?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)")
		args = append(args,
			b.ID,
			b.Slug,
			b.Name,
			b.Description,
			string(tagsRaw),
			b.BodyMarkdown,
			string(skills.SourceBuiltin),
			b.ContentSHA256,
			nowMS,
			nowMS,
		)
	}
	query := `INSERT OR IGNORE INTO ops_skills (
		id, slug, name, description, tags_json, body_markdown,
		source, enabled, content_sha256, created_at, updated_at
	) VALUES ` + strings.Join(placeholders, ", ")
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("seed builtin skills: %w", err)
	}
	return nil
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

		if m.disableForeignKeys {
			err = s.applyMigrationWithoutForeignKeys(ctx, m)
		} else {
			err = s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
				return execMigrationTx(ctx, tx, m)
			})
		}
		if err != nil {
			return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
		}
	}

	return nil
}

func execMigrationTx(ctx context.Context, tx *sql.Tx, m migration) error {
	for i, stmt := range m.stmts {
		if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
			return fmt.Errorf("execute statement %d: %w", i, execErr)
		}
	}
	if m.afterFn != nil {
		if afterErr := m.afterFn(ctx, tx); afterErr != nil {
			return fmt.Errorf("post-migration hook: %w", afterErr)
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
}

// applyMigrationWithoutForeignKeys runs a table-rebuild migration safely on a single
// pinned sql.Conn: PRAGMA foreign_keys = OFF is executed outside the transaction,
// PRAGMA foreign_key_check is verified to return 0 rows inside the transaction before
// commit, and PRAGMA foreign_keys = ON is unconditionally restored before the connection
// is returned to the pool.
func (s *SQLiteStore) applyMigrationWithoutForeignKeys(ctx context.Context, m migration) (retErr error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire dedicated sqlite conn: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close dedicated sqlite conn: %w", closeErr))
		}
	}()

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF;"); err != nil {
		return fmt.Errorf("disable pragma foreign_keys: %w", err)
	}
	defer func() {
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, restoreErr := conn.ExecContext(restoreCtx, "PRAGMA foreign_keys = ON;"); restoreErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("restore pragma foreign_keys=ON: %w", restoreErr))
		}
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	for i, stmt := range m.stmts {
		if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
			return fmt.Errorf("execute statement %d: %w", i, execErr)
		}
	}
	if m.afterFn != nil {
		if afterErr := m.afterFn(ctx, tx); afterErr != nil {
			return fmt.Errorf("post-migration hook: %w", afterErr)
		}
	}

	fkRows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check;")
	if err != nil {
		return fmt.Errorf("pragma foreign_key_check: %w", err)
	}
	var violations []string
	for fkRows.Next() {
		var (
			table  string
			rowid  sql.NullInt64
			parent string
			fkid   int
		)
		if scanErr := fkRows.Scan(&table, &rowid, &parent, &fkid); scanErr != nil {
			_ = fkRows.Close()
			return fmt.Errorf("scan foreign_key_check violation: %w", scanErr)
		}
		violations = append(violations, fmt.Sprintf("table=%s rowid=%d parent=%s fkid=%d", table, rowid.Int64, parent, fkid))
	}
	if rowsErr := fkRows.Err(); rowsErr != nil {
		_ = fkRows.Close()
		return fmt.Errorf("iterate foreign_key_check: %w", rowsErr)
	}
	if closeErr := fkRows.Close(); closeErr != nil {
		return fmt.Errorf("close foreign_key_check rows: %w", closeErr)
	}
	if len(violations) > 0 {
		return fmt.Errorf("foreign_key_check failed with %d violation(s): %s", len(violations), strings.Join(violations, "; "))
	}

	if _, insertErr := tx.ExecContext(
		ctx,
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
		m.version,
		m.name,
		time.Now().UTC().UnixMilli(),
	); insertErr != nil {
		return fmt.Errorf("record migration %d: %w", m.version, insertErr)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration tx: %w", err)
	}
	return nil
}
