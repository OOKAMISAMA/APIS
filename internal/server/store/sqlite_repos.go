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
	scope_generation, created_at, updated_at`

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
		&s.ScopeGeneration,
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

const sessionListSelectColumns = `
	s.id, s.title, s.title_source, s.llm_provider_id, s.auto_mode_until,
	CASE WHEN TRIM(s.system_prompt_snapshot) != '' THEN 1 ELSE 0 END AS prompt_frozen,
	s.prompt_snapshot_meta_json, s.affinity_epoch,
	s.cache_stats_json, s.rollup_anchor_message_id, s.rollup_summary_text,
	s.scope_generation, s.created_at, s.updated_at`

func scanSessionListRow(scanner rowScanner) (*SessionListRow, error) {
	var (
		s             Session
		titleSource   string
		llmProviderID sql.NullString
		autoModeUntil sql.NullInt64
		promptFrozen  int
		createdAt     int64
		updatedAt     int64
	)
	err := scanner.Scan(
		&s.ID,
		&s.Title,
		&titleSource,
		&llmProviderID,
		&autoModeUntil,
		&promptFrozen,
		&s.PromptSnapshotMetaJSON,
		&s.AffinityEpoch,
		&s.CacheStatsJSON,
		&s.RollupAnchorMessageID,
		&s.RollupSummaryText,
		&s.ScopeGeneration,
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

// SetAutoModeUntil atomically updates only auto_mode_until and updated_at for a session.
func (r *sqliteSessionRepo) SetAutoModeUntil(ctx context.Context, id string, until *time.Time, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("set auto mode until: %w", ErrInvalidInput)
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

// ClearAutoModeIfExpired atomically clears auto_mode_until ONLY if it is currently set
// and less than or equal to now, preventing a stale expiry timer from clearing a newly
// re-enabled auto-mode window.
func (r *sqliteSessionRepo) ClearAutoModeIfExpired(ctx context.Context, id string, now time.Time) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("clear expired auto mode: %w", ErrInvalidInput)
	}
	nowMS := timeOrNowMillis(now)
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE sessions
		SET auto_mode_until = NULL, updated_at = ?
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

const attachmentSelectCols = `id, session_id, message_id, kind, mime_type, original_filename, storage_key, size_bytes, width, height, sha256, created_at, bound_at`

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

func validateAttachmentForCreate(att *SessionAttachment) error {
	if att == nil ||
		strings.TrimSpace(att.ID) == "" ||
		strings.TrimSpace(att.SessionID) == "" ||
		strings.TrimSpace(att.MIMEType) == "" ||
		strings.TrimSpace(att.StorageKey) == "" ||
		strings.TrimSpace(att.SHA256) == "" ||
		att.SizeBytes < 0 ||
		att.Width <= 0 ||
		att.Height <= 0 {
		return fmt.Errorf("create attachment: %w", ErrInvalidInput)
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
			storage_key, size_bytes, width, height, sha256, created_at, bound_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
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
