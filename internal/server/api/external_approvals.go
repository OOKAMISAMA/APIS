package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/mcp"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultExternalApprovalsLimit = 50
	maxExternalApprovalsLimit     = 200
	approvalBroadcastQueryTimeout = 3 * time.Second

	errCodeApprovalNotPending = "APPROVAL_NOT_PENDING"
	errCodeApprovalExpired    = "APPROVAL_EXPIRED"
	errCodeCommandTampered    = "COMMAND_TAMPERED"
	errCodeExecBusUnavailable = "EXEC_BUS_UNAVAILABLE"
)

// ExternalApprovalDTO is the Web Admin representation of an external execution
// record in the external approval queue.
type ExternalApprovalDTO struct {
	ID                string                        `json:"id"`
	OriginKind        store.ExternalOriginKind      `json:"origin_kind"`
	ServiceTokenID    string                        `json:"service_token_id"`
	ActorLabel        string                        `json:"actor_label"`
	ToolName          store.ExternalToolName        `json:"tool_name"`
	NodeID            string                        `json:"node_id"`
	NodeName          string                        `json:"node_name,omitempty"`
	Command           string                        `json:"command"`
	Reason            string                        `json:"reason,omitempty"`
	RiskLevel         store.RiskLevel               `json:"risk_level"`
	GuardRule         string                        `json:"guard_rule,omitempty"`
	GuardReason       string                        `json:"guard_reason,omitempty"`
	ApprovalMode      store.ExternalApprovalMode    `json:"approval_mode"`
	Status            store.ExternalExecutionStatus `json:"status"`
	ApprovalURL       string                        `json:"approval_url,omitempty"`
	ApprovalExpiresAt *time.Time                    `json:"approval_expires_at,omitempty"`
	ApprovedBy        string                        `json:"approved_by,omitempty"`
	ApprovedAt        *time.Time                    `json:"approved_at,omitempty"`
	RejectReason      string                        `json:"reject_reason,omitempty"`
	ExitCode          *int                          `json:"exit_code,omitempty"`
	OutputText        string                        `json:"output_text"`
	Truncated         bool                          `json:"truncated"`
	DurationMS        int64                         `json:"duration_ms"`
	StartedAt         *time.Time                    `json:"started_at,omitempty"`
	FinishedAt        *time.Time                    `json:"finished_at,omitempty"`
	CreatedAt         time.Time                     `json:"created_at"`
}

// ExternalApprovalListResponse is returned by GET /api/v1/external-approvals.
type ExternalApprovalListResponse struct {
	Items        []ExternalApprovalDTO `json:"items"`
	Total        int                   `json:"total"`
	PendingCount int                   `json:"pending_count"`
	Limit        int                   `json:"limit"`
	Offset       int                   `json:"offset"`
	ServerTime   time.Time             `json:"server_time"`
}

// ExternalApprovalDecisionResponse is returned by approve/reject endpoints.
type ExternalApprovalDecisionResponse struct {
	OK        bool                `json:"ok"`
	Execution ExternalApprovalDTO `json:"execution"`
}

type approveExternalRequest struct {
	Comment string `json:"comment,omitempty"`
}

type rejectExternalRequest struct {
	Reason string `json:"reason,omitempty"`
}

// NewExternalApprovalChangeHandler returns a lock-free callback suitable for
// execbus.Config.OnApprovalChanged that queries the latest active external
// pending approval count and broadcasts `external_approval.changed` globally
// over SSEBroker.
func NewExternalApprovalChangeHandler(st store.Store, broker *SSEBroker) func(ctx context.Context, execID string) {
	return newExternalApprovalChangeHandlerWithClock(st, broker, nil)
}

func newExternalApprovalChangeHandlerWithClock(
	st store.Store,
	broker *SSEBroker,
	nowFn func() time.Time,
) func(ctx context.Context, execID string) {
	if st == nil || st.ExternalExecutions() == nil || broker == nil {
		return func(context.Context, string) {}
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return func(ctx context.Context, execID string) {
		base := context.Background()
		if ctx != nil {
			base = context.WithoutCancel(ctx)
		}
		qCtx, cancel := context.WithTimeout(base, approvalBroadcastQueryTimeout)
		defer cancel()

		count, err := st.ExternalExecutions().CountPendingApprovals(qCtx, nowFn().UTC())
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				slog.Warn("count pending external approvals for SSE broadcast failed", "exec_id", execID, "err", err)
			}
			return
		}
		broker.PublishExternalApprovalChanged(count, execID)
	}
}

func (s *Server) broadcastExternalApprovalChanged(ctx context.Context, execID string) {
	if s.approvalChangedFn == nil {
		return
	}
	s.approvalChangedFn(ctx, execID)
}

func (s *Server) handleListExternalApprovals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	rawStatus := strings.TrimSpace(q.Get("status"))
	var statusFilter store.ExternalExecutionStatus
	switch strings.ToLower(rawStatus) {
	case "":
		statusFilter = store.ExternalExecStatusPendingApproval
	case "all":
		statusFilter = ""
	default:
		candidate := store.ExternalExecutionStatus(rawStatus)
		if !candidate.IsValid() {
			writeAPIError(w, http.StatusBadRequest, "invalid status parameter")
			return
		}
		statusFilter = candidate
	}

	limit := defaultExternalApprovalsLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid limit parameter")
			return
		}
		if parsed > maxExternalApprovalsLimit {
			parsed = maxExternalApprovalsLimit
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
		offset = parsed
	}

	now := s.now()
	records, total, err := s.store.ExternalExecutions().List(r.Context(), store.ExternalExecutionFilter{
		Status: statusFilter,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list external approvals")
		return
	}

	pendingCount, err := s.store.ExternalExecutions().CountPendingApprovals(r.Context(), now)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to count pending external approvals")
		return
	}

	nodeNames := s.loadNodeNamesForExternalExecs(r.Context(), records)
	items := make([]ExternalApprovalDTO, 0, len(records))
	for _, rec := range records {
		if rec == nil {
			continue
		}
		items = append(items, s.toExternalApprovalDTO(r.Context(), rec, nodeNames[rec.NodeID]))
	}

	writeAPIJSON(w, http.StatusOK, ExternalApprovalListResponse{
		Items:        items,
		Total:        total,
		PendingCount: pendingCount,
		Limit:        limit,
		Offset:       offset,
		ServerTime:   now,
	})
}

func (s *Server) handleApproveExternalApproval(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "external approval id is required")
		return
	}
	if s.execBus == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeExecBusUnavailable, "external execution bus is unavailable")
		return
	}

	var req approveExternalRequest
	if err := decodeOptionalStrictJSONBody(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	approver := adminUsername
	if claims, ok := claimsFromContext(r.Context()); ok && strings.TrimSpace(claims.Sub) != "" {
		approver = claims.Sub
	}

	execRec, err := s.execBus.ApproveExternal(r.Context(), id, approver, req.Comment)
	if err != nil {
		s.writeExternalApprovalMutationError(w, r, execRec, err)
		return
	}

	nodeName := s.lookupNodeName(r.Context(), execRec.NodeID)
	writeAPIJSON(w, http.StatusOK, ExternalApprovalDecisionResponse{
		OK:        true,
		Execution: s.toExternalApprovalDTO(r.Context(), execRec, nodeName),
	})
}

func (s *Server) handleRejectExternalApproval(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "external approval id is required")
		return
	}
	if s.execBus == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeExecBusUnavailable, "external execution bus is unavailable")
		return
	}

	var req rejectExternalRequest
	if err := decodeOptionalStrictJSONBody(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	rejecter := adminUsername
	if claims, ok := claimsFromContext(r.Context()); ok && strings.TrimSpace(claims.Sub) != "" {
		rejecter = claims.Sub
	}

	execRec, err := s.execBus.RejectExternal(r.Context(), id, rejecter, req.Reason)
	if err != nil {
		s.writeExternalApprovalMutationError(w, r, execRec, err)
		return
	}

	nodeName := s.lookupNodeName(r.Context(), execRec.NodeID)
	writeAPIJSON(w, http.StatusOK, ExternalApprovalDecisionResponse{
		OK:        true,
		Execution: s.toExternalApprovalDTO(r.Context(), execRec, nodeName),
	})
}

func (s *Server) writeExternalApprovalMutationError(w http.ResponseWriter, r *http.Request, execRec *store.ExternalExecution, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIErrorCode(w, http.StatusNotFound, mcp.CodeNotFound, "external approval record not found")
	case errors.Is(err, store.ErrApprovalNotPending):
		writeAPIErrorCode(w, http.StatusConflict, errCodeApprovalNotPending, "external execution is no longer pending approval")
	case errors.Is(err, store.ErrApprovalExpired):
		writeAPIErrorCode(w, http.StatusConflict, errCodeApprovalExpired, "external execution approval window has expired")
	case errors.Is(err, store.ErrServiceTokenRevoked):
		writeAPIErrorCode(w, http.StatusConflict, errCodeServiceTokenRevoked, "associated service token has been revoked")
	case errors.Is(err, store.ErrServiceTokenExpired):
		writeAPIErrorCode(w, http.StatusConflict, errCodeServiceTokenExpired, "associated service token has expired")
	case errors.Is(err, store.ErrScopeForbidden):
		writeAPIErrorCode(w, http.StatusForbidden, mcp.CodeScopeForbidden, "target node is no longer within the service token scope")
	case errors.Is(err, execbus.ErrCommandTampered):
		writeAPIErrorCode(w, http.StatusConflict, errCodeCommandTampered, "command payload integrity verification failed")
	case errors.Is(err, execbus.ErrRedlineBlocked):
		writeAPIErrorCode(w, http.StatusForbidden, mcp.CodeRedlineBlocked, "command is blocked by L3 red-line security policy")
	case errors.Is(err, execbus.ErrMalformedCommand):
		writeAPIErrorCode(w, http.StatusForbidden, mcp.CodeMalformedCommandBlocked, "command could not be parsed into a valid Shell AST or contains illegal/empty input")
	case errors.Is(err, execbus.ErrReadonlyMutationDenied):
		writeAPIErrorCode(w, http.StatusForbidden, mcp.CodeReadonlyToolMutationDenied, "readonly tool cannot execute non-L1 commands")
	case errors.Is(err, execbus.ErrRiskCeilingExceeded):
		writeAPIErrorCode(w, http.StatusForbidden, mcp.CodeRiskCeilingExceeded, "command exceeds service token risk ceiling")
	case errors.Is(err, execbus.ErrBusClosed):
		writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeExecBusUnavailable, "external execution bus is shutting down")
	case errors.Is(err, execbus.ErrInvalidRequest):
		writeAPIErrorCode(w, http.StatusBadRequest, mcp.CodeInvalidRequest, "invalid external approval request")
	default:
		if execRec != nil && execRec.Status == store.ExternalExecStatusFailed {
			nodeName := s.lookupNodeName(r.Context(), execRec.NodeID)
			msg := strings.TrimSpace(execRec.RejectReason)
			if msg == "" {
				msg = "approved command failed to dispatch to target node"
			}
			writeAPIJSON(w, http.StatusBadGateway, map[string]any{
				"error":     msg,
				"code":      mcp.CodeDispatchFailed,
				"execution": s.toExternalApprovalDTO(r.Context(), execRec, nodeName),
			})
			return
		}
		writeAPIErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to process external approval decision")
	}
}

func decodeOptionalStrictJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegisterBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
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

func (s *Server) loadNodeNamesForExternalExecs(ctx context.Context, records []*store.ExternalExecution) map[string]string {
	out := make(map[string]string)
	if len(records) == 0 {
		return out
	}
	seen := make(map[string]struct{}, len(records))
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		if rec == nil || rec.NodeID == "" {
			continue
		}
		if _, dup := seen[rec.NodeID]; dup {
			continue
		}
		seen[rec.NodeID] = struct{}{}
		ids = append(ids, rec.NodeID)
	}
	if len(ids) == 0 {
		return out
	}
	nodes, err := s.store.Nodes().ListByIDs(ctx, ids)
	if err != nil {
		return out
	}
	for _, n := range nodes {
		if n != nil {
			out[n.ID] = n.Name
		}
	}
	return out
}

func (s *Server) lookupNodeName(ctx context.Context, nodeID string) string {
	if strings.TrimSpace(nodeID) == "" {
		return ""
	}
	n, err := s.store.Nodes().GetByID(ctx, nodeID)
	if err != nil || n == nil {
		return ""
	}
	return n.Name
}

func (s *Server) toExternalApprovalDTO(ctx context.Context, rec *store.ExternalExecution, nodeName string) ExternalApprovalDTO {
	durationMS := rec.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	dto := ExternalApprovalDTO{
		ID:                rec.ID,
		OriginKind:        rec.OriginKind,
		ServiceTokenID:    rec.ServiceTokenID,
		ActorLabel:        rec.ActorLabel,
		ToolName:          rec.ToolName,
		NodeID:            rec.NodeID,
		NodeName:          nodeName,
		Command:           rec.Command,
		Reason:            rec.Reason,
		RiskLevel:         rec.RiskLevel,
		GuardRule:         rec.GuardRule,
		GuardReason:       rec.GuardReason,
		ApprovalMode:      rec.ApprovalMode,
		Status:            rec.Status,
		ApprovalExpiresAt: rec.ApprovalExpiresAt,
		ApprovedBy:        rec.ApprovedBy,
		ApprovedAt:        rec.ApprovedAt,
		RejectReason:      rec.RejectReason,
		ExitCode:          rec.ExitCode,
		OutputText:        rec.OutputText,
		Truncated:         rec.OutputTruncated,
		DurationMS:        durationMS,
		StartedAt:         rec.StartedAt,
		FinishedAt:        rec.FinishedAt,
		CreatedAt:         rec.CreatedAt,
	}
	if s.externalSvc != nil && rec.Status == store.ExternalExecStatusPendingApproval {
		dto.ApprovalURL = s.externalSvc.BuildApprovalURL(ctx, rec.ID)
	}
	return dto
}
