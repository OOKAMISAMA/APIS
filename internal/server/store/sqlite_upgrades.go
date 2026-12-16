package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

type sqliteAgentUpgradeRepo struct {
	store *SQLiteStore
}

const agentUpgradeSelectColumns = `
	id, batch_id, node_id, node_name_snapshot, is_relay, wave,
	from_version, target_version, target_os, target_arch, target_sha256,
	file_size, busy_policy, allow_downgrade, status, progress_pct,
	error_code, error_message, stage_history_json, initiated_by, client_ip,
	expires_at, created_at, started_at, finished_at`

const activeUpgradeStatusSQLList = `'pending', 'dispatched', 'downloading', 'verifying', 'applying', 'restarting', 'canceling'`

func scanAgentUpgrade(scanner rowScanner) (*AgentUpgrade, error) {
	var (
		u              AgentUpgrade
		batchID        sql.NullString
		nodeID         sql.NullString
		isRelay        int
		allowDowngrade int
		status         string
		expiresAt      int64
		createdAt      int64
		startedAt      sql.NullInt64
		finishedAt     sql.NullInt64
	)
	err := scanner.Scan(
		&u.ID,
		&batchID,
		&nodeID,
		&u.NodeNameSnapshot,
		&isRelay,
		&u.Wave,
		&u.FromVersion,
		&u.TargetVersion,
		&u.TargetOS,
		&u.TargetArch,
		&u.TargetSHA256,
		&u.FileSize,
		&u.BusyPolicy,
		&allowDowngrade,
		&status,
		&u.ProgressPct,
		&u.ErrorCode,
		&u.ErrorMessage,
		&u.StageHistoryJSON,
		&u.InitiatedBy,
		&u.ClientIP,
		&expiresAt,
		&createdAt,
		&startedAt,
		&finishedAt,
	)
	if err != nil {
		return nil, err
	}
	u.BatchID = nullableStringFromSQL(batchID)
	u.NodeID = nullableStringFromSQL(nodeID)
	u.IsRelay = isRelay != 0
	u.AllowDowngrade = allowDowngrade != 0
	u.Status = AgentUpgradeStatus(status)
	u.ExpiresAt = time.UnixMilli(expiresAt).UTC()
	u.CreatedAt = time.UnixMilli(createdAt).UTC()
	u.StartedAt = nullableTimeFromSQL(startedAt)
	u.FinishedAt = nullableTimeFromSQL(finishedAt)
	return &u, nil
}

func scanAgentUpgradeBatch(scanner rowScanner) (*AgentUpgradeBatch, error) {
	var (
		b              AgentUpgradeBatch
		allowDowngrade int
		status         string
		createdAt      int64
		finishedAt     sql.NullInt64
	)
	err := scanner.Scan(
		&b.ID,
		&b.TargetVersion,
		&b.MaxConcurrency,
		&b.FailurePolicy,
		&b.BusyPolicy,
		&allowDowngrade,
		&status,
		&b.TotalCount,
		&b.SucceededCount,
		&b.FailedCount,
		&b.CanceledCount,
		&b.InitiatedBy,
		&b.ClientIP,
		&createdAt,
		&finishedAt,
	)
	if err != nil {
		return nil, err
	}
	b.AllowDowngrade = allowDowngrade != 0
	b.Status = AgentUpgradeBatchStatus(status)
	b.CreatedAt = time.UnixMilli(createdAt).UTC()
	b.FinishedAt = nullableTimeFromSQL(finishedAt)
	return &b, nil
}

func (r *sqliteAgentUpgradeRepo) CreateBatch(ctx context.Context, batch *AgentUpgradeBatch) error {
	if batch == nil || strings.TrimSpace(batch.ID) == "" || strings.TrimSpace(batch.TargetVersion) == "" {
		return fmt.Errorf("create upgrade batch: %w", ErrInvalidInput)
	}
	maxConc := batch.MaxConcurrency
	if maxConc <= 0 {
		maxConc = 3
	}
	failPolicy := defaultIfEmpty(batch.FailurePolicy, "continue")
	busyPolicy := defaultIfEmpty(batch.BusyPolicy, "reject")
	status := batch.Status
	if status == "" {
		status = UpgradeBatchRunning
	}
	createdAt := timeOrNowMillis(batch.CreatedAt)

	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO agent_upgrade_batches (
			id, target_version, max_concurrency, failure_policy, busy_policy,
			allow_downgrade, status, total_count, succeeded_count, failed_count,
			canceled_count, initiated_by, client_ip, created_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		batch.ID,
		batch.TargetVersion,
		maxConc,
		failPolicy,
		busyPolicy,
		boolToSQL(batch.AllowDowngrade),
		string(status),
		batch.TotalCount,
		batch.SucceededCount,
		batch.FailedCount,
		batch.CanceledCount,
		defaultIfEmpty(batch.InitiatedBy, "admin"),
		batch.ClientIP,
		createdAt,
		nullableTimeToSQL(batch.FinishedAt),
	)
	if err != nil {
		return mapSQLiteErr("create upgrade batch", err)
	}
	return nil
}

func (r *sqliteAgentUpgradeRepo) CreateBatchWithUpgrades(ctx context.Context, batch *AgentUpgradeBatch, upgrades []*AgentUpgrade) error {
	if batch == nil || strings.TrimSpace(batch.ID) == "" || strings.TrimSpace(batch.TargetVersion) == "" {
		return fmt.Errorf("create upgrade batch: %w", ErrInvalidInput)
	}
	maxConc := batch.MaxConcurrency
	if maxConc <= 0 {
		maxConc = 3
	}
	failPolicy := defaultIfEmpty(batch.FailurePolicy, "continue")
	busyPolicy := defaultIfEmpty(batch.BusyPolicy, "reject")
	status := batch.Status
	if status == "" {
		status = UpgradeBatchRunning
	}
	createdAt := timeOrNowMillis(batch.CreatedAt)

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO agent_upgrade_batches (
				id, target_version, max_concurrency, failure_policy, busy_policy,
				allow_downgrade, status, total_count, succeeded_count, failed_count,
				canceled_count, initiated_by, client_ip, created_at, finished_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			batch.ID,
			batch.TargetVersion,
			maxConc,
			failPolicy,
			busyPolicy,
			boolToSQL(batch.AllowDowngrade),
			string(status),
			batch.TotalCount,
			batch.SucceededCount,
			batch.FailedCount,
			batch.CanceledCount,
			defaultIfEmpty(batch.InitiatedBy, "admin"),
			batch.ClientIP,
			createdAt,
			nullableTimeToSQL(batch.FinishedAt),
		)
		if err != nil {
			return mapSQLiteErr("create upgrade batch", err)
		}

		for _, upg := range upgrades {
			if upg == nil || strings.TrimSpace(upg.ID) == "" ||
				strings.TrimSpace(upg.TargetVersion) == "" ||
				strings.TrimSpace(upg.TargetOS) == "" ||
				strings.TrimSpace(upg.TargetArch) == "" ||
				strings.TrimSpace(upg.TargetSHA256) == "" ||
				upg.FileSize <= 0 {
				return fmt.Errorf("create batch upgrade task: %w", ErrInvalidInput)
			}
			uStatus := upg.Status
			if uStatus == "" {
				uStatus = UpgradeStatusPending
			}
			if !uStatus.IsValid() {
				return fmt.Errorf("create batch upgrade task: invalid status %q: %w", uStatus, ErrInvalidInput)
			}
			wave := upg.Wave
			if wave == 0 {
				wave = 1
			}
			uBusy := defaultIfEmpty(upg.BusyPolicy, "reject")
			uCreatedAt := timeOrNowMillis(upg.CreatedAt)
			uExpiresAt := timeOrNowMillis(upg.ExpiresAt)
			_, err := tx.ExecContext(
				ctx,
				`INSERT INTO agent_upgrades (
					id, batch_id, node_id, node_name_snapshot, is_relay, wave,
					from_version, target_version, target_os, target_arch, target_sha256,
					file_size, busy_policy, allow_downgrade, status, progress_pct,
					error_code, error_message, stage_history_json, initiated_by, client_ip,
					expires_at, created_at, started_at, finished_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				upg.ID,
				nullableStringToSQL(upg.BatchID),
				nullableStringToSQL(upg.NodeID),
				upg.NodeNameSnapshot,
				boolToSQL(upg.IsRelay),
				wave,
				upg.FromVersion,
				upg.TargetVersion,
				upg.TargetOS,
				upg.TargetArch,
				upg.TargetSHA256,
				upg.FileSize,
				uBusy,
				boolToSQL(upg.AllowDowngrade),
				string(uStatus),
				upg.ProgressPct,
				upg.ErrorCode,
				upg.ErrorMessage,
				defaultIfEmpty(upg.StageHistoryJSON, "[]"),
				defaultIfEmpty(upg.InitiatedBy, "admin"),
				upg.ClientIP,
				uExpiresAt,
				uCreatedAt,
				nullableTimeToSQL(upg.StartedAt),
				nullableTimeToSQL(upg.FinishedAt),
			)
			if err != nil {
				return mapSQLiteErr("create batch upgrade task", err)
			}
		}
		return nil
	})
}

func (r *sqliteAgentUpgradeRepo) GetBatchByID(ctx context.Context, id string) (*AgentUpgradeBatch, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT id, target_version, max_concurrency, failure_policy, busy_policy,
			allow_downgrade, status, total_count, succeeded_count, failed_count,
			canceled_count, initiated_by, client_ip, created_at, finished_at
		FROM agent_upgrade_batches WHERE id = ?`,
		id,
	)
	b, err := scanAgentUpgradeBatch(row)
	if err != nil {
		return nil, mapSQLiteErr("get upgrade batch", err)
	}
	return b, nil
}

func (r *sqliteAgentUpgradeRepo) ListIncompleteBatches(ctx context.Context) ([]*AgentUpgradeBatch, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT id, target_version, max_concurrency, failure_policy, busy_policy,
			allow_downgrade, status, total_count, succeeded_count, failed_count,
			canceled_count, initiated_by, client_ip, created_at, finished_at
		FROM agent_upgrade_batches
		WHERE status IN ('running', 'paused')
		ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list incomplete upgrade batches: %w", err)
	}
	defer rows.Close()

	var out []*AgentUpgradeBatch
	for rows.Next() {
		b, err := scanAgentUpgradeBatch(rows)
		if err != nil {
			return nil, fmt.Errorf("scan incomplete upgrade batch: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate incomplete upgrade batches: %w", err)
	}
	return out, nil
}

func (r *sqliteAgentUpgradeRepo) UpdateBatch(ctx context.Context, batch *AgentUpgradeBatch) error {
	if batch == nil || strings.TrimSpace(batch.ID) == "" {
		return fmt.Errorf("update upgrade batch: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE agent_upgrade_batches
		SET status = ?, total_count = ?, succeeded_count = ?, failed_count = ?,
			canceled_count = ?, finished_at = ?
		WHERE id = ?`,
		string(batch.Status),
		batch.TotalCount,
		batch.SucceededCount,
		batch.FailedCount,
		batch.CanceledCount,
		nullableTimeToSQL(batch.FinishedAt),
		batch.ID,
	)
	if err != nil {
		return mapSQLiteErr("update upgrade batch", err)
	}
	return ensureRowsAffected(res, "update upgrade batch")
}

func (r *sqliteAgentUpgradeRepo) Create(ctx context.Context, upg *AgentUpgrade) error {
	if upg == nil || strings.TrimSpace(upg.ID) == "" ||
		strings.TrimSpace(upg.TargetVersion) == "" ||
		strings.TrimSpace(upg.TargetOS) == "" ||
		strings.TrimSpace(upg.TargetArch) == "" ||
		strings.TrimSpace(upg.TargetSHA256) == "" ||
		upg.FileSize <= 0 {
		return fmt.Errorf("create agent upgrade: %w", ErrInvalidInput)
	}
	status := upg.Status
	if status == "" {
		status = UpgradeStatusPending
	}
	if !status.IsValid() {
		return fmt.Errorf("create agent upgrade: invalid status %q: %w", status, ErrInvalidInput)
	}
	wave := upg.Wave
	if wave == 0 {
		wave = 1
	}
	busyPolicy := defaultIfEmpty(upg.BusyPolicy, "reject")
	createdAt := timeOrNowMillis(upg.CreatedAt)
	expiresAt := timeOrNowMillis(upg.ExpiresAt)

	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO agent_upgrades (
			id, batch_id, node_id, node_name_snapshot, is_relay, wave,
			from_version, target_version, target_os, target_arch, target_sha256,
			file_size, busy_policy, allow_downgrade, status, progress_pct,
			error_code, error_message, stage_history_json, initiated_by, client_ip,
			expires_at, created_at, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		upg.ID,
		nullableStringToSQL(upg.BatchID),
		nullableStringToSQL(upg.NodeID),
		upg.NodeNameSnapshot,
		boolToSQL(upg.IsRelay),
		wave,
		upg.FromVersion,
		upg.TargetVersion,
		upg.TargetOS,
		upg.TargetArch,
		upg.TargetSHA256,
		upg.FileSize,
		busyPolicy,
		boolToSQL(upg.AllowDowngrade),
		string(status),
		upg.ProgressPct,
		upg.ErrorCode,
		upg.ErrorMessage,
		defaultIfEmpty(upg.StageHistoryJSON, "[]"),
		defaultIfEmpty(upg.InitiatedBy, "admin"),
		upg.ClientIP,
		expiresAt,
		createdAt,
		nullableTimeToSQL(upg.StartedAt),
		nullableTimeToSQL(upg.FinishedAt),
	)
	if err != nil {
		return mapSQLiteErr("create agent upgrade", err)
	}
	return nil
}

func (r *sqliteAgentUpgradeRepo) GetByID(ctx context.Context, id string) (*AgentUpgrade, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+agentUpgradeSelectColumns+` FROM agent_upgrades WHERE id = ?`,
		id,
	)
	u, err := scanAgentUpgrade(row)
	if err != nil {
		return nil, mapSQLiteErr("get agent upgrade", err)
	}
	return u, nil
}

func (r *sqliteAgentUpgradeRepo) GetActiveByNodeID(ctx context.Context, nodeID string) (*AgentUpgrade, error) {
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+agentUpgradeSelectColumns+`
		FROM agent_upgrades
		WHERE node_id = ? AND status IN (`+activeUpgradeStatusSQLList+`)
		ORDER BY created_at DESC LIMIT 1`,
		nodeID,
	)
	u, err := scanAgentUpgrade(row)
	if err != nil {
		return nil, mapSQLiteErr("get active agent upgrade", err)
	}
	return u, nil
}

func (r *sqliteAgentUpgradeRepo) ListActive(ctx context.Context) ([]*AgentUpgrade, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+agentUpgradeSelectColumns+`
		FROM agent_upgrades
		WHERE status IN (`+activeUpgradeStatusSQLList+`)
		ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list active agent upgrades: %w", err)
	}
	defer rows.Close()

	var out []*AgentUpgrade
	for rows.Next() {
		u, err := scanAgentUpgrade(rows)
		if err != nil {
			return nil, fmt.Errorf("scan active agent upgrade: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active agent upgrades: %w", err)
	}
	return out, nil
}

func (r *sqliteAgentUpgradeRepo) ListByBatch(ctx context.Context, batchID string) ([]*AgentUpgrade, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+agentUpgradeSelectColumns+`
		FROM agent_upgrades
		WHERE batch_id = ?
		ORDER BY wave ASC, created_at ASC`,
		batchID,
	)
	if err != nil {
		return nil, fmt.Errorf("list batch upgrades: %w", err)
	}
	defer rows.Close()

	var out []*AgentUpgrade
	for rows.Next() {
		u, err := scanAgentUpgrade(rows)
		if err != nil {
			return nil, fmt.Errorf("scan batch upgrade: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batch upgrades: %w", err)
	}
	return out, nil
}

func (r *sqliteAgentUpgradeRepo) List(ctx context.Context, filter AgentUpgradeFilter) ([]*AgentUpgrade, int, error) {
	var (
		clauses []string
		args    []any
	)
	if s := strings.TrimSpace(filter.NodeID); s != "" {
		clauses = append(clauses, "node_id = ?")
		args = append(args, s)
	}
	if s := strings.TrimSpace(filter.BatchID); s != "" {
		clauses = append(clauses, "batch_id = ?")
		args = append(args, s)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, string(filter.Status))
	}
	if filter.From != nil {
		clauses = append(clauses, "created_at >= ?")
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		clauses = append(clauses, "created_at <= ?")
		args = append(args, filter.To.UTC().UnixMilli())
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		like := "%" + q + "%"
		clauses = append(clauses, "(id LIKE ? OR node_name_snapshot LIKE ? OR from_version LIKE ? OR target_version LIKE ? OR error_code LIKE ?)")
		args = append(args, like, like, like, like, like)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var total int
	if err := r.store.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM agent_upgrades`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count agent upgrades: %w", err)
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

	querySQL := `SELECT ` + agentUpgradeSelectColumns + ` FROM agent_upgrades` + whereSQL + ` ORDER BY created_at DESC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any(nil), args...), limit, offset)

	rows, err := r.store.db.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list agent upgrades: %w", err)
	}
	defer rows.Close()

	var out []*AgentUpgrade
	for rows.Next() {
		u, err := scanAgentUpgrade(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan agent upgrade: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate agent upgrades: %w", err)
	}
	return out, total, nil
}

// Transition atomically reads, validates/mutates, and persists an AgentUpgrade
// record inside an explicit SQLite WAL transaction.
func (r *sqliteAgentUpgradeRepo) Transition(ctx context.Context, id string, mutate func(upg *AgentUpgrade) (bool, error)) (*AgentUpgrade, error) {
	if strings.TrimSpace(id) == "" || mutate == nil {
		return nil, fmt.Errorf("transition agent upgrade: %w", ErrInvalidInput)
	}
	var result *AgentUpgrade
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT `+agentUpgradeSelectColumns+` FROM agent_upgrades WHERE id = ?`,
			id,
		)
		upg, err := scanAgentUpgrade(row)
		if err != nil {
			return mapSQLiteErr("transition get agent upgrade", err)
		}
		changed, err := mutate(upg)
		if err != nil {
			return err
		}
		if !changed {
			result = upg
			return nil
		}
		if !upg.Status.IsValid() {
			return fmt.Errorf("transition agent upgrade: invalid target status %q: %w", upg.Status, ErrInvalidInput)
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE agent_upgrades
			SET status = ?, progress_pct = ?, error_code = ?, error_message = ?,
				stage_history_json = ?, expires_at = ?, started_at = ?, finished_at = ?
			WHERE id = ?`,
			string(upg.Status),
			upg.ProgressPct,
			upg.ErrorCode,
			upg.ErrorMessage,
			defaultIfEmpty(upg.StageHistoryJSON, "[]"),
			timeOrNowMillis(upg.ExpiresAt),
			nullableTimeToSQL(upg.StartedAt),
			nullableTimeToSQL(upg.FinishedAt),
			upg.ID,
		)
		if err != nil {
			return mapSQLiteErr("transition update agent upgrade", err)
		}
		if err := ensureRowsAffected(res, "transition update agent upgrade"); err != nil {
			return err
		}
		result = upg
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// UpdateProgress updates ONLY progress_pct monotonically without touching
// stage_history_json (used for throttled downloading progress ticks).
func (r *sqliteAgentUpgradeRepo) UpdateProgress(ctx context.Context, id string, expectedStatus AgentUpgradeStatus, progressPct int) error {
	if strings.TrimSpace(id) == "" || !expectedStatus.IsValid() {
		return fmt.Errorf("update upgrade progress: %w", ErrInvalidInput)
	}
	if progressPct < 0 {
		progressPct = 0
	}
	if progressPct > 100 {
		progressPct = 100
	}
	_, err := r.store.db.ExecContext(
		ctx,
		`UPDATE agent_upgrades
		SET progress_pct = CASE WHEN ? > progress_pct THEN ? ELSE progress_pct END
		WHERE id = ? AND status = ?`,
		progressPct,
		progressPct,
		id,
		string(expectedStatus),
	)
	if err != nil {
		return mapSQLiteErr("update upgrade progress", err)
	}
	return nil
}
