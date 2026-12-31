package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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
			relay_listen_addr, internal_ip, public_ip, os_info,
			agent_version, agent_commit, os_name, arch, capabilities_json, self_update_json,
			tags_json, node_context, metrics_json, last_heartbeat_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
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
		node.AgentVersion,
		node.AgentCommit,
		node.OSName,
		node.Arch,
		defaultIfEmpty(node.CapabilitiesJSON, "[]"),
		defaultIfEmpty(node.SelfUpdateJSON, "{}"),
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
		&n.AgentVersion,
		&n.AgentCommit,
		&n.OSName,
		&n.Arch,
		&n.CapabilitiesJSON,
		&n.SelfUpdateJSON,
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
	relay_listen_addr, internal_ip, public_ip, os_info,
	agent_version, agent_commit, os_name, arch, capabilities_json, self_update_json,
	tags_json, node_context, metrics_json, last_heartbeat_at, created_at`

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

func (r *sqliteNodeRepo) ListByIDs(ctx context.Context, ids []string) ([]*Node, error) {
	unique := dedupeNonEmptyStrings(ids)
	if len(unique) == 0 {
		return nil, nil
	}

	const chunkSize = 500
	result := make([]*Node, 0, len(unique))
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := r.store.db.QueryContext(
			ctx,
			`SELECT `+nodeSelectColumns+` FROM nodes WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("list nodes by ids: %w", err)
		}
		for rows.Next() {
			n, scanErr := scanNode(rows)
			if scanErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan node by id: %w", scanErr)
			}
			result = append(result, n)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate nodes by ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close nodes by ids rows: %w", err)
		}
	}
	return result, nil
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
			agent_version = ?, agent_commit = ?, os_name = ?, arch = ?,
			capabilities_json = ?, self_update_json = ?,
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
		node.AgentVersion,
		node.AgentCommit,
		node.OSName,
		node.Arch,
		defaultIfEmpty(node.CapabilitiesJSON, "[]"),
		defaultIfEmpty(node.SelfUpdateJSON, "{}"),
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
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("delete node: %w", ErrInvalidInput)
	}
	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, id)
		if err != nil {
			return mapSQLiteErr("delete node", err)
		}
		if err := ensureRowsAffected(res, "delete node"); err != nil {
			return err
		}

		if _, err := removeNodeFromServiceTokenScopesTx(ctx, tx, id); err != nil {
			return fmt.Errorf("prune deleted node from service token scopes: %w", err)
		}

		nowMS := time.Now().UTC().UnixMilli()
		if _, err := pruneNodeFromCronTriageJobsTx(ctx, tx, id, nowMS); err != nil {
			return fmt.Errorf("prune deleted node from cron triage jobs: %w", err)
		}

		if _, err := tx.ExecContext(
			ctx,
			`UPDATE external_executions
			 SET status = 'canceled',
			     reject_reason = 'node_deleted',
			     finished_at = ?
			 WHERE node_id = ? AND status = 'pending_approval'`,
			nowMS,
			id,
		); err != nil {
			return fmt.Errorf("cancel pending external executions for deleted node: %w", err)
		}
		return nil
	})
}

// --- SessionRepository ---

type sqliteSessionRepo struct {
	store *SQLiteStore
}

const sessionSelectColumns = `
	id, title, title_source, llm_provider_id, auto_mode_until, auto_mode_level,
	system_prompt_snapshot, prompt_snapshot_meta_json, affinity_epoch,
	cache_stats_json, rollup_anchor_message_id, rollup_summary_text,
	scope_generation, node_history_complete,
	forked_from_session_id, forked_from_message_id, forked_from_title,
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

	autoModeLevel := session.AutoModeLevel
	if autoModeLevel == "" {
		autoModeLevel = AutoModeLevelSmartReadonly
	}
	if !autoModeLevel.IsValid() {
		return fmt.Errorf("create session: invalid auto_mode_level %q: %w", autoModeLevel, ErrInvalidInput)
	}
	if session.AutoModeUntil == nil {
		autoModeLevel = AutoModeLevelSmartReadonly
	}
	session.AutoModeLevel = autoModeLevel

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
			id, title, title_source, llm_provider_id, auto_mode_until, auto_mode_level,
			system_prompt_snapshot, prompt_snapshot_meta_json, affinity_epoch,
			cache_stats_json, rollup_anchor_message_id, rollup_summary_text,
			forked_from_session_id, forked_from_message_id, forked_from_title,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID,
		session.Title,
		string(titleSource),
		nullableStringToSQL(session.LLMProviderID),
		nullableTimeToSQL(session.AutoModeUntil),
		string(autoModeLevel),
		session.SystemPromptSnapshot,
		defaultIfEmpty(session.PromptSnapshotMetaJSON, "{}"),
		session.AffinityEpoch,
		defaultIfEmpty(session.CacheStatsJSON, "{}"),
		session.RollupAnchorMessageID,
		session.RollupSummaryText,
		nullableNonEmptyStringToSQL(session.ForkedFromSessionID),
		session.ForkedFromMessageID,
		session.ForkedFromTitle,
		createdAt,
		updatedAt,
	)
	if err != nil {
		return mapSQLiteErr("create session", err)
	}
	session.NodeHistoryComplete = true
	return nil
}

func scanSession(scanner rowScanner) (*Session, error) {
	var (
		s                   Session
		titleSource         string
		llmProviderID       sql.NullString
		autoModeUntil       sql.NullInt64
		autoModeLevel       string
		nodeHistoryComplete int
		forkedFromSessionID sql.NullString
		createdAt           int64
		updatedAt           int64
	)
	err := scanner.Scan(
		&s.ID,
		&s.Title,
		&titleSource,
		&llmProviderID,
		&autoModeUntil,
		&autoModeLevel,
		&s.SystemPromptSnapshot,
		&s.PromptSnapshotMetaJSON,
		&s.AffinityEpoch,
		&s.CacheStatsJSON,
		&s.RollupAnchorMessageID,
		&s.RollupSummaryText,
		&s.ScopeGeneration,
		&nodeHistoryComplete,
		&forkedFromSessionID,
		&s.ForkedFromMessageID,
		&s.ForkedFromTitle,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		return nil, err
	}
	s.TitleSource = SessionTitleSource(defaultIfEmpty(titleSource, string(SessionTitleSourceDefault)))
	s.LLMProviderID = nullableStringFromSQL(llmProviderID)
	s.AutoModeUntil = nullableTimeFromSQL(autoModeUntil)
	s.AutoModeLevel = AutoModeLevel(defaultIfEmpty(autoModeLevel, string(AutoModeLevelSmartReadonly)))
	s.PromptSnapshotMetaJSON = defaultIfEmpty(s.PromptSnapshotMetaJSON, "{}")
	s.CacheStatsJSON = defaultIfEmpty(s.CacheStatsJSON, "{}")
	s.NodeHistoryComplete = nodeHistoryComplete != 0
	if forkedFromSessionID.Valid {
		s.ForkedFromSessionID = forkedFromSessionID.String
	}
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

const sessionListSelectColumns = `
	s.id, s.title, s.title_source, s.llm_provider_id, s.auto_mode_until, s.auto_mode_level,
	CASE WHEN TRIM(s.system_prompt_snapshot) != '' THEN 1 ELSE 0 END AS prompt_frozen,
	s.prompt_snapshot_meta_json, s.affinity_epoch,
	s.cache_stats_json, s.rollup_anchor_message_id, s.rollup_summary_text,
	s.scope_generation, s.node_history_complete,
	s.forked_from_session_id, s.forked_from_message_id, s.forked_from_title,
	s.created_at, s.updated_at`

func scanSessionListRow(scanner rowScanner) (*SessionListRow, error) {
	var (
		s                   Session
		titleSource         string
		llmProviderID       sql.NullString
		autoModeUntil       sql.NullInt64
		autoModeLevel       string
		promptFrozen        int
		nodeHistoryComplete int
		forkedFromSessionID sql.NullString
		createdAt           int64
		updatedAt           int64
	)
	err := scanner.Scan(
		&s.ID,
		&s.Title,
		&titleSource,
		&llmProviderID,
		&autoModeUntil,
		&autoModeLevel,
		&promptFrozen,
		&s.PromptSnapshotMetaJSON,
		&s.AffinityEpoch,
		&s.CacheStatsJSON,
		&s.RollupAnchorMessageID,
		&s.RollupSummaryText,
		&s.ScopeGeneration,
		&nodeHistoryComplete,
		&forkedFromSessionID,
		&s.ForkedFromMessageID,
		&s.ForkedFromTitle,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		return nil, err
	}
	s.TitleSource = SessionTitleSource(defaultIfEmpty(titleSource, string(SessionTitleSourceDefault)))
	s.LLMProviderID = nullableStringFromSQL(llmProviderID)
	s.AutoModeUntil = nullableTimeFromSQL(autoModeUntil)
	s.AutoModeLevel = AutoModeLevel(defaultIfEmpty(autoModeLevel, string(AutoModeLevelSmartReadonly)))
	s.PromptSnapshotMetaJSON = defaultIfEmpty(s.PromptSnapshotMetaJSON, "{}")
	s.CacheStatsJSON = defaultIfEmpty(s.CacheStatsJSON, "{}")
	s.NodeHistoryComplete = nodeHistoryComplete != 0
	if forkedFromSessionID.Valid {
		s.ForkedFromSessionID = forkedFromSessionID.String
	}
	s.CreatedAt = time.UnixMilli(createdAt).UTC()
	s.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return &SessionListRow{
		Session:      &s,
		PromptFrozen: promptFrozen != 0,
	}, nil
}

func (r *sqliteSessionRepo) ListFiltered(ctx context.Context, filter SessionFilter) ([]*SessionListRow, int, error) {
	if filter.RequireSessionIDs {
		ids := dedupeNonEmptyStrings(filter.IncludeSessionIDs)
		if len(ids) == 0 {
			return []*SessionListRow{}, 0, nil
		}
		filter.IncludeSessionIDs = ids
	}

	var (
		clauses []string
		args    []any
	)

	if terms := ParseSearchTerms(filter.TitleQuery); len(terms) > 0 {
		for _, term := range terms {
			clauses = append(clauses, `s.title LIKE ? ESCAPE '\'`)
			args = append(args, EscapeLikePattern(term))
		}
	}
	if nodeID := strings.TrimSpace(filter.NodeID); nodeID != "" {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM session_nodes sn WHERE sn.session_id = s.id AND sn.node_id = ?)`)
		args = append(args, nodeID)
	}
	if filter.From != nil {
		clauses = append(clauses, `s.updated_at >= ?`)
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		clauses = append(clauses, `s.updated_at <= ?`)
		args = append(args, filter.To.UTC().UnixMilli())
	}
	if filter.RequireSessionIDs {
		placeholders := make([]string, len(filter.IncludeSessionIDs))
		for i, id := range filter.IncludeSessionIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		clauses = append(clauses, `s.id IN (`+strings.Join(placeholders, ",")+`)`)
	}
	if excl := dedupeNonEmptyStrings(filter.ExcludeSessionIDs); len(excl) > 0 {
		placeholders := make([]string, len(excl))
		for i, id := range excl {
			placeholders[i] = "?"
			args = append(args, id)
		}
		clauses = append(clauses, `s.id NOT IN (`+strings.Join(placeholders, ",")+`)`)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var total int
	if err := r.store.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sessions s`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count filtered sessions: %w", err)
	}
	if total == 0 {
		return []*SessionListRow{}, 0, nil
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	querySQL := `SELECT ` + sessionListSelectColumns + ` FROM sessions s` + whereSQL + ` ORDER BY s.updated_at DESC, s.id ASC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any(nil), args...), limit, offset)

	rows, err := r.store.db.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list filtered sessions: %w", err)
	}
	defer rows.Close()

	result := make([]*SessionListRow, 0, minInt(limit, total))
	for rows.Next() {
		row, scanErr := scanSessionListRow(rows)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("scan filtered session: %w", scanErr)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate filtered sessions: %w", err)
	}
	return result, total, nil
}

// Update updates only interactive user-facing session metadata (title, llm_provider_id,
// updated_at) and NEVER overwrites auto_mode_until, prompt snapshot, affinity_epoch,
// cache_stats_json, rollup columns, or scope_generation managed by atomic column-level methods.
// Non-manual updates never overwrite a title that has already transitioned to 'auto' or 'manual'.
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
			updated_at = ?
		WHERE id = ?`,
		isManual,
		session.Title,
		isManual,
		nullableStringToSQL(session.LLMProviderID),
		updatedAt,
		session.ID,
	)
	if err != nil {
		return mapSQLiteErr("update session", err)
	}
	return ensureRowsAffected(res, "update session")
}

// SetAutoModeUntil atomically updates auto_mode_until and updated_at for a session.
// When until is nil (disabling auto-mode), auto_mode_level is also reset to 'smart_readonly'.
func (r *sqliteSessionRepo) SetAutoModeUntil(ctx context.Context, id string, until *time.Time, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("set auto mode until: %w", ErrInvalidInput)
	}
	if until == nil {
		return r.SetAutoMode(ctx, id, nil, AutoModeLevelSmartReadonly, updatedAt)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions SET auto_mode_until = ?, updated_at = ? WHERE id = ?`,
		nullableTimeToSQL(until),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("set auto mode until", err)
	}
	return ensureRowsAffected(res, "set auto mode until")
}

// SetAutoMode atomically updates auto_mode_until, auto_mode_level, and updated_at.
// When until is nil (disabling auto-mode), auto_mode_level is unconditionally reset
// to 'smart_readonly'. An empty level defaults to 'smart_readonly'; any invalid
// non-empty level is rejected with ErrInvalidInput.
func (r *sqliteSessionRepo) SetAutoMode(ctx context.Context, id string, until *time.Time, level AutoModeLevel, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("set auto mode: %w", ErrInvalidInput)
	}
	effectiveLevel := AutoModeLevel(strings.TrimSpace(string(level)))
	if until == nil {
		effectiveLevel = AutoModeLevelSmartReadonly
	} else {
		if effectiveLevel == "" {
			effectiveLevel = AutoModeLevelSmartReadonly
		}
		if !effectiveLevel.IsValid() {
			return fmt.Errorf("set auto mode: invalid auto_mode_level %q: %w", effectiveLevel, ErrInvalidInput)
		}
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions SET auto_mode_until = ?, auto_mode_level = ?, updated_at = ? WHERE id = ?`,
		nullableTimeToSQL(until),
		string(effectiveLevel),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("set auto mode", err)
	}
	return ensureRowsAffected(res, "set auto mode")
}

// ClearAutoModeIfExpired atomically clears auto_mode_until and resets auto_mode_level
// to 'smart_readonly' ONLY if auto_mode_until is currently set and less than or equal
// to now, preventing a stale expiry timer from clearing a newly re-enabled window.
func (r *sqliteSessionRepo) ClearAutoModeIfExpired(ctx context.Context, id string, now time.Time) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("clear expired auto mode: %w", ErrInvalidInput)
	}
	nowMS := timeOrNowMillis(now)
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions
		SET auto_mode_until = NULL, auto_mode_level = 'smart_readonly', updated_at = ?
		WHERE id = ? AND auto_mode_until IS NOT NULL AND auto_mode_until <= ?`,
		nowMS,
		id,
		nowMS,
	)
	if err != nil {
		return false, mapSQLiteErr("clear expired auto mode", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("clear expired auto mode rows affected: %w", err)
	}
	return affected > 0, nil
}

// ClearAllExpiredAutoModes batch-clears stale expired auto_mode_until windows
// across all sessions (called on server startup so persisted stale `smart_ops`
// rows are normalized immediately without waiting for lazy session access).
func (r *sqliteSessionRepo) ClearAllExpiredAutoModes(ctx context.Context, now time.Time) (int64, error) {
	nowMS := timeOrNowMillis(now)
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions
		SET auto_mode_until = NULL, auto_mode_level = 'smart_readonly', updated_at = ?
		WHERE auto_mode_until IS NOT NULL AND auto_mode_until <= ?`,
		nowMS,
		nowMS,
	)
	if err != nil {
		return 0, mapSQLiteErr("clear all expired auto modes", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("clear all expired auto modes rows affected: %w", err)
	}
	return affected, nil
}

// TouchUpdatedAt updates only sessions.updated_at without touching title, provider, or auto_mode_until.
func (r *sqliteSessionRepo) TouchUpdatedAt(ctx context.Context, id string, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("touch session updated_at: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("touch session updated_at", err)
	}
	return ensureRowsAffected(res, "touch session updated_at")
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

// ForceUpdateAutoTitle atomically overwrites a session's title and sets
// title_source = 'auto' for an explicit user-triggered AI rename ONLY when the
// session's current (title, title_source) still match the snapshot captured
// before the LLM call. Returns ErrNotFound if the session was deleted, or
// ErrConflict if the title or title_source changed concurrently.
func (r *sqliteSessionRepo) ForceUpdateAutoTitle(
	ctx context.Context,
	id, expectedTitle string,
	expectedTitleSource SessionTitleSource,
	title string,
	updatedAt time.Time,
) error {
	id = strings.TrimSpace(id)
	title = strings.TrimSpace(title)
	if id == "" || title == "" {
		return fmt.Errorf("force update auto title: %w", ErrInvalidInput)
	}
	if expectedTitleSource == "" {
		expectedTitleSource = SessionTitleSourceDefault
	}
	if !expectedTitleSource.IsValid() {
		return fmt.Errorf("force update auto title: invalid expected title_source %q: %w", expectedTitleSource, ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions
		SET title = ?, title_source = 'auto', updated_at = ?
		WHERE id = ? AND title = ? AND title_source = ?`,
		title,
		timeOrNowMillis(updatedAt),
		id,
		expectedTitle,
		string(expectedTitleSource),
	)
	if err != nil {
		return mapSQLiteErr("force update auto title", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("force update auto title rows affected: %w", err)
	}
	if affected == 0 {
		var exists int
		if qErr := r.store.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&exists); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("force update auto title: %w", ErrNotFound)
			}
			return mapSQLiteErr("force update auto title check exists", qErr)
		}
		return fmt.Errorf("force update auto title: %w", ErrConflict)
	}
	return nil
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
	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(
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
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET scope_generation = scope_generation + 1 WHERE id = ?`, sn.SessionID); err != nil {
			return mapSQLiteErr("bump scope generation on add node", err)
		}
		return nil
	})
}

func (r *sqliteSessionRepo) RemoveNode(ctx context.Context, sessionID, nodeID string) error {
	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`DELETE FROM session_nodes WHERE session_id = ? AND node_id = ?`,
			sessionID,
			nodeID,
		)
		if err != nil {
			return mapSQLiteErr("remove session node", err)
		}
		if err := ensureRowsAffected(res, "remove session node"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET scope_generation = scope_generation + 1 WHERE id = ?`, sessionID); err != nil {
			return mapSQLiteErr("bump scope generation on remove node", err)
		}
		return nil
	})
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

func (r *sqliteSessionRepo) ListNodesBySessionIDs(ctx context.Context, sessionIDs []string) (map[string][]*SessionNode, error) {
	unique := dedupeNonEmptyStrings(sessionIDs)
	out := make(map[string][]*SessionNode, len(unique))
	if len(unique) == 0 {
		return out, nil
	}

	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := r.store.db.QueryContext(
			ctx,
			`SELECT session_id, node_id, color_token, added_at
			FROM session_nodes
			WHERE session_id IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY session_id ASC, added_at ASC, node_id ASC`,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("list session nodes by session ids: %w", err)
		}
		for rows.Next() {
			var (
				sn      SessionNode
				addedAt int64
			)
			if scanErr := rows.Scan(&sn.SessionID, &sn.NodeID, &sn.ColorToken, &addedAt); scanErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan session node batch: %w", scanErr)
			}
			sn.AddedAt = time.UnixMilli(addedAt).UTC()
			out[sn.SessionID] = append(out[sn.SessionID], &sn)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate session nodes batch: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close session nodes batch rows: %w", err)
		}
	}
	return out, nil
}

// ListHistoricalNodeIDsBySessionIDs returns, for each existing session in sessionIDs,
// its node_history_complete provenance flag together with the deduplicated, sorted
// union of all node IDs ever associated with that session across session_node_history,
// active session_nodes, and command_executions (node_id != ''). Because
// session_node_history has no ON DELETE CASCADE from nodes, historical taint survives
// both unbind and node deletion; pre-Migration-014 sessions report Complete=false so
// callers can fail closed.
func (r *sqliteSessionRepo) ListHistoricalNodeIDsBySessionIDs(ctx context.Context, sessionIDs []string) (map[string]SessionNodeHistorySnapshot, error) {
	unique := dedupeNonEmptyStrings(sessionIDs)
	out := make(map[string]SessionNodeHistorySnapshot, len(unique))
	if len(unique) == 0 {
		return out, nil
	}

	const chunkSize = 150
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		sessArgs := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			sessArgs[i] = id
		}
		inClause := strings.Join(placeholders, ",")

		sessRows, err := r.store.db.QueryContext(
			ctx,
			`SELECT id, node_history_complete FROM sessions WHERE id IN (`+inClause+`)`,
			sessArgs...,
		)
		if err != nil {
			return nil, fmt.Errorf("list session node history completeness: %w", err)
		}
		for sessRows.Next() {
			var (
				sessionID string
				complete  int
			)
			if scanErr := sessRows.Scan(&sessionID, &complete); scanErr != nil {
				_ = sessRows.Close()
				return nil, fmt.Errorf("scan session node history completeness: %w", scanErr)
			}
			out[sessionID] = SessionNodeHistorySnapshot{
				Complete: complete != 0,
			}
		}
		if err := sessRows.Err(); err != nil {
			_ = sessRows.Close()
			return nil, fmt.Errorf("iterate session node history completeness: %w", err)
		}
		if err := sessRows.Close(); err != nil {
			return nil, fmt.Errorf("close session node history completeness rows: %w", err)
		}

		args := make([]any, 0, len(chunk)*3)
		for pass := 0; pass < 3; pass++ {
			for _, id := range chunk {
				args = append(args, id)
			}
		}

		query := `SELECT session_id, node_id FROM session_node_history
			WHERE session_id IN (` + inClause + `) AND node_id != ''
			UNION
			SELECT session_id, node_id FROM session_nodes
			WHERE session_id IN (` + inClause + `) AND node_id != ''
			UNION
			SELECT session_id, node_id FROM command_executions
			WHERE session_id IN (` + inClause + `) AND node_id != ''
			ORDER BY session_id ASC, node_id ASC`

		rows, err := r.store.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("list historical session node ids: %w", err)
		}
		for rows.Next() {
			var sessionID, nodeID string
			if scanErr := rows.Scan(&sessionID, &nodeID); scanErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan historical session node id: %w", scanErr)
			}
			nodeID = strings.TrimSpace(nodeID)
			if nodeID == "" {
				continue
			}
			snap, exists := out[sessionID]
			if !exists {
				continue
			}
			snap.NodeIDs = append(snap.NodeIDs, nodeID)
			out[sessionID] = snap
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate historical session node ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close historical session node ids rows: %w", err)
		}
	}

	for sid, snap := range out {
		snap.NodeIDs = dedupeNonEmptyStrings(snap.NodeIDs)
		sort.Strings(snap.NodeIDs)
		out[sid] = snap
	}
	return out, nil
}

// ListIDsByNode returns every session ID currently bound to nodeID in a single
// atomic SQL read snapshot ordered by immutable session_id ASC (no LIMIT/OFFSET,
// immune to concurrent sessions.updated_at mutations; R-09).
func (r *sqliteSessionRepo) ListIDsByNode(ctx context.Context, nodeID string) ([]string, error) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return []string{}, nil
	}
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT DISTINCT sn.session_id
		FROM session_nodes sn
		INNER JOIN sessions s ON s.id = sn.session_id
		WHERE sn.node_id = ?
		ORDER BY sn.session_id ASC`,
		nodeID,
	)
	if err != nil {
		return nil, fmt.Errorf("list session ids by node: %w", err)
	}
	defer rows.Close()

	ids := make([]string, 0)
	for rows.Next() {
		var sessionID string
		if scanErr := rows.Scan(&sessionID); scanErr != nil {
			return nil, fmt.Errorf("scan session id by node: %w", scanErr)
		}
		if strings.TrimSpace(sessionID) != "" {
			ids = append(ids, sessionID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session ids by node: %w", err)
	}
	return ids, nil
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
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET scope_generation = scope_generation + 1 WHERE id = ?`, sessionID); err != nil {
			return mapSQLiteErr("bump scope generation on replace nodes", err)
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
	var assignedSeq int64
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE session_id = ?`,
			msg.SessionID,
		).Scan(&assignedSeq); err != nil {
			return fmt.Errorf("allocate message seq: %w", err)
		}
		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO messages (id, session_id, role, content, tool_calls_json, blocks_json, seq, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.ID,
			msg.SessionID,
			string(msg.Role),
			msg.Content,
			defaultIfEmpty(msg.ToolCallsJSON, "[]"),
			msg.BlocksJSON,
			assignedSeq,
			timeOrNowMillis(msg.CreatedAt),
		)
		if err != nil {
			return mapSQLiteErr("create message", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	msg.Seq = assignedSeq
	return nil
}

func scanMessage(scanner rowScanner) (*Message, error) {
	var (
		m         Message
		role      string
		createdAt int64
	)
	err := scanner.Scan(&m.ID, &m.SessionID, &role, &m.Content, &m.ToolCallsJSON, &m.BlocksJSON, &m.Seq, &createdAt)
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
		`SELECT id, session_id, role, content, tool_calls_json, blocks_json, seq, created_at FROM messages WHERE id = ?`,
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
		`SELECT id, session_id, role, content, tool_calls_json, blocks_json, seq, created_at
		FROM messages WHERE session_id = ? ORDER BY created_at ASC, seq ASC, rowid ASC`,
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
	truncated, duration_ms, started_at, created_at,
	review_source, review_decision, review_model, review_reason, review_latency_ms`

func (r *sqliteCommandExecutionRepo) Create(ctx context.Context, exec *CommandExecution) error {
	if exec == nil || exec.ID == "" || exec.SessionID == "" || exec.NodeID == "" {
		return fmt.Errorf("create command execution: %w", ErrInvalidInput)
	}
	if exec.ReviewLatencyMS < 0 {
		return fmt.Errorf("create command execution: negative review_latency_ms: %w", ErrInvalidInput)
	}
	reviewSource := defaultIfEmpty(exec.ReviewSource, "none")
	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO command_executions (
			id, session_id, message_id, node_id, original_command, final_command,
			risk_level, trigger_type, reject_reason, status, exit_code, output_text,
			truncated, duration_ms, started_at, created_at,
			review_source, review_decision, review_model, review_reason, review_latency_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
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
		reviewSource,
		exec.ReviewDecision,
		exec.ReviewModel,
		exec.ReviewReason,
		exec.ReviewLatencyMS,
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
		&c.ReviewSource,
		&c.ReviewDecision,
		&c.ReviewModel,
		&c.ReviewReason,
		&c.ReviewLatencyMS,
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
	c.ReviewSource = defaultIfEmpty(c.ReviewSource, "none")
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
	if exec.ReviewLatencyMS < 0 {
		return fmt.Errorf("update command execution: negative review_latency_ms: %w", ErrInvalidInput)
	}
	reviewSource := defaultIfEmpty(exec.ReviewSource, "none")
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE command_executions SET
			message_id = ?, original_command = ?, final_command = ?,
			risk_level = ?, trigger_type = ?, reject_reason = ?, status = ?,
			exit_code = ?, output_text = ?, truncated = ?, duration_ms = ?, started_at = ?,
			review_source = ?, review_decision = ?, review_model = ?, review_reason = ?, review_latency_ms = ?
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
		reviewSource,
		exec.ReviewDecision,
		exec.ReviewModel,
		exec.ReviewReason,
		exec.ReviewLatencyMS,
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

	rows, err := r.store.queryer(ctx).QueryContext(ctx, query, args...)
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

		apiKeyBoundOrigin := ""
		if strings.TrimSpace(normalized.APIKeyEncrypted) != "" {
			if strings.TrimSpace(normalized.APIKeyBoundOrigin) != "" {
				apiKeyBoundOrigin = strings.TrimSpace(normalized.APIKeyBoundOrigin)
			} else {
				apiKeyBoundOrigin = NormalizeBaseURLOrigin(normalized.BaseURL)
			}
		}
		normalized.APIKeyBoundOrigin = apiKeyBoundOrigin

		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO llm_providers (
				id, name, provider_type, wire_api, auth_type, base_url, api_key_encrypted, api_key_bound_origin,
				oauth_tokens_encrypted, oauth_account_id, oauth_expires_at,
				model_id, temperature, max_tool_steps, extra_config_json, is_default
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			normalized.ID,
			normalized.Name,
			string(normalized.ProviderType),
			string(normalized.WireAPI),
			string(normalized.AuthType),
			normalized.BaseURL,
			normalized.APIKeyEncrypted,
			nullableNonEmptyStringToSQL(normalized.APIKeyBoundOrigin),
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
	provider.APIKeyBoundOrigin = normalized.APIKeyBoundOrigin
	provider.ExtraConfigJSON = normalized.ExtraConfigJSON
	return nil
}

func nullableNonEmptyStringToSQL(s string) sql.NullString {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func scanLLMProvider(scanner rowScanner) (*LLMProvider, error) {
	var (
		p                 LLMProvider
		providerType      string
		wireAPI           string
		authType          string
		apiKeyBoundOrigin sql.NullString
		oauthExpiresAt    sql.NullInt64
		isDefault         int
	)
	err := scanner.Scan(
		&p.ID,
		&p.Name,
		&providerType,
		&wireAPI,
		&authType,
		&p.BaseURL,
		&p.APIKeyEncrypted,
		&apiKeyBoundOrigin,
		&p.OAuthTokensEncrypted,
		&p.OAuthAccountID,
		&oauthExpiresAt,
		&p.OAuthVersion,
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
	if apiKeyBoundOrigin.Valid {
		p.APIKeyBoundOrigin = strings.TrimSpace(apiKeyBoundOrigin.String)
	}
	p.OAuthExpiresAt = nullableTimeFromSQL(oauthExpiresAt)
	p.IsDefault = isDefault != 0
	return &p, nil
}

const llmProviderSelectColumns = `
	id, name, provider_type, wire_api, auth_type, base_url, api_key_encrypted, api_key_bound_origin,
	oauth_tokens_encrypted, oauth_account_id, oauth_expires_at, oauth_version,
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

		apiKeyBoundOrigin := ""
		if strings.TrimSpace(normalized.APIKeyEncrypted) != "" {
			if strings.TrimSpace(normalized.APIKeyBoundOrigin) != "" {
				apiKeyBoundOrigin = strings.TrimSpace(normalized.APIKeyBoundOrigin)
			} else {
				apiKeyBoundOrigin = NormalizeBaseURLOrigin(normalized.BaseURL)
			}
		}
		normalized.APIKeyBoundOrigin = apiKeyBoundOrigin

		res, err := tx.ExecContext(
			ctx,
			`UPDATE llm_providers SET
				name = ?, provider_type = ?, wire_api = ?, auth_type = ?,
				base_url = ?, api_key_encrypted = ?, api_key_bound_origin = ?,
				oauth_tokens_encrypted = ?, oauth_account_id = ?, oauth_expires_at = ?,
				oauth_version = oauth_version + 1,
				model_id = ?, temperature = ?, max_tool_steps = ?, extra_config_json = ?, is_default = ?
			WHERE id = ?`,
			normalized.Name,
			string(normalized.ProviderType),
			string(normalized.WireAPI),
			string(normalized.AuthType),
			normalized.BaseURL,
			normalized.APIKeyEncrypted,
			nullableNonEmptyStringToSQL(normalized.APIKeyBoundOrigin),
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
	provider.APIKeyBoundOrigin = normalized.APIKeyBoundOrigin
	provider.ExtraConfigJSON = normalized.ExtraConfigJSON
	return nil
}

// UpdateConfig updates non-OAuth provider configuration columns only, preserving
// oauth_tokens_encrypted, oauth_account_id, oauth_expires_at, and oauth_version
// so concurrent refreshes or revocations are never overwritten by a stale row snapshot.
//
// Cross-origin safety (R-04): UpdateConfig refuses with ErrConflict if base_url
// changes origin while OAuth tokens are active or while oauth_version moved
// concurrently (preventing "new origin + old token" or stale revert to "old origin + new token").
func (r *sqliteLLMProviderRepo) UpdateConfig(ctx context.Context, provider *LLMProvider) error {
	if provider == nil || provider.ID == "" {
		return fmt.Errorf("update llm provider config: %w", ErrInvalidInput)
	}
	return r.UpdateConfigAndOAuth(ctx, ProviderConfigUpdateParams{
		Provider:      provider,
		UpdateBaseURL: true,
		OAuthMutation: ProviderOAuthKeep,
	})
}

// UpdateConfigAndOAuth atomically updates provider configuration columns and
// (optionally) OAuth credentials in a single SQLite transaction with CAS and
// cross-origin origin-credential binding enforcement (R-04).
func (r *sqliteLLMProviderRepo) UpdateConfigAndOAuth(ctx context.Context, params ProviderConfigUpdateParams) error {
	provider := params.Provider
	if provider == nil || provider.ID == "" {
		return fmt.Errorf("update llm provider config: %w", ErrInvalidInput)
	}
	mutation := params.OAuthMutation
	if mutation == "" {
		mutation = ProviderOAuthKeep
	}
	switch mutation {
	case ProviderOAuthKeep, ProviderOAuthClear, ProviderOAuthReplace:
	default:
		return fmt.Errorf("update llm provider config: invalid oauth mutation %q: %w", mutation, ErrInvalidInput)
	}

	normalized := *provider
	normalized.ApplyDefaults()
	if err := normalized.Validate(); err != nil {
		return fmt.Errorf("update llm provider config: %w", err)
	}

	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			curBaseURL      string
			curAPIKey       string
			curOAuthTokens  string
			curOAuthVersion int64
		)
		if err := tx.QueryRowContext(
			ctx,
			`SELECT base_url, api_key_encrypted, oauth_tokens_encrypted, oauth_version FROM llm_providers WHERE id = ?`,
			normalized.ID,
		).Scan(&curBaseURL, &curAPIKey, &curOAuthTokens, &curOAuthVersion); err != nil {
			return mapSQLiteErr("load llm provider before config update", err)
		}

		if params.ExpectedBaseURL != "" && strings.TrimSpace(curBaseURL) != strings.TrimSpace(params.ExpectedBaseURL) {
			return fmt.Errorf("update llm provider config: base_url changed concurrently: %w", ErrConflict)
		}
		if params.ExpectedOAuthVersion != nil && curOAuthVersion != *params.ExpectedOAuthVersion {
			return fmt.Errorf("update llm provider config: oauth_version changed concurrently: %w", ErrConflict)
		}
		if params.ExpectedAPIKeyEncrypted != nil && curAPIKey != *params.ExpectedAPIKeyEncrypted {
			return fmt.Errorf("update llm provider config: api_key changed concurrently: %w", ErrConflict)
		}

		effectiveBaseURL := curBaseURL
		if params.UpdateBaseURL {
			effectiveBaseURL = normalized.BaseURL
		}

		// In-transaction cross-origin invariants (R-04 / B-2):
		// Changing base_url across origins is NEVER allowed while preserving active OAuth tokens,
		// preserving an old API key, or reverting against a newer oauth_version snapshot.
		if params.UpdateBaseURL && strings.TrimSpace(curBaseURL) != "" && !IsSameOriginBaseURL(curBaseURL, effectiveBaseURL) {
			if mutation == ProviderOAuthKeep && strings.TrimSpace(curOAuthTokens) != "" {
				return fmt.Errorf("update llm provider config: cross-origin base_url change requires atomic oauth clear or replace: %w", ErrConflict)
			}
			if mutation == ProviderOAuthKeep && curOAuthVersion != provider.OAuthVersion {
				return fmt.Errorf("update llm provider config: stale snapshot cannot alter base_url origin: %w", ErrConflict)
			}
			if !params.UpdateAPIKey && strings.TrimSpace(curAPIKey) != "" {
				return fmt.Errorf("update llm provider config: cross-origin base_url change requires atomic api_key clear or replace: %w", ErrConflict)
			}
		}

		if normalized.IsDefault {
			if _, err := tx.ExecContext(ctx, `UPDATE llm_providers SET is_default = 0 WHERE is_default = 1 AND id != ?`, normalized.ID); err != nil {
				return fmt.Errorf("clear previous default llm provider: %w", err)
			}
		}

		// Build column-level UPDATE so metadata-only edits NEVER touch base_url,
		// api_key_encrypted, api_key_bound_origin, or OAuth credential columns.
		setClauses := []string{
			"name = ?",
			"provider_type = ?",
			"wire_api = ?",
			"auth_type = ?",
			"model_id = ?",
			"temperature = ?",
			"max_tool_steps = ?",
			"extra_config_json = ?",
			"is_default = ?",
		}
		args := []any{
			normalized.Name,
			string(normalized.ProviderType),
			string(normalized.WireAPI),
			string(normalized.AuthType),
			normalized.ModelID,
			normalized.Temperature,
			normalized.MaxToolSteps,
			normalized.ExtraConfigJSON,
			boolToSQL(normalized.IsDefault),
		}

		if params.UpdateBaseURL {
			setClauses = append(setClauses, "base_url = ?")
			args = append(args, effectiveBaseURL)
		}
		if params.UpdateAPIKey {
			boundOrigin := ""
			if strings.TrimSpace(normalized.APIKeyEncrypted) != "" {
				boundOrigin = NormalizeBaseURLOrigin(effectiveBaseURL)
			}
			normalized.APIKeyBoundOrigin = boundOrigin
			setClauses = append(setClauses, "api_key_encrypted = ?", "api_key_bound_origin = ?")
			args = append(args, normalized.APIKeyEncrypted, nullableNonEmptyStringToSQL(boundOrigin))
		}

		switch mutation {
		case ProviderOAuthKeep:
			// Preserve all OAuth columns untouched.
		case ProviderOAuthClear:
			setClauses = append(setClauses,
				"oauth_tokens_encrypted = ''",
				"oauth_account_id = ''",
				"oauth_expires_at = NULL",
				"oauth_version = oauth_version + 1",
			)
		case ProviderOAuthReplace:
			setClauses = append(setClauses,
				"oauth_tokens_encrypted = ?",
				"oauth_account_id = ?",
				"oauth_expires_at = ?",
				"oauth_version = oauth_version + 1",
			)
			args = append(args,
				params.OAuthTokensEncrypted,
				params.OAuthAccountID,
				nullableTimeToSQL(params.OAuthExpiresAt),
			)
		}

		args = append(args, normalized.ID)
		query := "UPDATE llm_providers SET " + strings.Join(setClauses, ", ") + " WHERE id = ?"
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return mapSQLiteErr("update llm provider config", err)
		}
		return ensureRowsAffected(res, "update llm provider config")
	})
	if err != nil {
		return err
	}

	provider.ProviderType = normalized.ProviderType
	provider.WireAPI = normalized.WireAPI
	provider.AuthType = normalized.AuthType
	if params.UpdateAPIKey {
		provider.APIKeyBoundOrigin = normalized.APIKeyBoundOrigin
	}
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
			oauth_tokens_encrypted = ?, oauth_account_id = ?, oauth_expires_at = ?,
			oauth_version = oauth_version + 1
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

// UpdateOAuthTokensCAS atomically updates OAuth credentials and increments oauth_version
// ONLY when both oauth_version and oauth_tokens_encrypted match the expected prior snapshot.
// Returns ErrNotFound if the provider does not exist, or ErrConflict if a concurrent
// revoke/rotation superseded the expected state.
func (r *sqliteLLMProviderRepo) UpdateOAuthTokensCAS(
	ctx context.Context,
	id string,
	expectedVersion int64,
	expectedEncrypted string,
	tokensEncrypted string,
	accountID string,
	expiresAt *time.Time,
) (int64, error) {
	if strings.TrimSpace(id) == "" {
		return 0, fmt.Errorf("cas update llm provider oauth tokens: %w", ErrInvalidInput)
	}
	var newVersion int64
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var curVersion int64
		if err := tx.QueryRowContext(ctx, `SELECT oauth_version FROM llm_providers WHERE id = ?`, id).Scan(&curVersion); err != nil {
			return mapSQLiteErr("cas check llm provider", err)
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE llm_providers SET
				oauth_tokens_encrypted = ?, oauth_account_id = ?, oauth_expires_at = ?,
				oauth_version = oauth_version + 1
			WHERE id = ? AND oauth_version = ? AND oauth_tokens_encrypted = ?`,
			tokensEncrypted,
			accountID,
			nullableTimeToSQL(expiresAt),
			id,
			expectedVersion,
			expectedEncrypted,
		)
		if err != nil {
			return mapSQLiteErr("cas update llm provider oauth tokens", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("cas update llm provider oauth tokens rows affected: %w", err)
		}
		if affected == 0 {
			return fmt.Errorf("cas update llm provider oauth tokens: %w", ErrConflict)
		}
		newVersion = expectedVersion + 1
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newVersion, nil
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

// SetBatch atomically upserts multiple settings inside a single SQLite transaction (R-15).
func (r *sqliteSettingRepo) SetBatch(ctx context.Context, settings []*Setting) error {
	if len(settings) == 0 {
		return nil
	}
	for _, s := range settings {
		if s == nil || s.Key == "" {
			return fmt.Errorf("set settings batch: %w", ErrInvalidInput)
		}
	}
	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, s := range settings {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO settings (key, value_json, updated_at) VALUES (?, ?, ?)
				ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
				s.Key,
				s.ValueJSON,
				timeOrNowMillis(s.UpdatedAt),
			); err != nil {
				return mapSQLiteErr("set settings batch", err)
			}
		}
		return nil
	})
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

// --- AttachmentRepository ---

type sqliteAttachmentRepo struct {
	store *SQLiteStore
}

const attachmentSelectCols = `id, session_id, message_id, kind, mime_type, original_filename, storage_key, size_bytes, width, height, encoding, line_count, redaction_count, summary_json, sha256, created_at, bound_at`

func scanAttachment(scanner rowScanner) (*SessionAttachment, error) {
	var (
		a         SessionAttachment
		messageID sql.NullString
		kind      string
		createdAt int64
		boundAt   sql.NullInt64
	)
	err := scanner.Scan(
		&a.ID,
		&a.SessionID,
		&messageID,
		&kind,
		&a.MIMEType,
		&a.OriginalFilename,
		&a.StorageKey,
		&a.SizeBytes,
		&a.Width,
		&a.Height,
		&a.Encoding,
		&a.LineCount,
		&a.RedactionCount,
		&a.SummaryJSON,
		&a.SHA256,
		&createdAt,
		&boundAt,
	)
	if err != nil {
		return nil, err
	}
	a.MessageID = nullableStringFromSQL(messageID)
	a.Kind = AttachmentKind(kind)
	a.CreatedAt = time.UnixMilli(createdAt).UTC()
	a.BoundAt = nullableTimeFromSQL(boundAt)
	return &a, nil
}

func validateAttachmentFields(att *SessionAttachment, requireSessionID bool) error {
	if att == nil ||
		strings.TrimSpace(att.ID) == "" ||
		(requireSessionID && strings.TrimSpace(att.SessionID) == "") ||
		strings.TrimSpace(att.MIMEType) == "" ||
		strings.TrimSpace(att.StorageKey) == "" ||
		strings.TrimSpace(att.SHA256) == "" ||
		att.SizeBytes < 0 ||
		att.LineCount < 0 ||
		att.RedactionCount < 0 {
		return ErrInvalidInput
	}
	kind := att.Kind
	if kind == "" {
		kind = AttachmentKindImage
	}
	switch kind {
	case AttachmentKindImage:
		if att.Width <= 0 || att.Height <= 0 {
			return ErrInvalidInput
		}
	case AttachmentKindTextLog:
		if att.Width != 0 || att.Height != 0 {
			return ErrInvalidInput
		}
	default:
		return ErrInvalidInput
	}
	return nil
}

func validateAttachmentForCreate(att *SessionAttachment) error {
	if err := validateAttachmentFields(att, true); err != nil {
		return fmt.Errorf("create attachment: %w", err)
	}
	return nil
}

func insertAttachmentExec(ctx context.Context, exec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, att *SessionAttachment) error {
	kind := att.Kind
	if kind == "" {
		kind = AttachmentKindImage
	}
	_, err := exec.ExecContext(
		ctx,
		`INSERT INTO session_attachments (
			id, session_id, message_id, kind, mime_type, original_filename,
			storage_key, size_bytes, width, height, encoding, line_count,
			redaction_count, summary_json, sha256, created_at, bound_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		att.ID,
		att.SessionID,
		nullableStringToSQL(att.MessageID),
		string(kind),
		att.MIMEType,
		att.OriginalFilename,
		att.StorageKey,
		att.SizeBytes,
		att.Width,
		att.Height,
		att.Encoding,
		att.LineCount,
		att.RedactionCount,
		att.SummaryJSON,
		att.SHA256,
		timeOrNowMillis(att.CreatedAt),
		nullableTimeToSQL(att.BoundAt),
	)
	if err != nil {
		return mapSQLiteErr("create attachment", err)
	}
	return nil
}

func (r *sqliteAttachmentRepo) Create(ctx context.Context, att *SessionAttachment) error {
	if err := validateAttachmentForCreate(att); err != nil {
		return err
	}
	return insertAttachmentExec(ctx, r.store.db, att)
}

func (r *sqliteAttachmentRepo) CreateWithQuota(ctx context.Context, att *SessionAttachment, limits AttachmentQuotaLimits) error {
	if err := validateAttachmentForCreate(att); err != nil {
		return err
	}
	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var sessionExists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sessions WHERE id = ?`, att.SessionID).Scan(&sessionExists); err != nil {
			return fmt.Errorf("verify session exists for attachment: %w", err)
		}
		if sessionExists == 0 {
			return fmt.Errorf("create attachment session %q: %w", att.SessionID, ErrNotFound)
		}

		if limits.MaxPerSession > 0 {
			var sessionCount int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM session_attachments WHERE session_id = ?`, att.SessionID).Scan(&sessionCount); err != nil {
				return fmt.Errorf("count session attachments: %w", err)
			}
			if sessionCount >= limits.MaxPerSession {
				return fmt.Errorf("session %q attachments (%d >= %d): %w", att.SessionID, sessionCount, limits.MaxPerSession, ErrSessionQuotaExceeded)
			}
		}

		if limits.MaxTotalBytes > 0 {
			var globalBytes int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM session_attachments`).Scan(&globalBytes); err != nil {
				return fmt.Errorf("sum global attachment bytes: %w", err)
			}
			if globalBytes+att.SizeBytes > limits.MaxTotalBytes {
				return fmt.Errorf("global attachment bytes (%d + %d > %d): %w", globalBytes, att.SizeBytes, limits.MaxTotalBytes, ErrStorageQuotaExceeded)
			}
		}

		return insertAttachmentExec(ctx, tx, att)
	})
}

func (r *sqliteAttachmentRepo) GetByID(ctx context.Context, id string) (*SessionAttachment, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("get attachment: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+attachmentSelectCols+` FROM session_attachments WHERE id = ?`,
		id,
	)
	att, err := scanAttachment(row)
	if err != nil {
		return nil, mapSQLiteErr("get attachment", err)
	}
	return att, nil
}

func (r *sqliteAttachmentRepo) ListBySession(ctx context.Context, sessionID string) ([]*SessionAttachment, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("list attachments by session: %w", ErrInvalidInput)
	}
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+attachmentSelectCols+` FROM session_attachments WHERE session_id = ? ORDER BY created_at ASC, id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list attachments by session: %w", err)
	}
	defer rows.Close()

	var result []*SessionAttachment
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			return nil, fmt.Errorf("scan attachment: %w", err)
		}
		result = append(result, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate attachments: %w", err)
	}
	return result, nil
}

func (r *sqliteAttachmentRepo) ListByIDs(ctx context.Context, sessionID string, ids []string) ([]*SessionAttachment, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("list attachments by ids: %w", ErrInvalidInput)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, sessionID)
	for i, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("list attachments by ids: empty id: %w", ErrInvalidInput)
		}
		placeholders[i] = "?"
		args = append(args, id)
	}

	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+attachmentSelectCols+` FROM session_attachments WHERE session_id = ? AND id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("list attachments by ids: %w", err)
	}
	defer rows.Close()

	byID := make(map[string]*SessionAttachment, len(ids))
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			return nil, fmt.Errorf("scan attachment by id: %w", err)
		}
		byID[att.ID] = att
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate attachments by ids: %w", err)
	}

	ordered := make([]*SessionAttachment, 0, len(byID))
	for _, id := range ids {
		if att, ok := byID[id]; ok {
			ordered = append(ordered, att)
		}
	}
	return ordered, nil
}

func (r *sqliteAttachmentRepo) CreateMessageWithAttachments(
	ctx context.Context,
	msg *Message,
	attachmentIDs []string,
	boundAt time.Time,
) ([]*SessionAttachment, error) {
	if msg == nil || strings.TrimSpace(msg.ID) == "" || strings.TrimSpace(msg.SessionID) == "" || msg.Role == "" {
		return nil, fmt.Errorf("create message with attachments: %w", ErrInvalidInput)
	}

	seen := make(map[string]struct{}, len(attachmentIDs))
	for _, id := range attachmentIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" || trimmed != id {
			return nil, fmt.Errorf("create message with attachments: invalid attachment id %q: %w", id, ErrInvalidInput)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("create message with attachments: duplicate attachment id %q: %w", id, ErrInvalidInput)
		}
		seen[id] = struct{}{}
	}

	if boundAt.IsZero() {
		boundAt = time.Now().UTC()
	} else {
		boundAt = boundAt.UTC()
	}
	boundMS := boundAt.UnixMilli()

	var bound []*SessionAttachment
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var sessionExists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sessions WHERE id = ?`, msg.SessionID).Scan(&sessionExists); err != nil {
			return fmt.Errorf("verify session exists: %w", err)
		}
		if sessionExists == 0 {
			return fmt.Errorf("create message with attachments session %q: %w", msg.SessionID, ErrNotFound)
		}

		// Verify all requested attachments exist, belong to msg.SessionID, and are unbound drafts.
		loaded := make([]*SessionAttachment, 0, len(attachmentIDs))
		for _, attID := range attachmentIDs {
			row := tx.QueryRowContext(
				ctx,
				`SELECT `+attachmentSelectCols+` FROM session_attachments WHERE id = ? AND session_id = ?`,
				attID,
				msg.SessionID,
			)
			att, scanErr := scanAttachment(row)
			if scanErr != nil {
				return mapSQLiteErr("load attachment for binding", scanErr)
			}
			if att.MessageID != nil {
				return fmt.Errorf("attachment %q already bound to %q: %w", att.ID, *att.MessageID, ErrAttachmentBound)
			}
			loaded = append(loaded, att)
		}

		// Persist message row with monotonic per-session seq.
		var assignedSeq int64
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE session_id = ?`,
			msg.SessionID,
		).Scan(&assignedSeq); err != nil {
			return fmt.Errorf("allocate message seq: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO messages (id, session_id, role, content, tool_calls_json, blocks_json, seq, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.ID,
			msg.SessionID,
			string(msg.Role),
			msg.Content,
			defaultIfEmpty(msg.ToolCallsJSON, "[]"),
			msg.BlocksJSON,
			assignedSeq,
			timeOrNowMillis(msg.CreatedAt),
		); err != nil {
			return mapSQLiteErr("insert message", err)
		}
		msg.Seq = assignedSeq

		// Atomically bind every attachment to msg.ID.
		msgIDCopy := msg.ID
		boundTimeCopy := boundAt
		for _, att := range loaded {
			res, err := tx.ExecContext(
				ctx,
				`UPDATE session_attachments
				SET message_id = ?, bound_at = ?
				WHERE id = ? AND session_id = ? AND message_id IS NULL`,
				msg.ID,
				boundMS,
				att.ID,
				msg.SessionID,
			)
			if err != nil {
				return mapSQLiteErr("bind attachment to message", err)
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("bind attachment rows affected: %w", err)
			}
			if affected != 1 {
				return fmt.Errorf("attachment %q bind conflict: %w", att.ID, ErrAttachmentBound)
			}
			att.MessageID = &msgIDCopy
			att.BoundAt = &boundTimeCopy
		}

		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, boundMS, msg.SessionID); err != nil {
			return fmt.Errorf("touch session updated_at: %w", err)
		}

		bound = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return bound, nil
}

func (r *sqliteAttachmentRepo) DeleteDraft(ctx context.Context, sessionID, id string) (*SessionAttachment, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("delete draft attachment: %w", ErrInvalidInput)
	}
	var deleted *SessionAttachment
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT `+attachmentSelectCols+` FROM session_attachments WHERE id = ? AND session_id = ?`,
			id,
			sessionID,
		)
		att, scanErr := scanAttachment(row)
		if scanErr != nil {
			return mapSQLiteErr("load draft attachment", scanErr)
		}
		if att.MessageID != nil {
			return fmt.Errorf("delete attachment %q bound to %q: %w", att.ID, *att.MessageID, ErrAttachmentBound)
		}

		res, err := tx.ExecContext(
			ctx,
			`DELETE FROM session_attachments WHERE id = ? AND session_id = ? AND message_id IS NULL`,
			id,
			sessionID,
		)
		if err != nil {
			return mapSQLiteErr("delete draft attachment", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete draft attachment rows affected: %w", err)
		}
		if affected != 1 {
			return fmt.Errorf("delete draft attachment %q: %w", id, ErrAttachmentBound)
		}
		deleted = att
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

func (r *sqliteAttachmentRepo) DeleteDraftByID(ctx context.Context, id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, fmt.Errorf("delete draft attachment by id: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`DELETE FROM session_attachments WHERE id = ? AND message_id IS NULL`,
		id,
	)
	if err != nil {
		return false, mapSQLiteErr("delete draft attachment by id", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete draft attachment by id rows affected: %w", err)
	}
	return affected > 0, nil
}

func (r *sqliteAttachmentRepo) ListExpiredDrafts(ctx context.Context, cutoff time.Time, limit int) ([]*SessionAttachment, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+attachmentSelectCols+`
		FROM session_attachments
		WHERE message_id IS NULL AND created_at < ?
		ORDER BY created_at ASC, id ASC
		LIMIT ?`,
		cutoff.UTC().UnixMilli(),
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list expired draft attachments: %w", err)
	}
	defer rows.Close()

	var result []*SessionAttachment
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			return nil, fmt.Errorf("scan expired draft attachment: %w", err)
		}
		result = append(result, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired draft attachments: %w", err)
	}
	return result, nil
}

func (r *sqliteAttachmentRepo) DeleteByIDs(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`DELETE FROM session_attachments WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return 0, mapSQLiteErr("delete attachments by ids", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete attachments by ids rows affected: %w", err)
	}
	return affected, nil
}

func (r *sqliteAttachmentRepo) SessionStats(ctx context.Context, sessionID string) (int, int64, error) {
	if strings.TrimSpace(sessionID) == "" {
		return 0, 0, fmt.Errorf("session attachment stats: %w", ErrInvalidInput)
	}
	var (
		count      int
		totalBytes int64
	)
	err := r.store.db.QueryRowContext(
		ctx,
		`SELECT COUNT(1), COALESCE(SUM(size_bytes), 0) FROM session_attachments WHERE session_id = ?`,
		sessionID,
	).Scan(&count, &totalBytes)
	if err != nil {
		return 0, 0, fmt.Errorf("session attachment stats: %w", err)
	}
	return count, totalBytes, nil
}

func (r *sqliteAttachmentRepo) GlobalTotalBytes(ctx context.Context) (int64, error) {
	var totalBytes int64
	if err := r.store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM session_attachments`).Scan(&totalBytes); err != nil {
		return 0, fmt.Errorf("global attachment total bytes: %w", err)
	}
	return totalBytes, nil
}

type sqliteRevokedTokenRepo struct {
	store *SQLiteStore
}

func (r *sqliteRevokedTokenRepo) Revoke(ctx context.Context, jti string, expiresAt, revokedAt time.Time) error {
	jti = strings.TrimSpace(jti)
	if jti == "" {
		return fmt.Errorf("revoke jti: %w", ErrInvalidInput)
	}
	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT OR REPLACE INTO revoked_jtis (jti, expires_at, revoked_at) VALUES (?, ?, ?)`,
		jti,
		expiresAt.UTC().UnixMilli(),
		timeOrNowMillis(revokedAt),
	)
	if err != nil {
		return mapSQLiteErr("revoke jti", err)
	}
	return nil
}

func (r *sqliteRevokedTokenRepo) ListActive(ctx context.Context, now time.Time) (map[string]time.Time, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT jti, expires_at FROM revoked_jtis WHERE expires_at > ?`,
		timeOrNowMillis(now),
	)
	if err != nil {
		return nil, fmt.Errorf("list active revoked jtis: %w", err)
	}
	defer rows.Close()

	out := make(map[string]time.Time)
	for rows.Next() {
		var (
			jti       string
			expiresMs int64
		)
		if err := rows.Scan(&jti, &expiresMs); err != nil {
			return nil, fmt.Errorf("scan revoked jti: %w", err)
		}
		out[jti] = time.UnixMilli(expiresMs).UTC()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate revoked jtis: %w", err)
	}
	return out, nil
}

func (r *sqliteRevokedTokenRepo) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	res, err := r.store.db.ExecContext(
		ctx,
		`DELETE FROM revoked_jtis WHERE expires_at <= ?`,
		timeOrNowMillis(now),
	)
	if err != nil {
		return 0, fmt.Errorf("delete expired revoked jtis: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired revoked jtis rows affected: %w", err)
	}
	return affected, nil
}

// --- ServiceTokenRepository ---

type sqliteServiceTokenRepo struct {
	store *SQLiteStore
}

const serviceTokenSelectColumns = `
	id, name, actor_label, token_hash, token_prefix, node_scope_json,
	max_risk_level, l2_approval_policy, capabilities_json, allowed_cidrs,
	expires_at, revoked_at, last_used_at, last_used_ip, created_by, created_at`

func scanServiceToken(scanner rowScanner) (*ServiceToken, error) {
	var (
		t           ServiceToken
		maxRisk     string
		l2Policy    string
		expiresAt   int64
		revokedAt   sql.NullInt64
		lastUsedAt  sql.NullInt64
		createdAt   int64
	)
	err := scanner.Scan(
		&t.ID,
		&t.Name,
		&t.ActorLabel,
		&t.TokenHash,
		&t.TokenPrefix,
		&t.NodeScopeJSON,
		&maxRisk,
		&l2Policy,
		&t.CapabilitiesJSON,
		&t.AllowedCIDRs,
		&expiresAt,
		&revokedAt,
		&lastUsedAt,
		&t.LastUsedIP,
		&t.CreatedBy,
		&createdAt,
	)
	if err != nil {
		return nil, err
	}
	t.MaxRiskLevel = RiskLevel(maxRisk)
	t.L2ApprovalPolicy = L2ApprovalPolicy(l2Policy)
	t.ExpiresAt = time.UnixMilli(expiresAt).UTC()
	t.RevokedAt = nullableTimeFromSQL(revokedAt)
	t.LastUsedAt = nullableTimeFromSQL(lastUsedAt)
	t.CreatedAt = time.UnixMilli(createdAt).UTC()
	return &t, nil
}

func (r *sqliteServiceTokenRepo) Create(ctx context.Context, token *ServiceToken) error {
	if token == nil ||
		strings.TrimSpace(token.ID) == "" ||
		strings.TrimSpace(token.Name) == "" ||
		strings.TrimSpace(token.ActorLabel) == "" ||
		strings.TrimSpace(token.TokenHash) == "" ||
		strings.TrimSpace(token.TokenPrefix) == "" ||
		strings.TrimSpace(token.CreatedBy) == "" ||
		token.ExpiresAt.IsZero() {
		return fmt.Errorf("create service token: %w", ErrInvalidInput)
	}
	maxRisk := token.MaxRiskLevel
	if maxRisk == "" {
		maxRisk = RiskLevelL1
	}
	if maxRisk != RiskLevelL1 && maxRisk != RiskLevelL2 {
		return fmt.Errorf("create service token: invalid max_risk_level %q: %w", maxRisk, ErrInvalidInput)
	}
	policy := token.L2ApprovalPolicy
	if policy == "" {
		policy = L2ApprovalPolicyAPISOOB
	}
	if !policy.IsValid() {
		return fmt.Errorf("create service token: invalid l2_approval_policy %q: %w", policy, ErrInvalidInput)
	}
	if maxRisk == RiskLevelL1 && policy != L2ApprovalPolicyAPISOOB {
		return fmt.Errorf("create service token: L1 token cannot use %q policy: %w", policy, ErrInvalidInput)
	}

	nodeScopeJSON := defaultIfEmpty(strings.TrimSpace(token.NodeScopeJSON), "[]")
	capsJSON := defaultIfEmpty(strings.TrimSpace(token.CapabilitiesJSON), "[]")
	if !json.Valid([]byte(nodeScopeJSON)) || !json.Valid([]byte(capsJSON)) {
		return fmt.Errorf("create service token: invalid scope or capabilities json: %w", ErrInvalidInput)
	}

	createdAt := timeOrNowMillis(token.CreatedAt)
	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO service_tokens (
			id, name, actor_label, token_hash, token_prefix, node_scope_json,
			max_risk_level, l2_approval_policy, capabilities_json, allowed_cidrs,
			expires_at, revoked_at, last_used_at, last_used_ip, created_by, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		token.ID,
		token.Name,
		token.ActorLabel,
		strings.ToLower(strings.TrimSpace(token.TokenHash)),
		token.TokenPrefix,
		nodeScopeJSON,
		string(maxRisk),
		string(policy),
		capsJSON,
		strings.TrimSpace(token.AllowedCIDRs),
		token.ExpiresAt.UTC().UnixMilli(),
		nullableTimeToSQL(token.RevokedAt),
		nullableTimeToSQL(token.LastUsedAt),
		strings.TrimSpace(token.LastUsedIP),
		token.CreatedBy,
		createdAt,
	)
	if err != nil {
		return mapSQLiteErr("create service token", err)
	}
	return nil
}

func (r *sqliteServiceTokenRepo) GetByID(ctx context.Context, id string) (*ServiceToken, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("get service token by id: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+serviceTokenSelectColumns+` FROM service_tokens WHERE id = ?`,
		id,
	)
	tok, err := scanServiceToken(row)
	if err != nil {
		return nil, mapSQLiteErr("get service token by id", err)
	}
	return tok, nil
}

func (r *sqliteServiceTokenRepo) GetByHash(ctx context.Context, tokenHash string) (*ServiceToken, error) {
	tokenHash = strings.ToLower(strings.TrimSpace(tokenHash))
	if tokenHash == "" {
		return nil, fmt.Errorf("get service token by hash: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+serviceTokenSelectColumns+` FROM service_tokens WHERE token_hash = ?`,
		tokenHash,
	)
	tok, err := scanServiceToken(row)
	if err != nil {
		return nil, mapSQLiteErr("get service token by hash", err)
	}
	return tok, nil
}

func (r *sqliteServiceTokenRepo) List(ctx context.Context) ([]*ServiceToken, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+serviceTokenSelectColumns+` FROM service_tokens ORDER BY created_at DESC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list service tokens: %w", err)
	}
	defer rows.Close()

	result := make([]*ServiceToken, 0)
	for rows.Next() {
		tok, scanErr := scanServiceToken(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan service token: %w", scanErr)
		}
		result = append(result, tok)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate service tokens: %w", err)
	}
	return result, nil
}

func (r *sqliteServiceTokenRepo) Revoke(ctx context.Context, id string, revokedAt time.Time) (int64, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return 0, fmt.Errorf("revoke service token: %w", ErrInvalidInput)
	}

	var canceledCount int64
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var existingRevoked sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT revoked_at FROM service_tokens WHERE id = ?`, id).Scan(&existingRevoked); err != nil {
			return mapSQLiteErr("revoke service token", err)
		}

		revokedMS := timeOrNowMillis(revokedAt)
		if !existingRevoked.Valid {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE service_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
				revokedMS,
				id,
			); err != nil {
				return fmt.Errorf("mark service token revoked: %w", err)
			}
		}

		res, err := tx.ExecContext(
			ctx,
			`UPDATE external_executions
			 SET status = 'canceled',
			     reject_reason = 'token_revoked',
			     finished_at = ?
			 WHERE service_token_id = ? AND status = 'pending_approval'`,
			revokedMS,
			id,
		)
		if err != nil {
			return fmt.Errorf("cancel pending approvals for revoked token: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("cancel pending approvals rows affected: %w", err)
		}
		canceledCount = affected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return canceledCount, nil
}

func (r *sqliteServiceTokenRepo) TouchLastUsed(ctx context.Context, id string, usedAt time.Time, ip string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("touch service token last used: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE service_tokens SET last_used_at = ?, last_used_ip = ? WHERE id = ?`,
		timeOrNowMillis(usedAt),
		strings.TrimSpace(ip),
		id,
	)
	if err != nil {
		return mapSQLiteErr("touch service token last used", err)
	}
	return ensureRowsAffected(res, "touch service token last used")
}

func (r *sqliteServiceTokenRepo) RemoveNodeFromScopes(ctx context.Context, nodeID string) (int64, error) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return 0, fmt.Errorf("remove node from service token scopes: %w", ErrInvalidInput)
	}
	var updated int64
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		n, txErr := removeNodeFromServiceTokenScopesTx(ctx, tx, nodeID)
		if txErr != nil {
			return txErr
		}
		updated = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return updated, nil
}

func removeNodeFromServiceTokenScopesTx(ctx context.Context, tx *sql.Tx, nodeID string) (int64, error) {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, node_scope_json FROM service_tokens WHERE revoked_at IS NULL`,
	)
	if err != nil {
		return 0, fmt.Errorf("select active service tokens for scope pruning: %w", err)
	}

	type pendingUpdate struct {
		id        string
		scopeJSON string
	}
	var updates []pendingUpdate

	for rows.Next() {
		var id, rawScope string
		if scanErr := rows.Scan(&id, &rawScope); scanErr != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan service token scope: %w", scanErr)
		}
		scopeIDs := decodeStringSliceJSON(rawScope)
		filtered := make([]string, 0, len(scopeIDs))
		removed := false
		for _, candidate := range scopeIDs {
			if candidate == nodeID {
				removed = true
				continue
			}
			filtered = append(filtered, candidate)
		}
		if !removed {
			continue
		}
		encoded, marshalErr := json.Marshal(filtered)
		if marshalErr != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("marshal pruned node_scope_json for token %q: %w", id, marshalErr)
		}
		updates = append(updates, pendingUpdate{
			id:        id,
			scopeJSON: string(encoded),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate active service tokens for scope pruning: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close active service tokens rows: %w", err)
	}

	for _, u := range updates {
		if _, execErr := tx.ExecContext(
			ctx,
			`UPDATE service_tokens SET node_scope_json = ? WHERE id = ?`,
			u.scopeJSON,
			u.id,
		); execErr != nil {
			return 0, fmt.Errorf("update pruned node_scope_json for token %q: %w", u.id, execErr)
		}
	}
	return int64(len(updates)), nil
}

// --- ExternalExecutionRepository ---

type sqliteExternalExecutionRepo struct {
	store *SQLiteStore
}

const externalExecutionSelectColumns = `
	id, origin_kind, service_token_id, actor_label, tool_name, idempotency_key,
	node_id, command, command_sha256, reason, risk_level, guard_rule, guard_reason,
	approval_mode, status, approval_expires_at, approved_by, approved_at, reject_reason,
	exit_code, output_text, output_truncated, duration_ms, started_at, finished_at, created_at`

func scanExternalExecution(scanner rowScanner) (*ExternalExecution, error) {
	var (
		e                 ExternalExecution
		originKind        string
		toolName          string
		riskLevel         string
		approvalMode      string
		status            string
		approvalExpiresAt sql.NullInt64
		approvedAt        sql.NullInt64
		exitCode          sql.NullInt64
		outputTruncated   int
		startedAt         sql.NullInt64
		finishedAt        sql.NullInt64
		createdAt         int64
	)
	err := scanner.Scan(
		&e.ID,
		&originKind,
		&e.ServiceTokenID,
		&e.ActorLabel,
		&toolName,
		&e.IdempotencyKey,
		&e.NodeID,
		&e.Command,
		&e.CommandSHA256,
		&e.Reason,
		&riskLevel,
		&e.GuardRule,
		&e.GuardReason,
		&approvalMode,
		&status,
		&approvalExpiresAt,
		&e.ApprovedBy,
		&approvedAt,
		&e.RejectReason,
		&exitCode,
		&e.OutputText,
		&outputTruncated,
		&e.DurationMS,
		&startedAt,
		&finishedAt,
		&createdAt,
	)
	if err != nil {
		return nil, err
	}
	e.OriginKind = ExternalOriginKind(originKind)
	e.ToolName = ExternalToolName(toolName)
	e.RiskLevel = RiskLevel(riskLevel)
	e.ApprovalMode = ExternalApprovalMode(approvalMode)
	e.Status = ExternalExecutionStatus(status)
	e.ApprovalExpiresAt = nullableTimeFromSQL(approvalExpiresAt)
	e.ApprovedAt = nullableTimeFromSQL(approvedAt)
	e.ExitCode = nullableIntFromSQL(exitCode)
	e.OutputTruncated = outputTruncated != 0
	e.StartedAt = nullableTimeFromSQL(startedAt)
	e.FinishedAt = nullableTimeFromSQL(finishedAt)
	e.CreatedAt = time.UnixMilli(createdAt).UTC()
	return &e, nil
}

func (r *sqliteExternalExecutionRepo) Create(ctx context.Context, exec *ExternalExecution) error {
	if exec == nil ||
		strings.TrimSpace(exec.ID) == "" ||
		strings.TrimSpace(exec.ServiceTokenID) == "" ||
		strings.TrimSpace(exec.ActorLabel) == "" ||
		strings.TrimSpace(exec.NodeID) == "" ||
		exec.Command == "" ||
		strings.TrimSpace(exec.CommandSHA256) == "" ||
		!exec.OriginKind.IsValid() ||
		!exec.ToolName.IsValid() ||
		(exec.RiskLevel != RiskLevelL1 && exec.RiskLevel != RiskLevelL2 && exec.RiskLevel != RiskLevelL3) ||
		!exec.ApprovalMode.IsValid() ||
		!exec.Status.IsValid() {
		return fmt.Errorf("create external execution: %w", ErrInvalidInput)
	}

	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO external_executions (
			id, origin_kind, service_token_id, actor_label, tool_name, idempotency_key,
			node_id, command, command_sha256, reason, risk_level, guard_rule, guard_reason,
			approval_mode, status, approval_expires_at, approved_by, approved_at, reject_reason,
			exit_code, output_text, output_truncated, duration_ms, started_at, finished_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		exec.ID,
		string(exec.OriginKind),
		exec.ServiceTokenID,
		exec.ActorLabel,
		string(exec.ToolName),
		exec.IdempotencyKey,
		exec.NodeID,
		exec.Command,
		exec.CommandSHA256,
		exec.Reason,
		string(exec.RiskLevel),
		exec.GuardRule,
		exec.GuardReason,
		string(exec.ApprovalMode),
		string(exec.Status),
		nullableTimeToSQL(exec.ApprovalExpiresAt),
		exec.ApprovedBy,
		nullableTimeToSQL(exec.ApprovedAt),
		exec.RejectReason,
		nullableIntToSQL(exec.ExitCode),
		exec.OutputText,
		boolToSQL(exec.OutputTruncated),
		exec.DurationMS,
		nullableTimeToSQL(exec.StartedAt),
		nullableTimeToSQL(exec.FinishedAt),
		timeOrNowMillis(exec.CreatedAt),
	)
	if err != nil {
		return mapSQLiteErr("create external execution", err)
	}
	return nil
}

func (r *sqliteExternalExecutionRepo) GetByID(ctx context.Context, id string) (*ExternalExecution, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("get external execution by id: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+externalExecutionSelectColumns+` FROM external_executions WHERE id = ?`,
		id,
	)
	exec, err := scanExternalExecution(row)
	if err != nil {
		return nil, mapSQLiteErr("get external execution by id", err)
	}
	return exec, nil
}

func (r *sqliteExternalExecutionRepo) GetByIdempotencyKey(ctx context.Context, serviceTokenID, idempotencyKey string) (*ExternalExecution, error) {
	serviceTokenID = strings.TrimSpace(serviceTokenID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if serviceTokenID == "" || idempotencyKey == "" {
		return nil, fmt.Errorf("get external execution by idempotency key: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+externalExecutionSelectColumns+`
		 FROM external_executions
		 WHERE service_token_id = ? AND idempotency_key = ?`,
		serviceTokenID,
		idempotencyKey,
	)
	exec, err := scanExternalExecution(row)
	if err != nil {
		return nil, mapSQLiteErr("get external execution by idempotency key", err)
	}
	return exec, nil
}

func (r *sqliteExternalExecutionRepo) List(ctx context.Context, filter ExternalExecutionFilter) ([]*ExternalExecution, int, error) {
	var (
		clauses []string
		args    []any
	)
	if v := strings.TrimSpace(filter.ServiceTokenID); v != "" {
		clauses = append(clauses, "service_token_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.NodeID); v != "" {
		clauses = append(clauses, "node_id = ?")
		args = append(args, v)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, string(filter.Status))
	}
	if len(filter.Statuses) > 0 {
		placeholders := make([]string, len(filter.Statuses))
		for i, st := range filter.Statuses {
			placeholders[i] = "?"
			args = append(args, string(st))
		}
		clauses = append(clauses, "status IN ("+strings.Join(placeholders, ",")+")")
	}
	if filter.RiskLevel != "" {
		clauses = append(clauses, "risk_level = ?")
		args = append(args, string(filter.RiskLevel))
	}
	if filter.ApprovalMode != "" {
		clauses = append(clauses, "approval_mode = ?")
		args = append(args, string(filter.ApprovalMode))
	}
	if filter.OriginKind != "" {
		clauses = append(clauses, "origin_kind = ?")
		args = append(args, string(filter.OriginKind))
	}
	if filter.ToolName != "" {
		clauses = append(clauses, "tool_name = ?")
		args = append(args, string(filter.ToolName))
	}
	if q := strings.TrimSpace(filter.CommandQuery); q != "" {
		clauses = append(clauses, `command LIKE ? ESCAPE '\'`)
		args = append(args, EscapeLikePattern(q))
	}
	if filter.From != nil {
		clauses = append(clauses, "created_at >= ?")
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		clauses = append(clauses, "created_at <= ?")
		args = append(args, filter.To.UTC().UnixMilli())
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	q := r.store.queryer(ctx)
	var total int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(1) FROM external_executions`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count external executions: %w", err)
	}
	if total == 0 {
		return []*ExternalExecution{}, 0, nil
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	querySQL := `SELECT ` + externalExecutionSelectColumns + ` FROM external_executions` + whereSQL + ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any(nil), args...), limit, offset)

	rows, err := q.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list external executions: %w", err)
	}
	defer rows.Close()

	result := make([]*ExternalExecution, 0, minInt(limit, total))
	for rows.Next() {
		exec, scanErr := scanExternalExecution(rows)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("scan external execution: %w", scanErr)
		}
		result = append(result, exec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate external executions: %w", err)
	}
	return result, total, nil
}

func (r *sqliteExternalExecutionRepo) CountPendingApprovals(ctx context.Context, now time.Time) (int, error) {
	nowMS := timeOrNowMillis(now)
	var count int
	err := r.store.db.QueryRowContext(
		ctx,
		`SELECT COUNT(1)
		 FROM external_executions
		 WHERE status = 'pending_approval'
		   AND (approval_expires_at IS NULL OR approval_expires_at > ?)`,
		nowMS,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count pending external approvals: %w", err)
	}
	return count, nil
}

func (r *sqliteExternalExecutionRepo) TransitionPendingToRunning(
	ctx context.Context,
	id, approvedBy string,
	now time.Time,
	verifyFn func(exec *ExternalExecution, token *ServiceToken) error,
) (*ExternalExecution, error) {
	id = strings.TrimSpace(id)
	approvedBy = strings.TrimSpace(approvedBy)
	if id == "" || approvedBy == "" {
		return nil, fmt.Errorf("transition external execution to running: %w", ErrInvalidInput)
	}

	nowUTC := now.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	nowMS := nowUTC.UnixMilli()

	var updated *ExternalExecution
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT `+externalExecutionSelectColumns+` FROM external_executions WHERE id = ?`,
			id,
		)
		exec, err := scanExternalExecution(row)
		if err != nil {
			return mapSQLiteErr("load external execution for approval", err)
		}
		if exec.Status != ExternalExecStatusPendingApproval {
			return fmt.Errorf("approve external execution %q (status=%s): %w", id, exec.Status, ErrApprovalNotPending)
		}
		if exec.ApprovalExpiresAt != nil && !exec.ApprovalExpiresAt.After(nowUTC) {
			return fmt.Errorf("approve external execution %q: %w", id, ErrApprovalExpired)
		}

		tokRow := tx.QueryRowContext(
			ctx,
			`SELECT `+serviceTokenSelectColumns+` FROM service_tokens WHERE id = ?`,
			exec.ServiceTokenID,
		)
		token, err := scanServiceToken(tokRow)
		if err != nil {
			return mapSQLiteErr("load service token for approval", err)
		}
		if token.RevokedAt != nil {
			return fmt.Errorf("approve external execution %q (token=%s): %w", id, token.ID, ErrServiceTokenRevoked)
		}
		if !token.ExpiresAt.After(nowUTC) {
			return fmt.Errorf("approve external execution %q (token=%s): %w", id, token.ID, ErrServiceTokenExpired)
		}
		if !token.HasNodeInScope(exec.NodeID) {
			return fmt.Errorf("approve external execution %q (node=%s): %w", id, exec.NodeID, ErrScopeForbidden)
		}

		if verifyFn != nil {
			if err := verifyFn(exec, token); err != nil {
				return err
			}
		}

		res, err := tx.ExecContext(
			ctx,
			`UPDATE external_executions
			 SET status = 'running',
			     approved_by = ?,
			     approved_at = ?,
			     started_at = ?
			 WHERE id = ?
			   AND status = 'pending_approval'
			   AND (approval_expires_at IS NULL OR approval_expires_at > ?)`,
			approvedBy,
			nowMS,
			nowMS,
			id,
			nowMS,
		)
		if err != nil {
			return mapSQLiteErr("transition external execution to running", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("transition external execution to running rows affected: %w", err)
		}
		if affected == 0 {
			return fmt.Errorf("approve external execution %q: %w", id, ErrApprovalNotPending)
		}

		ts := time.UnixMilli(nowMS).UTC()
		exec.Status = ExternalExecStatusRunning
		exec.ApprovedBy = approvedBy
		exec.ApprovedAt = &ts
		exec.StartedAt = &ts
		updated = exec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *sqliteExternalExecutionRepo) TransitionPendingToRejected(ctx context.Context, id, reason string, now time.Time) (*ExternalExecution, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("reject external execution: %w", ErrInvalidInput)
	}
	nowUTC := now.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	nowMS := nowUTC.UnixMilli()

	var updated *ExternalExecution
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE external_executions
			 SET status = 'rejected',
			     reject_reason = ?,
			     finished_at = ?
			 WHERE id = ?
			   AND status = 'pending_approval'
			   AND (approval_expires_at IS NULL OR approval_expires_at > ?)`,
			strings.TrimSpace(reason),
			nowMS,
			id,
			nowMS,
		)
		if err != nil {
			return mapSQLiteErr("reject external execution", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reject external execution rows affected: %w", err)
		}
		if affected == 0 {
			var (
				curStatus string
				expAt     sql.NullInt64
			)
			scanErr := tx.QueryRowContext(
				ctx,
				`SELECT status, approval_expires_at FROM external_executions WHERE id = ?`,
				id,
			).Scan(&curStatus, &expAt)
			if scanErr != nil {
				return mapSQLiteErr("reject external execution", scanErr)
			}
			if ExternalExecutionStatus(curStatus) == ExternalExecStatusPendingApproval && expAt.Valid && expAt.Int64 <= nowMS {
				return fmt.Errorf("reject external execution %q: %w", id, ErrApprovalExpired)
			}
			return fmt.Errorf("reject external execution %q (status=%s): %w", id, curStatus, ErrApprovalNotPending)
		}

		row := tx.QueryRowContext(
			ctx,
			`SELECT `+externalExecutionSelectColumns+` FROM external_executions WHERE id = ?`,
			id,
		)
		exec, scanErr := scanExternalExecution(row)
		if scanErr != nil {
			return mapSQLiteErr("reload rejected external execution", scanErr)
		}
		updated = exec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *sqliteExternalExecutionRepo) TransitionToCanceled(ctx context.Context, id, reason string, now time.Time) (*ExternalExecution, ExternalExecutionStatus, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, "", fmt.Errorf("cancel external execution: %w", ErrInvalidInput)
	}
	nowMS := timeOrNowMillis(now)

	var (
		updated    *ExternalExecution
		prevStatus ExternalExecutionStatus
	)
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT `+externalExecutionSelectColumns+` FROM external_executions WHERE id = ?`,
			id,
		)
		exec, err := scanExternalExecution(row)
		if err != nil {
			return mapSQLiteErr("load external execution for cancel", err)
		}
		prevStatus = exec.Status
		if exec.Status != ExternalExecStatusPendingApproval && exec.Status != ExternalExecStatusRunning {
			return fmt.Errorf("cancel external execution %q (status=%s): %w", id, exec.Status, ErrConflict)
		}

		trimmedReason := strings.TrimSpace(reason)
		res, err := tx.ExecContext(
			ctx,
			`UPDATE external_executions
			 SET status = 'canceled',
			     reject_reason = ?,
			     finished_at = ?
			 WHERE id = ? AND status IN ('pending_approval', 'running')`,
			trimmedReason,
			nowMS,
			id,
		)
		if err != nil {
			return mapSQLiteErr("cancel external execution", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("cancel external execution rows affected: %w", err)
		}
		if affected == 0 {
			return fmt.Errorf("cancel external execution %q: %w", id, ErrConflict)
		}

		ts := time.UnixMilli(nowMS).UTC()
		exec.Status = ExternalExecStatusCanceled
		exec.RejectReason = trimmedReason
		exec.FinishedAt = &ts
		updated = exec
		return nil
	})
	if err != nil {
		return nil, prevStatus, err
	}
	return updated, prevStatus, nil
}

func (r *sqliteExternalExecutionRepo) MarkRunningResult(ctx context.Context, id string, result ExternalExecutionResult) (*ExternalExecution, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("mark external execution result: %w", ErrInvalidInput)
	}
	switch result.Status {
	case ExternalExecStatusCompleted, ExternalExecStatusFailed, ExternalExecStatusCanceled:
	default:
		return nil, fmt.Errorf("mark external execution result: invalid terminal status %q: %w", result.Status, ErrInvalidInput)
	}

	finishedMS := timeOrNowMillis(result.FinishedAt)
	trimmedReason := strings.TrimSpace(result.RejectReason)

	var updated *ExternalExecution
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE external_executions
			 SET status = ?,
			     exit_code = ?,
			     output_text = ?,
			     output_truncated = ?,
			     duration_ms = ?,
			     reject_reason = CASE WHEN ? != '' THEN ? ELSE reject_reason END,
			     finished_at = ?
			 WHERE id = ? AND status = 'running'`,
			string(result.Status),
			nullableIntToSQL(result.ExitCode),
			result.OutputText,
			boolToSQL(result.OutputTruncated),
			result.DurationMS,
			trimmedReason,
			trimmedReason,
			finishedMS,
			id,
		)
		if err != nil {
			return mapSQLiteErr("mark external execution result", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("mark external execution result rows affected: %w", err)
		}
		if affected == 0 {
			var curStatus string
			scanErr := tx.QueryRowContext(
				ctx,
				`SELECT status FROM external_executions WHERE id = ?`,
				id,
			).Scan(&curStatus)
			if scanErr != nil {
				if errors.Is(scanErr, sql.ErrNoRows) {
					return mapSQLiteErr("mark external execution result", scanErr)
				}
				return fmt.Errorf("check external execution status: %w", scanErr)
			}
			return fmt.Errorf("mark external execution %q result (status=%s): %w", id, curStatus, ErrConflict)
		}

		row := tx.QueryRowContext(
			ctx,
			`SELECT `+externalExecutionSelectColumns+` FROM external_executions WHERE id = ?`,
			id,
		)
		exec, scanErr := scanExternalExecution(row)
		if scanErr != nil {
			return mapSQLiteErr("reload external execution result", scanErr)
		}
		updated = exec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *sqliteExternalExecutionRepo) ExpirePendingBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	cutoffMS := timeOrNowMillis(cutoff)
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE external_executions
		 SET status = 'expired',
		     reject_reason = CASE WHEN reject_reason = '' THEN 'approval_expired' ELSE reject_reason END,
		     finished_at = ?
		 WHERE status = 'pending_approval'
		   AND approval_expires_at IS NOT NULL
		   AND approval_expires_at <= ?`,
		cutoffMS,
		cutoffMS,
	)
	if err != nil {
		return 0, fmt.Errorf("expire pending external executions: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("expire pending external executions rows affected: %w", err)
	}
	return affected, nil
}
