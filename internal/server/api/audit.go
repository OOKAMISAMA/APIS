package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultAuditLimit      = 50
	maxAuditLimit          = 200
	maxAuditOffset         = 10000
	auditExternalBatchSize = 200
	maxAuditTieDrainRows   = 1000

	auditOriginAll      = "all"
	auditOriginWeb      = "web"
	auditOriginExternal = "external"
	auditOriginTriage   = "triage"
)

// AuditListResponse is returned by GET /api/v1/audit.
type AuditListResponse struct {
	Items      []CommandExecutionResponse `json:"items"`
	Limit      int                        `json:"limit"`
	Offset     int                        `json:"offset"`
	ServerTime time.Time                  `json:"server_time"`
}

func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	origin := strings.ToLower(strings.TrimSpace(q.Get("origin")))
	if origin == "" {
		origin = auditOriginAll
	}
	switch origin {
	case auditOriginAll, auditOriginWeb, auditOriginExternal, auditOriginTriage:
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid origin parameter; must be all, web, external, or triage")
		return
	}

	limit := defaultAuditLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid limit parameter")
			return
		}
		if parsed > maxAuditLimit {
			parsed = maxAuditLimit
		}
		limit = parsed
	}

	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid offset parameter")
			return
		}
		if parsed > maxAuditOffset {
			writeAPIError(w, http.StatusBadRequest, "offset exceeds maximum supported audit pagination window")
			return
		}
		offset = parsed
	}

	var fromTime, toTime *time.Time
	if rawFrom := strings.TrimSpace(q.Get("from")); rawFrom != "" {
		t, err := parseFlexibleTime(rawFrom)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid from timestamp")
			return
		}
		fromTime = &t
	}
	if rawTo := strings.TrimSpace(q.Get("to")); rawTo != "" {
		t, err := parseFlexibleTime(rawTo)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid to timestamp")
			return
		}
		toTime = &t
	}

	sessionID := strings.TrimSpace(q.Get("session_id"))
	triageRunID := strings.TrimSpace(q.Get("triage_run_id"))
	nodeID := strings.TrimSpace(q.Get("node_id"))
	riskLevel := store.RiskLevel(strings.TrimSpace(q.Get("risk_level")))
	triggerType := store.TriggerType(strings.TrimSpace(q.Get("trigger_type")))
	status := strings.TrimSpace(q.Get("status"))
	cmdQuery := strings.TrimSpace(q.Get("q"))
	now := s.now()

	if origin == auditOriginWeb {
		if triageRunID != "" {
			writeAPIJSON(w, http.StatusOK, AuditListResponse{
				Items:      []CommandExecutionResponse{},
				Limit:      limit,
				Offset:     offset,
				ServerTime: now,
			})
			return
		}
		execs, err := s.store.CommandExecutions().ListAudit(r.Context(), store.AuditFilter{
			SessionID:    sessionID,
			NodeID:       nodeID,
			RiskLevel:    riskLevel,
			TriggerType:  triggerType,
			Status:       status,
			CommandQuery: cmdQuery,
			From:         fromTime,
			To:           toTime,
			Limit:        limit,
			Offset:       offset,
		})
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to query audit logs")
			return
		}
		writeAPIJSON(w, http.StatusOK, AuditListResponse{
			Items:      toExecutionResponsesAt(execs, now),
			Limit:      limit,
			Offset:     offset,
			ServerTime: now,
		})
		return
	}

	if origin == auditOriginTriage {
		triageFilter, match := buildTriageAuditFilter(sessionID, triageRunID, nodeID, riskLevel, triggerType, status, cmdQuery, fromTime, toTime, limit, offset)
		if !match || s.store.Triage() == nil {
			writeAPIJSON(w, http.StatusOK, AuditListResponse{
				Items:      []CommandExecutionResponse{},
				Limit:      limit,
				Offset:     offset,
				ServerTime: now,
			})
			return
		}
		triageExecs, err := s.store.Triage().ListExecutionsForAudit(r.Context(), triageFilter)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to query triage audit logs")
			return
		}
		items := make([]CommandExecutionResponse, 0, len(triageExecs))
		for _, te := range triageExecs {
			if te == nil {
				continue
			}
			items = append(items, triageExecutionToCommandResponse(te, now))
		}
		writeAPIJSON(w, http.StatusOK, AuditListResponse{
			Items:      items,
			Limit:      limit,
			Offset:     offset,
			ServerTime: now,
		})
		return
	}

	need := offset + limit
	merged := make([]CommandExecutionResponse, 0, need)

	if origin == auditOriginAll && triageRunID == "" {
		webExecs, err := s.store.CommandExecutions().ListAudit(r.Context(), store.AuditFilter{
			SessionID:    sessionID,
			NodeID:       nodeID,
			RiskLevel:    riskLevel,
			TriggerType:  triggerType,
			Status:       status,
			CommandQuery: cmdQuery,
			From:         fromTime,
			To:           toTime,
			Limit:        need,
			Offset:       0,
		})
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to query web audit logs")
			return
		}
		merged = append(merged, toExecutionResponsesAt(webExecs, now)...)
	}

	// External executions do not have a web session_id, triage_run_id, or trigger_type,
	// and only hold valid ExternalExecutionStatus values.
	shouldQueryExternal := sessionID == "" && triggerType == "" && triageRunID == ""
	var extStatus store.ExternalExecutionStatus
	if status != "" {
		candidate := store.ExternalExecutionStatus(status)
		if !candidate.IsValid() {
			shouldQueryExternal = false
		} else {
			extStatus = candidate
		}
	}
	if shouldQueryExternal && s.store.ExternalExecutions() != nil {
		extExecs, err := s.listExternalExecutionsForAudit(r.Context(), store.ExternalExecutionFilter{
			NodeID:       nodeID,
			RiskLevel:    riskLevel,
			Status:       extStatus,
			CommandQuery: cmdQuery,
			From:         fromTime,
			To:           toTime,
		}, need)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to query external audit logs")
			return
		}
		for _, ext := range extExecs {
			if ext == nil {
				continue
			}
			merged = append(merged, externalExecutionToCommandResponse(ext, now))
		}
	}

	// Triage executions (web_subagent, external_mcp_triage, external_rest_triage)
	// are ordered by (created_at DESC, id DESC) directly in SQLite.
	if origin == auditOriginAll && s.store.Triage() != nil {
		triageFilter, match := buildTriageAuditFilter(sessionID, triageRunID, nodeID, riskLevel, triggerType, status, cmdQuery, fromTime, toTime, need, 0)
		if match {
			triageExecs, err := s.store.Triage().ListExecutionsForAudit(r.Context(), triageFilter)
			if err != nil {
				writeAPIError(w, http.StatusInternalServerError, "failed to query triage audit logs")
				return
			}
			for _, te := range triageExecs {
				if te == nil {
					continue
				}
				merged = append(merged, triageExecutionToCommandResponse(te, now))
			}
		}
	}

	// Stable deterministic merge order: created_at DESC (Unix ms), tie-break id DESC.
	sort.Slice(merged, func(i, j int) bool {
		ti := merged[i].CreatedAt.UTC().UnixMilli()
		tj := merged[j].CreatedAt.UTC().UnixMilli()
		if ti != tj {
			return ti > tj
		}
		return merged[i].ID > merged[j].ID
	})

	start := offset
	if start > len(merged) {
		start = len(merged)
	}
	end := start + limit
	if end > len(merged) {
		end = len(merged)
	}
	page := merged[start:end]
	if page == nil {
		page = []CommandExecutionResponse{}
	}

	writeAPIJSON(w, http.StatusOK, AuditListResponse{
		Items:      page,
		Limit:      limit,
		Offset:     offset,
		ServerTime: now,
	})
}

func (s *Server) listExternalExecutionsForAudit(
	ctx context.Context,
	baseFilter store.ExternalExecutionFilter,
	need int,
) ([]*store.ExternalExecution, error) {
	if need <= 0 {
		return nil, nil
	}

	collected := make([]*store.ExternalExecution, 0, need)
	fetchOffset := 0
	var (
		boundaryMS    int64
		drainingTie   bool
		tieDrained    int
		totalExpected int
	)

	for {
		batchLimit := auditExternalBatchSize
		if !drainingTie {
			remaining := need - len(collected)
			if remaining > 0 && remaining < batchLimit {
				// Fetch one full batch when near boundary or remaining rows; keep SQL calls minimal.
				batchLimit = remaining
			}
		}

		f := baseFilter
		f.Limit = batchLimit
		f.Offset = fetchOffset

		batch, total, err := s.store.ExternalExecutions().List(ctx, f)
		if err != nil {
			return nil, err
		}
		totalExpected = total
		if len(batch) == 0 {
			break
		}

		fetchOffset += len(batch)

		if !drainingTie {
			collected = append(collected, batch...)
			if len(collected) < need {
				if fetchOffset >= totalExpected {
					break
				}
				continue
			}
			// We have at least `need` rows. Because SQLite ExternalExecutions().List
			// orders by (created_at DESC, id ASC) while unified audit tie-breaks by
			// (created_at DESC, id DESC), drain any remaining rows sharing the exact
			// same created_at millisecond as collected[need-1] before stopping.
			if fetchOffset >= totalExpected {
				break
			}
			boundaryMS = collected[need-1].CreatedAt.UTC().UnixMilli()
			if collected[len(collected)-1].CreatedAt.UTC().UnixMilli() < boundaryMS {
				break
			}
			drainingTie = true
			continue
		}

		reachedOlder := false
		for _, rec := range batch {
			if rec == nil {
				continue
			}
			if rec.CreatedAt.UTC().UnixMilli() < boundaryMS {
				reachedOlder = true
				break
			}
			collected = append(collected, rec)
			tieDrained++
			if tieDrained >= maxAuditTieDrainRows {
				reachedOlder = true
				break
			}
		}
		if reachedOlder || fetchOffset >= totalExpected {
			break
		}
	}

	return collected, nil
}

func (s *Server) handleGetAudit(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "audit id is required")
		return
	}

	now := s.now()
	if strings.HasPrefix(id, store.TriageExecutionIDPrefix) && s.store.Triage() != nil {
		triageRec, err := s.store.Triage().GetExecutionByID(r.Context(), id)
		if err == nil {
			writeAPIJSON(w, http.StatusOK, triageExecutionToCommandResponse(triageRec, now))
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusInternalServerError, "failed to load audit record")
			return
		}
	}

	if strings.HasPrefix(id, store.ExternalExecutionIDPrefix) && s.store.ExternalExecutions() != nil {
		extRec, err := s.store.ExternalExecutions().GetByID(r.Context(), id)
		if err == nil {
			writeAPIJSON(w, http.StatusOK, externalExecutionToCommandResponse(extRec, now))
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusInternalServerError, "failed to load audit record")
			return
		}
	}

	execRec, err := s.store.CommandExecutions().GetByID(r.Context(), id)
	if err == nil {
		writeAPIJSON(w, http.StatusOK, toExecutionResponseAt(execRec, now))
		return
	}
	if !errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusInternalServerError, "failed to load audit record")
		return
	}

	if !strings.HasPrefix(id, store.ExternalExecutionIDPrefix) && s.store.ExternalExecutions() != nil {
		extRec, extErr := s.store.ExternalExecutions().GetByID(r.Context(), id)
		if extErr == nil {
			writeAPIJSON(w, http.StatusOK, externalExecutionToCommandResponse(extRec, now))
			return
		}
		if !errors.Is(extErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusInternalServerError, "failed to load audit record")
			return
		}
	}

	if !strings.HasPrefix(id, store.TriageExecutionIDPrefix) && s.store.Triage() != nil {
		triageRec, tErr := s.store.Triage().GetExecutionByID(r.Context(), id)
		if tErr == nil {
			writeAPIJSON(w, http.StatusOK, triageExecutionToCommandResponse(triageRec, now))
			return
		}
		if !errors.Is(tErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusInternalServerError, "failed to load audit record")
			return
		}
	}

	writeAPIError(w, http.StatusNotFound, "audit record not found")
}

func buildTriageAuditFilter(
	sessionID, triageRunID, nodeID string,
	riskLevel store.RiskLevel,
	triggerType store.TriggerType,
	status string,
	cmdQuery string,
	fromTime, toTime *time.Time,
	limit, offset int,
) (store.TriageExecutionAuditFilter, bool) {
	f := store.TriageExecutionAuditFilter{
		SessionID:    sessionID,
		TriageRunID:  triageRunID,
		NodeID:       nodeID,
		RiskLevel:    riskLevel,
		CommandQuery: cmdQuery,
		From:         fromTime,
		To:           toTime,
		Limit:        limit,
		Offset:       offset,
	}

	if status != "" {
		cand := store.TriageExecutionStatus(status)
		if !cand.IsValid() {
			return f, false
		}
		f.Status = cand
	}

	if triggerType != "" {
		switch triggerType {
		case store.TriggerL1Auto:
			if f.Status == store.TriageExecStatusBlocked {
				return f, false
			}
			if f.RiskLevel != "" && f.RiskLevel != store.RiskLevelL1 {
				return f, false
			}
			f.RiskLevel = store.RiskLevelL1
		case store.TriggerRejected:
			if f.Status != "" && f.Status != store.TriageExecStatusBlocked {
				return f, false
			}
			f.Status = store.TriageExecStatusBlocked
		default:
			// Triage is strictly L1-only auto or guard-blocked; never approved/modified/auto_mode.
			return f, false
		}
	}

	return f, true
}

func triageExecutionToCommandResponse(e *store.TriageExecution, now time.Time) CommandExecutionResponse {
	durationMS := e.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}

	sessionID := ""
	if e.ParentSessionID != nil {
		sessionID = strings.TrimSpace(*e.ParentSessionID)
	}

	triggerType := store.TriggerL1Auto
	approvalMode := string(store.ExternalApprovalModeNoneL1)
	rejectReason := ""
	if e.Status == store.TriageExecStatusBlocked {
		triggerType = store.TriggerRejected
		approvalMode = string(store.ExternalApprovalModeBlocked)
		rejectReason = e.GuardReason
	}

	resp := CommandExecutionResponse{
		ID:              e.ID,
		SessionID:       sessionID,
		NodeID:          e.NodeID,
		OriginalCommand: e.Command,
		FinalCommand:    e.Command,
		RiskLevel:       e.RiskLevel,
		TriggerType:     triggerType,
		RejectReason:    rejectReason,
		Status:          string(e.Status),
		ExitCode:        e.ExitCode,
		OutputText:      e.OutputText,
		Truncated:       e.OutputTruncated,
		DurationMS:      durationMS,
		StartedAt:       e.StartedAt,
		CreatedAt:       e.CreatedAt,
		OriginKind:      string(e.OriginKind),
		ActorLabel:      e.ActorLabel,
		ToolName:        "execute_command",
		ApprovalMode:    approvalMode,
		TriageRunID:     e.TriageRunID,
	}

	if e.Status == store.TriageExecStatusRunning {
		base := e.CreatedAt.UTC()
		if e.StartedAt != nil && !e.StartedAt.IsZero() {
			base = e.StartedAt.UTC()
		}
		elapsed := now.Sub(base).Milliseconds()
		if elapsed < 0 {
			elapsed = 0
		}
		resp.ElapsedMS = &elapsed
	}
	return resp
}

func externalExecutionToCommandResponse(e *store.ExternalExecution, now time.Time) CommandExecutionResponse {
	durationMS := e.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}

	triggerType := mapExternalApprovalModeToTriggerType(e.ApprovalMode, e.Status)
	rejectReason := e.RejectReason
	if rejectReason == "" && e.Status == store.ExternalExecStatusBlocked {
		rejectReason = e.GuardReason
	}

	resp := CommandExecutionResponse{
		ID:              e.ID,
		SessionID:       "",
		NodeID:          e.NodeID,
		OriginalCommand: e.Command,
		FinalCommand:    e.Command,
		RiskLevel:       e.RiskLevel,
		TriggerType:     triggerType,
		RejectReason:    rejectReason,
		Status:          string(e.Status),
		ExitCode:        e.ExitCode,
		OutputText:      e.OutputText,
		Truncated:       e.OutputTruncated,
		DurationMS:      durationMS,
		StartedAt:       e.StartedAt,
		CreatedAt:       e.CreatedAt,
		OriginKind:      string(e.OriginKind),
		ActorLabel:      e.ActorLabel,
		ToolName:        string(e.ToolName),
		ApprovalMode:    string(e.ApprovalMode),
	}

	if e.Status == store.ExternalExecStatusRunning {
		base := e.CreatedAt.UTC()
		if e.StartedAt != nil && !e.StartedAt.IsZero() {
			base = e.StartedAt.UTC()
		}
		elapsed := now.Sub(base).Milliseconds()
		if elapsed < 0 {
			elapsed = 0
		}
		resp.ElapsedMS = &elapsed
	}
	return resp
}

func mapExternalApprovalModeToTriggerType(mode store.ExternalApprovalMode, status store.ExternalExecutionStatus) store.TriggerType {
	if status == store.ExternalExecStatusRejected || status == store.ExternalExecStatusBlocked {
		return store.TriggerRejected
	}
	switch mode {
	case store.ExternalApprovalModeNoneL1:
		return store.TriggerL1Auto
	case store.ExternalApprovalModeAPISOOB:
		return store.TriggerApproved
	case store.ExternalApprovalModeClientDelegated:
		return store.TriggerAutoMode
	case store.ExternalApprovalModeBlocked:
		return store.TriggerRejected
	default:
		return store.TriggerApproved
	}
}

func parseFlexibleTime(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		// Treat values >= 1e12 as Unix milliseconds; otherwise Unix seconds.
		if n >= 1_000_000_000_000 || n <= -1_000_000_000_000 {
			return time.UnixMilli(n).UTC(), nil
		}
		return time.Unix(n, 0).UTC(), nil
	}
	return time.Time{}, ErrInvalidRequest
}
