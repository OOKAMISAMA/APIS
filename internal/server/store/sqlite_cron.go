package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type sqliteCronJobRepo struct {
	store *SQLiteStore
}

var _ CronJobRepository = (*sqliteCronJobRepo)(nil)

const cronJobSelectColumns = `
	id, name, cron_expr, timezone, node_ids_json, skill_slugs_json,
	objective, max_steps, timeout_sec, notify_min_severity,
	auto_handoff_on_critical, enabled, consecutive_failures,
	last_run_id, last_run_status, last_severity, last_error,
	last_run_at, next_run_at, created_at, updated_at`

func scanCronTriageJob(scanner rowScanner) (*CronTriageJob, error) {
	var (
		job                   CronTriageJob
		notifyMinSeverity     string
		autoHandoffOnCritical int
		enabled               int
		lastRunAt             sql.NullInt64
		nextRunAt             sql.NullInt64
		createdAt             int64
		updatedAt             int64
	)
	if err := scanner.Scan(
		&job.ID,
		&job.Name,
		&job.CronExpr,
		&job.Timezone,
		&job.NodeIDsJSON,
		&job.SkillSlugsJSON,
		&job.Objective,
		&job.MaxSteps,
		&job.TimeoutSec,
		&notifyMinSeverity,
		&autoHandoffOnCritical,
		&enabled,
		&job.ConsecutiveFailures,
		&job.LastRunID,
		&job.LastRunStatus,
		&job.LastSeverity,
		&job.LastError,
		&lastRunAt,
		&nextRunAt,
		&createdAt,
		&updatedAt,
	); err != nil {
		return nil, err
	}
	job.NotifyMinSeverity = CronNotifyMinSeverity(notifyMinSeverity)
	job.AutoHandoffOnCritical = autoHandoffOnCritical != 0
	job.Enabled = enabled != 0
	job.LastRunAt = nullableTimeFromSQL(lastRunAt)
	job.NextRunAt = nullableTimeFromSQL(nextRunAt)
	job.CreatedAt = time.UnixMilli(createdAt).UTC()
	job.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return &job, nil
}

func validateCronJobFields(job *CronTriageJob) (nodeIDsJSON, skillSlugsJSON, tz string, notifyMin CronNotifyMinSeverity, err error) {
	if job == nil ||
		strings.TrimSpace(job.ID) == "" ||
		strings.TrimSpace(job.Name) == "" ||
		strings.TrimSpace(job.CronExpr) == "" ||
		strings.TrimSpace(job.Objective) == "" {
		return "", "", "", "", fmt.Errorf("missing required cron job fields: %w", ErrInvalidInput)
	}
	if job.MaxSteps < 1 || job.MaxSteps > 10 {
		return "", "", "", "", fmt.Errorf("max_steps %d out of range [1..10]: %w", job.MaxSteps, ErrInvalidInput)
	}
	if job.TimeoutSec < 15 || job.TimeoutSec > 180 {
		return "", "", "", "", fmt.Errorf("timeout_sec %d out of range [15..180]: %w", job.TimeoutSec, ErrInvalidInput)
	}
	tz = strings.TrimSpace(job.Timezone)
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	notifyMin = job.NotifyMinSeverity
	if notifyMin == "" {
		notifyMin = CronNotifyMinWarning
	}
	if !notifyMin.IsValid() {
		return "", "", "", "", fmt.Errorf("invalid notify_min_severity %q: %w", notifyMin, ErrInvalidInput)
	}
	var ok bool
	nodeIDsJSON, ok = normalizeJSONArrayString(job.NodeIDsJSON, "")
	if !ok || nodeIDsJSON == "" {
		return "", "", "", "", fmt.Errorf("invalid node_ids_json: %w", ErrInvalidInput)
	}
	skillSlugsJSON, ok = normalizeJSONArrayString(job.SkillSlugsJSON, "[]")
	if !ok {
		return "", "", "", "", fmt.Errorf("invalid skill_slugs_json: %w", ErrInvalidInput)
	}
	return nodeIDsJSON, skillSlugsJSON, tz, notifyMin, nil
}

func (r *sqliteCronJobRepo) Create(ctx context.Context, job *CronTriageJob) error {
	nodeIDsJSON, skillSlugsJSON, tz, notifyMin, err := validateCronJobFields(job)
	if err != nil {
		return fmt.Errorf("create cron triage job: %w", err)
	}
	nowMS := timeOrNowMillis(job.CreatedAt)
	updatedMS := nowMS
	if !job.UpdatedAt.IsZero() {
		updatedMS = job.UpdatedAt.UTC().UnixMilli()
	}

	_, err = r.store.db.ExecContext(
		ctx,
		`INSERT INTO cron_triage_jobs (
			id, name, cron_expr, timezone, node_ids_json, skill_slugs_json,
			objective, max_steps, timeout_sec, notify_min_severity,
			auto_handoff_on_critical, enabled, consecutive_failures,
			last_run_id, last_run_status, last_severity, last_error,
			last_run_at, next_run_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(job.ID),
		strings.TrimSpace(job.Name),
		strings.TrimSpace(job.CronExpr),
		tz,
		nodeIDsJSON,
		skillSlugsJSON,
		strings.TrimSpace(job.Objective),
		job.MaxSteps,
		job.TimeoutSec,
		string(notifyMin),
		boolToSQL(job.AutoHandoffOnCritical),
		boolToSQL(job.Enabled),
		job.ConsecutiveFailures,
		job.LastRunID,
		job.LastRunStatus,
		job.LastSeverity,
		job.LastError,
		nullableTimeToSQL(job.LastRunAt),
		nullableTimeToSQL(job.NextRunAt),
		nowMS,
		updatedMS,
	)
	if err != nil {
		return mapSQLiteErr("create cron triage job", err)
	}
	return nil
}

func (r *sqliteCronJobRepo) GetByID(ctx context.Context, id string) (*CronTriageJob, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("get cron triage job: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+cronJobSelectColumns+` FROM cron_triage_jobs WHERE id = ?`,
		id,
	)
	job, err := scanCronTriageJob(row)
	if err != nil {
		return nil, mapSQLiteErr("get cron triage job", err)
	}
	return job, nil
}

func (r *sqliteCronJobRepo) List(ctx context.Context, enabledOnly bool) ([]*CronTriageJob, error) {
	query := `SELECT ` + cronJobSelectColumns + ` FROM cron_triage_jobs`
	if enabledOnly {
		query += ` WHERE enabled = 1`
	}
	query += ` ORDER BY created_at DESC, id ASC`

	rows, err := r.store.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list cron triage jobs: %w", err)
	}
	defer rows.Close()

	result := make([]*CronTriageJob, 0)
	for rows.Next() {
		job, scanErr := scanCronTriageJob(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan cron triage job: %w", scanErr)
		}
		result = append(result, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate cron triage jobs: %w", err)
	}
	return result, nil
}

func (r *sqliteCronJobRepo) ListDue(ctx context.Context, now time.Time) ([]*CronTriageJob, error) {
	nowMS := timeOrNowMillis(now)
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+cronJobSelectColumns+`
		 FROM cron_triage_jobs
		 WHERE enabled = 1 AND next_run_at IS NOT NULL AND next_run_at <= ?
		 ORDER BY next_run_at ASC, id ASC`,
		nowMS,
	)
	if err != nil {
		return nil, fmt.Errorf("list due cron triage jobs: %w", err)
	}
	defer rows.Close()

	result := make([]*CronTriageJob, 0)
	for rows.Next() {
		job, scanErr := scanCronTriageJob(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan due cron triage job: %w", scanErr)
		}
		result = append(result, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due cron triage jobs: %w", err)
	}
	return result, nil
}

func (r *sqliteCronJobRepo) Update(ctx context.Context, job *CronTriageJob) error {
	nodeIDsJSON, skillSlugsJSON, tz, notifyMin, err := validateCronJobFields(job)
	if err != nil {
		return fmt.Errorf("update cron triage job: %w", err)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE cron_triage_jobs
		 SET name = ?,
		     cron_expr = ?,
		     timezone = ?,
		     node_ids_json = ?,
		     skill_slugs_json = ?,
		     objective = ?,
		     max_steps = ?,
		     timeout_sec = ?,
		     notify_min_severity = ?,
		     auto_handoff_on_critical = ?,
		     enabled = ?,
		     consecutive_failures = ?,
		     last_error = ?,
		     next_run_at = ?,
		     updated_at = ?
		 WHERE id = ?`,
		strings.TrimSpace(job.Name),
		strings.TrimSpace(job.CronExpr),
		tz,
		nodeIDsJSON,
		skillSlugsJSON,
		strings.TrimSpace(job.Objective),
		job.MaxSteps,
		job.TimeoutSec,
		string(notifyMin),
		boolToSQL(job.AutoHandoffOnCritical),
		boolToSQL(job.Enabled),
		job.ConsecutiveFailures,
		job.LastError,
		nullableTimeToSQL(job.NextRunAt),
		timeOrNowMillis(job.UpdatedAt),
		strings.TrimSpace(job.ID),
	)
	if err != nil {
		return mapSQLiteErr("update cron triage job", err)
	}
	return ensureRowsAffected(res, "update cron triage job")
}

func (r *sqliteCronJobRepo) SetEnabled(
	ctx context.Context,
	id string,
	enabled bool,
	nextRunAt *time.Time,
	resetFailures bool,
	updatedAt time.Time,
) (*CronTriageJob, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("set cron triage job enabled: %w", ErrInvalidInput)
	}

	var updated *CronTriageJob
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			res sql.Result
			err error
		)
		if resetFailures {
			res, err = tx.ExecContext(
				ctx,
				`UPDATE cron_triage_jobs
				 SET enabled = ?,
				     consecutive_failures = 0,
				     last_error = CASE WHEN ? = 1 THEN '' ELSE last_error END,
				     next_run_at = ?,
				     updated_at = ?
				 WHERE id = ?`,
				boolToSQL(enabled),
				boolToSQL(enabled),
				nullableTimeToSQL(nextRunAt),
				timeOrNowMillis(updatedAt),
				id,
			)
		} else {
			res, err = tx.ExecContext(
				ctx,
				`UPDATE cron_triage_jobs
				 SET enabled = ?,
				     next_run_at = ?,
				     updated_at = ?
				 WHERE id = ?`,
				boolToSQL(enabled),
				nullableTimeToSQL(nextRunAt),
				timeOrNowMillis(updatedAt),
				id,
			)
		}
		if err != nil {
			return mapSQLiteErr("set cron triage job enabled", err)
		}
		if err := ensureRowsAffected(res, "set cron triage job enabled"); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `SELECT `+cronJobSelectColumns+` FROM cron_triage_jobs WHERE id = ?`, id)
		job, scanErr := scanCronTriageJob(row)
		if scanErr != nil {
			return mapSQLiteErr("reload cron triage job", scanErr)
		}
		updated = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *sqliteCronJobRepo) UpdateRunState(ctx context.Context, id string, state CronJobRunStateUpdate) (*CronTriageJob, error) {
	id = strings.TrimSpace(id)
	if id == "" || state.ConsecutiveFailures < 0 {
		return nil, fmt.Errorf("update cron triage job run state: %w", ErrInvalidInput)
	}

	var updated *CronTriageJob
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		setClauses := []string{
			"consecutive_failures = ?",
			"last_run_id = ?",
			"last_run_status = ?",
			"last_severity = ?",
			"last_error = ?",
			"updated_at = ?",
		}
		args := []any{
			state.ConsecutiveFailures,
			state.LastRunID,
			state.LastRunStatus,
			state.LastSeverity,
			state.LastError,
			timeOrNowMillis(state.UpdatedAt),
		}
		if state.LastRunAt != nil {
			setClauses = append(setClauses, "last_run_at = ?")
			args = append(args, state.LastRunAt.UTC().UnixMilli())
		}
		if state.UpdateNextRunAt {
			setClauses = append(setClauses, "next_run_at = ?")
			args = append(args, nullableTimeToSQL(state.NextRunAt))
		}
		if state.Enabled != nil {
			setClauses = append(setClauses, "enabled = ?")
			args = append(args, boolToSQL(*state.Enabled))
		}
		args = append(args, id)

		res, err := tx.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs SET `+strings.Join(setClauses, ", ")+` WHERE id = ?`,
			args...,
		)
		if err != nil {
			return mapSQLiteErr("update cron triage job run state", err)
		}
		if err := ensureRowsAffected(res, "update cron triage job run state"); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `SELECT `+cronJobSelectColumns+` FROM cron_triage_jobs WHERE id = ?`, id)
		job, scanErr := scanCronTriageJob(row)
		if scanErr != nil {
			return mapSQLiteErr("reload cron triage job", scanErr)
		}
		updated = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *sqliteCronJobRepo) Delete(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("delete cron triage job: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(ctx, `DELETE FROM cron_triage_jobs WHERE id = ?`, id)
	if err != nil {
		return mapSQLiteErr("delete cron triage job", err)
	}
	return ensureRowsAffected(res, "delete cron triage job")
}

// pruneNodeFromCronTriageJobsTx removes nodeID from every cron_triage_jobs.node_ids_json
// inside an active transaction. If an enabled job loses its last target node, it is
// automatically disabled with last_error = "all_nodes_deleted".
func pruneNodeFromCronTriageJobsTx(ctx context.Context, tx *sql.Tx, nodeID string, nowMS int64) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, node_ids_json, enabled FROM cron_triage_jobs`)
	if err != nil {
		return 0, fmt.Errorf("select cron triage jobs for node pruning: %w", err)
	}

	type pendingUpdate struct {
		id              string
		nodeIDsJSON     string
		disableAllGone  bool
	}
	var updates []pendingUpdate

	for rows.Next() {
		var (
			id          string
			rawNodeIDs  string
			enabledInt  int
		)
		if scanErr := rows.Scan(&id, &rawNodeIDs, &enabledInt); scanErr != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan cron triage job node_ids_json: %w", scanErr)
		}
		nodeIDs := decodeStringSliceJSON(rawNodeIDs)
		filtered := make([]string, 0, len(nodeIDs))
		removed := false
		for _, candidate := range nodeIDs {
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
			return 0, fmt.Errorf("marshal pruned node_ids_json for cron job %q: %w", id, marshalErr)
		}
		updates = append(updates, pendingUpdate{
			id:             id,
			nodeIDsJSON:    string(encoded),
			disableAllGone: len(filtered) == 0 && enabledInt != 0,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate cron triage jobs for node pruning: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close cron triage jobs rows: %w", err)
	}

	for _, u := range updates {
		if u.disableAllGone {
			if _, execErr := tx.ExecContext(
				ctx,
				`UPDATE cron_triage_jobs
				 SET node_ids_json = ?,
				     enabled = 0,
				     last_error = 'all_nodes_deleted',
				     updated_at = ?
				 WHERE id = ?`,
				u.nodeIDsJSON,
				nowMS,
				u.id,
			); execErr != nil {
				return 0, fmt.Errorf("disable cron job %q after all nodes deleted: %w", u.id, execErr)
			}
		} else {
			if _, execErr := tx.ExecContext(
				ctx,
				`UPDATE cron_triage_jobs
				 SET node_ids_json = ?,
				     updated_at = ?
				 WHERE id = ?`,
				u.nodeIDsJSON,
				nowMS,
				u.id,
			); execErr != nil {
				return 0, fmt.Errorf("update pruned node_ids_json for cron job %q: %w", u.id, execErr)
			}
		}
	}
	return int64(len(updates)), nil
}
