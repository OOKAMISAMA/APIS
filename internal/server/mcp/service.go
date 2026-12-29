package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/skills"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

const (
	defaultSearchHistoryLimit = 10
	maxSearchHistoryLimit     = 20
	defaultCronRunsLimit      = 10
	maxCronRunsLimit          = 20
	maxSearchQueryRunes       = 200
	maxSearchQueryTerms       = 8
	maxSkillFilterTagRunes    = 64
	maxSkillFilterQueryRunes  = 200
	searchScanPageSize        = 50
	maxSearchScanPages        = 5
	defaultCancelReason       = "canceled_by_caller"
	pendingApprovalNextAction = "Ask an APIS administrator to review and approve this command at approval_url, then poll apis_get_exec_status with exec_id."
)

// ServiceError represents a structured, sanitized domain/policy error shared
// between MCP tools/call (isError: true) and Headless REST HTTP responses.
type ServiceError struct {
	HTTPStatus  int
	Code        string
	Message     string
	Hint        string
	ExecID      string
	TriageID    string
	Status      store.ExternalExecutionStatus
	RiskLevel   store.RiskLevel
	GuardRule   string
	GuardReason string
	Err         error
}

func (e *ServiceError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *ServiceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ToToolErrorPayload returns the sanitized structured error payload for MCP tools/call.
func (e *ServiceError) ToToolErrorPayload() ToolErrorPayload {
	return ToolErrorPayload{
		ErrorCode:   e.Code,
		Message:     e.Message,
		Hint:        e.Hint,
		ExecID:      e.ExecID,
		TriageID:    e.TriageID,
		Status:      string(e.Status),
		RiskLevel:   string(e.RiskLevel),
		GuardRule:   e.GuardRule,
		GuardReason: e.GuardReason,
	}
}

// ExternalNodeDTO is the sanitized node view returned by apis_list_nodes and
// GET /api/v1/external/nodes.
type ExternalNodeDTO struct {
	ID              string                     `json:"id"`
	Name            string                     `json:"name"`
	Status          store.NodeStatus           `json:"status"`
	OS              string                     `json:"os,omitempty"`
	Arch            string                     `json:"arch,omitempty"`
	Tags            []string                   `json:"tags"`
	Metrics         *protocol.HeartbeatPayload `json:"metrics,omitempty"`
	AgentVersion    string                     `json:"agent_version,omitempty"`
	LastHeartbeatAt *time.Time                 `json:"last_heartbeat_at,omitempty"`
}

// ListNodesResult is returned by apis_list_nodes and GET /api/v1/external/nodes.
type ListNodesResult struct {
	Nodes []ExternalNodeDTO `json:"nodes"`
}

// ExecReadonlyInput carries parameters for apis_exec_readonly / REST readonly execution.
type ExecReadonlyInput struct {
	NodeID     string `json:"node_id"`
	Command    string `json:"command"`
	Reason     string `json:"reason"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	WaitMS     *int   `json:"wait_ms,omitempty"`
}

// ExecMutateInput carries parameters for apis_exec_mutate / REST mutate execution.
type ExecMutateInput struct {
	NodeID         string `json:"node_id"`
	Command        string `json:"command"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	TimeoutSec     int    `json:"timeout_sec,omitempty"`
	WaitMS         *int   `json:"wait_ms,omitempty"`
}

// ExecResult is returned by apis_exec_readonly and apis_exec_mutate.
type ExecResult struct {
	ExecID       string                        `json:"exec_id"`
	Status       store.ExternalExecutionStatus `json:"status"`
	NodeID       string                        `json:"node_id"`
	ToolName     store.ExternalToolName        `json:"tool_name,omitempty"`
	RiskLevel    store.RiskLevel               `json:"risk_level,omitempty"`
	ApprovalMode store.ExternalApprovalMode    `json:"approval_mode,omitempty"`
	GuardRule    string                        `json:"guard_rule,omitempty"`
	GuardReason  string                        `json:"guard_reason,omitempty"`
	ApprovalURL  string                        `json:"approval_url,omitempty"`
	ExpiresAt    *time.Time                    `json:"expires_at,omitempty"`
	NextAction   string                        `json:"next_action,omitempty"`
	ExitCode     *int                          `json:"exit_code,omitempty"`
	Output       string                        `json:"output"`
	Truncated    bool                          `json:"truncated"`
	DurationMS   int64                         `json:"duration_ms"`
	RejectReason string                        `json:"reject_reason,omitempty"`
	StartedAt    *time.Time                    `json:"started_at,omitempty"`
	FinishedAt   *time.Time                    `json:"finished_at,omitempty"`
}

// ExecStatusResult is returned by apis_get_exec_status and GET /api/v1/external/executions/{id}.
type ExecStatusResult struct {
	ExecID           string                        `json:"exec_id"`
	Status           store.ExternalExecutionStatus `json:"status"`
	NodeID           string                        `json:"node_id"`
	ToolName         store.ExternalToolName        `json:"tool_name,omitempty"`
	RiskLevel        store.RiskLevel               `json:"risk_level,omitempty"`
	ApprovalMode     store.ExternalApprovalMode    `json:"approval_mode,omitempty"`
	GuardRule        string                        `json:"guard_rule,omitempty"`
	GuardReason      string                        `json:"guard_reason,omitempty"`
	ApprovalURL      string                        `json:"approval_url,omitempty"`
	ExpiresAt        *time.Time                    `json:"expires_at,omitempty"`
	ApprovedBy       string                        `json:"approved_by,omitempty"`
	ApprovedAt       *time.Time                    `json:"approved_at,omitempty"`
	RejectReason     string                        `json:"reject_reason,omitempty"`
	ExitCode         *int                          `json:"exit_code,omitempty"`
	Output           string                        `json:"output"`
	OutputOffset     int                           `json:"output_offset"`
	NextOffset       int                           `json:"next_offset"`
	TotalOutputBytes int                           `json:"total_output_bytes"`
	Truncated        bool                          `json:"truncated"`
	DurationMS       int64                         `json:"duration_ms"`
	StartedAt        *time.Time                    `json:"started_at,omitempty"`
	FinishedAt       *time.Time                    `json:"finished_at,omitempty"`
	CreatedAt        time.Time                     `json:"created_at"`
}

// CancelExecResult is returned by apis_cancel_exec and POST /api/v1/external/executions/{id}/cancel.
type CancelExecResult struct {
	ExecID       string                        `json:"exec_id"`
	Status       store.ExternalExecutionStatus `json:"status"`
	NodeID       string                        `json:"node_id"`
	RejectReason string                        `json:"reject_reason,omitempty"`
	FinishedAt   *time.Time                    `json:"finished_at,omitempty"`
}

// SearchHistoryInput carries parameters for apis_search_history / GET /api/v1/external/search.
type SearchHistoryInput struct {
	Query  string `json:"query"`
	NodeID string `json:"node_id,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// SearchHistoryHit describes one strictly scoped search match within a session.
type SearchHistoryHit struct {
	MatchType    store.SearchMatchType `json:"match_type"`
	CommandField string                `json:"command_field,omitempty"`
	NodeID       string                `json:"node_id,omitempty"`
	Snippet      string                `json:"snippet"`
	CreatedAt    time.Time             `json:"created_at"`
	Score        float64               `json:"score"`
}

// SearchHistoryGroup aggregates search matches for a single strictly authorized session.
type SearchHistoryGroup struct {
	SessionID        string             `json:"session_id"`
	SessionTitle     string             `json:"session_title"`
	SessionUpdatedAt time.Time          `json:"session_updated_at"`
	NodeIDs          []string           `json:"node_ids"`
	MatchCount       int                `json:"match_count"`
	Matches          []SearchHistoryHit `json:"matches"`
}

// SearchHistoryResult is returned by apis_search_history and GET /api/v1/external/search.
// Counts are always computed exclusively from the strictly subset-filtered items.
type SearchHistoryResult struct {
	Query         string               `json:"query"`
	Items         []SearchHistoryGroup `json:"items"`
	TotalSessions int                  `json:"total_sessions"`
	TotalHits     int                  `json:"total_hits"`
}

// ListSkillsInput carries optional filtering parameters for apis_list_skills
// and GET /api/v1/external/skills.
type ListSkillsInput struct {
	Tag   string `json:"tag,omitempty"`
	Query string `json:"query,omitempty"`
}

// ExternalSkillSummaryDTO is the metadata-only view returned by apis_list_skills
// and GET /api/v1/external/skills (omits body_markdown to conserve Agent tokens).
type ExternalSkillSummaryDTO struct {
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Tags        []string  `json:"tags"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ListSkillsResult is returned by apis_list_skills and GET /api/v1/external/skills.
type ListSkillsResult struct {
	Skills []ExternalSkillSummaryDTO `json:"skills"`
}

// ExternalSkillDetailDTO is returned by apis_get_skill and GET /api/v1/external/skills/{slug}
// strictly for enabled Ops Skills.
type ExternalSkillDetailDTO struct {
	Slug          string    `json:"slug"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Tags          []string  `json:"tags"`
	BodyMarkdown  string    `json:"body_markdown"`
	ContentSHA256 string    `json:"content_sha256"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// DelegateTriageInput carries parameters for apis_delegate_triage and
// POST /api/v1/external/triages.
type DelegateTriageInput struct {
	NodeIDs        []string `json:"node_ids"`
	Objective      string   `json:"objective"`
	SkillSlugs     []string `json:"skill_slugs,omitempty"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
	MaxSteps       int      `json:"max_steps,omitempty"`
	TimeoutSec     int      `json:"timeout_sec,omitempty"`
	WaitMS         *int     `json:"wait_ms,omitempty"`
}

// TriageRunResultDTO is the unified external response returned by
// apis_delegate_triage, apis_get_triage_status, apis_cancel_triage, and their
// isomorphic External REST endpoints.
type TriageRunResultDTO struct {
	TriageID         string                   `json:"triage_id"`
	Status           store.TriageRunStatus    `json:"status"`
	NodeIDs          []string                 `json:"node_ids"`
	SkillSlugs       []string                 `json:"skill_slugs"`
	Objective        string                   `json:"objective"`
	StepsUsed        int                      `json:"steps_used"`
	MaxSteps         int                      `json:"max_steps"`
	TokenUsage       triage.TokenUsage        `json:"token_usage"`
	SummaryMarkdown  string                   `json:"summary_markdown"`
	EvidenceExecIDs  []string                 `json:"evidence_exec_ids"`
	SuggestedActions []triage.SuggestedAction `json:"suggested_actions"`
	TriageURL        string                   `json:"triage_url"`
	ErrorMessage     string                   `json:"error_message,omitempty"`
	DurationMS       int64                    `json:"duration_ms"`
	StartedAt        time.Time                `json:"started_at"`
	FinishedAt       *time.Time               `json:"finished_at,omitempty"`
	CreatedAt        time.Time                `json:"created_at"`
}

// ListCronJobsInput carries parameters for apis_list_cron_jobs and
// GET /api/v1/external/cron-jobs.
type ListCronJobsInput struct {
	EnabledOnly bool `json:"enabled_only,omitempty"`
}

// ExternalCronJobDTO is the scope-filtered read-only metadata view returned by
// apis_list_cron_jobs and GET /api/v1/external/cron-jobs.
type ExternalCronJobDTO struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	CronExpr      string     `json:"cron_expr"`
	Timezone      string     `json:"timezone"`
	NodeIDs       []string   `json:"node_ids"`
	Enabled       bool       `json:"enabled"`
	LastRunStatus string     `json:"last_run_status,omitempty"`
	LastSeverity  string     `json:"last_severity,omitempty"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	NextRunAt     *time.Time `json:"next_run_at,omitempty"`
}

// ListCronJobsResult is returned by apis_list_cron_jobs and GET /api/v1/external/cron-jobs.
type ListCronJobsResult struct {
	Jobs []ExternalCronJobDTO `json:"jobs"`
}

// ListCronRunsInput carries parameters for apis_list_cron_runs and
// GET /api/v1/external/cron-runs.
type ListCronRunsInput struct {
	CronJobID string `json:"cron_job_id,omitempty"`
	Severity  string `json:"severity,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// ExternalCronRunDTO is the scope-filtered read-only run summary returned by
// apis_list_cron_runs and GET /api/v1/external/cron-runs.
type ExternalCronRunDTO struct {
	TriageID         string                   `json:"triage_id"`
	CronJobID        string                   `json:"cron_job_id"`
	Status           store.TriageRunStatus    `json:"status"`
	Severity         store.TriageSeverity     `json:"severity,omitempty"`
	NodeIDs          []string                 `json:"node_ids"`
	SummaryMarkdown  string                   `json:"summary_markdown"`
	SuggestedActions []triage.SuggestedAction `json:"suggested_actions"`
	TriageURL        string                   `json:"triage_url"`
	CreatedAt        time.Time                `json:"created_at"`
}

// ListCronRunsResult is returned by apis_list_cron_runs and GET /api/v1/external/cron-runs.
type ListCronRunsResult struct {
	Runs []ExternalCronRunDTO `json:"runs"`
}

// ServiceConfig configures the shared headless external execution service.
type ServiceConfig struct {
	Store           store.Store
	ExecBus         *execbus.Bus
	TriageEngine    *triage.Engine
	ToolUsageSink   usage.ToolUsageSink
	ListNodesByIDs  func(ctx context.Context, ids []string) ([]ExternalNodeDTO, error)
	ApprovalBaseURL func(ctx context.Context) string
	SanitizeOutput  func(string) string
	Now             func() time.Time
}

// Service implements the external agent operations shared by the MCP gateway
// and the isomorphic Headless REST API.
type Service struct {
	store           store.Store
	execBus         *execbus.Bus
	triageEngine    *triage.Engine
	toolUsage       usage.ToolUsageSink
	listNodesByIDs  func(ctx context.Context, ids []string) ([]ExternalNodeDTO, error)
	approvalBaseURL func(ctx context.Context) string
	sanitizeOutput  func(string) string
	nowFn           func() time.Time
}

// NewService constructs a Service after validating required dependencies.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("new mcp service: nil store")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	toolUsage := cfg.ToolUsageSink
	if toolUsage == nil && cfg.ExecBus != nil {
		toolUsage = cfg.ExecBus.ToolUsageSink()
	}
	return &Service{
		store:           cfg.Store,
		execBus:         cfg.ExecBus,
		triageEngine:    cfg.TriageEngine,
		toolUsage:       toolUsage,
		listNodesByIDs:  cfg.ListNodesByIDs,
		approvalBaseURL: cfg.ApprovalBaseURL,
		sanitizeOutput:  cfg.SanitizeOutput,
		nowFn:           nowFn,
	}, nil
}

// BuildApprovalURL safely constructs the Web approval deep link for execID using
// only the trusted server base URL resolver (never request Host headers).
func (s *Service) BuildApprovalURL(ctx context.Context, execID string) string {
	relPath := "/audit?tab=external-approvals&approval=" + url.QueryEscape(strings.TrimSpace(execID))
	if s == nil || s.approvalBaseURL == nil {
		return relPath
	}
	base := strings.TrimRight(strings.TrimSpace(s.approvalBaseURL(ctx)), "/")
	if base == "" {
		return relPath
	}
	return base + relPath
}

// BuildTriageURL safely constructs the Web audit deep link for a triage run
// using only the trusted server base URL resolver (never untrusted Host headers).
func (s *Service) BuildTriageURL(ctx context.Context, triageID string) string {
	relPath := "/audit?tab=triage&run=" + url.QueryEscape(strings.TrimSpace(triageID))
	if s == nil || s.approvalBaseURL == nil {
		return relPath
	}
	base := strings.TrimRight(strings.TrimSpace(s.approvalBaseURL(ctx)), "/")
	if base == "" {
		return relPath
	}
	return base + relPath
}

// ListNodes implements apis_list_nodes and GET /api/v1/external/nodes.
func (s *Service) ListNodes(ctx context.Context, tok *store.ServiceToken, statusFilter string) (result *ListNodesResult, retErr error) {
	start := s.now()
	defer func() { s.recordMCPToolUsage(ctx, ToolNameListNodes, "", start, retErr) }()

	if err := requireTokenCapability(tok, store.ServiceTokenCapNodesRead); err != nil {
		return nil, err
	}

	filter := strings.ToLower(strings.TrimSpace(statusFilter))
	if filter == "" {
		filter = "all"
	}
	switch filter {
	case "all", "online", "offline":
	default:
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "status_filter must be all, online, or offline",
			Hint:       "Pass status_filter as 'all', 'online', or 'offline'.",
		}
	}

	scopeIDs := tok.NodeScopeIDs()
	if len(scopeIDs) == 0 {
		return &ListNodesResult{Nodes: []ExternalNodeDTO{}}, nil
	}

	var nodes []ExternalNodeDTO
	if s.listNodesByIDs != nil {
		var err error
		nodes, err = s.listNodesByIDs(ctx, scopeIDs)
		if err != nil {
			return nil, fmt.Errorf("list scoped nodes: %w", err)
		}
	} else {
		dbNodes, err := s.store.Nodes().ListByIDs(ctx, scopeIDs)
		if err != nil {
			return nil, fmt.Errorf("list scoped nodes from store: %w", err)
		}
		nodes = make([]ExternalNodeDTO, 0, len(dbNodes))
		for _, n := range dbNodes {
			if n == nil {
				continue
			}
			osVal := strings.TrimSpace(n.OSName)
			if osVal == "" {
				osVal = strings.TrimSpace(n.OSInfo)
			}
			nodes = append(nodes, ExternalNodeDTO{
				ID:              n.ID,
				Name:            n.Name,
				Status:          n.Status,
				OS:              osVal,
				Arch:            n.Arch,
				Tags:            []string{},
				AgentVersion:    n.AgentVersion,
				LastHeartbeatAt: n.LastHeartbeatAt,
			})
		}
	}

	// Enforce strict scope intersection even if the injected lister returns extra items.
	allowed := make(map[string]struct{}, len(scopeIDs))
	for _, id := range scopeIDs {
		allowed[id] = struct{}{}
	}

	filtered := make([]ExternalNodeDTO, 0, len(nodes))
	for _, n := range nodes {
		if _, ok := allowed[n.ID]; !ok {
			continue
		}
		if n.Tags == nil {
			n.Tags = []string{}
		}
		if n.Status == "" {
			n.Status = store.NodeStatusOffline
		}
		switch filter {
		case "online":
			if n.Status != store.NodeStatusOnline {
				continue
			}
		case "offline":
			if n.Status == store.NodeStatusOnline {
				continue
			}
		}
		filtered = append(filtered, n)
	}

	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].ID < filtered[j].ID
	})
	return &ListNodesResult{Nodes: filtered}, nil
}

// ExecReadonly implements apis_exec_readonly and POST /api/v1/external/executions/readonly.
func (s *Service) ExecReadonly(
	ctx context.Context,
	tok *store.ServiceToken,
	origin store.ExternalOriginKind,
	in ExecReadonlyInput,
) (*ExecResult, error) {
	if err := requireTokenCapability(tok, store.ServiceTokenCapExecPropose); err != nil {
		return nil, err
	}
	if err := validateCommonExecInput(in.NodeID, in.Command, in.Reason, in.TimeoutSec, in.WaitMS); err != nil {
		return nil, err
	}
	if s.execBus == nil {
		return nil, &ServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       CodeServiceUnavailable,
			Message:    "execution bus is unavailable",
			Hint:       "Ensure the central APIS server hub is initialized.",
		}
	}

	if origin == "" {
		origin = store.ExternalOriginMCP
	}
	rec, err := s.execBus.ProposeExternal(ctx, execbus.ProposeExternalRequest{
		Token:      tok,
		Origin:     origin,
		Tool:       store.ExternalToolExecReadonly,
		NodeID:     strings.TrimSpace(in.NodeID),
		Command:    in.Command,
		Reason:     strings.TrimSpace(in.Reason),
		TimeoutSec: in.TimeoutSec,
		WaitMS:     in.WaitMS,
	})
	if err != nil {
		return nil, s.mapProposeError(rec, err)
	}
	return s.toExecResult(ctx, rec), nil
}

// ExecMutate implements apis_exec_mutate and POST /api/v1/external/executions/mutate.
// Tokens with max_risk_level != L2 are rejected immediately before entering execbus
// (0 Hub dispatches) so L1 tokens cannot execute even L1 commands through apis_exec_mutate.
func (s *Service) ExecMutate(
	ctx context.Context,
	tok *store.ServiceToken,
	origin store.ExternalOriginKind,
	in ExecMutateInput,
) (*ExecResult, error) {
	if err := requireTokenCapability(tok, store.ServiceTokenCapExecPropose); err != nil {
		return nil, err
	}
	if tok.MaxRiskLevel != store.RiskLevelL2 {
		return nil, &ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       CodeRiskCeilingExceeded,
			Message:    "service token max_risk_level does not permit apis_exec_mutate",
			Hint:       "This token is restricted to L1 read-only commands; use apis_exec_readonly instead or request an L2 service token.",
		}
	}
	if err := validateCommonExecInput(in.NodeID, in.Command, in.Reason, in.TimeoutSec, in.WaitMS); err != nil {
		return nil, err
	}
	if s.execBus == nil {
		return nil, &ServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       CodeServiceUnavailable,
			Message:    "execution bus is unavailable",
			Hint:       "Ensure the central APIS server hub is initialized.",
		}
	}

	if origin == "" {
		origin = store.ExternalOriginMCP
	}
	rec, err := s.execBus.ProposeExternal(ctx, execbus.ProposeExternalRequest{
		Token:          tok,
		Origin:         origin,
		Tool:           store.ExternalToolExecMutate,
		NodeID:         strings.TrimSpace(in.NodeID),
		Command:        in.Command,
		Reason:         strings.TrimSpace(in.Reason),
		IdempotencyKey: strings.TrimSpace(in.IdempotencyKey),
		TimeoutSec:     in.TimeoutSec,
		WaitMS:         in.WaitMS,
	})
	if err != nil {
		return nil, s.mapProposeError(rec, err)
	}
	return s.toExecResult(ctx, rec), nil
}

// GetExecStatus implements apis_get_exec_status and GET /api/v1/external/executions/{id}.
func (s *Service) GetExecStatus(
	ctx context.Context,
	tok *store.ServiceToken,
	execID string,
	outputOffset int,
) (result *ExecStatusResult, retErr error) {
	start := s.now()
	defer func() {
		nodeID := ""
		if result != nil {
			nodeID = result.NodeID
		}
		s.recordMCPToolUsage(ctx, ToolNameGetExecStatus, nodeID, start, retErr)
	}()

	if tok == nil || (!tok.HasCapability(store.ServiceTokenCapExecPropose) && !tok.HasCapability(store.ServiceTokenCapAuditRead)) {
		return nil, &ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       CodeCapabilityForbidden,
			Message:    "service token lacks required capability (exec:propose or audit:read)",
			Hint:       "Grant exec:propose or audit:read to this service token.",
		}
	}
	execID = strings.TrimSpace(execID)
	if execID == "" {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "exec_id is required",
		}
	}
	if outputOffset < 0 {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "output_offset must be greater than or equal to 0",
		}
	}

	var (
		rec *store.ExternalExecution
		err error
	)
	if s.execBus != nil {
		rec, err = s.execBus.GetStatus(ctx, execID, tok.ID)
	} else {
		rec, err = s.store.ExternalExecutions().GetByID(ctx, execID)
		if err == nil && rec.ServiceTokenID != tok.ID {
			err = store.ErrNotFound
		}
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &ServiceError{
				HTTPStatus: http.StatusNotFound,
				Code:       CodeNotFound,
				Message:    "execution not found",
				Err:        err,
			}
		}
		if errors.Is(err, execbus.ErrInvalidRequest) {
			return nil, &ServiceError{
				HTTPStatus: http.StatusBadRequest,
				Code:       CodeInvalidRequest,
				Message:    "invalid exec_id",
				Err:        err,
			}
		}
		return nil, fmt.Errorf("get external execution status: %w", err)
	}

	slicedOutput, effectiveOffset, totalBytes := sliceOutputUTF8Safe(rec.OutputText, outputOffset)
	durationMS := rec.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}

	res := &ExecStatusResult{
		ExecID:           rec.ID,
		Status:           rec.Status,
		NodeID:           rec.NodeID,
		ToolName:         rec.ToolName,
		RiskLevel:        rec.RiskLevel,
		ApprovalMode:     rec.ApprovalMode,
		GuardRule:        rec.GuardRule,
		GuardReason:      rec.GuardReason,
		ExpiresAt:        rec.ApprovalExpiresAt,
		ApprovedBy:       rec.ApprovedBy,
		ApprovedAt:       rec.ApprovedAt,
		RejectReason:     rec.RejectReason,
		ExitCode:         rec.ExitCode,
		Output:           slicedOutput,
		OutputOffset:     effectiveOffset,
		NextOffset:       totalBytes,
		TotalOutputBytes: totalBytes,
		Truncated:        rec.OutputTruncated,
		DurationMS:       durationMS,
		StartedAt:        rec.StartedAt,
		FinishedAt:       rec.FinishedAt,
		CreatedAt:        rec.CreatedAt,
	}
	if rec.Status == store.ExternalExecStatusPendingApproval {
		res.ApprovalURL = s.BuildApprovalURL(ctx, rec.ID)
	}
	return res, nil
}

// CancelExec implements apis_cancel_exec and POST /api/v1/external/executions/{id}/cancel.
func (s *Service) CancelExec(
	ctx context.Context,
	tok *store.ServiceToken,
	execID string,
	reason string,
) (result *CancelExecResult, retErr error) {
	start := s.now()
	defer func() {
		nodeID := ""
		if result != nil {
			nodeID = result.NodeID
		}
		s.recordMCPToolUsage(ctx, ToolNameCancelExec, nodeID, start, retErr)
	}()

	if err := requireTokenCapability(tok, store.ServiceTokenCapExecPropose); err != nil {
		return nil, err
	}
	execID = strings.TrimSpace(execID)
	if execID == "" {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "exec_id is required",
		}
	}
	if s.execBus == nil {
		return nil, &ServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       CodeServiceUnavailable,
			Message:    "execution bus is unavailable",
		}
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = defaultCancelReason
	}

	canceled, err := s.execBus.CancelExternal(ctx, execID, tok.ID, reason)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, &ServiceError{
				HTTPStatus: http.StatusNotFound,
				Code:       CodeNotFound,
				Message:    "execution not found",
				Err:        err,
			}
		case errors.Is(err, store.ErrConflict):
			return nil, &ServiceError{
				HTTPStatus: http.StatusConflict,
				Code:       CodeConflict,
				Message:    "execution is already in a terminal state and cannot be canceled",
				Err:        err,
			}
		case errors.Is(err, execbus.ErrInvalidRequest):
			return nil, &ServiceError{
				HTTPStatus: http.StatusBadRequest,
				Code:       CodeInvalidRequest,
				Message:    "invalid cancel request",
				Err:        err,
			}
		default:
			return nil, fmt.Errorf("cancel external execution: %w", err)
		}
	}

	return &CancelExecResult{
		ExecID:       canceled.ID,
		Status:       canceled.Status,
		NodeID:       canceled.NodeID,
		RejectReason: canceled.RejectReason,
		FinishedAt:   canceled.FinishedAt,
	}, nil
}

// SearchHistory implements apis_search_history and GET /api/v1/external/search.
// It strictly retains only sessions with complete post-Migration-014 node history
// provenance (node_history_complete = 1) whose full historical node set
// (append-only session_node_history UNION session_nodes UNION command_executions)
// is non-empty AND a subset of token.NodeScopeIDs, eliminating cross-scope leakage
// after node unbind/deletion or v1.7/v13 upgrades and preventing any existence
// oracle from unfiltered global counts.
func (s *Service) SearchHistory(
	ctx context.Context,
	tok *store.ServiceToken,
	in SearchHistoryInput,
) (result *SearchHistoryResult, retErr error) {
	start := s.now()
	telemetryNodeID := ""
	defer func() { s.recordMCPToolUsage(ctx, ToolNameSearchHistory, telemetryNodeID, start, retErr) }()

	if err := requireTokenCapability(tok, store.ServiceTokenCapHistorySearch); err != nil {
		return nil, err
	}

	rawQuery := strings.TrimSpace(in.Query)
	if rawQuery == "" {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "query is required",
		}
	}
	if utf8.RuneCountInString(rawQuery) > maxSearchQueryRunes {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "query exceeds 200 characters",
		}
	}
	terms := store.ParseSearchTerms(rawQuery)
	if len(terms) == 0 {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "query is required",
		}
	}
	if len(terms) > maxSearchQueryTerms {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "query contains too many terms (max 8)",
		}
	}

	limit := in.Limit
	if limit == 0 {
		limit = defaultSearchHistoryLimit
	}
	if limit < 0 {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "limit must be between 1 and 20",
		}
	}
	if limit > maxSearchHistoryLimit {
		limit = maxSearchHistoryLimit
	}

	requestedNodeID := strings.TrimSpace(in.NodeID)
	if requestedNodeID != "" && !tok.HasNodeInScope(requestedNodeID) {
		return nil, &ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       CodeScopeForbidden,
			Message:    "requested node_id is outside service token node scope",
			Hint:       "Only search history for nodes within this service token's node_scope_ids.",
		}
	}
	telemetryNodeID = sanitizeMCPTelemetryNodeID(requestedNodeID)

	scopeIDs := tok.NodeScopeIDs()
	if len(scopeIDs) == 0 {
		return &SearchHistoryResult{
			Query:         rawQuery,
			Items:         []SearchHistoryGroup{},
			TotalSessions: 0,
			TotalHits:     0,
		}, nil
	}

	allowedSet := make(map[string]struct{}, len(scopeIDs))
	for _, id := range scopeIDs {
		allowedSet[id] = struct{}{}
	}

	// Narrow the SQL candidate query when searching a single node while still
	// performing strict full-subset verification below.
	filterNodeID := requestedNodeID
	if filterNodeID == "" && len(scopeIDs) == 1 {
		filterNodeID = scopeIDs[0]
	}

	now := s.nowFn().UTC()
	filteredGroups := make([]SearchHistoryGroup, 0, limit)
	totalFilteredHits := 0

	for pageIdx := 0; pageIdx < maxSearchScanPages && len(filteredGroups) < limit; pageIdx++ {
		page, err := s.store.Sessions().Search(ctx, store.SessionSearchFilter{
			Query:                   rawQuery,
			Terms:                   terms,
			IncludeCommands:         true,
			IncludeOutput:           false,
			OnlyCompleteNodeHistory: true,
			NodeID:                  filterNodeID,
			Sort:                    store.SearchSortRelevance,
			Limit:                   searchScanPageSize,
			Offset:                  pageIdx * searchScanPageSize,
			HitsPerSession:          10,
			Now:                     now,
			SanitizeOutput:          s.sanitizeOutput,
		})
		if err != nil {
			return nil, fmt.Errorf("search session history: %w", err)
		}
		if len(page.Items) == 0 {
			break
		}

		sessionIDs := make([]string, 0, len(page.Items))
		for _, g := range page.Items {
			sessionIDs = append(sessionIDs, g.SessionID)
		}

		historicalBySession, err := s.store.Sessions().ListHistoricalNodeIDsBySessionIDs(ctx, sessionIDs)
		if err != nil {
			return nil, fmt.Errorf("load historical session node ids for scope filter: %w", err)
		}

		for _, g := range page.Items {
			if len(filteredGroups) >= limit {
				break
			}
			snap, ok := historicalBySession[g.SessionID]
			if !ok || !snap.Complete || len(snap.NodeIDs) == 0 {
				// Fail-closed: reject pre-014 legacy sessions with incomplete node history
				// provenance and sessions with no historical or active bound nodes.
				continue
			}

			// Strict subset check: EVERY historical node of the session MUST be in allowedSet.
			allAllowed := true
			hasRequestedNode := requestedNodeID == ""
			scopedNodeIDs := make([]string, 0, len(snap.NodeIDs))
			for _, rawNodeID := range snap.NodeIDs {
				nid := strings.TrimSpace(rawNodeID)
				if nid == "" {
					allAllowed = false
					break
				}
				if _, ok := allowedSet[nid]; !ok {
					allAllowed = false
					break
				}
				if nid == requestedNodeID {
					hasRequestedNode = true
				}
				scopedNodeIDs = append(scopedNodeIDs, nid)
			}
			if !allAllowed || !hasRequestedNode || len(scopedNodeIDs) == 0 {
				continue
			}
			sort.Strings(scopedNodeIDs)

			// Defense-in-depth hit filter: drop any hit referencing a node outside allowedSet.
			hits := make([]SearchHistoryHit, 0, len(g.Matches))
			for _, h := range g.Matches {
				if h.NodeID != "" {
					if _, ok := allowedSet[h.NodeID]; !ok {
						continue
					}
					if requestedNodeID != "" && h.NodeID != requestedNodeID {
						continue
					}
				}
				hits = append(hits, SearchHistoryHit{
					MatchType:    h.MatchType,
					CommandField: h.CommandField,
					NodeID:       h.NodeID,
					Snippet:      h.Snippet,
					CreatedAt:    h.CreatedAt,
					Score:        h.Score,
				})
			}
			if len(hits) == 0 {
				continue
			}

			totalFilteredHits += len(hits)
			filteredGroups = append(filteredGroups, SearchHistoryGroup{
				SessionID:        g.SessionID,
				SessionTitle:     g.SessionTitle,
				SessionUpdatedAt: g.SessionUpdatedAt,
				NodeIDs:          scopedNodeIDs,
				MatchCount:       len(hits),
				Matches:          hits,
			})
		}

		if !page.HasMore {
			break
		}
	}

	return &SearchHistoryResult{
		Query:         rawQuery,
		Items:         filteredGroups,
		TotalSessions: len(filteredGroups),
		TotalHits:     totalFilteredHits,
	}, nil
}

// ListSkills implements apis_list_skills and GET /api/v1/external/skills.
// It returns only metadata of enabled Ops Skills (omitting body_markdown)
// in deterministic slug ASCII ascending order.
func (s *Service) ListSkills(
	ctx context.Context,
	tok *store.ServiceToken,
	in ListSkillsInput,
) (result *ListSkillsResult, retErr error) {
	start := s.now()
	defer func() { s.recordMCPToolUsage(ctx, ToolNameListSkills, "", start, retErr) }()

	if err := requireTokenCapability(tok, store.ServiceTokenCapSkillsRead); err != nil {
		return nil, err
	}

	if strings.ContainsRune(in.Tag, '\x00') || strings.ContainsRune(in.Query, '\x00') {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "tag and query must not contain NUL bytes",
		}
	}
	tag := strings.TrimSpace(in.Tag)
	if utf8.RuneCountInString(tag) > maxSkillFilterTagRunes {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    fmt.Sprintf("tag exceeds %d characters", maxSkillFilterTagRunes),
		}
	}
	query := strings.TrimSpace(in.Query)
	if utf8.RuneCountInString(query) > maxSkillFilterQueryRunes {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    fmt.Sprintf("query exceeds %d characters", maxSkillFilterQueryRunes),
		}
	}

	recs, err := s.store.Skills().List(ctx, store.SkillFilter{
		EnabledOnly: true,
		Tag:         tag,
		Query:       query,
	})
	if err != nil {
		return nil, fmt.Errorf("list enabled ops skills: %w", err)
	}

	items := make([]ExternalSkillSummaryDTO, 0, len(recs))
	for _, rec := range recs {
		if rec == nil || !rec.Enabled {
			continue
		}
		tags := rec.Tags
		if tags == nil {
			tags = []string{}
		}
		items = append(items, ExternalSkillSummaryDTO{
			Slug:        rec.Slug,
			Name:        rec.Name,
			Description: rec.Description,
			Tags:        tags,
			UpdatedAt:   rec.UpdatedAt,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Slug < items[j].Slug
	})
	return &ListSkillsResult{Skills: items}, nil
}

// GetSkill implements apis_get_skill and GET /api/v1/external/skills/{slug}.
// Disabled and non-existent slugs uniformly return SKILL_NOT_FOUND (HTTP 404)
// to prevent enumeration of disabled skills.
func (s *Service) GetSkill(
	ctx context.Context,
	tok *store.ServiceToken,
	slug string,
) (result *ExternalSkillDetailDTO, retErr error) {
	start := s.now()
	defer func() { s.recordMCPToolUsage(ctx, ToolNameGetSkill, "", start, retErr) }()

	if err := requireTokenCapability(tok, store.ServiceTokenCapSkillsRead); err != nil {
		return nil, err
	}

	if strings.ContainsRune(slug, '\x00') {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "slug must not contain NUL bytes",
		}
	}
	cleanSlug := strings.TrimSpace(slug)
	if cleanSlug == "" {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "slug is required",
		}
	}

	notFoundErr := func(cause error) *ServiceError {
		return &ServiceError{
			HTTPStatus: http.StatusNotFound,
			Code:       CodeSkillNotFound,
			Message:    "ops skill not found",
			Hint:       "Call apis_list_skills to list currently enabled Ops Skills.",
			Err:        cause,
		}
	}

	if err := skills.ValidateSlug(cleanSlug); err != nil {
		return nil, notFoundErr(err)
	}

	rec, err := s.store.Skills().GetBySlug(ctx, cleanSlug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFoundErr(err)
		}
		return nil, fmt.Errorf("get ops skill %q: %w", cleanSlug, err)
	}
	if rec == nil || !rec.Enabled {
		return nil, notFoundErr(store.ErrNotFound)
	}

	tags := rec.Tags
	if tags == nil {
		tags = []string{}
	}
	return &ExternalSkillDetailDTO{
		Slug:          rec.Slug,
		Name:          rec.Name,
		Description:   rec.Description,
		Tags:          tags,
		BodyMarkdown:  rec.BodyMarkdown,
		ContentSHA256: rec.ContentSHA256,
		UpdatedAt:     rec.UpdatedAt,
	}, nil
}

// DelegateTriage implements apis_delegate_triage and POST /api/v1/external/triages.
// The delegated triage run executes asynchronously under triage.Engine's server
// lifecycle context (never canceled when HTTP wait_ms expires), strictly locked
// to L1 read-only commands, reusing the system default primary LLM provider.
func (s *Service) DelegateTriage(
	ctx context.Context,
	tok *store.ServiceToken,
	origin store.TriageOriginKind,
	in DelegateTriageInput,
) (result *TriageRunResultDTO, retErr error) {
	start := s.now()
	telemetryNodeID := ""
	defer func() {
		s.recordMCPToolUsage(ctx, ToolNameDelegateTriage, telemetryNodeID, start, retErr)
	}()

	if err := requireTokenCapability(tok, store.ServiceTokenCapTriageDelegate); err != nil {
		return nil, err
	}

	waitMS := triage.DefaultExternalWaitMS
	if in.WaitMS != nil {
		if *in.WaitMS < 0 || *in.WaitMS > triage.MaxExternalWaitMS {
			return nil, &ServiceError{
				HTTPStatus: http.StatusBadRequest,
				Code:       CodeInvalidRequest,
				Message:    fmt.Sprintf("wait_ms must be between 0 and %d", triage.MaxExternalWaitMS),
			}
		}
		waitMS = *in.WaitMS
	}

	if origin == "" {
		origin = store.TriageOriginExternalMCP
	}
	if origin != store.TriageOriginExternalMCP && origin != store.TriageOriginExternalREST {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "invalid triage origin",
		}
	}

	if s.triageEngine == nil {
		return nil, &ServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       CodeServiceUnavailable,
			Message:    "autonomous triage engine is unavailable",
			Hint:       "Ensure the central APIS triage engine is initialized.",
		}
	}

	tokenID := tok.ID
	scopeChecker := func(checkCtx context.Context, nodeID string) error {
		freshTok, err := s.store.ServiceTokens().GetByID(checkCtx, tokenID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return store.ErrServiceTokenRevoked
			}
			return err
		}
		if freshTok.RevokedAt != nil {
			return store.ErrServiceTokenRevoked
		}
		if !freshTok.ExpiresAt.After(s.nowFn().UTC()) {
			return store.ErrServiceTokenExpired
		}
		if !freshTok.HasNodeInScope(nodeID) {
			return triage.ErrScopeForbidden
		}
		if _, err := s.store.Nodes().GetByID(checkCtx, nodeID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return triage.ErrScopeForbidden
			}
			return err
		}
		return nil
	}

	run, err := s.triageEngine.Delegate(ctx, triage.RunRequest{
		Origin:         origin,
		ServiceTokenID: tok.ID,
		ActorLabel:     tok.ActorLabel,
		IdempotencyKey: strings.TrimSpace(in.IdempotencyKey),
		NodeIDs:        in.NodeIDs,
		SkillSlugs:     in.SkillSlugs,
		Objective:      in.Objective,
		MaxSteps:       in.MaxSteps,
		TimeoutSec:     in.TimeoutSec,
		ScopeChecker:   scopeChecker,
	}, waitMS)
	if err != nil {
		return nil, s.mapTriageError(err)
	}
	dto := s.toTriageRunResultDTO(ctx, run)
	if dto != nil && len(dto.NodeIDs) == 1 {
		telemetryNodeID = sanitizeMCPTelemetryNodeID(dto.NodeIDs[0])
	}
	return dto, nil
}

// GetTriageStatus implements apis_get_triage_status and GET /api/v1/external/triages/{id}.
// Enforces strong service-token ownership: non-owned and non-existent IDs both
// uniformly return 404 / TRIAGE_NOT_FOUND to prevent enumeration.
func (s *Service) GetTriageStatus(
	ctx context.Context,
	tok *store.ServiceToken,
	triageID string,
) (result *TriageRunResultDTO, retErr error) {
	start := s.now()
	defer func() { s.recordMCPToolUsage(ctx, ToolNameGetTriageStatus, "", start, retErr) }()

	if tok == nil || (!tok.HasCapability(store.ServiceTokenCapTriageDelegate) && !tok.HasCapability(store.ServiceTokenCapAuditRead)) {
		return nil, &ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       CodeCapabilityForbidden,
			Message:    "service token lacks required capability (triage:delegate or audit:read)",
			Hint:       "Grant triage:delegate or audit:read to this service token.",
		}
	}
	triageID = strings.TrimSpace(triageID)
	if triageID == "" {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "triage_id is required",
		}
	}

	run, err := s.store.Triage().GetRunByID(ctx, triageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, triageNotFoundError(err)
		}
		return nil, fmt.Errorf("get triage run %q: %w", triageID, err)
	}
	if run == nil || run.ServiceTokenID == nil || *run.ServiceTokenID != tok.ID {
		return nil, triageNotFoundError(store.ErrNotFound)
	}
	return s.toTriageRunResultDTO(ctx, run), nil
}

// CancelTriage implements apis_cancel_triage and POST /api/v1/external/triages/{id}/cancel.
// Enforces strong ownership before canceling; terminal runs return idempotently.
func (s *Service) CancelTriage(
	ctx context.Context,
	tok *store.ServiceToken,
	triageID string,
) (result *TriageRunResultDTO, retErr error) {
	start := s.now()
	defer func() { s.recordMCPToolUsage(ctx, ToolNameCancelTriage, "", start, retErr) }()

	if err := requireTokenCapability(tok, store.ServiceTokenCapTriageDelegate); err != nil {
		return nil, err
	}
	triageID = strings.TrimSpace(triageID)
	if triageID == "" {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "triage_id is required",
		}
	}

	run, err := s.store.Triage().GetRunByID(ctx, triageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, triageNotFoundError(err)
		}
		return nil, fmt.Errorf("lookup triage run %q for cancel: %w", triageID, err)
	}
	if run == nil || run.ServiceTokenID == nil || *run.ServiceTokenID != tok.ID {
		return nil, triageNotFoundError(store.ErrNotFound)
	}

	if run.Status.IsTerminal() {
		return s.toTriageRunResultDTO(ctx, run), nil
	}

	if s.triageEngine == nil {
		return nil, &ServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       CodeServiceUnavailable,
			Message:    "autonomous triage engine is unavailable",
		}
	}

	updated, err := s.triageEngine.CancelRun(ctx, triageID)
	if err != nil {
		return nil, s.mapTriageError(err)
	}
	return s.toTriageRunResultDTO(ctx, updated), nil
}

// ListCronJobs implements apis_list_cron_jobs and GET /api/v1/external/cron-jobs.
// It strictly returns only cron triage jobs whose non-empty target node_ids are
// a complete subset of the service token's node_scope_ids.
func (s *Service) ListCronJobs(
	ctx context.Context,
	tok *store.ServiceToken,
	in ListCronJobsInput,
) (result *ListCronJobsResult, retErr error) {
	start := s.now()
	defer func() { s.recordMCPToolUsage(ctx, ToolNameListCronJobs, "", start, retErr) }()

	if err := requireCronReadCapability(tok); err != nil {
		return nil, err
	}

	allowed := makeNodeScopeSet(tok)
	if len(allowed) == 0 || s.store.CronJobs() == nil {
		return &ListCronJobsResult{Jobs: []ExternalCronJobDTO{}}, nil
	}

	jobs, err := s.store.CronJobs().List(ctx, in.EnabledOnly)
	if err != nil {
		return nil, fmt.Errorf("list cron triage jobs: %w", err)
	}

	out := make([]ExternalCronJobDTO, 0, len(jobs))
	for _, job := range jobs {
		if job == nil {
			continue
		}
		nodeIDs := job.NodeIDs()
		if !isNonEmptySubsetOfScope(nodeIDs, allowed) {
			continue
		}

		// M-03: Only expose last_run_* metadata when LastRunID resolves to a run
		// whose node_ids are strictly a subset of the token's node_scope_ids.
		// If LastRunID is empty or references an out-of-scope historical run (e.g.,
		// after narrowing job.node_ids), zero out all last_run_* fields.
		var (
			lastRunStatus string
			lastSeverity  string
			lastRunAt     *time.Time
		)
		if lastRunID := strings.TrimSpace(job.LastRunID); lastRunID != "" && s.store.Triage() != nil {
			if run, rerr := s.store.Triage().GetRunByID(ctx, lastRunID); rerr == nil && run != nil {
				if isNonEmptySubsetOfScope(run.NodeIDs(), allowed) {
					lastRunStatus = job.LastRunStatus
					lastSeverity = job.LastSeverity
					lastRunAt = job.LastRunAt
				}
			}
		}

		out = append(out, ExternalCronJobDTO{
			ID:            job.ID,
			Name:          job.Name,
			CronExpr:      job.CronExpr,
			Timezone:      job.Timezone,
			NodeIDs:       nodeIDs,
			Enabled:       job.Enabled,
			LastRunStatus: lastRunStatus,
			LastSeverity:  lastSeverity,
			LastRunAt:     lastRunAt,
			NextRunAt:     job.NextRunAt,
		})
	}
	return &ListCronJobsResult{Jobs: out}, nil
}

// ListCronRuns implements apis_list_cron_runs and GET /api/v1/external/cron-runs.
// It strictly returns only cron_triage runs whose non-empty node_ids are a
// complete subset of the service token's node_scope_ids via SQL-level json_each
// filtering (L-03), eliminating in-memory scan truncation and out-of-scope vs
// unknown cron_job_id timing differences.
func (s *Service) ListCronRuns(
	ctx context.Context,
	tok *store.ServiceToken,
	in ListCronRunsInput,
) (result *ListCronRunsResult, retErr error) {
	start := s.now()
	defer func() { s.recordMCPToolUsage(ctx, ToolNameListCronRuns, "", start, retErr) }()

	if err := requireCronReadCapability(tok); err != nil {
		return nil, err
	}

	if strings.ContainsRune(in.CronJobID, '\x00') || strings.ContainsRune(in.Severity, '\x00') {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "cron_job_id and severity must not contain NUL bytes",
		}
	}

	var sevFilter store.TriageSeverity
	if rawSev := strings.TrimSpace(in.Severity); rawSev != "" {
		cand := store.TriageSeverity(strings.ToLower(rawSev))
		if !cand.IsNonEmptyValid() {
			return nil, &ServiceError{
				HTTPStatus: http.StatusBadRequest,
				Code:       CodeInvalidRequest,
				Message:    "severity must be healthy, warning, or critical",
			}
		}
		sevFilter = cand
	}

	limit := in.Limit
	if limit == 0 {
		limit = defaultCronRunsLimit
	}
	if limit < 0 {
		return nil, &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "limit must be between 1 and 20",
		}
	}
	if limit > maxCronRunsLimit {
		limit = maxCronRunsLimit
	}

	allowed := makeNodeScopeSet(tok)
	if len(allowed) == 0 || s.store.Triage() == nil {
		return &ListCronRunsResult{Runs: []ExternalCronRunDTO{}}, nil
	}

	allowedList := make([]string, 0, len(allowed))
	for id := range allowed {
		allowedList = append(allowedList, id)
	}
	sort.Strings(allowedList)

	cronJobID := strings.TrimSpace(in.CronJobID)
	runs, _, err := s.store.Triage().ListRuns(ctx, store.TriageRunFilter{
		OriginKind:     store.TriageOriginCron,
		CronJobID:      cronJobID,
		Severity:       sevFilter,
		AllowedNodeIDs: allowedList,
		Limit:          limit,
		Offset:         0,
	})
	if err != nil {
		return nil, fmt.Errorf("list cron triage runs: %w", err)
	}

	out := make([]ExternalCronRunDTO, 0, len(runs))
	for _, run := range runs {
		if run == nil {
			continue
		}
		nodeIDs := run.NodeIDs()
		// Defense-in-depth re-check after SQL json_each scope filtering.
		if !isNonEmptySubsetOfScope(nodeIDs, allowed) {
			continue
		}
		var actions []triage.SuggestedAction
		if err := json.Unmarshal([]byte(run.SuggestedActionsJSON), &actions); err != nil || actions == nil {
			actions = []triage.SuggestedAction{}
		}
		// L-04: Filter out any suggested_actions whose node_id falls outside
		// this run's allowed node_ids / token scope.
		actions = filterSuggestedActionsByScope(actions, nodeIDs, allowed)

		out = append(out, ExternalCronRunDTO{
			TriageID:         run.ID,
			CronJobID:        run.CronJobID,
			Status:           run.Status,
			Severity:         run.Severity,
			NodeIDs:          nodeIDs,
			SummaryMarkdown:  run.SummaryMarkdown,
			SuggestedActions: actions,
			TriageURL:        s.BuildTriageURL(ctx, run.ID),
			CreatedAt:        run.CreatedAt,
		})
	}

	return &ListCronRunsResult{Runs: out}, nil
}

func filterSuggestedActionsByScope(
	actions []triage.SuggestedAction,
	runNodeIDs []string,
	tokenScope map[string]struct{},
) []triage.SuggestedAction {
	if len(actions) == 0 {
		return []triage.SuggestedAction{}
	}
	runSet := make(map[string]struct{}, len(runNodeIDs))
	for _, raw := range runNodeIDs {
		if id := strings.TrimSpace(raw); id != "" {
			runSet[id] = struct{}{}
		}
	}
	filtered := make([]triage.SuggestedAction, 0, len(actions))
	for _, act := range actions {
		id := strings.TrimSpace(act.NodeID)
		if id == "" {
			continue
		}
		if _, inRun := runSet[id]; !inRun {
			continue
		}
		if tokenScope != nil {
			if _, inScope := tokenScope[id]; !inScope {
				continue
			}
		}
		act.NodeID = id
		filtered = append(filtered, act)
	}
	return filtered
}

func requireCronReadCapability(tok *store.ServiceToken) error {
	if tok == nil || (!tok.HasCapability(store.ServiceTokenCapCronRead) && !tok.HasCapability(store.ServiceTokenCapAuditRead)) {
		return &ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       CodeCapabilityForbidden,
			Message:    "service token lacks required capability (cron:read or audit:read)",
			Hint:       "Grant cron:read or audit:read to this service token.",
		}
	}
	return nil
}

func makeNodeScopeSet(tok *store.ServiceToken) map[string]struct{} {
	scopeIDs := tok.NodeScopeIDs()
	if len(scopeIDs) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(scopeIDs))
	for _, raw := range scopeIDs {
		if id := strings.TrimSpace(raw); id != "" {
			allowed[id] = struct{}{}
		}
	}
	return allowed
}

func isNonEmptySubsetOfScope(nodeIDs []string, allowed map[string]struct{}) bool {
	if len(nodeIDs) == 0 || len(allowed) == 0 {
		return false
	}
	for _, raw := range nodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return false
		}
		if _, ok := allowed[id]; !ok {
			return false
		}
	}
	return true
}

func triageNotFoundError(cause error) *ServiceError {
	return &ServiceError{
		HTTPStatus: http.StatusNotFound,
		Code:       CodeTriageNotFound,
		Message:    "triage run not found",
		Err:        cause,
	}
}

func (s *Service) toTriageRunResultDTO(ctx context.Context, run *store.TriageRun) *TriageRunResultDTO {
	if run == nil {
		return nil
	}
	evidenceIDs := []string{}
	if s.store != nil && s.store.Triage() != nil {
		if execs, err := s.store.Triage().ListExecutionsByRun(ctx, run.ID); err == nil {
			evidenceIDs = make([]string, 0, len(execs))
			for _, ex := range execs {
				if ex != nil && strings.TrimSpace(ex.ID) != "" {
					evidenceIDs = append(evidenceIDs, ex.ID)
				}
			}
		}
	}
	var actions []triage.SuggestedAction
	if err := json.Unmarshal([]byte(run.SuggestedActionsJSON), &actions); err != nil || actions == nil {
		actions = []triage.SuggestedAction{}
	}
	actions = filterSuggestedActionsByScope(actions, run.NodeIDs(), nil)
	durationMS := run.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	return &TriageRunResultDTO{
		TriageID:   run.ID,
		Status:     run.Status,
		NodeIDs:    run.NodeIDs(),
		SkillSlugs: run.SkillSlugs(),
		Objective:  run.Objective,
		StepsUsed:  run.StepsUsed,
		MaxSteps:   run.MaxSteps,
		TokenUsage: triage.TokenUsage{
			PromptTokens:     run.PromptTokens,
			CompletionTokens: run.CompletionTokens,
			CachedTokens:     run.CachedTokens,
		},
		SummaryMarkdown:  run.SummaryMarkdown,
		EvidenceExecIDs:  evidenceIDs,
		SuggestedActions: actions,
		TriageURL:        s.BuildTriageURL(ctx, run.ID),
		ErrorMessage:     run.ErrorMessage,
		DurationMS:       durationMS,
		StartedAt:        run.StartedAt,
		FinishedAt:       run.FinishedAt,
		CreatedAt:        run.CreatedAt,
	}
}

func (s *Service) mapTriageError(err error) error {
	switch {
	case errors.Is(err, triage.ErrScopeForbidden):
		return &ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       CodeScopeForbidden,
			Message:    "one or more requested node_ids are outside service token node scope or unavailable",
			Hint:       "Call apis_list_nodes to inspect the node IDs authorized for this token.",
			Err:        err,
		}
	case errors.Is(err, triage.ErrIdempotencyConflict):
		return &ServiceError{
			HTTPStatus: http.StatusConflict,
			Code:       CodeIdempotencyConflict,
			Message:    "idempotency_key was already used with different node_ids or objective",
			Hint:       "Generate a fresh idempotency_key for distinct triage parameters.",
			Err:        err,
		}
	case errors.Is(err, triage.ErrConcurrencyLimitExceeded):
		return &ServiceError{
			HTTPStatus: http.StatusTooManyRequests,
			Code:       CodeConcurrencyLimitExceeded,
			Message:    "triage concurrency limit exceeded for this token or server",
			Hint:       "Wait for an active triage run to finish or cancel one before starting another.",
			Err:        err,
		}
	case errors.Is(err, triage.ErrNoDefaultLLMProvider):
		return &ServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       CodeNoDefaultLLMProvider,
			Message:    "no default primary LLM provider is configured on APIS",
			Hint:       "Configure and activate a default LLM provider in APIS Settings before delegating triage.",
			Err:        err,
		}
	case errors.Is(err, triage.ErrSkillNotAvailable):
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeSkillNotFound,
			Message:    "one or more requested skill_slugs do not exist or are disabled",
			Hint:       "Call apis_list_skills to inspect currently enabled Ops Skills.",
			Err:        err,
		}
	case errors.Is(err, triage.ErrTriageNotFound):
		return triageNotFoundError(err)
	case errors.Is(err, store.ErrServiceTokenRevoked):
		return &ServiceError{
			HTTPStatus: http.StatusUnauthorized,
			Code:       CodeServiceTokenRevoked,
			Message:    "service token has been revoked",
			Err:        err,
		}
	case errors.Is(err, store.ErrServiceTokenExpired):
		return &ServiceError{
			HTTPStatus: http.StatusUnauthorized,
			Code:       CodeServiceTokenExpired,
			Message:    "service token has expired",
			Err:        err,
		}
	case errors.Is(err, triage.ErrInvalidRequest):
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "invalid triage delegation parameters",
			Hint:       "Verify node_ids (1..5), objective (1..500 chars), skill_slugs (0..3), max_steps (1..12), timeout_sec (15..180), wait_ms (0..30000), and idempotency_key (16..64 ASCII).",
			Err:        err,
		}
	case errors.Is(err, triage.ErrEngineClosed):
		return &ServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       CodeServiceUnavailable,
			Message:    "autonomous triage engine is shutting down",
			Err:        err,
		}
	default:
		return fmt.Errorf("delegate triage: %w", err)
	}
}

func (s *Service) toExecResult(ctx context.Context, rec *store.ExternalExecution) *ExecResult {
	durationMS := rec.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	res := &ExecResult{
		ExecID:       rec.ID,
		Status:       rec.Status,
		NodeID:       rec.NodeID,
		ToolName:     rec.ToolName,
		RiskLevel:    rec.RiskLevel,
		ApprovalMode: rec.ApprovalMode,
		GuardRule:    rec.GuardRule,
		GuardReason:  rec.GuardReason,
		ExitCode:     rec.ExitCode,
		Output:       rec.OutputText,
		Truncated:    rec.OutputTruncated,
		DurationMS:   durationMS,
		RejectReason: rec.RejectReason,
		StartedAt:    rec.StartedAt,
		FinishedAt:   rec.FinishedAt,
	}
	if rec.Status == store.ExternalExecStatusPendingApproval {
		res.ApprovalURL = s.BuildApprovalURL(ctx, rec.ID)
		res.ExpiresAt = rec.ApprovalExpiresAt
		res.NextAction = pendingApprovalNextAction
	}
	return res
}

func (s *Service) mapProposeError(rec *store.ExternalExecution, err error) error {
	se := &ServiceError{Err: err}
	if rec != nil {
		se.ExecID = rec.ID
		se.Status = rec.Status
		se.RiskLevel = rec.RiskLevel
		se.GuardRule = rec.GuardRule
		se.GuardReason = rec.GuardReason
	}

	switch {
	case errors.Is(err, execbus.ErrReadonlyMutationDenied):
		se.HTTPStatus = http.StatusForbidden
		se.Code = CodeReadonlyToolMutationDenied
		se.Message = "apis_exec_readonly only permits L1 read-only commands"
		se.Hint = "Use apis_exec_mutate if this mutation is intentional and your token allows max_risk_level=L2."
		return se

	case errors.Is(err, execbus.ErrRiskCeilingExceeded):
		se.HTTPStatus = http.StatusForbidden
		se.Code = CodeRiskCeilingExceeded
		se.Message = "command risk level exceeds service token max_risk_level"
		se.Hint = "Request a service token with max_risk_level=L2 or run an L1 read-only command."
		return se

	case errors.Is(err, execbus.ErrRedlineBlocked):
		se.HTTPStatus = http.StatusForbidden
		se.Code = CodeRedlineBlocked
		se.Message = "command matches an absolute L3 destructive red-line policy and is blocked"
		se.Hint = "Destructive L3 commands cannot be executed through APIS external tools."
		return se

	case errors.Is(err, execbus.ErrMalformedCommand):
		se.HTTPStatus = http.StatusForbidden
		se.Code = CodeMalformedCommandBlocked
		se.Message = "command could not be parsed into a valid Shell AST or contains illegal/empty input and is blocked"
		se.Hint = "Submit a syntactically valid, non-empty shell command without NUL bytes."
		return se

	case errors.Is(err, store.ErrScopeForbidden):
		se.HTTPStatus = http.StatusForbidden
		se.Code = CodeScopeForbidden
		se.Message = "target node_id is outside service token node scope"
		se.Hint = "Call apis_list_nodes to inspect the node IDs authorized for this token."
		return se

	case errors.Is(err, execbus.ErrIdempotencyConflict):
		se.HTTPStatus = http.StatusConflict
		se.Code = CodeIdempotencyConflict
		se.Message = "idempotency_key was already used with a different tool, node_id, or command"
		se.Hint = "Generate a fresh idempotency_key for distinct commands or nodes."
		return se

	case errors.Is(err, store.ErrServiceTokenRevoked):
		se.HTTPStatus = http.StatusUnauthorized
		se.Code = CodeServiceTokenRevoked
		se.Message = "service token has been revoked"
		return se

	case errors.Is(err, store.ErrServiceTokenExpired):
		se.HTTPStatus = http.StatusUnauthorized
		se.Code = CodeServiceTokenExpired
		se.Message = "service token has expired"
		return se

	case errors.Is(err, execbus.ErrInvalidRequest):
		se.HTTPStatus = http.StatusBadRequest
		se.Code = CodeInvalidRequest
		se.Message = "invalid execution proposal parameters"
		se.Hint = "Verify node_id, command, reason, timeout_sec (1..120), wait_ms (0..30000), and idempotency_key (16..64 safe ASCII chars)."
		return se

	case errors.Is(err, execbus.ErrBusClosed):
		se.HTTPStatus = http.StatusServiceUnavailable
		se.Code = CodeServiceUnavailable
		se.Message = "execution service is shutting down"
		return se

	default:
		// If execbus persisted a failed dispatch record (e.g. target node offline),
		// surface a sanitized DISPATCH_FAILED business error with the recorded exec_id.
		if rec != nil && rec.Status == store.ExternalExecStatusFailed {
			se.HTTPStatus = http.StatusBadGateway
			se.Code = CodeDispatchFailed
			msg := strings.TrimSpace(rec.RejectReason)
			if msg == "" {
				msg = "failed to dispatch command to target node"
			}
			se.Message = msg
			se.Hint = "Check target node connectivity with apis_list_nodes and retry."
			return se
		}
		return fmt.Errorf("propose external execution: %w", err)
	}
}

func requireTokenCapability(tok *store.ServiceToken, capName string) error {
	if tok == nil || !tok.HasCapability(capName) {
		return &ServiceError{
			HTTPStatus: http.StatusForbidden,
			Code:       CodeCapabilityForbidden,
			Message:    fmt.Sprintf("service token lacks required capability %q", capName),
			Hint:       fmt.Sprintf("Create a service token with %q capability to use this operation.", capName),
		}
	}
	return nil
}

func validateCommonExecInput(nodeID, command, reason string, timeoutSec int, waitMS *int) error {
	if strings.TrimSpace(nodeID) == "" {
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "node_id is required",
		}
	}
	if strings.TrimSpace(command) == "" {
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "command is required",
		}
	}
	if len(command) > execbus.MaxCommandBytes {
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    fmt.Sprintf("command exceeds maximum length of %d bytes", execbus.MaxCommandBytes),
		}
	}
	if strings.TrimSpace(reason) == "" {
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "reason is required",
		}
	}
	if len(reason) > execbus.MaxReasonBytes {
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    fmt.Sprintf("reason exceeds maximum length of %d bytes", execbus.MaxReasonBytes),
		}
	}
	if timeoutSec < 0 || timeoutSec > execbus.MaxExecTimeoutSec {
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    fmt.Sprintf("timeout_sec must be between 1 and %d", execbus.MaxExecTimeoutSec),
		}
	}
	if waitMS != nil && (*waitMS < 0 || *waitMS > execbus.MaxWaitMS) {
		return &ServiceError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    fmt.Sprintf("wait_ms must be between 0 and %d", execbus.MaxWaitMS),
		}
	}
	return nil
}

// sliceOutputUTF8Safe slices output starting at byte offset without ever
// panicking or splitting a multi-byte UTF-8 rune.
func sliceOutputUTF8Safe(output string, offset int) (sliced string, effectiveOffset int, totalBytes int) {
	totalBytes = len(output)
	if offset <= 0 {
		return output, 0, totalBytes
	}
	if offset >= totalBytes {
		return "", offset, totalBytes
	}
	start := offset
	for start < totalBytes && !utf8.RuneStart(output[start]) {
		start++
	}
	return output[start:], start, totalBytes
}

func (s *Service) now() time.Time {
	if s == nil || s.nowFn == nil {
		return time.Now().UTC()
	}
	return s.nowFn().UTC()
}

const maxMCPTelemetryNodeIDLen = 128

var mcpTelemetryNodeIDRegex = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)

func sanitizeMCPTelemetryNodeID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxMCPTelemetryNodeIDLen {
		return ""
	}
	if !mcpTelemetryNodeIDRegex.MatchString(trimmed) {
		return ""
	}
	return trimmed
}

func isMCPTelemetryNodeIDDeniedError(err error) bool {
	if err == nil {
		return false
	}
	var se *ServiceError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case CodeCapabilityForbidden,
		CodeScopeForbidden,
		CodeRiskCeilingExceeded,
		CodeServiceTokenRevoked,
		CodeServiceTokenExpired,
		CodeInvalidRequest:
		return true
	default:
		return false
	}
}

func (s *Service) recordMCPToolUsage(ctx context.Context, toolName, nodeID string, start time.Time, err error) {
	if s == nil || s.toolUsage == nil {
		return
	}
	end := s.now()
	durationMS := end.Sub(start).Milliseconds()
	if durationMS < 0 {
		durationMS = 0
	}
	safeNodeID := ""
	if !isMCPTelemetryNodeIDDeniedError(err) {
		safeNodeID = sanitizeMCPTelemetryNodeID(nodeID)
	}
	status, errCode := classifyMCPToolOutcome(ctx, err)
	s.toolUsage.Record(store.ToolUsageEvent{
		OccurredAt:   end.UnixMilli(),
		DayUTC:       end.Format("2006-01-02"),
		NodeID:       safeNodeID,
		Origin:       store.ToolUsageOriginMCP,
		ToolCategory: store.ToolCategoryMCP,
		ToolName:     toolName,
		GuardTier:    store.ToolGuardTierNone,
		Decision:     store.ToolDecisionDirect,
		Status:       status,
		ErrorCode:    errCode,
		DurationMS:   durationMS,
	})
}

func classifyMCPToolOutcome(ctx context.Context, err error) (status, errorCode string) {
	if err == nil {
		return store.ToolStatusOK, ""
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return store.ToolStatusTimeout, store.ToolErrorCodeTimeout
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return store.ToolStatusCanceled, store.ToolErrorCodeCanceled
	}
	var se *ServiceError
	if errors.As(err, &se) {
		switch se.Code {
		case CodeCapabilityForbidden, CodeScopeForbidden, CodeRiskCeilingExceeded, CodeServiceTokenRevoked, CodeServiceTokenExpired:
			return store.ToolStatusError, store.ToolErrorCodePermissionDenied
		case CodeInvalidRequest, CodeIdempotencyConflict, CodeConflict:
			return store.ToolStatusError, store.ToolErrorCodeInvalidInput
		case CodeNotFound, CodeSkillNotFound, CodeTriageNotFound:
			return store.ToolStatusError, store.ToolErrorCodeNotFound
		case CodeServiceUnavailable, CodeNoDefaultLLMProvider, CodeConcurrencyLimitExceeded:
			return store.ToolStatusError, store.ToolErrorCodeToolInternal
		default:
			return store.ToolStatusError, store.ToolErrorCodeUnknown
		}
	}
	return store.ToolStatusError, store.ToolErrorCodeToolInternal
}
