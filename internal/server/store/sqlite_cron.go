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

// Update performs a pure configuration update (H-02). It NEVER writes back
// runtime state columns (enabled, consecutive_failures, last_error). It only
// updates next_run_at when cron_expr or timezone actually changed (and the job
// is currently enabled), and clears stale last_run_* metadata only when
// node_ids_json changed (defense-in-depth for M-03).
func (r *sqliteCronJobRepo) Update(ctx context.Context, job *CronTriageJob) error {
	nodeIDsJSON, skillSlugsJSON, tz, notifyMin, err := validateCronJobFields(job)
	if err != nil {
		return fmt.Errorf("update cron triage job: %w", err)
	}
	id := strings.TrimSpace(job.ID)
	newExpr := strings.TrimSpace(job.CronExpr)
	nowMS := timeOrNowMillis(job.UpdatedAt)

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			curExpr        string
			curTZ          string
			curNodeIDsJSON string
			curEnabled     int
		)
		if scanErr := tx.QueryRowContext(
			ctx,
			`SELECT cron_expr, timezone, node_ids_json, enabled FROM cron_triage_jobs WHERE id = ?`,
			id,
		).Scan(&curExpr, &curTZ, &curNodeIDsJSON, &curEnabled); scanErr != nil {
			return mapSQLiteErr("update cron triage job", scanErr)
		}

		scheduleChanged := curExpr != newExpr || curTZ != tz
		nodesChanged := curNodeIDsJSON != nodeIDsJSON

		setClauses := []string{
			"name = ?",
			"cron_expr = ?",
			"timezone = ?",
			"node_ids_json = ?",
			"skill_slugs_json = ?",
			"objective = ?",
			"max_steps = ?",
			"timeout_sec = ?",
			"notify_min_severity = ?",
			"auto_handoff_on_critical = ?",
			"updated_at = ?",
		}
		args := []any{
			strings.TrimSpace(job.Name),
			newExpr,
			tz,
			nodeIDsJSON,
			skillSlugsJSON,
			strings.TrimSpace(job.Objective),
			job.MaxSteps,
			job.TimeoutSec,
			string(notifyMin),
			boolToSQL(job.AutoHandoffOnCritical),
			nowMS,
		}

		if scheduleChanged {
			if curEnabled != 0 {
				setClauses = append(setClauses, "next_run_at = ?")
				args = append(args, nullableTimeToSQL(job.NextRunAt))
			} else {
				setClauses = append(setClauses, "next_run_at = NULL")
			}
		}
		if nodesChanged {
			setClauses = append(setClauses,
				"last_run_id = ''",
				"last_run_status = ''",
				"last_severity = ''",
				"last_run_at = NULL",
			)
		}

		args = append(args, id)
		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs SET `+strings.Join(setClauses, ", ")+` WHERE id = ?`,
			args...,
		)
		if execErr != nil {
			return mapSQLiteErr("update cron triage job", execErr)
		}
		return ensureRowsAffected(res, "update cron triage job")
	})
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
		enabledInt := boolToSQL(enabled)
		resetInt := boolToSQL(resetFailures)
		// M-06: Only reset consecutive_failures and last_error on an actual
		// SQL-level 0 -> 1 transition. Repeated PATCH {"enabled": true} on an
		// already-enabled job MUST NOT clear consecutive_failures or last_error.
		res, err := tx.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs
			 SET consecutive_failures = CASE WHEN ? = 1 AND enabled = 0 AND ? = 1 THEN 0 ELSE consecutive_failures END,
			     last_error = CASE WHEN ? = 1 AND enabled = 0 AND ? = 1 THEN '' ELSE last_error END,
			     enabled = ?,
			     next_run_at = CASE
			         WHEN ? = 0 THEN NULL
			         WHEN enabled = 0 OR next_run_at IS NULL THEN ?
			         ELSE next_run_at
			     END,
			     updated_at = ?
			 WHERE id = ?`,
			resetInt, enabledInt,
			resetInt, enabledInt,
			enabledInt,
			enabledInt, nullableTimeToSQL(nextRunAt),
			timeOrNowMillis(updatedAt),
			id,
		)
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

func (r *sqliteCronJobRepo) AdvanceNextRun(ctx context.Context, id string, nextRunAt time.Time, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" || nextRunAt.IsZero() {
		return fmt.Errorf("advance cron next_run_at: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE cron_triage_jobs
		 SET next_run_at = ?,
		     updated_at = ?
		 WHERE id = ? AND enabled = 1`,
		nextRunAt.UTC().UnixMilli(),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("advance cron next_run_at", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("advance cron next_run_at rows affected: %w", err)
	}
	if affected == 0 {
		var exists int
		if qerr := r.store.db.QueryRowContext(ctx, `SELECT 1 FROM cron_triage_jobs WHERE id = ?`, id).Scan(&exists); qerr != nil {
			return mapSQLiteErr("advance cron next_run_at", qerr)
		}
		return fmt.Errorf("advance cron next_run_at (job disabled): %w", ErrConflict)
	}
	return nil
}

func (r *sqliteCronJobRepo) RecordSkippedRun(ctx context.Context, id string, status string, nextRunAt *time.Time, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	status = strings.TrimSpace(status)
	if id == "" || status == "" {
		return fmt.Errorf("record skipped cron run: %w", ErrInvalidInput)
	}
	var (
		res sql.Result
		err error
	)
	if nextRunAt != nil {
		res, err = r.store.db.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs
			 SET last_run_status = ?,
			     next_run_at = CASE WHEN enabled = 1 THEN ? ELSE next_run_at END,
			     updated_at = ?
			 WHERE id = ?`,
			status,
			nextRunAt.UTC().UnixMilli(),
			timeOrNowMillis(updatedAt),
			id,
		)
	} else {
		res, err = r.store.db.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs
			 SET last_run_status = ?,
			     updated_at = ?
			 WHERE id = ?`,
			status,
			timeOrNowMillis(updatedAt),
			id,
		)
	}
	if err != nil {
		return mapSQLiteErr("record skipped cron run", err)
	}
	return ensureRowsAffected(res, "record skipped cron run")
}

func (r *sqliteCronJobRepo) RecordRunCompleted(
	ctx context.Context,
	id, runID, status, severity string,
	runAt time.Time,
	nextRunAt *time.Time,
) error {
	id = strings.TrimSpace(id)
	status = strings.TrimSpace(status)
	if id == "" || status == "" {
		return fmt.Errorf("record completed cron run: %w", ErrInvalidInput)
	}
	runAtMS := timeOrNowMillis(runAt)
	var (
		res sql.Result
		err error
	)
	if nextRunAt != nil {
		res, err = r.store.db.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs
			 SET consecutive_failures = 0,
			     last_error = '',
			     last_run_id = ?,
			     last_run_status = ?,
			     last_severity = ?,
			     last_run_at = ?,
			     next_run_at = CASE WHEN enabled = 1 THEN ? ELSE next_run_at END,
			     updated_at = ?
			 WHERE id = ?`,
			strings.TrimSpace(runID),
			status,
			strings.TrimSpace(severity),
			runAtMS,
			nextRunAt.UTC().UnixMilli(),
			runAtMS,
			id,
		)
	} else {
		res, err = r.store.db.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs
			 SET consecutive_failures = 0,
			     last_error = '',
			     last_run_id = ?,
			     last_run_status = ?,
			     last_severity = ?,
			     last_run_at = ?,
			     updated_at = ?
			 WHERE id = ?`,
			strings.TrimSpace(runID),
			status,
			strings.TrimSpace(severity),
			runAtMS,
			runAtMS,
			id,
		)
	}
	if err != nil {
		return mapSQLiteErr("record completed cron run", err)
	}
	return ensureRowsAffected(res, "record completed cron run")
}

func (r *sqliteCronJobRepo) RecordRunFailureAndMaybeBreak(
	ctx context.Context,
	id, runID, errMsg string,
	runAt time.Time,
	nextRunAt *time.Time,
	threshold int,
) (int, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" || threshold <= 0 {
		return 0, false, fmt.Errorf("record failed cron run: %w", ErrInvalidInput)
	}
	runAtMS := timeOrNowMillis(runAt)
	cleanRunID := strings.TrimSpace(runID)
	cleanErr := strings.TrimSpace(errMsg)
	if len(cleanErr) > 512 {
		cleanErr = cleanErr[:512]
	}

	var (
		newFailures int
		tripped     bool
	)
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			wasEnabled int
			curFail    int
		)
		if scanErr := tx.QueryRowContext(
			ctx,
			`SELECT enabled, consecutive_failures FROM cron_triage_jobs WHERE id = ?`,
			id,
		).Scan(&wasEnabled, &curFail); scanErr != nil {
			return mapSQLiteErr("record failed cron run", scanErr)
		}

		newFailures = curFail + 1
		tripped = wasEnabled != 0 && newFailures >= threshold

		persistedErr := cleanErr
		if tripped {
			persistedErr = "circuit_breaker_paused"
		}

		setClauses := []string{
			"consecutive_failures = consecutive_failures + 1",
			"last_run_id = CASE WHEN ? != '' THEN ? ELSE last_run_id END",
			"last_run_status = 'failed'",
			"last_severity = ''",
			"last_error = ?",
			"last_run_at = ?",
			"updated_at = ?",
		}
		args := []any{
			cleanRunID,
			cleanRunID,
			persistedErr,
			runAtMS,
			runAtMS,
		}

		if tripped {
			setClauses = append(setClauses, "enabled = 0", "next_run_at = NULL")
		} else if nextRunAt != nil {
			setClauses = append(setClauses, "next_run_at = CASE WHEN enabled = 1 THEN ? ELSE next_run_at END")
			args = append(args, nextRunAt.UTC().UnixMilli())
		}

		args = append(args, id)
		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE cron_triage_jobs SET `+strings.Join(setClauses, ", ")+` WHERE id = ?`,
			args...,
		)
		if execErr != nil {
			return mapSQLiteErr("record failed cron run", execErr)
		}
		return ensureRowsAffected(res, "record failed cron run")
	})
	if err != nil {
		return 0, false, err
	}
	return newFailures, tripped, nil
}

func (r *sqliteCronJobRepo) RecordRunCanceled(ctx context.Context, id, runID string, runAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("record canceled cron run: %w", ErrInvalidInput)
	}
	runAtMS := timeOrNowMillis(runAt)
	cleanRunID := strings.TrimSpace(runID)
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE cron_triage_jobs
		 SET last_run_id = CASE WHEN ? != '' THEN ? ELSE last_run_id END,
		     last_run_status = 'canceled',
		     last_run_at = ?,
		     updated_at = ?
		 WHERE id = ?`,
		cleanRunID,
		cleanRunID,
		runAtMS,
		runAtMS,
		id,
	)
	if err != nil {
		return mapSQLiteErr("record canceled cron run", err)
	}
	return ensureRowsAffected(res, "record canceled cron run")
}

func (r *sqliteCronJobRepo) DisableJobWithError(ctx context.Context, id, status, errCode string, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("disable cron job with error: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE cron_triage_jobs
		 SET enabled = 0,
		     last_run_status = ?,
		     last_error = ?,
		     next_run_at = NULL,
		     updated_at = ?
		 WHERE id = ?`,
		strings.TrimSpace(status),
		strings.TrimSpace(errCode),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("disable cron job with error", err)
	}
	return ensureRowsAffected(res, "disable cron job with error")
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
