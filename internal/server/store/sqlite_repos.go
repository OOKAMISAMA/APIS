package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func defaultIfEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func timeOrNowMillis(t time.Time) int64 {
	if t.IsZero() {
		return time.Now().UTC().UnixMilli()
	}
	return t.UTC().UnixMilli()
}

func nullableTimeToSQL(t *time.Time) sql.NullInt64 {
	if t == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UTC().UnixMilli(), Valid: true}
}

func nullableTimeFromSQL(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.UnixMilli(v.Int64).UTC()
	return &t
}

func nullableStringToSQL(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func nullableStringFromSQL(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullableIntToSQL(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func nullableIntFromSQL(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func boolToSQL(b bool) int {
	if b {
		return 1
	}
	return 0
}

type rowScanner interface {
	Scan(dest ...any) error
}

// --- NodeRepository ---

type sqliteNodeRepo struct {
	store *SQLiteStore
}

func (r *sqliteNodeRepo) Create(ctx context.Context, node *Node) error {
	if node == nil || node.ID == "" || node.Name == "" || node.SecretHash == "" {
		return fmt.Errorf("create node: %w", ErrInvalidInput)
	}
	status := node.Status
	if status == "" {
		status = NodeStatusOffline
	}
	mode := node.ConnectMode
	if mode == "" {
		mode = protocol.ConnectModeDirect
	}
	createdAt := timeOrNowMillis(node.CreatedAt)

	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO nodes (
			id, name, secret_hash, status, connect_mode, via_relay_node_id,
			relay_listen_addr, internal_ip, public_ip, os_info, tags_json,
			node_context, metrics_json, last_heartbeat_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		node.ID,
		node.Name,
		node.SecretHash,
		string(status),
		string(mode),
		nullableStringToSQL(node.ViaRelayNodeID),
		node.RelayListenAddr,
		node.InternalIP,
		node.PublicIP,
		node.OSInfo,
		defaultIfEmpty(node.TagsJSON, "[]"),
		node.NodeContext,
		defaultIfEmpty(node.MetricsJSON, "{}"),
		nullableTimeToSQL(node.LastHeartbeatAt),
		createdAt,
	)
	if err != nil {
		return mapSQLiteErr("create node", err)
	}
	return nil
}

func scanNode(scanner rowScanner) (*Node, error) {
	var (
		n               Node
		status          string
		mode            string
		viaRelay        sql.NullString
		lastHeartbeatAt sql.NullInt64
		createdAt       int64
	)
	err := scanner.Scan(
		&n.ID,
		&n.Name,
		&n.SecretHash,
		&status,
		&mode,
		&viaRelay,
		&n.RelayListenAddr,
		&n.InternalIP,
		&n.PublicIP,
		&n.OSInfo,
		&n.TagsJSON,
		&n.NodeContext,
		&n.MetricsJSON,
		&lastHeartbeatAt,
		&createdAt,
	)
	if err != nil {
		return nil, err
	}
	n.Status = NodeStatus(status)
	n.ConnectMode = protocol.ConnectMode(mode)
	n.ViaRelayNodeID = nullableStringFromSQL(viaRelay)
	n.LastHeartbeatAt = nullableTimeFromSQL(lastHeartbeatAt)
	n.CreatedAt = time.UnixMilli(createdAt).UTC()
	return &n, nil
}

const nodeSelectColumns = `
	id, name, secret_hash, status, connect_mode, via_relay_node_id,
	relay_listen_addr, internal_ip, public_ip, os_info, tags_json,
	node_context, metrics_json, last_heartbeat_at, created_at`

func (r *sqliteNodeRepo) GetByID(ctx context.Context, id string) (*Node, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+nodeSelectColumns+` FROM nodes WHERE id = ?`,
		id,
	)
	node, err := scanNode(row)
	if err != nil {
		return nil, mapSQLiteErr("get node", err)
	}
	return node, nil
}

func (r *sqliteNodeRepo) List(ctx context.Context, filter NodeFilter) ([]*Node, error) {
	var clauses []string
	var args []any

	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, string(filter.Status))
	}
	if filter.ViaRelayNodeID != "" {
		clauses = append(clauses, "via_relay_node_id = ?")
		args = append(args, filter.ViaRelayNodeID)
	}
	if filter.Search != "" {
		like := "%" + filter.Search + "%"
		clauses = append(clauses, "(name LIKE ? OR id LIKE ? OR internal_ip LIKE ? OR public_ip LIKE ?)")
		args = append(args, like, like, like, like)
	}
	if filter.Tag != "" {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM json_each(tags_json) WHERE value = ?)")
		args = append(args, filter.Tag)
	}

	query := `SELECT ` + nodeSelectColumns + ` FROM nodes`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id ASC"

	rows, err := r.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer rows.Close()

	var result []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, fmt.Errorf("scan node: %w", err)
		}
		result = append(result, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate nodes: %w", err)
	}
	return result, nil
}

func (r *sqliteNodeRepo) Update(ctx context.Context, node *Node) error {
	if node == nil || node.ID == "" {
		return fmt.Errorf("update node: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE nodes SET
			name = ?, status = ?, connect_mode = ?, via_relay_node_id = ?,
			relay_listen_addr = ?, internal_ip = ?, public_ip = ?, os_info = ?,
			tags_json = ?, node_context = ?, metrics_json = ?, last_heartbeat_at = ?
		WHERE id = ?`,
		node.Name,
		string(node.Status),
		string(node.ConnectMode),
		nullableStringToSQL(node.ViaRelayNodeID),
		node.RelayListenAddr,
		node.InternalIP,
		node.PublicIP,
		node.OSInfo,
		defaultIfEmpty(node.TagsJSON, "[]"),
		node.NodeContext,
		defaultIfEmpty(node.MetricsJSON, "{}"),
		nullableTimeToSQL(node.LastHeartbeatAt),
		node.ID,
	)
	if err != nil {
		return mapSQLiteErr("update node", err)
	}
	return ensureRowsAffected(res, "update node")
}

func (r *sqliteNodeRepo) UpdateSecretHash(ctx context.Context, id, secretHash string) error {
	if id == "" || secretHash == "" {
		return fmt.Errorf("update node secret hash: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE nodes SET secret_hash = ? WHERE id = ?`,
		secretHash,
		id,
	)
	if err != nil {
		return mapSQLiteErr("update node secret hash", err)
	}
	return ensureRowsAffected(res, "update node secret hash")
}

func (r *sqliteNodeRepo) UpdateHeartbeat(ctx context.Context, id string, status NodeStatus, metricsJSON string, heartbeatAt time.Time) error {
	if id == "" || status == "" {
		return fmt.Errorf("update node heartbeat: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE nodes SET status = ?, metrics_json = ?, last_heartbeat_at = ? WHERE id = ?`,
		string(status),
		defaultIfEmpty(metricsJSON, "{}"),
		timeOrNowMillis(heartbeatAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("update node heartbeat", err)
	}
	return ensureRowsAffected(res, "update node heartbeat")
}

func (r *sqliteNodeRepo) UpdateStatusByRelay(ctx context.Context, relayNodeID string, status NodeStatus) (int64, error) {
	if relayNodeID == "" || status == "" {
		return 0, fmt.Errorf("update status by relay: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE nodes SET status = ? WHERE via_relay_node_id = ?`,
		string(status),
		relayNodeID,
	)
	if err != nil {
		return 0, mapSQLiteErr("update status by relay", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("update status by relay rows affected: %w", err)
	}
	return affected, nil
}

func (r *sqliteNodeRepo) Delete(ctx context.Context, id string) error {
	res, err := r.store.db.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, id)
	if err != nil {
		return mapSQLiteErr("delete node", err)
	}
	return ensureRowsAffected(res, "delete node")
}

// --- SessionRepository ---

type sqliteSessionRepo struct {
	store *SQLiteStore
}

const sessionSelectColumns = `
	id, title, title_source, llm_provider_id, auto_mode_until,
	system_prompt_snapshot, prompt_snapshot_meta_json, affinity_epoch,
	cache_stats_json, rollup_anchor_message_id, rollup_summary_text,
	created_at, updated_at`

func (r *sqliteSessionRepo) Create(ctx context.Context, session *Session) error {
	if session == nil || session.ID == "" {
		return fmt.Errorf("create session: %w", ErrInvalidInput)
	}
	if session.AffinityEpoch < 0 {
		return fmt.Errorf("create session: negative affinity_epoch: %w", ErrInvalidInput)
	}
	titleSource := session.TitleSource
	if titleSource == "" {
		trimmedTitle := strings.TrimSpace(session.Title)
		if trimmedTitle == "" || trimmedTitle == DefaultSessionTitle {
			titleSource = SessionTitleSourceDefault
		} else {
			titleSource = SessionTitleSourceManual
		}
	}
	if !titleSource.IsValid() {
		return fmt.Errorf("create session: invalid title_source %q: %w", titleSource, ErrInvalidInput)
	}
	session.TitleSource = titleSource

	now := time.Now().UTC()
	createdAt := timeOrNowMillis(session.CreatedAt)
	updatedAt := createdAt
	if !session.UpdatedAt.IsZero() {
		updatedAt = session.UpdatedAt.UTC().UnixMilli()
	} else if session.CreatedAt.IsZero() {
		updatedAt = now.UnixMilli()
	}

	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO sessions (
			id, title, title_source, llm_provider_id, auto_mode_until,
			system_prompt_snapshot, prompt_snapshot_meta_json, affinity_epoch,
			cache_stats_json, rollup_anchor_message_id, rollup_summary_text,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID,
		session.Title,
		string(titleSource),
		nullableStringToSQL(session.LLMProviderID),
		nullableTimeToSQL(session.AutoModeUntil),
		session.SystemPromptSnapshot,
		defaultIfEmpty(session.PromptSnapshotMetaJSON, "{}"),
		session.AffinityEpoch,
		defaultIfEmpty(session.CacheStatsJSON, "{}"),
		session.RollupAnchorMessageID,
		session.RollupSummaryText,
		createdAt,
		updatedAt,
	)
	if err != nil {
		return mapSQLiteErr("create session", err)
	}
	return nil
}

func scanSession(scanner rowScanner) (*Session, error) {
	var (
		s             Session
		titleSource   string
		llmProviderID sql.NullString
		autoModeUntil sql.NullInt64
		createdAt     int64
		updatedAt     int64
	)
	err := scanner.Scan(
		&s.ID,
		&s.Title,
		&titleSource,
		&llmProviderID,
		&autoModeUntil,
		&s.SystemPromptSnapshot,
		&s.PromptSnapshotMetaJSON,
		&s.AffinityEpoch,
		&s.CacheStatsJSON,
		&s.RollupAnchorMessageID,
		&s.RollupSummaryText,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		return nil, err
	}
	s.TitleSource = SessionTitleSource(defaultIfEmpty(titleSource, string(SessionTitleSourceDefault)))
	s.LLMProviderID = nullableStringFromSQL(llmProviderID)
	s.AutoModeUntil = nullableTimeFromSQL(autoModeUntil)
	s.PromptSnapshotMetaJSON = defaultIfEmpty(s.PromptSnapshotMetaJSON, "{}")
	s.CacheStatsJSON = defaultIfEmpty(s.CacheStatsJSON, "{}")
	s.CreatedAt = time.UnixMilli(createdAt).UTC()
	s.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return &s, nil
}

func (r *sqliteSessionRepo) GetByID(ctx context.Context, id string) (*Session, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+sessionSelectColumns+` FROM sessions WHERE id = ?`,
		id,
	)
	s, err := scanSession(row)
	if err != nil {
		return nil, mapSQLiteErr("get session", err)
	}
	return s, nil
}

func (r *sqliteSessionRepo) List(ctx context.Context) ([]*Session, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+sessionSelectColumns+`
		FROM sessions ORDER BY updated_at DESC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	var result []*Session
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		result = append(result, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return result, nil
}

// Update updates only interactive user-facing session metadata (title, llm_provider_id,
// auto_mode_until, updated_at) and never clobbers prompt snapshot, affinity_epoch,
// cache_stats_json, or rollup columns managed by atomic column-level methods.
// Non-manual updates (e.g. touching updated_at or auto_mode_until with a stale Session
// struct) never overwrite a title that has already transitioned to 'auto' or 'manual'.
func (r *sqliteSessionRepo) Update(ctx context.Context, session *Session) error {
	if session == nil || session.ID == "" {
		return fmt.Errorf("update session: %w", ErrInvalidInput)
	}
	if session.TitleSource != "" && !session.TitleSource.IsValid() {
		return fmt.Errorf("update session: invalid title_source %q: %w", session.TitleSource, ErrInvalidInput)
	}
	isManual := boolToSQL(session.TitleSource == SessionTitleSourceManual)
	updatedAt := timeOrNowMillis(session.UpdatedAt)
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions
		SET title = CASE WHEN ? = 1 OR title_source = 'default' THEN ? ELSE title END,
			title_source = CASE WHEN ? = 1 THEN 'manual' ELSE title_source END,
			llm_provider_id = ?,
			auto_mode_until = ?,
			updated_at = ?
		WHERE id = ?`,
		isManual,
		session.Title,
		isManual,
		nullableStringToSQL(session.LLMProviderID),
		nullableTimeToSQL(session.AutoModeUntil),
		updatedAt,
		session.ID,
	)
	if err != nil {
		return mapSQLiteErr("update session", err)
	}
	return ensureRowsAffected(res, "update session")
}

// UpdateAutoTitle atomically persists an LLM-generated session title ONLY if the
// session still holds a 'default' title_source, guaranteeing manual renames and
// prior auto-titles can never be overwritten under concurrent races.
func (r *sqliteSessionRepo) UpdateAutoTitle(ctx context.Context, id, title string, updatedAt time.Time) (bool, error) {
	id = strings.TrimSpace(id)
	title = strings.TrimSpace(title)
	if id == "" || title == "" {
		return false, fmt.Errorf("update auto title: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions
		SET title = ?, title_source = 'auto', updated_at = ?
		WHERE id = ? AND title_source = 'default'`,
		title,
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return false, mapSQLiteErr("update auto title", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update auto title rows affected: %w", err)
	}
	return affected > 0, nil
}

func (r *sqliteSessionRepo) FreezePromptSnapshot(ctx context.Context, id, snapshot, metaJSON string, updatedAt time.Time) error {
	if id == "" {
		return fmt.Errorf("freeze prompt snapshot: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions SET system_prompt_snapshot = ?, prompt_snapshot_meta_json = ?, updated_at = ? WHERE id = ?`,
		snapshot,
		defaultIfEmpty(metaJSON, "{}"),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("freeze prompt snapshot", err)
	}
	return ensureRowsAffected(res, "freeze prompt snapshot")
}

func (r *sqliteSessionRepo) UpdatePromptSnapshotMeta(ctx context.Context, id, metaJSON string, updatedAt time.Time) error {
	if id == "" {
		return fmt.Errorf("update prompt snapshot meta: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions SET prompt_snapshot_meta_json = ?, updated_at = ? WHERE id = ?`,
		defaultIfEmpty(metaJSON, "{}"),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("update prompt snapshot meta", err)
	}
	return ensureRowsAffected(res, "update prompt snapshot meta")
}

func (r *sqliteSessionRepo) BumpAffinityEpoch(ctx context.Context, id, cacheStatsJSON string, updatedAt time.Time) (int, error) {
	if id == "" {
		return 0, fmt.Errorf("bump affinity epoch: %w", ErrInvalidInput)
	}
	var newEpoch int
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			res sql.Result
			err error
		)
		if strings.TrimSpace(cacheStatsJSON) != "" {
			res, err = tx.ExecContext(
				ctx,
				`UPDATE sessions SET affinity_epoch = affinity_epoch + 1, cache_stats_json = ?, updated_at = ? WHERE id = ?`,
				cacheStatsJSON,
				timeOrNowMillis(updatedAt),
				id,
			)
		} else {
			res, err = tx.ExecContext(
				ctx,
				`UPDATE sessions SET affinity_epoch = affinity_epoch + 1, updated_at = ? WHERE id = ?`,
				timeOrNowMillis(updatedAt),
				id,
			)
		}
		if err != nil {
			return mapSQLiteErr("bump affinity epoch", err)
		}
		if err := ensureRowsAffected(res, "bump affinity epoch"); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT affinity_epoch FROM sessions WHERE id = ?`, id).Scan(&newEpoch); err != nil {
			return mapSQLiteErr("select bumped affinity epoch", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newEpoch, nil
}

func (r *sqliteSessionRepo) UpdateCacheStats(ctx context.Context, id, cacheStatsJSON string, updatedAt time.Time) error {
	if id == "" {
		return fmt.Errorf("update cache stats: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions SET cache_stats_json = ?, updated_at = ? WHERE id = ?`,
		defaultIfEmpty(cacheStatsJSON, "{}"),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("update cache stats", err)
	}
	return ensureRowsAffected(res, "update cache stats")
}

func (r *sqliteSessionRepo) UpdateRollupState(ctx context.Context, params RollupStateUpdate) (int, error) {
	if strings.TrimSpace(params.SessionID) == "" {
		return 0, fmt.Errorf("update rollup state: %w", ErrInvalidInput)
	}
	updatedMS := timeOrNowMillis(params.UpdatedAt)
	updatedUTC := time.UnixMilli(updatedMS).UTC()
	var newEpoch int

	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		cacheStatsJSON := strings.TrimSpace(params.CacheStatsJSON)
		if cacheStatsJSON == "" {
			var existingStats string
			if err := tx.QueryRowContext(ctx, `SELECT cache_stats_json FROM sessions WHERE id = ?`, params.SessionID).Scan(&existingStats); err != nil {
				return mapSQLiteErr("select session for rollup state", err)
			}
			cacheStatsJSON = existingStats
		}
		if params.BumpAffinityEpoch {
			stats := ParseSessionCacheStats(cacheStatsJSON)
			stats.LastEpochBumpReason = "rollup_reset"
			if stats.LastEpochBumpedAt == nil {
				bumpedAt := updatedUTC
				stats.LastEpochBumpedAt = &bumpedAt
			}
			cacheStatsJSON = MarshalSessionCacheStats(stats)
		}

		var (
			res sql.Result
			err error
		)
		if params.BumpAffinityEpoch {
			res, err = tx.ExecContext(
				ctx,
				`UPDATE sessions
				SET rollup_anchor_message_id = ?,
					rollup_summary_text = ?,
					system_prompt_snapshot = ?,
					prompt_snapshot_meta_json = ?,
					cache_stats_json = ?,
					affinity_epoch = affinity_epoch + 1,
					updated_at = ?
				WHERE id = ?`,
				params.RollupAnchorMessageID,
				params.RollupSummaryText,
				params.SystemPromptSnapshot,
				defaultIfEmpty(params.PromptSnapshotMetaJSON, "{}"),
				defaultIfEmpty(cacheStatsJSON, "{}"),
				updatedMS,
				params.SessionID,
			)
		} else {
			res, err = tx.ExecContext(
				ctx,
				`UPDATE sessions
				SET rollup_anchor_message_id = ?,
					rollup_summary_text = ?,
					system_prompt_snapshot = ?,
					prompt_snapshot_meta_json = ?,
					cache_stats_json = ?,
					updated_at = ?
				WHERE id = ?`,
				params.RollupAnchorMessageID,
				params.RollupSummaryText,
				params.SystemPromptSnapshot,
				defaultIfEmpty(params.PromptSnapshotMetaJSON, "{}"),
				defaultIfEmpty(cacheStatsJSON, "{}"),
				updatedMS,
				params.SessionID,
			)
		}
		if err != nil {
			return mapSQLiteErr("update rollup state", err)
		}
		if err := ensureRowsAffected(res, "update rollup state"); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT affinity_epoch FROM sessions WHERE id = ?`, params.SessionID).Scan(&newEpoch); err != nil {
			return mapSQLiteErr("select rollup affinity epoch", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newEpoch, nil
}

func (r *sqliteSessionRepo) Delete(ctx context.Context, id string) error {
	res, err := r.store.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return mapSQLiteErr("delete session", err)
	}
	return ensureRowsAffected(res, "delete session")
}

func (r *sqliteSessionRepo) AddNode(ctx context.Context, sn *SessionNode) error {
	if sn == nil || sn.SessionID == "" || sn.NodeID == "" {
		return fmt.Errorf("add session node: %w", ErrInvalidInput)
	}
	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES (?, ?, ?, ?)`,
		sn.SessionID,
		sn.NodeID,
		sn.ColorToken,
		timeOrNowMillis(sn.AddedAt),
	)
	if err != nil {
		return mapSQLiteErr("add session node", err)
	}
	return nil
}

func (r *sqliteSessionRepo) RemoveNode(ctx context.Context, sessionID, nodeID string) error {
	res, err := r.store.db.ExecContext(
		ctx,
		`DELETE FROM session_nodes WHERE session_id = ? AND node_id = ?`,
		sessionID,
		nodeID,
	)
	if err != nil {
		return mapSQLiteErr("remove session node", err)
	}
	return ensureRowsAffected(res, "remove session node")
}

func (r *sqliteSessionRepo) ListNodes(ctx context.Context, sessionID string) ([]*SessionNode, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT session_id, node_id, color_token, added_at
		FROM session_nodes WHERE session_id = ? ORDER BY added_at ASC, node_id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list session nodes: %w", err)
	}
	defer rows.Close()

	var result []*SessionNode
	for rows.Next() {
		var (
			sn      SessionNode
			addedAt int64
		)
		if err := rows.Scan(&sn.SessionID, &sn.NodeID, &sn.ColorToken, &addedAt); err != nil {
			return nil, fmt.Errorf("scan session node: %w", err)
		}
		sn.AddedAt = time.UnixMilli(addedAt).UTC()
		result = append(result, &sn)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session nodes: %w", err)
	}
	return result, nil
}

func (r *sqliteSessionRepo) ReplaceNodes(ctx context.Context, sessionID string, nodes []*SessionNode) error {
	if sessionID == "" {
		return fmt.Errorf("replace session nodes: %w", ErrInvalidInput)
	}
	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sessions WHERE id = ?`, sessionID).Scan(&exists); err != nil {
			return fmt.Errorf("verify session exists: %w", err)
		}
		if exists == 0 {
			return fmt.Errorf("replace session nodes: %w", ErrNotFound)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM session_nodes WHERE session_id = ?`, sessionID); err != nil {
			return fmt.Errorf("clear session nodes: %w", err)
		}
		for _, sn := range nodes {
			if sn == nil || sn.NodeID == "" {
				return fmt.Errorf("replace session nodes entry: %w", ErrInvalidInput)
			}
			_, err := tx.ExecContext(
				ctx,
				`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES (?, ?, ?, ?)`,
				sessionID,
				sn.NodeID,
				sn.ColorToken,
				timeOrNowMillis(sn.AddedAt),
			)
			if err != nil {
				return mapSQLiteErr("insert session node", err)
			}
		}
		return nil
	})
}

// --- MessageRepository ---

type sqliteMessageRepo struct {
	store *SQLiteStore
}

func (r *sqliteMessageRepo) Create(ctx context.Context, msg *Message) error {
	if msg == nil || msg.ID == "" || msg.SessionID == "" || msg.Role == "" {
		return fmt.Errorf("create message: %w", ErrInvalidInput)
	}
	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO messages (id, session_id, role, content, tool_calls_json, blocks_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		msg.ID,
		msg.SessionID,
		string(msg.Role),
		msg.Content,
		defaultIfEmpty(msg.ToolCallsJSON, "[]"),
		msg.BlocksJSON,
		timeOrNowMillis(msg.CreatedAt),
	)
	if err != nil {
		return mapSQLiteErr("create message", err)
	}
	return nil
}

func scanMessage(scanner rowScanner) (*Message, error) {
	var (
		m         Message
		role      string
		createdAt int64
	)
	err := scanner.Scan(&m.ID, &m.SessionID, &role, &m.Content, &m.ToolCallsJSON, &m.BlocksJSON, &createdAt)
	if err != nil {
		return nil, err
	}
	m.Role = MessageRole(role)
	m.CreatedAt = time.UnixMilli(createdAt).UTC()
	return &m, nil
}

func (r *sqliteMessageRepo) GetByID(ctx context.Context, id string) (*Message, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT id, session_id, role, content, tool_calls_json, blocks_json, created_at FROM messages WHERE id = ?`,
		id,
	)
	msg, err := scanMessage(row)
	if err != nil {
		return nil, mapSQLiteErr("get message", err)
	}
	return msg, nil
}

func (r *sqliteMessageRepo) ListBySession(ctx context.Context, sessionID string) ([]*Message, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT id, session_id, role, content, tool_calls_json, blocks_json, created_at
		FROM messages WHERE session_id = ? ORDER BY created_at ASC, id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	defer rows.Close()

	var result []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}
	return result, nil
}

func (r *sqliteMessageRepo) DeleteBySession(ctx context.Context, sessionID string) error {
	if _, err := r.store.db.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ?`, sessionID); err != nil {
		return mapSQLiteErr("delete messages by session", err)
	}
	return nil
}

// --- CommandExecutionRepository ---

type sqliteCommandExecutionRepo struct {
	store *SQLiteStore
}

const cmdExecSelectColumns = `
	id, session_id, message_id, node_id, original_command, final_command,
	risk_level, trigger_type, reject_reason, status, exit_code, output_text,
	truncated, duration_ms, started_at, created_at`

func (r *sqliteCommandExecutionRepo) Create(ctx context.Context, exec *CommandExecution) error {
	if exec == nil || exec.ID == "" || exec.SessionID == "" || exec.NodeID == "" {
		return fmt.Errorf("create command execution: %w", ErrInvalidInput)
	}
	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO command_executions (
			id, session_id, message_id, node_id, original_command, final_command,
			risk_level, trigger_type, reject_reason, status, exit_code, output_text,
			truncated, duration_ms, started_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		exec.ID,
		exec.SessionID,
		nullableStringToSQL(exec.MessageID),
		exec.NodeID,
		exec.OriginalCommand,
		exec.FinalCommand,
		string(exec.RiskLevel),
		string(exec.TriggerType),
		exec.RejectReason,
		exec.Status,
		nullableIntToSQL(exec.ExitCode),
		exec.OutputText,
		boolToSQL(exec.Truncated),
		exec.DurationMS,
		nullableTimeToSQL(exec.StartedAt),
		timeOrNowMillis(exec.CreatedAt),
	)
	if err != nil {
		return mapSQLiteErr("create command execution", err)
	}
	return nil
}

func scanCommandExecution(scanner rowScanner) (*CommandExecution, error) {
	var (
		c           CommandExecution
		messageID   sql.NullString
		riskLevel   string
		triggerType string
		exitCode    sql.NullInt64
		truncated   int
		startedAt   sql.NullInt64
		createdAt   int64
	)
	err := scanner.Scan(
		&c.ID,
		&c.SessionID,
		&messageID,
		&c.NodeID,
		&c.OriginalCommand,
		&c.FinalCommand,
		&riskLevel,
		&triggerType,
		&c.RejectReason,
		&c.Status,
		&exitCode,
		&c.OutputText,
		&truncated,
		&c.DurationMS,
		&startedAt,
		&createdAt,
	)
	if err != nil {
		return nil, err
	}
	c.MessageID = nullableStringFromSQL(messageID)
	c.RiskLevel = RiskLevel(riskLevel)
	c.TriggerType = TriggerType(triggerType)
	c.ExitCode = nullableIntFromSQL(exitCode)
	c.Truncated = truncated != 0
	c.StartedAt = nullableTimeFromSQL(startedAt)
	c.CreatedAt = time.UnixMilli(createdAt).UTC()
	return &c, nil
}

func (r *sqliteCommandExecutionRepo) GetByID(ctx context.Context, id string) (*CommandExecution, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+cmdExecSelectColumns+` FROM command_executions WHERE id = ?`,
		id,
	)
	c, err := scanCommandExecution(row)
	if err != nil {
		return nil, mapSQLiteErr("get command execution", err)
	}
	return c, nil
}

func (r *sqliteCommandExecutionRepo) Update(ctx context.Context, exec *CommandExecution) error {
	if exec == nil || exec.ID == "" {
		return fmt.Errorf("update command execution: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE command_executions SET
			message_id = ?, original_command = ?, final_command = ?,
			risk_level = ?, trigger_type = ?, reject_reason = ?, status = ?,
			exit_code = ?, output_text = ?, truncated = ?, duration_ms = ?, started_at = ?
		WHERE id = ?`,
		nullableStringToSQL(exec.MessageID),
		exec.OriginalCommand,
		exec.FinalCommand,
		string(exec.RiskLevel),
		string(exec.TriggerType),
		exec.RejectReason,
		exec.Status,
		nullableIntToSQL(exec.ExitCode),
		exec.OutputText,
		boolToSQL(exec.Truncated),
		exec.DurationMS,
		nullableTimeToSQL(exec.StartedAt),
		exec.ID,
	)
	if err != nil {
		return mapSQLiteErr("update command execution", err)
	}
	return ensureRowsAffected(res, "update command execution")
}

func (r *sqliteCommandExecutionRepo) ListBySession(ctx context.Context, sessionID string) ([]*CommandExecution, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+cmdExecSelectColumns+` FROM command_executions
		WHERE session_id = ? ORDER BY created_at ASC, id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list command executions by session: %w", err)
	}
	defer rows.Close()

	var result []*CommandExecution
	for rows.Next() {
		c, err := scanCommandExecution(rows)
		if err != nil {
			return nil, fmt.Errorf("scan command execution: %w", err)
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate command executions: %w", err)
	}
	return result, nil
}

func (r *sqliteCommandExecutionRepo) ListAudit(ctx context.Context, filter AuditFilter) ([]*CommandExecution, error) {
	var clauses []string
	var args []any

	if filter.SessionID != "" {
		clauses = append(clauses, "session_id = ?")
		args = append(args, filter.SessionID)
	}
	if filter.NodeID != "" {
		clauses = append(clauses, "node_id = ?")
		args = append(args, filter.NodeID)
	}
	if filter.RiskLevel != "" {
		clauses = append(clauses, "risk_level = ?")
		args = append(args, string(filter.RiskLevel))
	}
	if filter.TriggerType != "" {
		clauses = append(clauses, "trigger_type = ?")
		args = append(args, string(filter.TriggerType))
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.CommandQuery != "" {
		like := "%" + filter.CommandQuery + "%"
		clauses = append(clauses, "(original_command LIKE ? OR final_command LIKE ?)")
		args = append(args, like, like)
	}
	if filter.From != nil {
		clauses = append(clauses, "created_at >= ?")
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		clauses = append(clauses, "created_at <= ?")
		args = append(args, filter.To.UTC().UnixMilli())
	}

	query := `SELECT ` + cmdExecSelectColumns + ` FROM command_executions`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC"

	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
		if filter.Offset > 0 {
			query += " OFFSET ?"
			args = append(args, filter.Offset)
		}
	} else if filter.Offset > 0 {
		query += " LIMIT -1 OFFSET ?"
		args = append(args, filter.Offset)
	}

	rows, err := r.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list audit executions: %w", err)
	}
	defer rows.Close()

	var result []*CommandExecution
	for rows.Next() {
		c, err := scanCommandExecution(rows)
		if err != nil {
			return nil, fmt.Errorf("scan audit execution: %w", err)
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audit executions: %w", err)
	}
	return result, nil
}

func (r *sqliteCommandExecutionRepo) MarkStaleRunningInterrupted(ctx context.Context, now time.Time) (int64, error) {
	nowMS := timeOrNowMillis(now)
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE command_executions
		SET status = ?,
			duration_ms = CASE
				WHEN duration_ms > 0 THEN duration_ms
				ELSE MAX(0, ? - COALESCE(started_at, created_at))
			END
		WHERE LOWER(status) IN ('running', 'dispatched', 'executing')`,
		protocol.TaskStatusConnectionLost,
		nowMS,
	)
	if err != nil {
		return 0, fmt.Errorf("mark stale running command executions interrupted: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mark stale running command executions rows affected: %w", err)
	}
	return affected, nil
}

// --- LLMProviderRepository ---

type sqliteLLMProviderRepo struct {
	store *SQLiteStore
}

func (r *sqliteLLMProviderRepo) Create(ctx context.Context, provider *LLMProvider) error {
	if provider == nil || provider.ID == "" || provider.Name == "" || provider.BaseURL == "" || provider.ModelID == "" {
		return fmt.Errorf("create llm provider: %w", ErrInvalidInput)
	}

	normalized := *provider
	normalized.ApplyDefaults()
	if err := normalized.Validate(); err != nil {
		return fmt.Errorf("create llm provider: %w", err)
	}

	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if normalized.IsDefault {
			if _, err := tx.ExecContext(ctx, `UPDATE llm_providers SET is_default = 0 WHERE is_default = 1`); err != nil {
				return fmt.Errorf("clear default llm provider: %w", err)
			}
		}

		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO llm_providers (
				id, name, provider_type, wire_api, auth_type, base_url, api_key_encrypted,
				oauth_tokens_encrypted, oauth_account_id, oauth_expires_at,
				model_id, temperature, max_tool_steps, extra_config_json, is_default
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			normalized.ID,
			normalized.Name,
			string(normalized.ProviderType),
			string(normalized.WireAPI),
			string(normalized.AuthType),
			normalized.BaseURL,
			normalized.APIKeyEncrypted,
			normalized.OAuthTokensEncrypted,
			normalized.OAuthAccountID,
			nullableTimeToSQL(normalized.OAuthExpiresAt),
			normalized.ModelID,
			normalized.Temperature,
			normalized.MaxToolSteps,
			normalized.ExtraConfigJSON,
			boolToSQL(normalized.IsDefault),
		)
		if err != nil {
			return mapSQLiteErr("create llm provider", err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	provider.ProviderType = normalized.ProviderType
	provider.WireAPI = normalized.WireAPI
	provider.AuthType = normalized.AuthType
	provider.ExtraConfigJSON = normalized.ExtraConfigJSON
	return nil
}

func scanLLMProvider(scanner rowScanner) (*LLMProvider, error) {
	var (
		p              LLMProvider
		providerType   string
		wireAPI        string
		authType       string
		oauthExpiresAt sql.NullInt64
		isDefault      int
	)
	err := scanner.Scan(
		&p.ID,
		&p.Name,
		&providerType,
		&wireAPI,
		&authType,
		&p.BaseURL,
		&p.APIKeyEncrypted,
		&p.OAuthTokensEncrypted,
		&p.OAuthAccountID,
		&oauthExpiresAt,
		&p.ModelID,
		&p.Temperature,
		&p.MaxToolSteps,
		&p.ExtraConfigJSON,
		&isDefault,
	)
	if err != nil {
		return nil, err
	}
	p.ProviderType = ProviderType(providerType)
	p.WireAPI = WireAPI(wireAPI)
	p.AuthType = AuthType(authType)
	p.OAuthExpiresAt = nullableTimeFromSQL(oauthExpiresAt)
	p.IsDefault = isDefault != 0
	return &p, nil
}

const llmProviderSelectColumns = `
	id, name, provider_type, wire_api, auth_type, base_url, api_key_encrypted,
	oauth_tokens_encrypted, oauth_account_id, oauth_expires_at,
	model_id, temperature, max_tool_steps, extra_config_json, is_default`

func (r *sqliteLLMProviderRepo) GetByID(ctx context.Context, id string) (*LLMProvider, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+llmProviderSelectColumns+` FROM llm_providers WHERE id = ?`,
		id,
	)
	p, err := scanLLMProvider(row)
	if err != nil {
		return nil, mapSQLiteErr("get llm provider", err)
	}
	return p, nil
}

func (r *sqliteLLMProviderRepo) GetDefault(ctx context.Context) (*LLMProvider, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+llmProviderSelectColumns+` FROM llm_providers WHERE is_default = 1 LIMIT 1`,
	)
	p, err := scanLLMProvider(row)
	if err != nil {
		return nil, mapSQLiteErr("get default llm provider", err)
	}
	return p, nil
}

func (r *sqliteLLMProviderRepo) List(ctx context.Context) ([]*LLMProvider, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+llmProviderSelectColumns+` FROM llm_providers ORDER BY is_default DESC, name ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list llm providers: %w", err)
	}
	defer rows.Close()

	var result []*LLMProvider
	for rows.Next() {
		p, err := scanLLMProvider(rows)
		if err != nil {
			return nil, fmt.Errorf("scan llm provider: %w", err)
		}
		result = append(result, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate llm providers: %w", err)
	}
	return result, nil
}

func (r *sqliteLLMProviderRepo) Update(ctx context.Context, provider *LLMProvider) error {
	if provider == nil || provider.ID == "" {
		return fmt.Errorf("update llm provider: %w", ErrInvalidInput)
	}

	normalized := *provider
	normalized.ApplyDefaults()
	if err := normalized.Validate(); err != nil {
		return fmt.Errorf("update llm provider: %w", err)
	}

	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if normalized.IsDefault {
			if _, err := tx.ExecContext(ctx, `UPDATE llm_providers SET is_default = 0 WHERE is_default = 1 AND id != ?`, normalized.ID); err != nil {
				return fmt.Errorf("clear previous default llm provider: %w", err)
			}
		}

		res, err := tx.ExecContext(
			ctx,
			`UPDATE llm_providers SET
				name = ?, provider_type = ?, wire_api = ?, auth_type = ?,
				base_url = ?, api_key_encrypted = ?,
				oauth_tokens_encrypted = ?, oauth_account_id = ?, oauth_expires_at = ?,
				model_id = ?, temperature = ?, max_tool_steps = ?, extra_config_json = ?, is_default = ?
			WHERE id = ?`,
			normalized.Name,
			string(normalized.ProviderType),
			string(normalized.WireAPI),
			string(normalized.AuthType),
			normalized.BaseURL,
			normalized.APIKeyEncrypted,
			normalized.OAuthTokensEncrypted,
			normalized.OAuthAccountID,
			nullableTimeToSQL(normalized.OAuthExpiresAt),
			normalized.ModelID,
			normalized.Temperature,
			normalized.MaxToolSteps,
			normalized.ExtraConfigJSON,
			boolToSQL(normalized.IsDefault),
			normalized.ID,
		)
		if err != nil {
			return mapSQLiteErr("update llm provider", err)
		}
		return ensureRowsAffected(res, "update llm provider")
	})
	if err != nil {
		return err
	}

	provider.ProviderType = normalized.ProviderType
	provider.WireAPI = normalized.WireAPI
	provider.AuthType = normalized.AuthType
	provider.ExtraConfigJSON = normalized.ExtraConfigJSON
	return nil
}

func (r *sqliteLLMProviderRepo) UpdateOAuthTokens(ctx context.Context, id, tokensEncrypted, accountID string, expiresAt *time.Time) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("update llm provider oauth tokens: %w", ErrInvalidInput)
	}

	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE llm_providers SET
			oauth_tokens_encrypted = ?, oauth_account_id = ?, oauth_expires_at = ?
		WHERE id = ?`,
		tokensEncrypted,
		accountID,
		nullableTimeToSQL(expiresAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("update llm provider oauth tokens", err)
	}
	return ensureRowsAffected(res, "update llm provider oauth tokens")
}

func (r *sqliteLLMProviderRepo) SetDefault(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("set default llm provider: %w", ErrInvalidInput)
	}

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE llm_providers SET is_default = 0 WHERE is_default = 1`); err != nil {
			return fmt.Errorf("clear default llm provider: %w", err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE llm_providers SET is_default = 1 WHERE id = ?`, id)
		if err != nil {
			return mapSQLiteErr("set default llm provider", err)
		}
		return ensureRowsAffected(res, "set default llm provider")
	})
}

func (r *sqliteLLMProviderRepo) Delete(ctx context.Context, id string) error {
	res, err := r.store.db.ExecContext(ctx, `DELETE FROM llm_providers WHERE id = ?`, id)
	if err != nil {
		return mapSQLiteErr("delete llm provider", err)
	}
	return ensureRowsAffected(res, "delete llm provider")
}

// --- SettingRepository ---

type sqliteSettingRepo struct {
	store *SQLiteStore
}

func (r *sqliteSettingRepo) Get(ctx context.Context, key string) (*Setting, error) {
	var (
		s         Setting
		updatedAt int64
	)
	err := r.store.db.QueryRowContext(
		ctx,
		`SELECT key, value_json, updated_at FROM settings WHERE key = ?`,
		key,
	).Scan(&s.Key, &s.ValueJSON, &updatedAt)
	if err != nil {
		return nil, mapSQLiteErr("get setting", err)
	}
	s.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return &s, nil
}

func (r *sqliteSettingRepo) Set(ctx context.Context, setting *Setting) error {
	if setting == nil || setting.Key == "" {
		return fmt.Errorf("set setting: %w", ErrInvalidInput)
	}
	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO settings (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		setting.Key,
		setting.ValueJSON,
		timeOrNowMillis(setting.UpdatedAt),
	)
	if err != nil {
		return mapSQLiteErr("set setting", err)
	}
	return nil
}

func (r *sqliteSettingRepo) List(ctx context.Context) ([]*Setting, error) {
	rows, err := r.store.db.QueryContext(ctx, `SELECT key, value_json, updated_at FROM settings ORDER BY key ASC`)
	if err != nil {
		return nil, fmt.Errorf("list settings: %w", err)
	}
	defer rows.Close()

	var result []*Setting
	for rows.Next() {
		var (
			s         Setting
			updatedAt int64
		)
		if err := rows.Scan(&s.Key, &s.ValueJSON, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan setting: %w", err)
		}
		s.UpdatedAt = time.UnixMilli(updatedAt).UTC()
		result = append(result, &s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate settings: %w", err)
	}
	return result, nil
}

func (r *sqliteSettingRepo) Delete(ctx context.Context, key string) error {
	res, err := r.store.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	if err != nil {
		return mapSQLiteErr("delete setting", err)
	}
	return ensureRowsAffected(res, "delete setting")
}
