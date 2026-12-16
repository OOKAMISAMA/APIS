package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/upgrade"
)

// StartNodeUpgradeRequestDTO is the JSON body accepted by POST /api/v1/nodes/{id}/upgrade.
type StartNodeUpgradeRequestDTO struct {
	TargetVersion      string `json:"target_version,omitempty"`
	BusyPolicy         string `json:"busy_policy,omitempty"`
	DrainTimeoutSec    int    `json:"drain_timeout_sec,omitempty"`
	AllowDowngrade     bool   `json:"allow_downgrade,omitempty"`
	ConfirmDowngrade   bool   `json:"confirm_downgrade,omitempty"`
	AllowDevOverwrite  bool   `json:"allow_dev_overwrite,omitempty"`
	ConfirmRelayImpact bool   `json:"confirm_relay_impact,omitempty"`
}

// StartBatchUpgradeRequestDTO is the JSON body accepted by POST /api/v1/upgrades/batch.
type StartBatchUpgradeRequestDTO struct {
	NodeIDs            []string `json:"node_ids"`
	TargetVersion      string   `json:"target_version,omitempty"`
	MaxConcurrency     int      `json:"max_concurrency,omitempty"`
	FailurePolicy      string   `json:"failure_policy,omitempty"`
	BusyPolicy         string   `json:"busy_policy,omitempty"`
	DrainTimeoutSec    int      `json:"drain_timeout_sec,omitempty"`
	AllowDowngrade     bool     `json:"allow_downgrade,omitempty"`
	ConfirmDowngrade   bool     `json:"confirm_downgrade,omitempty"`
	AllowDevOverwrite  bool     `json:"allow_dev_overwrite,omitempty"`
	ConfirmRelayImpact bool     `json:"confirm_relay_impact,omitempty"`
}

// AgentUpgradeBatchResponse is the sanitized JSON view of an agent_upgrade_batches row.
type AgentUpgradeBatchResponse struct {
	ID             string                        `json:"id"`
	TargetVersion  string                        `json:"target_version"`
	MaxConcurrency int                           `json:"max_concurrency"`
	FailurePolicy  string                        `json:"failure_policy"`
	BusyPolicy     string                        `json:"busy_policy"`
	AllowDowngrade bool                          `json:"allow_downgrade"`
	Status         store.AgentUpgradeBatchStatus `json:"status"`
	TotalCount     int                           `json:"total_count"`
	SucceededCount int                           `json:"succeeded_count"`
	FailedCount    int                           `json:"failed_count"`
	CanceledCount  int                           `json:"canceled_count"`
	InitiatedBy    string                        `json:"initiated_by"`
	ClientIP       string                        `json:"client_ip,omitempty"`
	CreatedAt      time.Time                     `json:"created_at"`
	FinishedAt     *time.Time                    `json:"finished_at,omitempty"`
}

// BatchUpgradeDetailResponse pairs a batch summary with its associated tasks.
type BatchUpgradeDetailResponse struct {
	Batch    AgentUpgradeBatchResponse `json:"batch"`
	Upgrades []AgentUpgradeResponse    `json:"upgrades"`
}

// AgentUpgradeResponse is the sanitized JSON view of a single agent_upgrades row.
type AgentUpgradeResponse struct {
	ID               string                           `json:"id"`
	BatchID          string                           `json:"batch_id,omitempty"`
	NodeID           string                           `json:"node_id,omitempty"`
	NodeNameSnapshot string                           `json:"node_name_snapshot"`
	IsRelay          bool                             `json:"is_relay"`
	Wave             int                              `json:"wave"`
	FromVersion      string                           `json:"from_version"`
	TargetVersion    string                           `json:"target_version"`
	TargetOS         string                           `json:"target_os"`
	TargetArch       string                           `json:"target_arch"`
	TargetSHA256     string                           `json:"target_sha256"`
	FileSize         int64                            `json:"file_size"`
	BusyPolicy       string                           `json:"busy_policy"`
	AllowDowngrade   bool                             `json:"allow_downgrade"`
	Status           store.AgentUpgradeStatus         `json:"status"`
	ProgressPct      int                              `json:"progress_pct"`
	ErrorCode        string                           `json:"error_code,omitempty"`
	ErrorMessage     string                           `json:"error_message,omitempty"`
	StageHistory     []store.UpgradeStageHistoryEntry `json:"stage_history"`
	InitiatedBy      string                           `json:"initiated_by"`
	ClientIP         string                           `json:"client_ip,omitempty"`
	ExpiresAt        time.Time                        `json:"expires_at"`
	CreatedAt        time.Time                        `json:"created_at"`
	StartedAt        *time.Time                       `json:"started_at,omitempty"`
	FinishedAt       *time.Time                       `json:"finished_at,omitempty"`
}

// AgentUpgradeListResponse is returned by GET /api/v1/upgrades.
type AgentUpgradeListResponse struct {
	Upgrades []AgentUpgradeResponse `json:"upgrades"`
	Total    int                    `json:"total"`
	Limit    int                    `json:"limit"`
	Offset   int                    `json:"offset"`
}

func toAgentUpgradeResponse(u *store.AgentUpgrade) AgentUpgradeResponse {
	if u == nil {
		return AgentUpgradeResponse{}
	}
	var batchID, nodeID string
	if u.BatchID != nil {
		batchID = *u.BatchID
	}
	if u.NodeID != nil {
		nodeID = *u.NodeID
	}
	return AgentUpgradeResponse{
		ID:               u.ID,
		BatchID:          batchID,
		NodeID:           nodeID,
		NodeNameSnapshot: u.NodeNameSnapshot,
		IsRelay:          u.IsRelay,
		Wave:             u.Wave,
		FromVersion:      u.FromVersion,
		TargetVersion:    u.TargetVersion,
		TargetOS:         u.TargetOS,
		TargetArch:       u.TargetArch,
		TargetSHA256:     u.TargetSHA256,
		FileSize:         u.FileSize,
		BusyPolicy:       u.BusyPolicy,
		AllowDowngrade:   u.AllowDowngrade,
		Status:           u.Status,
		ProgressPct:      u.ProgressPct,
		ErrorCode:        u.ErrorCode,
		ErrorMessage:     u.ErrorMessage,
		StageHistory:     store.ParseUpgradeStageHistory(u.StageHistoryJSON),
		InitiatedBy:      u.InitiatedBy,
		ClientIP:         u.ClientIP,
		ExpiresAt:        u.ExpiresAt,
		CreatedAt:        u.CreatedAt,
		StartedAt:        u.StartedAt,
		FinishedAt:       u.FinishedAt,
	}
}

func toAgentUpgradeBatchResponse(b *store.AgentUpgradeBatch) AgentUpgradeBatchResponse {
	if b == nil {
		return AgentUpgradeBatchResponse{}
	}
	return AgentUpgradeBatchResponse{
		ID:             b.ID,
		TargetVersion:  b.TargetVersion,
		MaxConcurrency: b.MaxConcurrency,
		FailurePolicy:  b.FailurePolicy,
		BusyPolicy:     b.BusyPolicy,
		AllowDowngrade: b.AllowDowngrade,
		Status:         b.Status,
		TotalCount:     b.TotalCount,
		SucceededCount: b.SucceededCount,
		FailedCount:    b.FailedCount,
		CanceledCount:  b.CanceledCount,
		InitiatedBy:    b.InitiatedBy,
		ClientIP:       b.ClientIP,
		CreatedAt:      b.CreatedAt,
		FinishedAt:     b.FinishedAt,
	}
}

func toBatchUpgradeDetailResponse(res *upgrade.BatchUpgradeResult) BatchUpgradeDetailResponse {
	if res == nil {
		return BatchUpgradeDetailResponse{Upgrades: []AgentUpgradeResponse{}}
	}
	items := make([]AgentUpgradeResponse, 0, len(res.Upgrades))
	for _, u := range res.Upgrades {
		items = append(items, toAgentUpgradeResponse(u))
	}
	return BatchUpgradeDetailResponse{
		Batch:    toAgentUpgradeBatchResponse(res.Batch),
		Upgrades: items,
	}
}

func writeUpgradeDomainError(w http.ResponseWriter, err error) {
	if ae, ok := upgrade.AsAPIError(err); ok {
		payload := map[string]any{
			"error": ae.Message,
			"code":  ae.Code,
		}
		if len(ae.BlockingNodes) > 0 {
			payload["blocking_nodes"] = ae.BlockingNodes
		}
		if len(ae.NodeErrors) > 0 {
			payload["node_errors"] = ae.NodeErrors
		}
		status := ae.HTTPStatus
		if status <= 0 {
			status = http.StatusBadRequest
		}
		writeAPIJSON(w, status, payload)
		return
	}
	writeAPIError(w, http.StatusInternalServerError, "upgrade operation failed")
}

func (s *Server) handleStartNodeUpgrade(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if !s.requireSameOriginMutation(w, r) {
		return
	}
	if s.upgrades == nil {
		writeAPIJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "agent upgrade service is not enabled",
			"code":  "upgrade_service_unavailable",
		})
		return
	}

	nodeID := strings.TrimSpace(r.PathValue("id"))
	if nodeID == "" {
		writeAPIError(w, http.StatusBadRequest, "node id is required")
		return
	}

	var req StartNodeUpgradeRequestDTO
	if err := decodeJSONBody(r.Body, &req); err != nil && !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	initiatedBy := adminUsername
	if claims, ok := claimsFromContext(r.Context()); ok && strings.TrimSpace(claims.Sub) != "" {
		initiatedBy = claims.Sub
	}

	upg, err := s.upgrades.StartNodeUpgrade(r.Context(), upgrade.StartNodeUpgradeRequest{
		NodeID:             nodeID,
		TargetVersion:      req.TargetVersion,
		BusyPolicy:         req.BusyPolicy,
		DrainTimeoutSec:    req.DrainTimeoutSec,
		AllowDowngrade:     req.AllowDowngrade,
		ConfirmDowngrade:   req.ConfirmDowngrade,
		AllowDevOverwrite:  req.AllowDevOverwrite,
		ConfirmRelayImpact: req.ConfirmRelayImpact,
		InitiatedBy:        initiatedBy,
		ClientIP:           s.auth.clientIP(r),
	})
	if err != nil {
		writeUpgradeDomainError(w, err)
		return
	}

	writeAPIJSON(w, http.StatusAccepted, toAgentUpgradeResponse(upg))
}

func (s *Server) handleListUpgrades(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.AgentUpgradeFilter{
		NodeID:  strings.TrimSpace(q.Get("node_id")),
		BatchID: strings.TrimSpace(q.Get("batch_id")),
		Query:   strings.TrimSpace(q.Get("q")),
		Limit:   50,
		Offset:  0,
	}

	if rawStatus := strings.TrimSpace(q.Get("status")); rawStatus != "" {
		st := store.AgentUpgradeStatus(rawStatus)
		if !st.IsValid() {
			writeAPIError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
		filter.Status = st
	}
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid limit parameter")
			return
		}
		if n > 200 {
			n = 200
		}
		filter.Limit = n
	}
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		n, err := strconv.Atoi(rawOffset)
		if err != nil || n < 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid offset parameter")
			return
		}
		filter.Offset = n
	}
	if rawFrom := strings.TrimSpace(q.Get("from")); rawFrom != "" {
		ts, err := parseQueryTime(rawFrom)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid from timestamp")
			return
		}
		filter.From = &ts
	}
	if rawTo := strings.TrimSpace(q.Get("to")); rawTo != "" {
		ts, err := parseQueryTime(rawTo)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid to timestamp")
			return
		}
		filter.To = &ts
	}

	items, total, err := s.store.AgentUpgrades().List(r.Context(), filter)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list agent upgrades")
		return
	}
	respItems := make([]AgentUpgradeResponse, 0, len(items))
	for _, u := range items {
		respItems = append(respItems, toAgentUpgradeResponse(u))
	}
	writeAPIJSON(w, http.StatusOK, AgentUpgradeListResponse{
		Upgrades: respItems,
		Total:    total,
		Limit:    filter.Limit,
		Offset:   filter.Offset,
	})
}

func (s *Server) handleGetUpgrade(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "upgrade id is required")
		return
	}
	upg, err := s.store.AgentUpgrades().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "upgrade task not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load upgrade task")
		return
	}
	writeAPIJSON(w, http.StatusOK, toAgentUpgradeResponse(upg))
}

func (s *Server) handleCancelUpgrade(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if !s.requireSameOriginMutation(w, r) {
		return
	}
	if s.upgrades == nil {
		writeAPIJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "agent upgrade service is not enabled",
			"code":  "upgrade_service_unavailable",
		})
		return
	}

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "upgrade id is required")
		return
	}
	upg, err := s.upgrades.CancelUpgrade(r.Context(), id)
	if err != nil {
		writeUpgradeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, toAgentUpgradeResponse(upg))
}

func (s *Server) handleStartBatchUpgrade(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if !s.requireSameOriginMutation(w, r) {
		return
	}
	if s.upgrades == nil {
		writeAPIJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "agent upgrade service is not enabled",
			"code":  "upgrade_service_unavailable",
		})
		return
	}

	var req StartBatchUpgradeRequestDTO
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	initiatedBy := adminUsername
	if claims, ok := claimsFromContext(r.Context()); ok && strings.TrimSpace(claims.Sub) != "" {
		initiatedBy = claims.Sub
	}

	res, err := s.upgrades.StartBatchUpgrade(r.Context(), upgrade.StartBatchUpgradeRequest{
		NodeIDs:            req.NodeIDs,
		TargetVersion:      req.TargetVersion,
		MaxConcurrency:     req.MaxConcurrency,
		FailurePolicy:      req.FailurePolicy,
		BusyPolicy:         req.BusyPolicy,
		DrainTimeoutSec:    req.DrainTimeoutSec,
		AllowDowngrade:     req.AllowDowngrade,
		ConfirmDowngrade:   req.ConfirmDowngrade,
		AllowDevOverwrite:  req.AllowDevOverwrite,
		ConfirmRelayImpact: req.ConfirmRelayImpact,
		InitiatedBy:        initiatedBy,
		ClientIP:           s.auth.clientIP(r),
	})
	if err != nil {
		writeUpgradeDomainError(w, err)
		return
	}

	writeAPIJSON(w, http.StatusAccepted, toBatchUpgradeDetailResponse(res))
}

func (s *Server) handleGetUpgradeBatch(w http.ResponseWriter, r *http.Request) {
	batchID := strings.TrimSpace(r.PathValue("batchId"))
	if batchID == "" {
		writeAPIError(w, http.StatusBadRequest, "batch id is required")
		return
	}
	if s.upgrades != nil {
		res, err := s.upgrades.GetBatch(r.Context(), batchID)
		if err != nil {
			writeUpgradeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusOK, toBatchUpgradeDetailResponse(res))
		return
	}

	batch, err := s.store.AgentUpgrades().GetBatchByID(r.Context(), batchID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIJSON(w, http.StatusNotFound, map[string]string{
				"error": "upgrade batch not found",
				"code":  upgrade.CodeBatchNotFound,
			})
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load upgrade batch")
		return
	}
	upgrades, err := s.store.AgentUpgrades().ListByBatch(r.Context(), batchID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list batch upgrades")
		return
	}
	writeAPIJSON(w, http.StatusOK, toBatchUpgradeDetailResponse(&upgrade.BatchUpgradeResult{
		Batch:    batch,
		Upgrades: upgrades,
	}))
}

func (s *Server) handleCancelUpgradeBatch(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if !s.requireSameOriginMutation(w, r) {
		return
	}
	if s.upgrades == nil {
		writeAPIJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "agent upgrade service is not enabled",
			"code":  "upgrade_service_unavailable",
		})
		return
	}

	batchID := strings.TrimSpace(r.PathValue("batchId"))
	if batchID == "" {
		writeAPIError(w, http.StatusBadRequest, "batch id is required")
		return
	}
	res, err := s.upgrades.CancelBatch(r.Context(), batchID)
	if err != nil {
		writeUpgradeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, toBatchUpgradeDetailResponse(res))
}

func (s *Server) handleResumeUpgradeBatch(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if !s.requireSameOriginMutation(w, r) {
		return
	}
	if s.upgrades == nil {
		writeAPIJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "agent upgrade service is not enabled",
			"code":  "upgrade_service_unavailable",
		})
		return
	}

	batchID := strings.TrimSpace(r.PathValue("batchId"))
	if batchID == "" {
		writeAPIError(w, http.StatusBadRequest, "batch id is required")
		return
	}
	res, err := s.upgrades.ResumeBatch(r.Context(), batchID)
	if err != nil {
		writeUpgradeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, toBatchUpgradeDetailResponse(res))
}

func parseQueryTime(raw string) (time.Time, error) {
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.UnixMilli(ms).UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, errors.New("unsupported timestamp format")
}
