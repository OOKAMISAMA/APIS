package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

const (
	defaultTriageListLimit = 50
	maxTriageListLimit     = 200
	maxTriageListOffset    = 10000

	// TriageHandoffMetaKind tags the structured metadata JSON stored on a
	// system handoff context message so the Workbench frontend can render it
	// without trusting free-form text prefixes (anti-spoofing).
	TriageHandoffMetaKind = "triage_handoff"
)

type triageSubagentRunnerAdapter struct {
	engine *triage.Engine
}

// NewTriageSubagentRunner adapts *triage.Engine to ai.SubagentRunner while
// faithfully forwarding parent LLM overrides, hot scope checkers, and live
// progress callbacks without introducing a circular package dependency.
func NewTriageSubagentRunner(engine *triage.Engine) ai.SubagentRunner {
	if engine == nil {
		return nil
	}
	return &triageSubagentRunnerAdapter{engine: engine}
}

func (a *triageSubagentRunnerAdapter) RunSubagent(ctx context.Context, req ai.SubagentRunRequest) (*ai.SubagentRunResult, error) {
	if a == nil || a.engine == nil {
		return nil, ai.ErrSubagentUnavailable
	}

	var llmOverride *triage.LLMOverride
	if req.LLM != nil {
		llmOverride = &triage.LLMOverride{
			Client:      req.LLM.Client,
			ProviderID:  req.LLM.ProviderID,
			ModelID:     req.LLM.ModelID,
			Temperature: req.LLM.Temperature,
		}
	}

	var scopeChecker triage.ScopeChecker
	if req.ScopeChecker != nil {
		fn := req.ScopeChecker
		scopeChecker = func(checkCtx context.Context, nodeID string) error {
			return fn(checkCtx, nodeID)
		}
	}

	var onProgress triage.ProgressCallback
	if req.OnProgress != nil {
		cb := req.OnProgress
		onProgress = func(ev triage.ProgressEvent) {
			cb(ai.SubagentProgress{
				SessionID:      ev.SessionID,
				ToolCallID:     ev.ToolCallID,
				TriageID:       ev.TriageID,
				Status:         string(ev.Status),
				StepsUsed:      ev.StepsUsed,
				MaxSteps:       ev.MaxSteps,
				ExecCount:      ev.ExecCount,
				LatestNodeID:   ev.LatestNodeID,
				LatestCommand:  ev.LatestCommand,
				DurationMS:     ev.DurationMS,
				SummaryPreview: ev.SummaryPreview,
			})
		}
	}

	res, err := a.engine.Run(ctx, triage.RunRequest{
		Origin:           triage.OriginWebSubagent,
		ParentSessionID:  req.ParentSessionID,
		ParentToolCallID: req.ParentToolCallID,
		NodeIDs:          req.NodeIDs,
		SkillSlugs:       req.SkillSlugs,
		Objective:        req.Objective,
		MaxSteps:         req.MaxSteps,
		TimeoutSec:       req.TimeoutSec,
		ScopeChecker:     scopeChecker,
		LLM:              llmOverride,
		OnProgress:       onProgress,
		OnRunStarted:     req.OnRunStarted,
	})
	if err != nil {
		return nil, translateTriageSubagentError(err)
	}
	if res == nil {
		return nil, nil
	}

	actions := make([]ai.SubagentSuggestedAction, 0, len(res.SuggestedActions))
	for _, act := range res.SuggestedActions {
		actions = append(actions, ai.SubagentSuggestedAction{
			NodeID:   act.NodeID,
			Command:  act.Command,
			Reason:   act.Reason,
			RiskHint: act.RiskHint,
		})
	}
	evidence := make([]string, len(res.EvidenceExecIDs))
	copy(evidence, res.EvidenceExecIDs)

	return &ai.SubagentRunResult{
		TriageID:         res.TriageID,
		Status:           string(res.Status),
		StepsUsed:        res.StepsUsed,
		MaxSteps:         res.MaxSteps,
		ExecCount:        res.ExecCount,
		EvidenceExecIDs:  evidence,
		SummaryMarkdown:  res.SummaryMarkdown,
		SuggestedActions: actions,
		Usage: ai.SubagentTokenUsage{
			PromptTokens:     res.Usage.PromptTokens,
			CompletionTokens: res.Usage.CompletionTokens,
			CachedTokens:     res.Usage.CachedTokens,
		},
		ProviderID:   res.ProviderID,
		ModelID:      res.ModelID,
		DurationMS:   res.DurationMS,
		ErrorMessage: res.ErrorMessage,
	}, nil
}

func translateTriageSubagentError(err error) error {
	switch {
	case errors.Is(err, triage.ErrConcurrencyLimitExceeded):
		return fmt.Errorf("%w: %v", ai.ErrSubagentConcurrencyLimit, err)
	case errors.Is(err, triage.ErrSkillNotAvailable):
		return fmt.Errorf("%w: %v", ai.ErrSubagentSkillNotAvailable, err)
	case errors.Is(err, triage.ErrScopeForbidden):
		return fmt.Errorf("%w: %v", ai.ErrSubagentScopeForbidden, err)
	case errors.Is(err, triage.ErrNoDefaultLLMProvider):
		return fmt.Errorf("%w: %v", ai.ErrNoLLMClient, err)
	case errors.Is(err, triage.ErrInvalidRequest):
		return fmt.Errorf("%w: %v", ai.ErrInvalidConfig, err)
	case errors.Is(err, triage.ErrEngineClosed):
		return fmt.Errorf("%w: %v", ai.ErrSubagentUnavailable, err)
	default:
		return err
	}
}

// TriageRunDTO is the Web Admin HTTP representation of a triage_runs record.
type TriageRunDTO struct {
	ID               string                   `json:"id"`
	OriginKind       store.TriageOriginKind   `json:"origin_kind"`
	ParentSessionID  string                   `json:"parent_session_id,omitempty"`
	ParentToolCallID string                   `json:"parent_tool_call_id,omitempty"`
	ServiceTokenID   string                   `json:"service_token_id,omitempty"`
	ActorLabel       string                   `json:"actor_label,omitempty"`
	NodeIDs          []string                 `json:"node_ids"`
	SkillSlugs       []string                 `json:"skill_slugs"`
	Objective        string                   `json:"objective"`
	Status           store.TriageRunStatus    `json:"status"`
	StepsUsed        int                      `json:"steps_used"`
	MaxSteps         int                      `json:"max_steps"`
	ProviderID       string                   `json:"provider_id,omitempty"`
	ModelID          string                   `json:"model_id,omitempty"`
	TokenUsage       triage.TokenUsage        `json:"token_usage"`
	SummaryMarkdown  string                   `json:"summary_markdown"`
	SuggestedActions []triage.SuggestedAction `json:"suggested_actions"`
	ErrorMessage     string                   `json:"error_message,omitempty"`
	HandoffSessionID string                   `json:"handoff_session_id,omitempty"`
	DurationMS       int64                    `json:"duration_ms"`
	StartedAt        time.Time                `json:"started_at"`
	FinishedAt       *time.Time               `json:"finished_at,omitempty"`
	CreatedAt        time.Time                `json:"created_at"`
}

// TriageExecutionDTO is the Web Admin HTTP representation of a triage_executions step snapshot.
type TriageExecutionDTO struct {
	ID              string                      `json:"id"`
	TriageRunID     string                      `json:"triage_run_id"`
	StepIndex       int                         `json:"step_index"`
	NodeID          string                      `json:"node_id"`
	Command         string                      `json:"command"`
	RiskLevel       store.RiskLevel             `json:"risk_level"`
	GuardRule       string                      `json:"guard_rule,omitempty"`
	GuardReason     string                      `json:"guard_reason,omitempty"`
	Status          store.TriageExecutionStatus `json:"status"`
	ExitCode        *int                        `json:"exit_code,omitempty"`
	OutputText      string                      `json:"output_text"`
	OutputTruncated bool                        `json:"output_truncated"`
	DurationMS      int64                       `json:"duration_ms"`
	StartedAt       *time.Time                  `json:"started_at,omitempty"`
	FinishedAt      *time.Time                  `json:"finished_at,omitempty"`
	CreatedAt       time.Time                   `json:"created_at"`
}

// TriageRunListResponse is returned by GET /api/v1/triages.
type TriageRunListResponse struct {
	Items        []TriageRunDTO `json:"items"`
	Total        int            `json:"total"`
	RunningCount int            `json:"running_count"`
	Limit        int            `json:"limit"`
	Offset       int            `json:"offset"`
	ServerTime   time.Time      `json:"server_time"`
}

// TriageRunDetailResponse is returned by GET /api/v1/triages/{id}.
type TriageRunDetailResponse struct {
	TriageRunDTO
	Run             TriageRunDTO         `json:"run"`
	EvidenceExecIDs []string             `json:"evidence_exec_ids"`
	Executions      []TriageExecutionDTO `json:"executions"`
	ServerTime      time.Time            `json:"server_time"`
}

// TriageHandoffContextMeta is persisted as structured metadata on the pre-populated
// system message created by POST /api/v1/triages/{id}/handoff so the frontend can
// render a verified, unforgeable handoff context card without parsing free text.
type TriageHandoffContextMeta struct {
	Kind             string                   `json:"kind"`
	TriageID         string                   `json:"triage_id"`
	OriginKind       store.TriageOriginKind   `json:"origin_kind"`
	ActorLabel       string                   `json:"actor_label,omitempty"`
	Status           store.TriageRunStatus    `json:"status"`
	Objective        string                   `json:"objective"`
	NodeIDs          []string                 `json:"node_ids"`
	BoundNodeIDs     []string                 `json:"bound_node_ids"`
	MissingNodeIDs   []string                 `json:"missing_node_ids,omitempty"`
	SummaryMarkdown  string                   `json:"summary_markdown"`
	EvidenceExecIDs  []string                 `json:"evidence_exec_ids"`
	SuggestedActions []triage.SuggestedAction `json:"suggested_actions"`
	StepsUsed        int                      `json:"steps_used"`
	MaxSteps         int                      `json:"max_steps"`
	DurationMS       int64                    `json:"duration_ms"`
}

// TriageHandoffResponse is returned by POST /api/v1/triages/{id}/handoff.
type TriageHandoffResponse struct {
	SessionID      string   `json:"session_id"`
	WorkbenchURL   string   `json:"workbench_url"`
	Reused         bool     `json:"reused"`
	BoundNodeIDs   []string `json:"bound_node_ids"`
	MissingNodeIDs []string `json:"missing_node_ids,omitempty"`
	Notice         string   `json:"notice,omitempty"`
}

type triageHandoffRequest struct {
	ForceNew bool `json:"force_new,omitempty"`
}

func extractMessageHandoffMeta(m *store.Message) *TriageHandoffContextMeta {
	if m == nil || m.Role != store.RoleSystem {
		return nil
	}
	trimmed := strings.TrimSpace(m.ToolCallsJSON)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var meta TriageHandoffContextMeta
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		return nil
	}
	if meta.Kind != TriageHandoffMetaKind || strings.TrimSpace(meta.TriageID) == "" {
		return nil
	}
	if meta.NodeIDs == nil {
		meta.NodeIDs = []string{}
	}
	if meta.BoundNodeIDs == nil {
		meta.BoundNodeIDs = []string{}
	}
	if meta.EvidenceExecIDs == nil {
		meta.EvidenceExecIDs = []string{}
	}
	if meta.SuggestedActions == nil {
		meta.SuggestedActions = []triage.SuggestedAction{}
	}
	return &meta
}

func decodeTriageSuggestedActions(raw string) []triage.SuggestedAction {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return []triage.SuggestedAction{}
	}
	var actions []triage.SuggestedAction
	if err := json.Unmarshal([]byte(trimmed), &actions); err != nil || actions == nil {
		return []triage.SuggestedAction{}
	}
	return actions
}

func toTriageRunDTO(run *store.TriageRun) TriageRunDTO {
	if run == nil {
		return TriageRunDTO{
			NodeIDs:          []string{},
			SkillSlugs:       []string{},
			SuggestedActions: []triage.SuggestedAction{},
		}
	}
	parentSessionID := ""
	if run.ParentSessionID != nil {
		parentSessionID = strings.TrimSpace(*run.ParentSessionID)
	}
	serviceTokenID := ""
	if run.ServiceTokenID != nil {
		serviceTokenID = strings.TrimSpace(*run.ServiceTokenID)
	}
	durationMS := run.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	return TriageRunDTO{
		ID:               run.ID,
		OriginKind:       run.OriginKind,
		ParentSessionID:  parentSessionID,
		ParentToolCallID: run.ParentToolCallID,
		ServiceTokenID:   serviceTokenID,
		ActorLabel:       run.ActorLabel,
		NodeIDs:          run.NodeIDs(),
		SkillSlugs:       run.SkillSlugs(),
		Objective:        run.Objective,
		Status:           run.Status,
		StepsUsed:        run.StepsUsed,
		MaxSteps:         run.MaxSteps,
		ProviderID:       run.ProviderID,
		ModelID:          run.ModelID,
		TokenUsage: triage.TokenUsage{
			PromptTokens:     run.PromptTokens,
			CompletionTokens: run.CompletionTokens,
			CachedTokens:     run.CachedTokens,
		},
		SummaryMarkdown:  run.SummaryMarkdown,
		SuggestedActions: decodeTriageSuggestedActions(run.SuggestedActionsJSON),
		ErrorMessage:     run.ErrorMessage,
		HandoffSessionID: run.HandoffSessionID,
		DurationMS:       durationMS,
		StartedAt:        run.StartedAt,
		FinishedAt:       run.FinishedAt,
		CreatedAt:        run.CreatedAt,
	}
}

func toTriageExecutionDTO(ex *store.TriageExecution) TriageExecutionDTO {
	durationMS := ex.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	return TriageExecutionDTO{
		ID:              ex.ID,
		TriageRunID:     ex.TriageRunID,
		StepIndex:       ex.StepIndex,
		NodeID:          ex.NodeID,
		Command:         ex.Command,
		RiskLevel:       ex.RiskLevel,
		GuardRule:       ex.GuardRule,
		GuardReason:     ex.GuardReason,
		Status:          ex.Status,
		ExitCode:        ex.ExitCode,
		OutputText:      ex.OutputText,
		OutputTruncated: ex.OutputTruncated,
		DurationMS:      durationMS,
		StartedAt:       ex.StartedAt,
		FinishedAt:      ex.FinishedAt,
		CreatedAt:       ex.CreatedAt,
	}
}

func (s *Server) handleListTriages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	var originKind store.TriageOriginKind
	if rawOrigin := strings.TrimSpace(q.Get("origin")); rawOrigin != "" && !strings.EqualFold(rawOrigin, "all") {
		cand := store.TriageOriginKind(rawOrigin)
		if !cand.IsValid() {
			writeAPIError(w, http.StatusBadRequest, "invalid origin parameter")
			return
		}
		originKind = cand
	}

	var statusFilter store.TriageRunStatus
	if rawStatus := strings.TrimSpace(q.Get("status")); rawStatus != "" {
		cand := store.TriageRunStatus(rawStatus)
		if !cand.IsValid() {
			writeAPIError(w, http.StatusBadRequest, "invalid status parameter")
			return
		}
		statusFilter = cand
	}

	limit := defaultTriageListLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid limit parameter")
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
			writeAPIError(w, http.StatusBadRequest, "invalid offset parameter")
			return
		}
		if parsed > maxTriageListOffset {
			writeAPIError(w, http.StatusBadRequest, "offset exceeds maximum pagination window")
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

	runs, total, err := s.store.Triage().ListRuns(r.Context(), store.TriageRunFilter{
		OriginKind: originKind,
		Status:     statusFilter,
		NodeID:     strings.TrimSpace(q.Get("node_id")),
		Query:      strings.TrimSpace(q.Get("q")),
		From:       fromTime,
		To:         toTime,
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list triage runs")
		return
	}

	_, runningCount, err := s.store.Triage().ListRuns(r.Context(), store.TriageRunFilter{
		Status: store.TriageRunStatusRunning,
		Limit:  1,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to count running triage runs")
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

func (s *Server) handleGetTriage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "triage id is required")
		return
	}

	run, err := s.store.Triage().GetRunByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "triage run not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load triage run")
		return
	}

	execs, err := s.store.Triage().ListExecutionsByRun(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load triage executions")
		return
	}

	execDTOs := make([]TriageExecutionDTO, 0, len(execs))
	evidenceIDs := make([]string, 0, len(execs))
	for _, ex := range execs {
		if ex == nil {
			continue
		}
		execDTOs = append(execDTOs, toTriageExecutionDTO(ex))
		evidenceIDs = append(evidenceIDs, ex.ID)
	}

	runDTO := toTriageRunDTO(run)
	writeAPIJSON(w, http.StatusOK, TriageRunDetailResponse{
		TriageRunDTO:    runDTO,
		Run:             runDTO,
		EvidenceExecIDs: evidenceIDs,
		Executions:      execDTOs,
		ServerTime:      s.now(),
	})
}

func (s *Server) handleCancelTriage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "triage id is required")
		return
	}

	run, err := s.store.Triage().GetRunByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "triage run not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load triage run")
		return
	}

	if run.Status.IsTerminal() {
		writeAPIJSON(w, http.StatusOK, toTriageRunDTO(run))
		return
	}

	var updated *store.TriageRun
	if s.triageEngine != nil {
		updated, err = s.triageEngine.CancelRun(r.Context(), id)
		if err != nil {
			if errors.Is(err, triage.ErrTriageNotFound) {
				writeAPIError(w, http.StatusNotFound, "triage run not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to cancel triage run")
			return
		}
	} else {
		updated, err = s.store.Triage().FinishRun(r.Context(), id, store.TriageRunFinishParams{
			Status:       store.TriageRunStatusCanceled,
			ErrorMessage: "canceled_by_admin",
			FinishedAt:   s.now(),
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				updated, err = s.store.Triage().GetRunByID(r.Context(), id)
			}
			if err != nil {
				writeAPIError(w, http.StatusInternalServerError, "failed to cancel triage run")
				return
			}
		}
	}

	writeAPIJSON(w, http.StatusOK, toTriageRunDTO(updated))
}

func (s *Server) handleHandoffTriage(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "triage id is required")
		return
	}

	var req triageHandoffRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	run, err := s.store.Triage().GetRunByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "triage run not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load triage run")
		return
	}

	// Strictly allow handoff only for completed or partial terminal runs.
	if run.Status != store.TriageRunStatusCompleted && run.Status != store.TriageRunStatusPartial {
		writeAPIError(w, http.StatusConflict, "handoff is only permitted for completed or partial triage runs")
		return
	}

	// Idempotent reuse of an existing non-deleted handoff session unless force_new=true.
	if !req.ForceNew && strings.TrimSpace(run.HandoffSessionID) != "" {
		existingID := strings.TrimSpace(run.HandoffSessionID)
		if existingSess, getErr := s.store.Sessions().GetByID(r.Context(), existingID); getErr == nil && existingSess != nil {
			boundIDs := []string{}
			if bindings, listErr := s.store.Sessions().ListNodes(r.Context(), existingSess.ID); listErr == nil {
				boundIDs = make([]string, 0, len(bindings))
				for _, b := range bindings {
					if b != nil && b.NodeID != "" {
						boundIDs = append(boundIDs, b.NodeID)
					}
				}
			}
			writeAPIJSON(w, http.StatusOK, TriageHandoffResponse{
				SessionID:    existingSess.ID,
				WorkbenchURL: "/workbench?session=" + url.QueryEscape(existingSess.ID),
				Reused:       true,
				BoundNodeIDs: boundIDs,
			})
			return
		} else if getErr != nil && !errors.Is(getErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusInternalServerError, "failed to inspect existing handoff session")
			return
		}
	}

	// Filter original target nodes to those still present in the nodes table.
	origNodeIDs := dedupeNodeIDs(run.NodeIDs())
	validNodeIDs := make([]string, 0, len(origNodeIDs))
	missingNodeIDs := make([]string, 0)
	if len(origNodeIDs) > 0 {
		existingNodes, listErr := s.store.Nodes().ListByIDs(r.Context(), origNodeIDs)
		if listErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to verify target nodes for handoff")
			return
		}
		existsMap := make(map[string]struct{}, len(existingNodes))
		for _, n := range existingNodes {
			if n != nil {
				existsMap[n.ID] = struct{}{}
			}
		}
		for _, nid := range origNodeIDs {
			if _, ok := existsMap[nid]; ok {
				if len(validNodeIDs) < MaxSessionNodes {
					validNodeIDs = append(validNodeIDs, nid)
				}
			} else {
				missingNodeIDs = append(missingNodeIDs, nid)
			}
		}
	}

	execs, err := s.store.Triage().ListExecutionsByRun(r.Context(), run.ID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load triage evidence for handoff")
		return
	}
	evidenceIDs := make([]string, 0, len(execs))
	for _, ex := range execs {
		if ex != nil && strings.TrimSpace(ex.ID) != "" {
			evidenceIDs = append(evidenceIDs, ex.ID)
		}
	}
	suggestedActions := decodeTriageSuggestedActions(run.SuggestedActionsJSON)

	sessID, err := generateResourceID("sess")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate session id")
		return
	}

	now := s.now()
	sessTitle := buildHandoffSessionTitle(run.Objective, run.ID)
	sess := &store.Session{
		ID:          sessID,
		Title:       sessTitle,
		TitleSource: store.SessionTitleSourceManual,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.store.Sessions().Create(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create handoff session")
		return
	}

	if len(validNodeIDs) > 0 {
		usedColors := make(map[string]bool, len(validNodeIDs))
		bindings := make([]*store.SessionNode, 0, len(validNodeIDs))
		for _, nid := range validNodeIDs {
			bindings = append(bindings, &store.SessionNode{
				SessionID:  sessID,
				NodeID:     nid,
				ColorToken: pickNextColorToken(usedColors),
				AddedAt:    now,
			})
		}
		if err := s.store.Sessions().ReplaceNodes(r.Context(), sessID, bindings); err != nil {
			_ = s.store.Sessions().Delete(r.Context(), sessID)
			writeAPIError(w, http.StatusInternalServerError, "failed to bind valid nodes to handoff session")
			return
		}
	}

	// Pre-populate a single read-only structured handoff context message.
	// Option A strictly forbids triggering automatic LLM inference on handoff.
	handoffMeta := TriageHandoffContextMeta{
		Kind:             TriageHandoffMetaKind,
		TriageID:         run.ID,
		OriginKind:       run.OriginKind,
		ActorLabel:       run.ActorLabel,
		Status:           run.Status,
		Objective:        run.Objective,
		NodeIDs:          origNodeIDs,
		BoundNodeIDs:     validNodeIDs,
		MissingNodeIDs:   missingNodeIDs,
		SummaryMarkdown:  run.SummaryMarkdown,
		EvidenceExecIDs:  evidenceIDs,
		SuggestedActions: suggestedActions,
		StepsUsed:        run.StepsUsed,
		MaxSteps:         run.MaxSteps,
		DurationMS:       run.DurationMS,
	}
	metaRaw, err := json.Marshal(handoffMeta)
	if err != nil {
		_ = s.store.Sessions().Delete(r.Context(), sessID)
		writeAPIError(w, http.StatusInternalServerError, "failed to encode handoff metadata")
		return
	}

	content := formatHandoffContextMarkdown(handoffMeta)
	blocksRaw, err := json.Marshal(wire.MessageBlocksEnvelope{
		Version: 1,
		Blocks: []wire.ContentBlock{
			{Type: wire.BlockTypeText, Text: content},
		},
	})
	if err != nil {
		_ = s.store.Sessions().Delete(r.Context(), sessID)
		writeAPIError(w, http.StatusInternalServerError, "failed to encode handoff message blocks")
		return
	}

	msgID, err := generateResourceID("msg")
	if err != nil {
		_ = s.store.Sessions().Delete(r.Context(), sessID)
		writeAPIError(w, http.StatusInternalServerError, "failed to generate handoff message id")
		return
	}
	if err := s.store.Messages().Create(r.Context(), &store.Message{
		ID:            msgID,
		SessionID:     sessID,
		Role:          store.RoleSystem,
		Content:       content,
		ToolCallsJSON: string(metaRaw),
		BlocksJSON:    string(blocksRaw),
		CreatedAt:     now,
	}); err != nil {
		_ = s.store.Sessions().Delete(r.Context(), sessID)
		writeAPIError(w, http.StatusInternalServerError, "failed to persist handoff context message")
		return
	}

	if err := s.store.Triage().SetHandoffSessionID(r.Context(), run.ID, sessID); err != nil {
		_ = s.store.Sessions().Delete(r.Context(), sessID)
		writeAPIError(w, http.StatusInternalServerError, "failed to record handoff session link")
		return
	}

	notice := ""
	if len(origNodeIDs) > 0 && len(validNodeIDs) == 0 {
		notice = "原排障任务关联的节点均已删除，已创建空作用域会话，请在工作台手动绑定目标节点。"
	} else if len(missingNodeIDs) > 0 {
		notice = fmt.Sprintf("部分原排障节点已不存在（已跳过 %s），其余有效节点已自动绑定。", strings.Join(missingNodeIDs, ", "))
	}

	writeAPIJSON(w, http.StatusCreated, TriageHandoffResponse{
		SessionID:      sessID,
		WorkbenchURL:   "/workbench?session=" + url.QueryEscape(sessID),
		Reused:         false,
		BoundNodeIDs:   validNodeIDs,
		MissingNodeIDs: missingNodeIDs,
		Notice:         notice,
	})
}

func buildHandoffSessionTitle(objective, triageID string) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(objective)), " ")
	if clean == "" {
		return "排障交接: " + triageID
	}
	runes := []rune(clean)
	if len(runes) > 48 {
		clean = string(runes[:48]) + "…"
	}
	return "排障交接: " + clean
}

func formatHandoffContextMarkdown(meta TriageHandoffContextMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### 来源：自主排障 `%s`（%s）\n\n", meta.TriageID, meta.Status)
	fmt.Fprintf(&b, "**排障目标**：%s\n", meta.Objective)
	if len(meta.BoundNodeIDs) > 0 {
		fmt.Fprintf(&b, "**已绑定节点**：%s\n", strings.Join(meta.BoundNodeIDs, ", "))
	} else {
		b.WriteString("**已绑定节点**：无（原节点已删除，请手动添加节点）\n")
	}
	if len(meta.MissingNodeIDs) > 0 {
		fmt.Fprintf(&b, "**已跳过不存在节点**：%s\n", strings.Join(meta.MissingNodeIDs, ", "))
	}

	summary := strings.TrimSpace(meta.SummaryMarkdown)
	if summary != "" {
		b.WriteString("\n#### 根因诊断摘要\n")
		b.WriteString(summary)
		b.WriteByte('\n')
	}

	if len(meta.EvidenceExecIDs) > 0 {
		b.WriteString("\n#### 只读证据索引 (`evidence_exec_ids`)\n")
		for _, id := range meta.EvidenceExecIDs {
			fmt.Fprintf(&b, "- `%s`\n", id)
		}
	}

	if len(meta.SuggestedActions) > 0 {
		b.WriteString("\n#### 建议修复操作清单（只读参考，未自动执行）\n")
		for _, act := range meta.SuggestedActions {
			fmt.Fprintf(&b, "- 节点 `%s`：`%s`", act.NodeID, act.Command)
			if strings.TrimSpace(act.RiskHint) != "" {
				fmt.Fprintf(&b, " [%s]", strings.TrimSpace(act.RiskHint))
			}
			if strings.TrimSpace(act.Reason) != "" {
				fmt.Fprintf(&b, " — %s", strings.TrimSpace(act.Reason))
			}
			b.WriteByte('\n')
		}
	}

	b.WriteString("\n> 以上为自主排障交接的只读上下文。请审阅后按需发出修复指令，所有 L2/L3 变更均需经人工审批。")
	return strings.TrimSpace(b.String())
}
