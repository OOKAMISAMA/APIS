package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type sqliteTriageRepo struct {
	store *SQLiteStore
}

var _ TriageRepository = (*sqliteTriageRepo)(nil)

const triageRunSelectColumns = `
	id, origin_kind, parent_session_id, parent_tool_call_id,
	service_token_id, actor_label, idempotency_key, cron_job_id, severity,
	node_ids_json, skill_slugs_json, objective, status,
	steps_used, max_steps, provider_id, model_id,
	prompt_tokens, completion_tokens, cached_tokens,
	summary_markdown, suggested_actions_json, error_message,
	handoff_session_id, duration_ms, started_at, finished_at, created_at`

const triageExecJoinedSelectColumns = `
	e.id, e.triage_run_id, e.step_index, e.node_id, e.command, e.command_sha256,
	e.risk_level, e.guard_rule, e.guard_reason, e.status, e.exit_code,
	e.output_text, e.output_truncated, e.duration_ms,
	e.started_at, e.finished_at, e.created_at,
	r.origin_kind, r.actor_label, r.parent_session_id, r.service_token_id`

func scanTriageRun(scanner rowScanner) (*TriageRun, error) {
	var (
		run             TriageRun
		originKind      string
		parentSessionID sql.NullString
		serviceTokenID  sql.NullString
		severity        string
		status          string
		startedAt       int64
		finishedAt      sql.NullInt64
		createdAt       int64
	)
	if err := scanner.Scan(
		&run.ID,
		&originKind,
		&parentSessionID,
		&run.ParentToolCallID,
		&serviceTokenID,
		&run.ActorLabel,
		&run.IdempotencyKey,
		&run.CronJobID,
		&severity,
		&run.NodeIDsJSON,
		&run.SkillSlugsJSON,
		&run.Objective,
		&status,
		&run.StepsUsed,
		&run.MaxSteps,
		&run.ProviderID,
		&run.ModelID,
		&run.PromptTokens,
		&run.CompletionTokens,
		&run.CachedTokens,
		&run.SummaryMarkdown,
		&run.SuggestedActionsJSON,
		&run.ErrorMessage,
		&run.HandoffSessionID,
		&run.DurationMS,
		&startedAt,
		&finishedAt,
		&createdAt,
	); err != nil {
		return nil, err
	}
	run.OriginKind = TriageOriginKind(originKind)
	run.ParentSessionID = nullableStringFromSQL(parentSessionID)
	run.ServiceTokenID = nullableStringFromSQL(serviceTokenID)
	run.Severity = TriageSeverity(severity)
	run.Status = TriageRunStatus(status)
	run.StartedAt = time.UnixMilli(startedAt).UTC()
	run.FinishedAt = nullableTimeFromSQL(finishedAt)
	run.CreatedAt = time.UnixMilli(createdAt).UTC()
	return &run, nil
}

func scanTriageExecution(scanner rowScanner) (*TriageExecution, error) {
	var (
		exec            TriageExecution
		riskLevel       string
		status          string
		exitCode        sql.NullInt64
		outputTruncated int
		startedAt       sql.NullInt64
		finishedAt      sql.NullInt64
		createdAt       int64
		originKind      string
		parentSessionID sql.NullString
		serviceTokenID  sql.NullString
	)
	if err := scanner.Scan(
		&exec.ID,
		&exec.TriageRunID,
		&exec.StepIndex,
		&exec.NodeID,
		&exec.Command,
		&exec.CommandSHA256,
		&riskLevel,
		&exec.GuardRule,
		&exec.GuardReason,
		&status,
		&exitCode,
		&exec.OutputText,
		&outputTruncated,
		&exec.DurationMS,
		&startedAt,
		&finishedAt,
		&createdAt,
		&originKind,
		&exec.ActorLabel,
		&parentSessionID,
		&serviceTokenID,
	); err != nil {
		return nil, err
	}
	exec.RiskLevel = RiskLevel(riskLevel)
	exec.Status = TriageExecutionStatus(status)
	exec.ExitCode = nullableIntFromSQL(exitCode)
	exec.OutputTruncated = outputTruncated != 0
	exec.StartedAt = nullableTimeFromSQL(startedAt)
	exec.FinishedAt = nullableTimeFromSQL(finishedAt)
	exec.CreatedAt = time.UnixMilli(createdAt).UTC()
	exec.OriginKind = TriageOriginKind(originKind)
	exec.ParentSessionID = nullableStringFromSQL(parentSessionID)
	exec.ServiceTokenID = nullableStringFromSQL(serviceTokenID)
	return &exec, nil
}

func isTriageIdempotencyConflictErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") &&
		(strings.Contains(msg, "triage_runs.service_token_id") || strings.Contains(msg, "idx_triage_runs_idempotency"))
}

func normalizeJSONArrayString(raw string, fallback string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback, true
	}
	if !strings.HasPrefix(trimmed, "[") || !json.Valid([]byte(trimmed)) {
		return "", false
	}
	return trimmed, true
}

func (r *sqliteTriageRepo) CreateRun(ctx context.Context, run *TriageRun) error {
	return r.CreateRunWithIdempotencyWindow(ctx, run, 0, time.Time{})
}

func (r *sqliteTriageRepo) CreateRunWithIdempotencyWindow(
	ctx context.Context,
	run *TriageRun,
	window time.Duration,
	now time.Time,
) error {
	if run == nil ||
		strings.TrimSpace(run.ID) == "" ||
		!run.OriginKind.IsValid() ||
		!run.Severity.IsValid() ||
		strings.TrimSpace(run.Objective) == "" ||
		run.MaxSteps <= 0 ||
		!run.Status.IsValid() {
		return fmt.Errorf("create triage run: %w", ErrInvalidInput)
	}

	nodeIDsJSON, ok := normalizeJSONArrayString(run.NodeIDsJSON, "")
	if !ok || nodeIDsJSON == "" {
		return fmt.Errorf("create triage run: invalid node_ids_json: %w", ErrInvalidInput)
	}
	skillSlugsJSON, ok := normalizeJSONArrayString(run.SkillSlugsJSON, "[]")
	if !ok {
		return fmt.Errorf("create triage run: invalid skill_slugs_json: %w", ErrInvalidInput)
	}
	suggestedJSON, ok := normalizeJSONArrayString(run.SuggestedActionsJSON, "[]")
	if !ok {
		return fmt.Errorf("create triage run: invalid suggested_actions_json: %w", ErrInvalidInput)
	}

	nowMS := timeOrNowMillis(run.CreatedAt)
	startedMS := nowMS
	if !run.StartedAt.IsZero() {
		startedMS = run.StartedAt.UTC().UnixMilli()
	}

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// L-01: Enforce bounded idempotency window without altering Migration 16's
		// partial unique index (WHERE idempotency_key != ''). Any terminal record
		// older than (now - window) has its idempotency_key cleared (preserving
		// the full audit row) before inserting the new run.
		if window > 0 && run.ServiceTokenID != nil && strings.TrimSpace(*run.ServiceTokenID) != "" && strings.TrimSpace(run.IdempotencyKey) != "" {
			refNow := now.UTC()
			if refNow.IsZero() {
				refNow = time.UnixMilli(nowMS).UTC()
			}
			cutoffMS := refNow.Add(-window).UnixMilli()
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE triage_runs
				 SET idempotency_key = ''
				 WHERE service_token_id = ?
				   AND idempotency_key = ?
				   AND status != 'running'
				   AND created_at < ?`,
				strings.TrimSpace(*run.ServiceTokenID),
				strings.TrimSpace(run.IdempotencyKey),
				cutoffMS,
			); err != nil {
				return mapSQLiteErr("expire stale triage idempotency key", err)
			}
		}

		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO triage_runs (
				id, origin_kind, parent_session_id, parent_tool_call_id,
				service_token_id, actor_label, idempotency_key, cron_job_id, severity,
				node_ids_json, skill_slugs_json, objective, status,
				steps_used, max_steps, provider_id, model_id,
				prompt_tokens, completion_tokens, cached_tokens,
				summary_markdown, suggested_actions_json, error_message,
				handoff_session_id, duration_ms, started_at, finished_at, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			run.ID,
			string(run.OriginKind),
			nullableStringToSQL(run.ParentSessionID),
			run.ParentToolCallID,
			nullableStringToSQL(run.ServiceTokenID),
			run.ActorLabel,
			run.IdempotencyKey,
			strings.TrimSpace(run.CronJobID),
			string(run.Severity),
			nodeIDsJSON,
			skillSlugsJSON,
			run.Objective,
			string(run.Status),
			run.StepsUsed,
			run.MaxSteps,
			run.ProviderID,
			run.ModelID,
			run.PromptTokens,
			run.CompletionTokens,
			run.CachedTokens,
			run.SummaryMarkdown,
			suggestedJSON,
			run.ErrorMessage,
			run.HandoffSessionID,
			run.DurationMS,
			startedMS,
			nullableTimeToSQL(run.FinishedAt),
			nowMS,
		)
		if err != nil {
			if isTriageIdempotencyConflictErr(err) {
				return fmt.Errorf("create triage run idempotency conflict: %w: %w (%v)", ErrIdempotencyKeyExists, ErrAlreadyExists, err)
			}
			return mapSQLiteErr("create triage run", err)
		}
		return nil
	})
}

func (r *sqliteTriageRepo) GetRunByID(ctx context.Context, id string) (*TriageRun, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("get triage run by id: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+triageRunSelectColumns+` FROM triage_runs WHERE id = ?`,
		id,
	)
	run, err := scanTriageRun(row)
	if err != nil {
		return nil, mapSQLiteErr("get triage run by id", err)
	}
	return run, nil
}

func (r *sqliteTriageRepo) GetRunByIdempotencyKey(ctx context.Context, serviceTokenID, idempotencyKey string) (*TriageRun, error) {
	serviceTokenID = strings.TrimSpace(serviceTokenID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if serviceTokenID == "" || idempotencyKey == "" {
		return nil, fmt.Errorf("get triage run by idempotency key: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+triageRunSelectColumns+`
		 FROM triage_runs
		 WHERE service_token_id = ? AND idempotency_key = ?`,
		serviceTokenID,
		idempotencyKey,
	)
	run, err := scanTriageRun(row)
	if err != nil {
		return nil, mapSQLiteErr("get triage run by idempotency key", err)
	}
	return run, nil
}

func (r *sqliteTriageRepo) ListRuns(ctx context.Context, filter TriageRunFilter) ([]*TriageRun, int, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.OriginKind != "" {
		clauses = append(clauses, "origin_kind = ?")
		args = append(args, string(filter.OriginKind))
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
	if v := strings.TrimSpace(filter.ParentSessionID); v != "" {
		clauses = append(clauses, "parent_session_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.ServiceTokenID); v != "" {
		clauses = append(clauses, "service_token_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.CronJobID); v != "" {
		clauses = append(clauses, "cron_job_id = ?")
		args = append(args, v)
	}
	if filter.Severity != "" {
		clauses = append(clauses, "severity = ?")
		args = append(args, string(filter.Severity))
	}
	if v := strings.TrimSpace(filter.NodeID); v != "" {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM json_each(triage_runs.node_ids_json) WHERE json_each.value = ?)")
		args = append(args, v)
	}
	if len(filter.AllowedNodeIDs) > 0 {
		seen := make(map[string]struct{}, len(filter.AllowedNodeIDs))
		cleanAllowed := make([]string, 0, len(filter.AllowedNodeIDs))
		for _, raw := range filter.AllowedNodeIDs {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			cleanAllowed = append(cleanAllowed, id)
		}
		if len(cleanAllowed) == 0 {
			return []*TriageRun{}, 0, nil
		}
		placeholders := make([]string, len(cleanAllowed))
		for i, id := range cleanAllowed {
			placeholders[i] = "?"
			args = append(args, id)
		}
		clauses = append(clauses,
			"json_valid(triage_runs.node_ids_json) "+
				"AND json_type(triage_runs.node_ids_json) = 'array' "+
				"AND json_array_length(triage_runs.node_ids_json) > 0 "+
				"AND NOT EXISTS (SELECT 1 FROM json_each(triage_runs.node_ids_json) "+
				"WHERE json_each.type != 'text' OR TRIM(json_each.value) = '' OR json_each.value NOT IN ("+strings.Join(placeholders, ",")+"))",
		)
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		like := EscapeLikePattern(q)
		clauses = append(clauses, `(objective LIKE ? ESCAPE '\' OR summary_markdown LIKE ? ESCAPE '\' OR actor_label LIKE ? ESCAPE '\' OR id LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like, like)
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

	var total int
	if err := r.store.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM triage_runs`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count triage runs: %w", err)
	}
	if total == 0 {
		return []*TriageRun{}, 0, nil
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

	querySQL := `SELECT ` + triageRunSelectColumns + ` FROM triage_runs` + whereSQL + ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any(nil), args...), limit, offset)

	rows, err := r.store.db.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list triage runs: %w", err)
	}
	defer rows.Close()

	result := make([]*TriageRun, 0, minInt(limit, total))
	for rows.Next() {
		run, scanErr := scanTriageRun(rows)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("scan triage run: %w", scanErr)
		}
		result = append(result, run)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate triage runs: %w", err)
	}
	return result, total, nil
}

func (r *sqliteTriageRepo) UpdateRunProgress(ctx context.Context, id string, update TriageRunProgressUpdate) error {
	id = strings.TrimSpace(id)
	if id == "" || update.StepsUsed < 0 || update.PromptTokens < 0 || update.CompletionTokens < 0 || update.CachedTokens < 0 {
		return fmt.Errorf("update triage run progress: %w", ErrInvalidInput)
	}

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE triage_runs
			 SET steps_used = ?,
			     prompt_tokens = ?,
			     completion_tokens = ?,
			     cached_tokens = ?,
			     provider_id = CASE WHEN ? != '' THEN ? ELSE provider_id END,
			     model_id = CASE WHEN ? != '' THEN ? ELSE model_id END
			 WHERE id = ? AND status = 'running'`,
			update.StepsUsed,
			update.PromptTokens,
			update.CompletionTokens,
			update.CachedTokens,
			strings.TrimSpace(update.ProviderID),
			strings.TrimSpace(update.ProviderID),
			strings.TrimSpace(update.ModelID),
			strings.TrimSpace(update.ModelID),
			id,
		)
		if err != nil {
			return mapSQLiteErr("update triage run progress", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("update triage run progress rows affected: %w", err)
		}
		if affected == 0 {
			var curStatus string
			if scanErr := tx.QueryRowContext(ctx, `SELECT status FROM triage_runs WHERE id = ?`, id).Scan(&curStatus); scanErr != nil {
				return mapSQLiteErr("update triage run progress", scanErr)
			}
			return fmt.Errorf("update triage run %q progress (status=%s): %w", id, curStatus, ErrConflict)
		}
		return nil
	})
}

func (r *sqliteTriageRepo) FinishRun(ctx context.Context, id string, params TriageRunFinishParams) (*TriageRun, error) {
	id = strings.TrimSpace(id)
	if id == "" || !params.Status.IsTerminal() || !params.Severity.IsValid() {
		return nil, fmt.Errorf("finish triage run: %w", ErrInvalidInput)
	}

	suggestedJSON, ok := normalizeJSONArrayString(params.SuggestedActionsJSON, "[]")
	if !ok {
		return nil, fmt.Errorf("finish triage run: invalid suggested_actions_json: %w", ErrInvalidInput)
	}
	finishedMS := timeOrNowMillis(params.FinishedAt)
	durationMS := params.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}

	var updated *TriageRun
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE triage_runs
			 SET status = ?,
			     severity = CASE WHEN ? != '' THEN ? ELSE severity END,
			     steps_used = CASE WHEN ? > steps_used THEN ? ELSE steps_used END,
			     prompt_tokens = CASE WHEN ? > prompt_tokens THEN ? ELSE prompt_tokens END,
			     completion_tokens = CASE WHEN ? > completion_tokens THEN ? ELSE completion_tokens END,
			     cached_tokens = CASE WHEN ? > cached_tokens THEN ? ELSE cached_tokens END,
			     provider_id = CASE WHEN ? != '' THEN ? ELSE provider_id END,
			     model_id = CASE WHEN ? != '' THEN ? ELSE model_id END,
			     summary_markdown = ?,
			     suggested_actions_json = ?,
			     error_message = ?,
			     duration_ms = CASE WHEN ? > 0 THEN ? ELSE MAX(0, ? - started_at) END,
			     finished_at = ?
			 WHERE id = ? AND status = 'running'`,
			string(params.Status),
			string(params.Severity),
			string(params.Severity),
			params.StepsUsed,
			params.StepsUsed,
			params.PromptTokens,
			params.PromptTokens,
			params.CompletionTokens,
			params.CompletionTokens,
			params.CachedTokens,
			params.CachedTokens,
			strings.TrimSpace(params.ProviderID),
			strings.TrimSpace(params.ProviderID),
			strings.TrimSpace(params.ModelID),
			strings.TrimSpace(params.ModelID),
			params.SummaryMarkdown,
			suggestedJSON,
			strings.TrimSpace(params.ErrorMessage),
			durationMS,
			durationMS,
			finishedMS,
			finishedMS,
			id,
		)
		if err != nil {
			return mapSQLiteErr("finish triage run", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("finish triage run rows affected: %w", err)
		}
		if affected == 0 {
			var curStatus string
			if scanErr := tx.QueryRowContext(ctx, `SELECT status FROM triage_runs WHERE id = ?`, id).Scan(&curStatus); scanErr != nil {
				return mapSQLiteErr("finish triage run", scanErr)
			}
			return fmt.Errorf("finish triage run %q (status=%s): %w", id, curStatus, ErrConflict)
		}

		row := tx.QueryRowContext(
			ctx,
			`SELECT `+triageRunSelectColumns+` FROM triage_runs WHERE id = ?`,
			id,
		)
		run, scanErr := scanTriageRun(row)
		if scanErr != nil {
			return mapSQLiteErr("reload finished triage run", scanErr)
		}
		updated = run
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *sqliteTriageRepo) SetHandoffSessionID(ctx context.Context, id, handoffSessionID string) error {
	id = strings.TrimSpace(id)
	handoffSessionID = strings.TrimSpace(handoffSessionID)
	if id == "" || handoffSessionID == "" {
		return fmt.Errorf("set triage handoff session id: %w", ErrInvalidInput)
	}

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE triage_runs SET handoff_session_id = ? WHERE id = ?`,
			handoffSessionID,
			id,
		)
		if err != nil {
			return mapSQLiteErr("set triage handoff session id", err)
		}
		return ensureRowsAffected(res, "set triage handoff session id")
	})
}

// HandoffRun atomically verifies run status, reuses an existing non-deleted
// handoff session when !ForceNew, or creates the session, binds still-existing
// nodes, inserts the structured triage_handoff system message, and updates
// triage_runs.handoff_session_id — all within a single SQLite write transaction (M-03).
func (r *sqliteTriageRepo) HandoffRun(ctx context.Context, params TriageHandoffParams) (*TriageHandoffResult, error) {
	runID := strings.TrimSpace(params.TriageRunID)
	if runID == "" || params.BuildPayload == nil {
		return nil, fmt.Errorf("handoff triage run: %w", ErrInvalidInput)
	}
	maxNodes := params.MaxSessionNodes
	if maxNodes <= 0 {
		maxNodes = 10
	}

	var result *TriageHandoffResult
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		runRow := tx.QueryRowContext(
			ctx,
			`SELECT `+triageRunSelectColumns+` FROM triage_runs WHERE id = ?`,
			runID,
		)
		run, err := scanTriageRun(runRow)
		if err != nil {
			return mapSQLiteErr("handoff triage run lookup", err)
		}
		if run.Status != TriageRunStatusCompleted && run.Status != TriageRunStatusPartial {
			return fmt.Errorf("handoff triage run %q (status=%s): %w", runID, run.Status, ErrConflict)
		}

		// Idempotent reuse if !ForceNew and existing handoff_session_id still exists in sessions.
		if !params.ForceNew && strings.TrimSpace(run.HandoffSessionID) != "" {
			existingSessID := strings.TrimSpace(run.HandoffSessionID)
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sessions WHERE id = ?`, existingSessID).Scan(&exists); err != nil {
				return fmt.Errorf("verify existing handoff session %q: %w", existingSessID, err)
			}
			if exists > 0 {
				nodeRows, err := tx.QueryContext(
					ctx,
					`SELECT node_id FROM session_nodes WHERE session_id = ? ORDER BY added_at ASC, node_id ASC`,
					existingSessID,
				)
				if err != nil {
					return fmt.Errorf("list reused handoff session nodes: %w", err)
				}
				boundIDs := make([]string, 0)
				for nodeRows.Next() {
					var nid string
					if scanErr := nodeRows.Scan(&nid); scanErr != nil {
						_ = nodeRows.Close()
						return fmt.Errorf("scan reused handoff session node: %w", scanErr)
					}
					if strings.TrimSpace(nid) != "" {
						boundIDs = append(boundIDs, nid)
					}
				}
				if rowsErr := nodeRows.Err(); rowsErr != nil {
					_ = nodeRows.Close()
					return fmt.Errorf("iterate reused handoff session nodes: %w", rowsErr)
				}
				_ = nodeRows.Close()

				result = &TriageHandoffResult{
					SessionID:    existingSessID,
					Reused:       true,
					OrigNodeIDs:  dedupeNonEmptyStrings(run.NodeIDs()),
					BoundNodeIDs: boundIDs,
				}
				return nil
			}
		}

		// Filter original target nodes against live rows in nodes table inside the same tx.
		origNodeIDs := dedupeNonEmptyStrings(run.NodeIDs())
		validNodeIDs := make([]string, 0, len(origNodeIDs))
		missingNodeIDs := make([]string, 0)
		if len(origNodeIDs) > 0 {
			placeholders := make([]string, len(origNodeIDs))
			args := make([]any, len(origNodeIDs))
			for i, nid := range origNodeIDs {
				placeholders[i] = "?"
				args[i] = nid
			}
			nRows, err := tx.QueryContext(
				ctx,
				`SELECT id FROM nodes WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
				args...,
			)
			if err != nil {
				return fmt.Errorf("verify handoff target nodes: %w", err)
			}
			existsMap := make(map[string]struct{}, len(origNodeIDs))
			for nRows.Next() {
				var nid string
				if scanErr := nRows.Scan(&nid); scanErr != nil {
					_ = nRows.Close()
					return fmt.Errorf("scan handoff target node: %w", scanErr)
				}
				existsMap[nid] = struct{}{}
			}
			if rowsErr := nRows.Err(); rowsErr != nil {
				_ = nRows.Close()
				return fmt.Errorf("iterate handoff target nodes: %w", rowsErr)
			}
			_ = nRows.Close()

			for _, nid := range origNodeIDs {
				if _, ok := existsMap[nid]; ok {
					if len(validNodeIDs) < maxNodes {
						validNodeIDs = append(validNodeIDs, nid)
					}
				} else {
					missingNodeIDs = append(missingNodeIDs, nid)
				}
			}
		}

		// Load evidence execution IDs inside the same tx.
		execRows, err := tx.QueryContext(
			ctx,
			`SELECT id FROM triage_executions WHERE triage_run_id = ? ORDER BY step_index ASC, created_at ASC, id ASC`,
			run.ID,
		)
		if err != nil {
			return fmt.Errorf("load handoff evidence executions: %w", err)
		}
		evidenceIDs := make([]string, 0)
		for execRows.Next() {
			var exID string
			if scanErr := execRows.Scan(&exID); scanErr != nil {
				_ = execRows.Close()
				return fmt.Errorf("scan handoff evidence execution id: %w", scanErr)
			}
			if strings.TrimSpace(exID) != "" {
				evidenceIDs = append(evidenceIDs, exID)
			}
		}
		if rowsErr := execRows.Err(); rowsErr != nil {
			_ = execRows.Close()
			return fmt.Errorf("iterate handoff evidence execution ids: %w", rowsErr)
		}
		_ = execRows.Close()

		sess, bindings, msg, err := params.BuildPayload(run, origNodeIDs, validNodeIDs, missingNodeIDs, evidenceIDs)
		if err != nil {
			return err
		}
		if sess == nil || strings.TrimSpace(sess.ID) == "" || msg == nil || strings.TrimSpace(msg.ID) == "" {
			return fmt.Errorf("handoff build payload returned incomplete session or message: %w", ErrInvalidInput)
		}

		titleSource := sess.TitleSource
		if titleSource == "" {
			titleSource = SessionTitleSourceManual
		}
		if !titleSource.IsValid() {
			return fmt.Errorf("handoff invalid session title_source %q: %w", titleSource, ErrInvalidInput)
		}
		createdMS := timeOrNowMillis(sess.CreatedAt)
		updatedMS := createdMS
		if !sess.UpdatedAt.IsZero() {
			updatedMS = sess.UpdatedAt.UTC().UnixMilli()
		}

		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO sessions (
				id, title, title_source, llm_provider_id, auto_mode_until,
				system_prompt_snapshot, prompt_snapshot_meta_json, affinity_epoch,
				cache_stats_json, rollup_anchor_message_id, rollup_summary_text,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sess.ID,
			sess.Title,
			string(titleSource),
			nullableStringToSQL(sess.LLMProviderID),
			nullableTimeToSQL(sess.AutoModeUntil),
			sess.SystemPromptSnapshot,
			defaultIfEmpty(sess.PromptSnapshotMetaJSON, "{}"),
			sess.AffinityEpoch,
			defaultIfEmpty(sess.CacheStatsJSON, "{}"),
			sess.RollupAnchorMessageID,
			sess.RollupSummaryText,
			createdMS,
			updatedMS,
		); err != nil {
			return mapSQLiteErr("create handoff session", err)
		}

		if len(bindings) > 0 {
			for _, sn := range bindings {
				if sn == nil || strings.TrimSpace(sn.NodeID) == "" {
					return fmt.Errorf("handoff invalid session node binding: %w", ErrInvalidInput)
				}
				if _, err := tx.ExecContext(
					ctx,
					`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES (?, ?, ?, ?)`,
					sess.ID,
					sn.NodeID,
					sn.ColorToken,
					timeOrNowMillis(sn.AddedAt),
				); err != nil {
					return mapSQLiteErr("bind handoff session node", err)
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET scope_generation = scope_generation + 1 WHERE id = ?`, sess.ID); err != nil {
				return mapSQLiteErr("bump scope generation on handoff", err)
			}
		}

		var assignedSeq int64
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE session_id = ?`,
			sess.ID,
		).Scan(&assignedSeq); err != nil {
			return fmt.Errorf("allocate handoff message seq: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO messages (id, session_id, role, content, tool_calls_json, blocks_json, seq, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.ID,
			sess.ID,
			string(msg.Role),
			msg.Content,
			defaultIfEmpty(msg.ToolCallsJSON, "[]"),
			msg.BlocksJSON,
			assignedSeq,
			timeOrNowMillis(msg.CreatedAt),
		); err != nil {
			return mapSQLiteErr("create handoff message", err)
		}

		res, err := tx.ExecContext(
			ctx,
			`UPDATE triage_runs SET handoff_session_id = ? WHERE id = ?`,
			sess.ID,
			run.ID,
		)
		if err != nil {
			return mapSQLiteErr("update triage handoff_session_id", err)
		}
		if err := ensureRowsAffected(res, "update triage handoff_session_id"); err != nil {
			return err
		}

		result = &TriageHandoffResult{
			SessionID:      sess.ID,
			Reused:         false,
			OrigNodeIDs:    origNodeIDs,
			BoundNodeIDs:   validNodeIDs,
			MissingNodeIDs: missingNodeIDs,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *sqliteTriageRepo) MarkOrphanedRunningAsFailed(ctx context.Context, reason string, now time.Time) (int64, error) {
	affected, _, err := r.MarkOrphanedRunningAsFailedDetailed(ctx, reason, now, 5)
	return affected, err
}

func (r *sqliteTriageRepo) MarkOrphanedRunningAsFailedDetailed(
	ctx context.Context,
	reason string,
	now time.Time,
	circuitBreakerThreshold int,
) (int64, []OrphanedCronBreakEvent, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "server_restarted"
	}
	if circuitBreakerThreshold <= 0 {
		circuitBreakerThreshold = 5
	}
	nowMS := timeOrNowMillis(now)

	var (
		affectedRuns int64
		events       []OrphanedCronBreakEvent
	)
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// L-06: Capture orphaned running cron_triage runs in chronological order
		// before marking them failed so their parent cron_triage_jobs advance
		// consecutive_failures and trip circuit breaker atomically in the same tx.
		type orphanCronRun struct {
			runID       string
			cronJobID   string
			nodeIDsJSON string
			objective   string
		}
		rows, err := tx.QueryContext(
			ctx,
			`SELECT id, cron_job_id, node_ids_json, objective
			 FROM triage_runs
			 WHERE status = 'running'
			   AND origin_kind = 'cron_triage'
			   AND cron_job_id != ''
			 ORDER BY created_at ASC, id ASC`,
		)
		if err != nil {
			return fmt.Errorf("query orphaned running cron triage runs: %w", err)
		}
		var orphanCronRuns []orphanCronRun
		for rows.Next() {
			var item orphanCronRun
			if scanErr := rows.Scan(&item.runID, &item.cronJobID, &item.nodeIDsJSON, &item.objective); scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("scan orphaned running cron triage run: %w", scanErr)
			}
			orphanCronRuns = append(orphanCronRuns, item)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate orphaned running cron triage runs: %w", rowsErr)
		}
		if closeErr := rows.Close(); closeErr != nil {
			return fmt.Errorf("close orphaned running cron triage runs: %w", closeErr)
		}

		if _, err := tx.ExecContext(
			ctx,
			`UPDATE triage_executions
			 SET status = 'failed',
			     finished_at = COALESCE(finished_at, ?),
			     duration_ms = CASE
			         WHEN duration_ms > 0 THEN duration_ms
			         ELSE MAX(0, ? - COALESCE(started_at, created_at))
			     END
			 WHERE status = 'running'`,
			nowMS,
			nowMS,
		); err != nil {
			return fmt.Errorf("mark orphaned running triage executions failed: %w", err)
		}

		res, err := tx.ExecContext(
			ctx,
			`UPDATE triage_runs
			 SET status = 'failed',
			     error_message = CASE WHEN error_message = '' THEN ? ELSE error_message END,
			     finished_at = COALESCE(finished_at, ?),
			     duration_ms = CASE
			         WHEN duration_ms > 0 THEN duration_ms
			         ELSE MAX(0, ? - started_at)
			     END
			 WHERE status = 'running'`,
			reason,
			nowMS,
			nowMS,
		)
		if err != nil {
			return fmt.Errorf("mark orphaned running triage runs failed: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("mark orphaned running triage runs rows affected: %w", err)
		}
		affectedRuns = affected

		if len(orphanCronRuns) == 0 {
			return nil
		}

		type jobAgg struct {
			jobID       string
			count       int
			lastRunID   string
			nodeIDsJSON string
			objective   string
		}
		aggOrder := make([]string, 0, len(orphanCronRuns))
		aggByJob := make(map[string]*jobAgg, len(orphanCronRuns))
		for _, item := range orphanCronRuns {
			jid := strings.TrimSpace(item.cronJobID)
			if jid == "" {
				continue
			}
			agg, ok := aggByJob[jid]
			if !ok {
				agg = &jobAgg{jobID: jid}
				aggByJob[jid] = agg
				aggOrder = append(aggOrder, jid)
			}
			agg.count++
			agg.lastRunID = item.runID
			agg.nodeIDsJSON = item.nodeIDsJSON
			agg.objective = item.objective
		}

		events = make([]OrphanedCronBreakEvent, 0, len(aggOrder))
		for _, jid := range aggOrder {
			agg := aggByJob[jid]
			var (
				jobName        string
				jobNodeIDsJSON string
				jobObjective   string
				wasEnabled     int
				curFailures    int
			)
			scanErr := tx.QueryRowContext(
				ctx,
				`SELECT name, node_ids_json, objective, enabled, consecutive_failures
				 FROM cron_triage_jobs
				 WHERE id = ?`,
				jid,
			).Scan(&jobName, &jobNodeIDsJSON, &jobObjective, &wasEnabled, &curFailures)
			if scanErr != nil {
				if scanErr == sql.ErrNoRows {
					continue
				}
				return fmt.Errorf("load cron job %q during orphan cleanup: %w", jid, scanErr)
			}

			newFailures := curFailures + agg.count
			tripped := wasEnabled != 0 && newFailures >= circuitBreakerThreshold
			persistedErr := reason
			if tripped {
				persistedErr = "circuit_breaker_paused"
			}

			if tripped {
				if _, err := tx.ExecContext(
					ctx,
					`UPDATE cron_triage_jobs
					 SET consecutive_failures = ?,
					     last_run_id = ?,
					     last_run_status = 'failed',
					     last_severity = '',
					     last_error = ?,
					     last_run_at = ?,
					     enabled = 0,
					     next_run_at = NULL,
					     updated_at = ?
					 WHERE id = ?`,
					newFailures,
					agg.lastRunID,
					persistedErr,
					nowMS,
					nowMS,
					jid,
				); err != nil {
					return fmt.Errorf("trip circuit breaker on orphaned cron job %q: %w", jid, err)
				}
			} else {
				if _, err := tx.ExecContext(
					ctx,
					`UPDATE cron_triage_jobs
					 SET consecutive_failures = ?,
					     last_run_id = ?,
					     last_run_status = 'failed',
					     last_severity = '',
					     last_error = ?,
					     last_run_at = ?,
					     updated_at = ?
					 WHERE id = ?`,
					newFailures,
					agg.lastRunID,
					persistedErr,
					nowMS,
					nowMS,
					jid,
				); err != nil {
					return fmt.Errorf("update orphaned cron job %q failure count: %w", jid, err)
				}
			}

			nodeIDs := decodeStringSliceJSON(jobNodeIDsJSON)
			if len(nodeIDs) == 0 {
				nodeIDs = decodeStringSliceJSON(agg.nodeIDsJSON)
			}
			obj := strings.TrimSpace(jobObjective)
			if obj == "" {
				obj = strings.TrimSpace(agg.objective)
			}
			events = append(events, OrphanedCronBreakEvent{
				JobID:               jid,
				JobName:             jobName,
				LastRunID:           agg.lastRunID,
				ConsecutiveFailures: newFailures,
				CircuitBroken:       tripped,
				NodeIDs:             nodeIDs,
				Objective:           obj,
			})
		}

		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return affectedRuns, events, nil
}

// PruneHealthyCronRuns removes aged or over-quota healthy cron_triage runs
// (cascading to triage_executions via ON DELETE CASCADE). Warning, critical,
// running, and handoff-linked runs are strictly preserved.
func (r *sqliteTriageRepo) PruneHealthyCronRuns(ctx context.Context, olderThan time.Time, maxKeepPerJob int) (int64, error) {
	if olderThan.IsZero() && maxKeepPerJob <= 0 {
		return 0, nil
	}

	var totalDeleted int64
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if !olderThan.IsZero() {
			res, err := tx.ExecContext(
				ctx,
				`DELETE FROM triage_runs
				 WHERE origin_kind = 'cron_triage'
				   AND severity = 'healthy'
				   AND status != 'running'
				   AND handoff_session_id = ''
				   AND created_at < ?`,
				olderThan.UTC().UnixMilli(),
			)
			if err != nil {
				return fmt.Errorf("prune aged healthy cron triage runs: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("prune aged healthy cron triage runs rows affected: %w", err)
			}
			totalDeleted += n
		}

		if maxKeepPerJob > 0 {
			res, err := tx.ExecContext(
				ctx,
				`DELETE FROM triage_runs
				 WHERE id IN (
					SELECT id FROM (
						SELECT id,
							ROW_NUMBER() OVER (PARTITION BY cron_job_id ORDER BY created_at DESC, id DESC) AS rn
						FROM triage_runs
						WHERE origin_kind = 'cron_triage'
						  AND severity = 'healthy'
						  AND status != 'running'
						  AND handoff_session_id = ''
					) ranked
					WHERE ranked.rn > ?
				 )`,
				maxKeepPerJob,
			)
			if err != nil {
				return fmt.Errorf("prune excess healthy cron triage runs: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("prune excess healthy cron triage runs rows affected: %w", err)
			}
			totalDeleted += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return totalDeleted, nil
}

func (r *sqliteTriageRepo) CreateExecution(ctx context.Context, exec *TriageExecution) error {
	if exec == nil ||
		strings.TrimSpace(exec.ID) == "" ||
		strings.TrimSpace(exec.TriageRunID) == "" ||
		exec.StepIndex < 0 ||
		strings.TrimSpace(exec.NodeID) == "" ||
		exec.Command == "" ||
		strings.TrimSpace(exec.CommandSHA256) == "" ||
		(exec.RiskLevel != RiskLevelL1 && exec.RiskLevel != RiskLevelL2 && exec.RiskLevel != RiskLevelL3) ||
		!exec.Status.IsValid() {
		return fmt.Errorf("create triage execution: %w", ErrInvalidInput)
	}

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO triage_executions (
				id, triage_run_id, step_index, node_id, command, command_sha256,
				risk_level, guard_rule, guard_reason, status, exit_code,
				output_text, output_truncated, duration_ms, started_at, finished_at, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			exec.ID,
			exec.TriageRunID,
			exec.StepIndex,
			exec.NodeID,
			exec.Command,
			exec.CommandSHA256,
			string(exec.RiskLevel),
			exec.GuardRule,
			exec.GuardReason,
			string(exec.Status),
			nullableIntToSQL(exec.ExitCode),
			exec.OutputText,
			boolToSQL(exec.OutputTruncated),
			exec.DurationMS,
			nullableTimeToSQL(exec.StartedAt),
			nullableTimeToSQL(exec.FinishedAt),
			timeOrNowMillis(exec.CreatedAt),
		)
		if err != nil {
			return mapSQLiteErr("create triage execution", err)
		}
		return nil
	})
}

func (r *sqliteTriageRepo) GetExecutionByID(ctx context.Context, id string) (*TriageExecution, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("get triage execution by id: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+triageExecJoinedSelectColumns+`
		 FROM triage_executions e
		 INNER JOIN triage_runs r ON r.id = e.triage_run_id
		 WHERE e.id = ?`,
		id,
	)
	exec, err := scanTriageExecution(row)
	if err != nil {
		return nil, mapSQLiteErr("get triage execution by id", err)
	}
	return exec, nil
}

func (r *sqliteTriageRepo) ListExecutionsByRun(ctx context.Context, triageRunID string) ([]*TriageExecution, error) {
	triageRunID = strings.TrimSpace(triageRunID)
	if triageRunID == "" {
		return nil, fmt.Errorf("list triage executions by run: %w", ErrInvalidInput)
	}
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+triageExecJoinedSelectColumns+`
		 FROM triage_executions e
		 INNER JOIN triage_runs r ON r.id = e.triage_run_id
		 WHERE e.triage_run_id = ?
		 ORDER BY e.step_index ASC, e.created_at ASC, e.id ASC`,
		triageRunID,
	)
	if err != nil {
		return nil, fmt.Errorf("list triage executions by run: %w", err)
	}
	defer rows.Close()

	result := make([]*TriageExecution, 0)
	for rows.Next() {
		exec, scanErr := scanTriageExecution(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan triage execution: %w", scanErr)
		}
		result = append(result, exec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate triage executions by run: %w", err)
	}
	return result, nil
}

func (r *sqliteTriageRepo) ListExecutionsForAudit(ctx context.Context, filter TriageExecutionAuditFilter) ([]*TriageExecution, error) {
	var (
		clauses []string
		args    []any
	)
	if v := strings.TrimSpace(filter.SessionID); v != "" {
		clauses = append(clauses, "r.parent_session_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.TriageRunID); v != "" {
		clauses = append(clauses, "e.triage_run_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.ServiceTokenID); v != "" {
		clauses = append(clauses, "r.service_token_id = ?")
		args = append(args, v)
	}
	if filter.OriginKind != "" {
		clauses = append(clauses, "r.origin_kind = ?")
		args = append(args, string(filter.OriginKind))
	}
	if v := strings.TrimSpace(filter.NodeID); v != "" {
		clauses = append(clauses, "e.node_id = ?")
		args = append(args, v)
	}
	if filter.RiskLevel != "" {
		clauses = append(clauses, "e.risk_level = ?")
		args = append(args, string(filter.RiskLevel))
	}
	if filter.Status != "" {
		clauses = append(clauses, "e.status = ?")
		args = append(args, string(filter.Status))
	}
	if q := strings.TrimSpace(filter.CommandQuery); q != "" {
		clauses = append(clauses, `e.command LIKE ? ESCAPE '\'`)
		args = append(args, EscapeLikePattern(q))
	}
	if filter.From != nil {
		clauses = append(clauses, "e.created_at >= ?")
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		clauses = append(clauses, "e.created_at <= ?")
		args = append(args, filter.To.UTC().UnixMilli())
	}

	query := `SELECT ` + triageExecJoinedSelectColumns + `
		FROM triage_executions e
		INNER JOIN triage_runs r ON r.id = e.triage_run_id`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY e.created_at DESC, e.id DESC"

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
		return nil, fmt.Errorf("list triage executions for audit: %w", err)
	}
	defer rows.Close()

	result := make([]*TriageExecution, 0)
	for rows.Next() {
		exec, scanErr := scanTriageExecution(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan triage execution for audit: %w", scanErr)
		}
		result = append(result, exec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate triage executions for audit: %w", err)
	}
	return result, nil
}

func (r *sqliteTriageRepo) FinishExecution(ctx context.Context, id string, params TriageExecutionFinishParams) (*TriageExecution, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("finish triage execution: %w", ErrInvalidInput)
	}
	switch params.Status {
	case TriageExecStatusCompleted, TriageExecStatusFailed, TriageExecStatusCanceled:
	default:
		return nil, fmt.Errorf("finish triage execution: invalid terminal status %q: %w", params.Status, ErrInvalidInput)
	}

	finishedMS := timeOrNowMillis(params.FinishedAt)
	durationMS := params.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}

	var updated *TriageExecution
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE triage_executions
			 SET status = ?,
			     exit_code = ?,
			     output_text = ?,
			     output_truncated = ?,
			     duration_ms = CASE WHEN ? > 0 THEN ? ELSE MAX(0, ? - COALESCE(started_at, created_at)) END,
			     finished_at = ?
			 WHERE id = ? AND status = 'running'`,
			string(params.Status),
			nullableIntToSQL(params.ExitCode),
			params.OutputText,
			boolToSQL(params.OutputTruncated),
			durationMS,
			durationMS,
			finishedMS,
			finishedMS,
			id,
		)
		if err != nil {
			return mapSQLiteErr("finish triage execution", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("finish triage execution rows affected: %w", err)
		}
		if affected == 0 {
			var curStatus string
			if scanErr := tx.QueryRowContext(ctx, `SELECT status FROM triage_executions WHERE id = ?`, id).Scan(&curStatus); scanErr != nil {
				return mapSQLiteErr("finish triage execution", scanErr)
			}
			return fmt.Errorf("finish triage execution %q (status=%s): %w", id, curStatus, ErrConflict)
		}

		row := tx.QueryRowContext(
			ctx,
			`SELECT `+triageExecJoinedSelectColumns+`
			 FROM triage_executions e
			 INNER JOIN triage_runs r ON r.id = e.triage_run_id
			 WHERE e.id = ?`,
			id,
		)
		exec, scanErr := scanTriageExecution(row)
		if scanErr != nil {
			return mapSQLiteErr("reload finished triage execution", scanErr)
		}
		updated = exec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}
