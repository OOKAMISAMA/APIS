package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/mcp"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type externalCancelRequest struct {
	Reason string `json:"reason,omitempty"`
}

func (s *Server) listExternalNodesByIDs(ctx context.Context, ids []string) ([]mcp.ExternalNodeDTO, error) {
	if len(ids) == 0 {
		return []mcp.ExternalNodeDTO{}, nil
	}
	dbNodes, err := s.store.Nodes().ListByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.ExternalNodeDTO, 0, len(dbNodes))
	for _, n := range dbNodes {
		if n == nil {
			continue
		}
		dto := s.toNodeResponse(n)
		osVal := strings.TrimSpace(dto.OSName)
		if osVal == "" {
			osVal = strings.TrimSpace(dto.OSInfo)
		}
		tags := dto.Tags
		if tags == nil {
			tags = []string{}
		}
		out = append(out, mcp.ExternalNodeDTO{
			ID:              dto.ID,
			Name:            dto.Name,
			Status:          dto.Status,
			OS:              osVal,
			Arch:            dto.Arch,
			Tags:            tags,
			Metrics:         dto.Metrics,
			AgentVersion:    dto.AgentVersion,
			LastHeartbeatAt: dto.LastHeartbeatAt,
		})
	}
	return out, nil
}

func (s *Server) handleExternalListNodes(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	q := r.URL.Query()
	statusFilter := strings.TrimSpace(q.Get("status_filter"))
	if statusFilter == "" {
		statusFilter = strings.TrimSpace(q.Get("status"))
	}

	res, err := s.externalSvc.ListNodes(r.Context(), tok, statusFilter)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalExecReadonly(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	var req mcp.ExecReadonlyInput
	if err := decodeExternalJSONBody(w, r, &req, false); err != nil {
		writeExternalDecodeError(w, err)
		return
	}

	res, err := s.externalSvc.ExecReadonly(r.Context(), tok, store.ExternalOriginREST, req)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalExecMutate(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	var req mcp.ExecMutateInput
	if err := decodeExternalJSONBody(w, r, &req, false); err != nil {
		writeExternalDecodeError(w, err)
		return
	}

	res, err := s.externalSvc.ExecMutate(r.Context(), tok, store.ExternalOriginREST, req)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}

	status := http.StatusOK
	if res.Status == store.ExternalExecStatusPendingApproval {
		status = http.StatusAccepted
	}
	writeAPIJSON(w, status, res)
}

func (s *Server) handleExternalGetExecStatus(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	execID := strings.TrimSpace(r.PathValue("id"))
	outputOffset := 0
	if rawOffset := strings.TrimSpace(r.URL.Query().Get("output_offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, mcp.CodeInvalidRequest, "output_offset must be a non-negative integer")
			return
		}
		outputOffset = parsed
	}

	res, err := s.externalSvc.GetExecStatus(r.Context(), tok, execID, outputOffset)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalCancelExec(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	execID := strings.TrimSpace(r.PathValue("id"))
	var req externalCancelRequest
	if err := decodeExternalJSONBody(w, r, &req, true); err != nil {
		writeExternalDecodeError(w, err)
		return
	}

	res, err := s.externalSvc.CancelExec(r.Context(), tok, execID, req.Reason)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalSearchHistory(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	q := r.URL.Query()
	rawQuery := strings.TrimSpace(q.Get("q"))
	if rawQuery == "" {
		rawQuery = strings.TrimSpace(q.Get("query"))
	}

	limit := 0
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, mcp.CodeInvalidRequest, "limit must be a positive integer")
			return
		}
		limit = parsed
	}

	res, err := s.externalSvc.SearchHistory(r.Context(), tok, mcp.SearchHistoryInput{
		Query:  rawQuery,
		NodeID: strings.TrimSpace(q.Get("node_id")),
		Limit:  limit,
	})
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalListSkills(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	q := r.URL.Query()
	rawQuery := strings.TrimSpace(q.Get("q"))
	if rawQuery == "" {
		rawQuery = strings.TrimSpace(q.Get("query"))
	}

	res, err := s.externalSvc.ListSkills(r.Context(), tok, mcp.ListSkillsInput{
		Tag:   strings.TrimSpace(q.Get("tag")),
		Query: rawQuery,
	})
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalGetSkill(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	slug := strings.TrimSpace(r.PathValue("slug"))
	res, err := s.externalSvc.GetSkill(r.Context(), tok, slug)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalDelegateTriage(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}
	// Check capability BEFORE decoding JSON body to eliminate parameter-oracle probing.
	if !tok.HasCapability(store.ServiceTokenCapTriageDelegate) {
		writeExternalServiceError(w, &mcp.ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       mcp.CodeCapabilityForbidden,
			Message:    `service token lacks required capability "triage:delegate"`,
			Hint:       `Create a service token with "triage:delegate" capability to use this operation.`,
		})
		return
	}

	var req mcp.DelegateTriageInput
	if err := decodeExternalJSONBody(w, r, &req, false); err != nil {
		writeExternalDecodeError(w, err)
		return
	}

	res, err := s.externalSvc.DelegateTriage(r.Context(), tok, store.TriageOriginExternalREST, req)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}

	status := http.StatusOK
	if res.Status == store.TriageRunStatusRunning {
		status = http.StatusAccepted
	}
	writeAPIJSON(w, status, res)
}

func (s *Server) handleExternalGetTriageStatus(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}

	triageID := strings.TrimSpace(r.PathValue("id"))
	res, err := s.externalSvc.GetTriageStatus(r.Context(), tok, triageID)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalCancelTriage(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}
	if !tok.HasCapability(store.ServiceTokenCapTriageDelegate) {
		writeExternalServiceError(w, &mcp.ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       mcp.CodeCapabilityForbidden,
			Message:    `service token lacks required capability "triage:delegate"`,
			Hint:       `Create a service token with "triage:delegate" capability to use this operation.`,
		})
		return
	}

	triageID := strings.TrimSpace(r.PathValue("id"))
	res, err := s.externalSvc.CancelTriage(r.Context(), tok, triageID)
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalListCronJobs(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}
	// Check capability BEFORE parsing query parameters to prevent parameter-oracle probing.
	if !tok.HasCapability(store.ServiceTokenCapCronRead) && !tok.HasCapability(store.ServiceTokenCapAuditRead) {
		writeExternalServiceError(w, &mcp.ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       mcp.CodeCapabilityForbidden,
			Message:    "service token lacks required capability (cron:read or audit:read)",
			Hint:       "Grant cron:read or audit:read to this service token.",
		})
		return
	}

	enabledOnly := false
	if raw := strings.TrimSpace(r.URL.Query().Get("enabled_only")); raw != "" {
		switch strings.ToLower(raw) {
		case "true", "1":
			enabledOnly = true
		case "false", "0":
			enabledOnly = false
		default:
			writeAPIErrorCode(w, http.StatusBadRequest, mcp.CodeInvalidRequest, "enabled_only must be true or false")
			return
		}
	}

	res, err := s.externalSvc.ListCronJobs(r.Context(), tok, mcp.ListCronJobsInput{
		EnabledOnly: enabledOnly,
	})
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleExternalListCronRuns(w http.ResponseWriter, r *http.Request) {
	tok, ok := ServiceTokenFromContext(r.Context())
	if !ok {
		writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
		return
	}
	// Check capability BEFORE parsing query parameters to prevent parameter-oracle probing.
	if !tok.HasCapability(store.ServiceTokenCapCronRead) && !tok.HasCapability(store.ServiceTokenCapAuditRead) {
		writeExternalServiceError(w, &mcp.ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       mcp.CodeCapabilityForbidden,
			Message:    "service token lacks required capability (cron:read or audit:read)",
			Hint:       "Grant cron:read or audit:read to this service token.",
		})
		return
	}

	q := r.URL.Query()
	limit := 0
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, mcp.CodeInvalidRequest, "limit must be a positive integer")
			return
		}
		limit = parsed
	}

	res, err := s.externalSvc.ListCronRuns(r.Context(), tok, mcp.ListCronRunsInput{
		CronJobID: strings.TrimSpace(q.Get("cron_job_id")),
		Severity:  strings.TrimSpace(q.Get("severity")),
		Limit:     limit,
	})
	if err != nil {
		writeExternalServiceError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func decodeExternalJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	defer r.Body.Close()

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, mcp.MaxRequestBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ErrInvalidRequest
	}
	return nil
}

func writeExternalDecodeError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, mcp.CodeInvalidRequest, "request body exceeds 1 MiB limit")
		return
	}
	writeAPIErrorCode(w, http.StatusBadRequest, mcp.CodeInvalidRequest, "invalid request body")
}

func writeExternalServiceError(w http.ResponseWriter, err error) {
	var se *mcp.ServiceError
	if errors.As(err, &se) {
		status := se.HTTPStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		payload := map[string]any{
			"error":      se.Message,
			"code":       se.Code,
			"error_code": se.Code,
		}
		if se.Hint != "" {
			payload["hint"] = se.Hint
		}
		if se.ExecID != "" {
			payload["exec_id"] = se.ExecID
		}
		if se.TriageID != "" {
			payload["triage_id"] = se.TriageID
		}
		if se.Status != "" {
			payload["status"] = se.Status
		}
		if se.RiskLevel != "" {
			payload["risk_level"] = se.RiskLevel
		}
		if se.GuardRule != "" {
			payload["guard_rule"] = se.GuardRule
		}
		if se.GuardReason != "" {
			payload["guard_reason"] = se.GuardReason
		}
		writeAPIJSON(w, status, payload)
		return
	}
	writeAPIErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
}
