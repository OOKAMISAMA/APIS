package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/cron"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	maxCronBodyBytes        = 64 * 1024
	maxCronNameRunes        = 80
	maxCronObjectiveRunes   = 500
	minCronNodes            = 1
	maxCronNodes            = 5
	maxCronSkills           = 3
	defaultCronMaxSteps     = 6
	minCronMaxSteps         = 1
	maxCronMaxSteps         = 10
	defaultCronTimeoutSec   = 120
	minCronTimeoutSec       = 15
	maxCronTimeoutSec       = 180
	manualTriggerWaitLimit  = 5 * time.Second

	errCodeCronJobNotFound      = "CRON_JOB_NOT_FOUND"
	errCodeCronInvalidInput     = "CRON_INVALID_INPUT"
	errCodeCronInvalidExpr      = "CRON_INVALID_EXPRESSION"
	errCodeCronInvalidTimezone  = "CRON_INVALID_TIMEZONE"
	errCodeCronIntervalTooShort = "CRON_INTERVAL_TOO_SHORT"
	errCodeCronSchedulerDown    = "CRON_SCHEDULER_UNAVAILABLE"
)

// CronJobDTO is the Web Admin HTTP representation of a scheduled read-only cron triage job.
type CronJobDTO struct {
	ID                    string                      `json:"id"`
	Name                  string                      `json:"name"`
	CronExpr              string                      `json:"cron_expr"`
	Timezone              string                      `json:"timezone"`
	NodeIDs               []string                    `json:"node_ids"`
	SkillSlugs            []string                    `json:"skill_slugs"`
	Objective             string                      `json:"objective"`
	MaxSteps              int                         `json:"max_steps"`
	TimeoutSec            int                         `json:"timeout_sec"`
	NotifyMinSeverity     store.CronNotifyMinSeverity `json:"notify_min_severity"`
	AutoHandoffOnCritical bool                        `json:"auto_handoff_on_critical"`
	Enabled               bool                        `json:"enabled"`
	ConsecutiveFailures   int                         `json:"consecutive_failures"`
	LastRunID             string                      `json:"last_run_id,omitempty"`
	LastRunStatus         string                      `json:"last_run_status,omitempty"`
	LastSeverity          string                      `json:"last_severity,omitempty"`
	LastError             string                      `json:"last_error,omitempty"`
	LastRunAt             *time.Time                  `json:"last_run_at,omitempty"`
	NextRunAt             *time.Time                  `json:"next_run_at,omitempty"`
	CreatedAt             time.Time                   `json:"created_at"`
	UpdatedAt             time.Time                   `json:"updated_at"`
}

// CronJobListResponse is returned by GET /api/v1/cron-jobs.
type CronJobListResponse struct {
	Items      []CronJobDTO        `json:"items"`
	Scheduler  cron.StatusSnapshot `json:"scheduler"`
	ServerTime time.Time           `json:"server_time"`
}

type createCronJobRequest struct {
	Name                  string                      `json:"name"`
	CronExpr              string                      `json:"cron_expr"`
	Timezone              string                      `json:"timezone,omitempty"`
	NodeIDs               []string                    `json:"node_ids"`
	SkillSlugs            []string                    `json:"skill_slugs,omitempty"`
	Objective             string                      `json:"objective"`
	MaxSteps              int                         `json:"max_steps,omitempty"`
	TimeoutSec            int                         `json:"timeout_sec,omitempty"`
	NotifyMinSeverity     store.CronNotifyMinSeverity `json:"notify_min_severity,omitempty"`
	AutoHandoffOnCritical bool                        `json:"auto_handoff_on_critical,omitempty"`
	Enabled               *bool                       `json:"enabled,omitempty"`
}

type updateCronJobRequest struct {
	Name                  string                      `json:"name"`
	CronExpr              string                      `json:"cron_expr"`
	Timezone              string                      `json:"timezone,omitempty"`
	NodeIDs               []string                    `json:"node_ids"`
	SkillSlugs            *[]string                   `json:"skill_slugs,omitempty"`
	Objective             string                      `json:"objective"`
	MaxSteps              *int                        `json:"max_steps,omitempty"`
	TimeoutSec            *int                        `json:"timeout_sec,omitempty"`
	NotifyMinSeverity     store.CronNotifyMinSeverity `json:"notify_min_severity,omitempty"`
	AutoHandoffOnCritical *bool                       `json:"auto_handoff_on_critical,omitempty"`
	Enabled               *bool                       `json:"enabled,omitempty"`
}

type setCronJobEnabledRequest struct {
	Enabled *bool `json:"enabled"`
}

func toCronJobDTO(job *store.CronTriageJob) CronJobDTO {
	if job == nil {
		return CronJobDTO{
			NodeIDs:    []string{},
			SkillSlugs: []string{},
		}
	}
	nodeIDs := job.NodeIDs()
	if nodeIDs == nil {
		nodeIDs = []string{}
	}
	skillSlugs := job.SkillSlugs()
	if skillSlugs == nil {
		skillSlugs = []string{}
	}
	return CronJobDTO{
		ID:                    job.ID,
		Name:                  job.Name,
		CronExpr:              job.CronExpr,
		Timezone:              job.Timezone,
		NodeIDs:               nodeIDs,
		SkillSlugs:            skillSlugs,
		Objective:             job.Objective,
		MaxSteps:              job.MaxSteps,
		TimeoutSec:            job.TimeoutSec,
		NotifyMinSeverity:     job.NotifyMinSeverity,
		AutoHandoffOnCritical: job.AutoHandoffOnCritical,
		Enabled:               job.Enabled,
		ConsecutiveFailures:   job.ConsecutiveFailures,
		LastRunID:             job.LastRunID,
		LastRunStatus:         job.LastRunStatus,
		LastSeverity:          job.LastSeverity,
		LastError:             job.LastError,
		LastRunAt:             job.LastRunAt,
		NextRunAt:             job.NextRunAt,
		CreatedAt:             job.CreatedAt,
		UpdatedAt:             job.UpdatedAt,
	}
}

func (s *Server) handleListCronJobs(w http.ResponseWriter, r *http.Request) {
	enabledOnly := false
	if raw := strings.TrimSpace(r.URL.Query().Get("enabled_only")); raw != "" {
		switch strings.ToLower(raw) {
		case "true", "1":
			enabledOnly = true
		case "false", "0":
			enabledOnly = false
		default:
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "enabled_only must be true or false")
			return
		}
	}

	jobs, err := s.store.CronJobs().List(r.Context(), enabledOnly)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list cron triage jobs")
		return
	}

	items := make([]CronJobDTO, 0, len(jobs))
	for _, job := range jobs {
		if job == nil {
			continue
		}
		items = append(items, toCronJobDTO(job))
	}

	schedStatus := cron.StatusSnapshot{InFlightJobs: []string{}}
	if s.cronScheduler != nil {
		schedStatus = s.cronScheduler.Status()
		if schedStatus.InFlightJobs == nil {
			schedStatus.InFlightJobs = []string{}
		}
	}

	writeAPIJSON(w, http.StatusOK, CronJobListResponse{
		Items:      items,
		Scheduler:  schedStatus,
		ServerTime: s.now(),
	})
}

func (s *Server) handleGetCronJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cron job id is required")
		return
	}

	job, err := s.store.CronJobs().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load cron triage job")
		return
	}
	writeAPIJSON(w, http.StatusOK, toCronJobDTO(job))
}

func (s *Server) handleCreateCronJob(w http.ResponseWriter, r *http.Request) {
	var req createCronJobRequest
	if err := decodeStrictJSONBodyLimit(w, r, maxCronBodyBytes, &req); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "invalid request body")
		return
	}

	name, err := normalizeCronName(req.Name)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, err.Error())
		return
	}

	objective, err := normalizeCronObjective(req.Objective)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, err.Error())
		return
	}

	now := s.now()
	sched, err := cron.ParseScheduleAt(req.CronExpr, req.Timezone, now)
	if err != nil {
		writeCronScheduleError(w, err)
		return
	}

	nodeIDs, err := s.validateCronNodeIDs(r.Context(), req.NodeIDs)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, err.Error())
		return
	}
	nodeIDsJSON, err := json.Marshal(nodeIDs)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode node_ids")
		return
	}

	skillSlugs, err := s.validateCronSkillSlugs(r.Context(), req.SkillSlugs)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, err.Error())
		return
	}
	skillSlugsJSON, err := json.Marshal(skillSlugs)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode skill_slugs")
		return
	}

	maxSteps := req.MaxSteps
	if maxSteps == 0 {
		maxSteps = defaultCronMaxSteps
	}
	if maxSteps < minCronMaxSteps || maxSteps > maxCronMaxSteps {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, fmt.Sprintf("max_steps must be between %d and %d", minCronMaxSteps, maxCronMaxSteps))
		return
	}

	timeoutSec := req.TimeoutSec
	if timeoutSec == 0 {
		timeoutSec = defaultCronTimeoutSec
	}
	if timeoutSec < minCronTimeoutSec || timeoutSec > maxCronTimeoutSec {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, fmt.Sprintf("timeout_sec must be between %d and %d", minCronTimeoutSec, maxCronTimeoutSec))
		return
	}

	notifyMin := req.NotifyMinSeverity
	if notifyMin == "" {
		notifyMin = store.CronNotifyMinWarning
	}
	if !notifyMin.IsValid() {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "notify_min_severity must be warning, critical, or none")
		return
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	var nextRunAt *time.Time
	if enabled {
		next := sched.Next(now).UTC()
		nextRunAt = &next
	}

	id, err := generateResourceID(strings.TrimSuffix(store.CronJobIDPrefix, "_"))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate cron job id")
		return
	}

	job := &store.CronTriageJob{
		ID:                    id,
		Name:                  name,
		CronExpr:              sched.Expr(),
		Timezone:              sched.Timezone(),
		NodeIDsJSON:           string(nodeIDsJSON),
		SkillSlugsJSON:        string(skillSlugsJSON),
		Objective:             objective,
		MaxSteps:              maxSteps,
		TimeoutSec:            timeoutSec,
		NotifyMinSeverity:     notifyMin,
		AutoHandoffOnCritical: req.AutoHandoffOnCritical,
		Enabled:               enabled,
		NextRunAt:             nextRunAt,
		CreatedAt:             now,
		UpdatedAt:             now,
	}

	if err := s.store.CronJobs().Create(r.Context(), job); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create cron triage job")
		return
	}

	writeAPIJSON(w, http.StatusCreated, toCronJobDTO(job))
}

func (s *Server) handleUpdateCronJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cron job id is required")
		return
	}

	existing, err := s.store.CronJobs().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load cron triage job")
		return
	}

	var req updateCronJobRequest
	if err := decodeStrictJSONBodyLimit(w, r, maxCronBodyBytes, &req); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "invalid request body")
		return
	}

	name, err := normalizeCronName(req.Name)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, err.Error())
		return
	}

	objective, err := normalizeCronObjective(req.Objective)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, err.Error())
		return
	}

	tz := strings.TrimSpace(req.Timezone)
	if tz == "" {
		tz = existing.Timezone
	}
	now := s.now()
	sched, err := cron.ParseScheduleAt(req.CronExpr, tz, now)
	if err != nil {
		writeCronScheduleError(w, err)
		return
	}

	nodeIDs, err := s.validateCronNodeIDs(r.Context(), req.NodeIDs)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, err.Error())
		return
	}
	nodeIDsJSON, err := json.Marshal(nodeIDs)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode node_ids")
		return
	}

	skillSlugsJSON := existing.SkillSlugsJSON
	if req.SkillSlugs != nil {
		skillSlugs, serr := s.validateCronSkillSlugs(r.Context(), *req.SkillSlugs)
		if serr != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, serr.Error())
			return
		}
		encoded, merr := json.Marshal(skillSlugs)
		if merr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode skill_slugs")
			return
		}
		skillSlugsJSON = string(encoded)
	}

	maxSteps := existing.MaxSteps
	if req.MaxSteps != nil {
		if *req.MaxSteps < minCronMaxSteps || *req.MaxSteps > maxCronMaxSteps {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, fmt.Sprintf("max_steps must be between %d and %d", minCronMaxSteps, maxCronMaxSteps))
			return
		}
		maxSteps = *req.MaxSteps
	}

	timeoutSec := existing.TimeoutSec
	if req.TimeoutSec != nil {
		if *req.TimeoutSec < minCronTimeoutSec || *req.TimeoutSec > maxCronTimeoutSec {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, fmt.Sprintf("timeout_sec must be between %d and %d", minCronTimeoutSec, maxCronTimeoutSec))
			return
		}
		timeoutSec = *req.TimeoutSec
	}

	notifyMin := existing.NotifyMinSeverity
	if req.NotifyMinSeverity != "" {
		if !req.NotifyMinSeverity.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "notify_min_severity must be warning, critical, or none")
			return
		}
		notifyMin = req.NotifyMinSeverity
	}

	autoHandoff := existing.AutoHandoffOnCritical
	if req.AutoHandoffOnCritical != nil {
		autoHandoff = *req.AutoHandoffOnCritical
	}

	next := sched.Next(now).UTC()
	nextRunAt := &next

	// H-02: Pure configuration update — NEVER write back stale runtime state
	// (enabled, consecutive_failures, last_error, last_run_*).
	updatedCfg := &store.CronTriageJob{
		ID:                    existing.ID,
		Name:                  name,
		CronExpr:              sched.Expr(),
		Timezone:              sched.Timezone(),
		NodeIDsJSON:           string(nodeIDsJSON),
		SkillSlugsJSON:        skillSlugsJSON,
		Objective:             objective,
		MaxSteps:              maxSteps,
		TimeoutSec:            timeoutSec,
		NotifyMinSeverity:     notifyMin,
		AutoHandoffOnCritical: autoHandoff,
		NextRunAt:             nextRunAt,
		UpdatedAt:             now,
	}

	if err := s.store.CronJobs().Update(r.Context(), updatedCfg); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to update cron triage job")
		return
	}

	// If PUT explicitly requests an enabled state change, route through atomic
	// SetEnabled (which only resets consecutive_failures on SQL 0 -> 1 transition).
	var reloaded *store.CronTriageJob
	if req.Enabled != nil {
		var setNext *time.Time
		if *req.Enabled {
			setNext = nextRunAt
		}
		reloaded, err = s.store.CronJobs().SetEnabled(r.Context(), id, *req.Enabled, setNext, *req.Enabled, now)
	} else {
		reloaded, err = s.store.CronJobs().GetByID(r.Context(), id)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to reload cron triage job")
		return
	}

	writeAPIJSON(w, http.StatusOK, toCronJobDTO(reloaded))
}

func (s *Server) handleSetCronJobEnabled(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cron job id is required")
		return
	}

	var req setCronJobEnabledRequest
	if err := decodeStrictJSONBodyLimit(w, r, maxCronBodyBytes, &req); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "invalid request body")
		return
	}
	if req.Enabled == nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "enabled field is required")
		return
	}

	existing, err := s.store.CronJobs().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load cron triage job")
		return
	}

	now := s.now()
	var (
		nextRunAt     *time.Time
		resetFailures bool
	)
	if *req.Enabled {
		if _, err := s.validateCronNodeIDs(r.Context(), existing.NodeIDs()); err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cannot enable cron job without valid target nodes: "+err.Error())
			return
		}
		sched, serr := cron.ParseScheduleAt(existing.CronExpr, existing.Timezone, now)
		if serr != nil {
			writeCronScheduleError(w, serr)
			return
		}
		next := sched.Next(now).UTC()
		nextRunAt = &next
		resetFailures = true
	}

	updated, err := s.store.CronJobs().SetEnabled(r.Context(), id, *req.Enabled, nextRunAt, resetFailures, now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to update cron triage job enabled state")
		return
	}

	writeAPIJSON(w, http.StatusOK, toCronJobDTO(updated))
}

func (s *Server) handleDeleteCronJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cron job id is required")
		return
	}

	if _, err := s.store.CronJobs().GetByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load cron triage job")
		return
	}

	// M-06: Fence job first so neither stale ListDue ticks nor concurrent
	// TriggerAsync calls can start this job while we cancel in-flight runs and
	// delete its DB record. Unfencing runs after Delete completes (or on error).
	canceledInFlight := false
	if s.cronScheduler != nil {
		unfence := s.cronScheduler.FenceJob(id)
		defer unfence()
		canceledInFlight = s.cronScheduler.CancelJob(id)
	}

	if err := s.store.CronJobs().Delete(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to delete cron triage job")
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"id":                 id,
		"canceled_in_flight": canceledInFlight,
	})
}

func (s *Server) handleTriggerCronJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cron job id is required")
		return
	}
	if s.cronScheduler == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeCronSchedulerDown, "cron triage scheduler is unavailable")
		return
	}

	triggerCtx, cancel := context.WithTimeout(r.Context(), manualTriggerWaitLimit)
	defer cancel()

	res, err := s.cronScheduler.TriggerAsync(triggerCtx, id)
	if err != nil {
		switch {
		case errors.Is(err, cron.ErrJobNotFound):
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
		case errors.Is(err, cron.ErrJobNoValidNodes):
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cron triage job has no valid target nodes")
		case errors.Is(err, cron.ErrSchedulerClosed):
			writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeCronSchedulerDown, "cron triage scheduler is shutting down")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to trigger cron triage job")
		}
		return
	}

	status := http.StatusOK
	if res != nil && !res.Skipped && (res.Status == store.TriageRunStatusRunning || res.Status == cron.RunStatusQueued) {
		status = http.StatusAccepted
	}
	writeAPIJSON(w, status, res)
}

func (s *Server) handleListCronJobRuns(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "cron job id is required")
		return
	}

	if _, err := s.store.CronJobs().GetByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeCronJobNotFound, "cron triage job not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load cron triage job")
		return
	}

	q := r.URL.Query()
	var sevFilter store.TriageSeverity
	if rawSev := strings.TrimSpace(q.Get("severity")); rawSev != "" {
		cand := store.TriageSeverity(strings.ToLower(rawSev))
		if !cand.IsNonEmptyValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "severity must be healthy, warning, or critical")
			return
		}
		sevFilter = cand
	}

	var statusFilter store.TriageRunStatus
	if rawStatus := strings.TrimSpace(q.Get("status")); rawStatus != "" {
		cand := store.TriageRunStatus(strings.ToLower(rawStatus))
		if !cand.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "invalid status parameter")
			return
		}
		statusFilter = cand
	}

	limit := defaultTriageListLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "invalid limit parameter")
			return
		}
		if parsed > maxTriageListLimit {
			parsed = maxTriageListLimit
		}
		limit = parsed
	}

	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "invalid offset parameter")
			return
		}
		if parsed > maxTriageListOffset {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidInput, "offset exceeds maximum pagination window")
			return
		}
		offset = parsed
	}

	runs, total, err := s.store.Triage().ListRuns(r.Context(), store.TriageRunFilter{
		OriginKind: store.TriageOriginCron,
		CronJobID:  id,
		Severity:   sevFilter,
		Status:     statusFilter,
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list cron job runs")
		return
	}

	_, runningCount, err := s.store.Triage().ListRuns(r.Context(), store.TriageRunFilter{
		OriginKind: store.TriageOriginCron,
		CronJobID:  id,
		Status:     store.TriageRunStatusRunning,
		Limit:      1,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to count running cron job runs")
		return
	}

	items := make([]TriageRunDTO, 0, len(runs))
	for _, run := range runs {
		if run == nil {
			continue
		}
		items = append(items, toTriageRunDTO(run))
	}

	writeAPIJSON(w, http.StatusOK, TriageRunListResponse{
		Items:        items,
		Total:        total,
		RunningCount: runningCount,
		Limit:        limit,
		Offset:       offset,
		ServerTime:   s.now(),
	})
}

func normalizeCronName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if utf8.RuneCountInString(name) > maxCronNameRunes {
		return "", fmt.Errorf("name exceeds %d characters", maxCronNameRunes)
	}
	if strings.ContainsAny(name, "\x00\r\n") {
		return "", fmt.Errorf("name contains disallowed control characters")
	}
	return name, nil
}

func normalizeCronObjective(raw string) (string, error) {
	obj := strings.TrimSpace(raw)
	if obj == "" {
		return "", fmt.Errorf("objective is required")
	}
	if utf8.RuneCountInString(obj) > maxCronObjectiveRunes {
		return "", fmt.Errorf("objective exceeds %d characters", maxCronObjectiveRunes)
	}
	if strings.ContainsRune(obj, '\x00') {
		return "", fmt.Errorf("objective must not contain NUL bytes")
	}
	return obj, nil
}

func (s *Server) validateCronNodeIDs(ctx context.Context, raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		id := strings.TrimSpace(item)
		if id == "" {
			return nil, fmt.Errorf("node_ids must not contain empty values")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) < minCronNodes || len(ids) > maxCronNodes {
		return nil, fmt.Errorf("node_ids must contain between %d and %d unique target nodes", minCronNodes, maxCronNodes)
	}

	found, err := s.store.Nodes().ListByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("failed to verify target nodes")
	}
	foundSet := make(map[string]struct{}, len(found))
	for _, n := range found {
		if n != nil {
			foundSet[n.ID] = struct{}{}
		}
	}
	for _, id := range ids {
		if _, ok := foundSet[id]; !ok {
			return nil, fmt.Errorf("target node %q does not exist", id)
		}
	}
	return ids, nil
}

func (s *Server) validateCronSkillSlugs(ctx context.Context, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	slugs := make([]string, 0, len(raw))
	for _, item := range raw {
		slug := strings.TrimSpace(item)
		if slug == "" {
			return nil, fmt.Errorf("skill_slugs must not contain empty values")
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		slugs = append(slugs, slug)
	}
	if len(slugs) > maxCronSkills {
		return nil, fmt.Errorf("skill_slugs may contain at most %d skills", maxCronSkills)
	}
	for _, slug := range slugs {
		sk, err := s.store.Skills().GetBySlug(ctx, slug)
		if err != nil || sk == nil || !sk.Enabled {
			return nil, fmt.Errorf("ops skill %q does not exist or is disabled", slug)
		}
	}
	return slugs, nil
}

func writeCronScheduleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, cron.ErrIntervalTooShort):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronIntervalTooShort, "cron schedule minimum trigger interval is 15 minutes")
	case errors.Is(err, cron.ErrInvalidTimezone):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidTimezone, "invalid IANA timezone")
	default:
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeCronInvalidExpr, "invalid 5-field cron expression")
	}
}
