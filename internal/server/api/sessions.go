package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// MaxSessionNodes is the maximum number of nodes bound to a single troubleshooting session.
	MaxSessionNodes = 10
	// DefaultSessionTitle is used when creating a session without an explicit title.
	DefaultSessionTitle = store.DefaultSessionTitle
)

// sessionColorTokens defines the deterministic multi-node badge palette.
var sessionColorTokens = []string{
	"blue",
	"purple",
	"cyan",
	"emerald",
	"amber",
	"rose",
	"indigo",
	"teal",
	"orange",
	"pink",
}

// SessionNodeItem describes a node bound to a session along with its color badge and live status.
type SessionNodeItem struct {
	SessionID      string               `json:"session_id"`
	NodeID         string               `json:"node_id"`
	Name           string               `json:"name"`
	Status         store.NodeStatus     `json:"status"`
	ConnectMode    protocol.ConnectMode `json:"connect_mode,omitempty"`
	ViaRelayNodeID string               `json:"via_relay_node_id,omitempty"`
	ColorToken     string               `json:"color_token"`
	AddedAt        time.Time            `json:"added_at"`
}

// SessionRollupState exposes non-destructive Rollup checkpoint observability for a session.
type SessionRollupState struct {
	AnchorMessageID string     `json:"anchor_message_id,omitempty"`
	SummaryText     string     `json:"summary_text,omitempty"`
	RollupCount     int        `json:"rollup_count"`
	LastRollupAt    *time.Time `json:"last_rollup_at,omitempty"`
}

// SessionResponse is the HTTP representation of a troubleshooting session.
type SessionResponse struct {
	ID                      string                   `json:"id"`
	Title                   string                   `json:"title"`
	TitleSource             store.SessionTitleSource `json:"title_source,omitempty"`
	LLMProviderID           *string                  `json:"llm_provider_id,omitempty"`
	AutoModeUntil           *time.Time               `json:"auto_mode_until,omitempty"`
	AutoModeLevel           store.AutoModeLevel      `json:"auto_mode_level"`
	AffinityEpoch           int                      `json:"affinity_epoch"`
	AffinityKey             string                   `json:"affinity_key"`
	SupportsAffinityRouting bool                     `json:"supports_affinity_routing"`
	PromptFrozen            bool                     `json:"prompt_frozen"`
	CacheStats              store.SessionCacheStats  `json:"cache_stats"`
	ContextBudget           *providers.ContextBudget `json:"context_budget,omitempty"`
	RollupState             *SessionRollupState      `json:"rollup_state,omitempty"`
	ForkedFromSessionID     string                   `json:"forked_from_session_id,omitempty"`
	ForkedFromMessageID     string                   `json:"forked_from_message_id,omitempty"`
	ForkedFromTitle         string                   `json:"forked_from_title,omitempty"`
	CreatedAt               time.Time                `json:"created_at"`
	UpdatedAt               time.Time                `json:"updated_at"`
	Nodes                   []SessionNodeItem        `json:"nodes"`
	PendingApprovalsCount   int                      `json:"pending_approvals_count"`
	IsRunning               bool                     `json:"is_running"`
}

// MessageAttachmentDTO is the lightweight image/log attachment metadata embedded on
// user messages returned by history endpoints and POST /sessions/{id}/messages.
type MessageAttachmentDTO struct {
	ID             string               `json:"id"`
	Kind           store.AttachmentKind `json:"kind"`
	MIMEType       string               `json:"mime_type"`
	Filename       string               `json:"filename,omitempty"`
	SizeBytes      int64                `json:"size_bytes"`
	Width          int                  `json:"width"`
	Height         int                  `json:"height"`
	Encoding       string               `json:"encoding,omitempty"`
	LineCount      int                  `json:"line_count,omitempty"`
	RedactionCount int                  `json:"redaction_count,omitempty"`
	HydrationMode  string               `json:"hydration_mode,omitempty"`
	URL            string               `json:"url"`
}

// MessageResponse is the HTTP representation of a persisted session message.
type MessageResponse struct {
	ID               string                    `json:"id"`
	SessionID        string                    `json:"session_id"`
	Role             store.MessageRole         `json:"role"`
	Content          string                    `json:"content"`
	ReasoningContent string                    `json:"reasoning_content,omitempty"`
	ToolCallsJSON    string                    `json:"tool_calls_json"`
	Attachments      []MessageAttachmentDTO    `json:"attachments,omitempty"`
	Handoff          *TriageHandoffContextMeta `json:"handoff,omitempty"`
	CreatedAt        time.Time                 `json:"created_at"`
}

// CommandExecutionResponse is the HTTP representation of a command execution / audit record.
type CommandExecutionResponse struct {
	ID              string            `json:"id"`
	SessionID       string            `json:"session_id"`
	MessageID       *string           `json:"message_id,omitempty"`
	NodeID          string            `json:"node_id"`
	OriginalCommand string            `json:"original_command"`
	FinalCommand    string            `json:"final_command"`
	RiskLevel       store.RiskLevel   `json:"risk_level"`
	TriggerType     store.TriggerType `json:"trigger_type"`
	RejectReason    string            `json:"reject_reason,omitempty"`
	Status          string            `json:"status"`
	ExitCode        *int              `json:"exit_code,omitempty"`
	OutputText      string            `json:"output_text"`
	Truncated       bool              `json:"truncated"`
	DurationMS      int64             `json:"duration_ms"`
	ElapsedMS       *int64            `json:"elapsed_ms,omitempty"`
	StartedAt       *time.Time        `json:"started_at,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	OriginKind      string            `json:"origin_kind,omitempty"`
	ActorLabel      string            `json:"actor_label,omitempty"`
	ToolName        string            `json:"tool_name,omitempty"`
	ApprovalMode    string            `json:"approval_mode,omitempty"`
	TriageRunID     string            `json:"triage_run_id,omitempty"`
	ReviewSource    string            `json:"review_source,omitempty"`
	ReviewDecision  string            `json:"review_decision,omitempty"`
	ReviewModel     string            `json:"review_model,omitempty"`
	ReviewReason    string            `json:"review_reason,omitempty"`
	ReviewLatencyMS int64             `json:"review_latency_ms,omitempty"`
}

// SessionDetailResponse is returned by GET /api/v1/sessions/{id}.
type SessionDetailResponse struct {
	Session          SessionResponse            `json:"session"`
	Nodes            []SessionNodeItem          `json:"nodes"`
	Messages         []MessageResponse          `json:"messages"`
	Executions       []CommandExecutionResponse `json:"executions"`
	PendingApprovals []ai.PendingApproval       `json:"pending_approvals"`
	IsRunning        bool                       `json:"is_running"`
	ServerTime       time.Time                  `json:"server_time"`
}

type createSessionRequest struct {
	Title         string   `json:"title,omitempty"`
	LLMProviderID string   `json:"llm_provider_id,omitempty"`
	NodeIDs       []string `json:"node_ids,omitempty"`
}

type updateSessionRequest struct {
	Title         *string `json:"title,omitempty"`
	LLMProviderID *string `json:"llm_provider_id,omitempty"`
}

type replaceSessionNodesRequest struct {
	NodeIDs []string `json:"node_ids"`
}

type addSessionNodesRequest struct {
	NodeID  string   `json:"node_id,omitempty"`
	NodeIDs []string `json:"node_ids,omitempty"`
}

type postMessageRequest struct {
	Content       string   `json:"content"`
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
	MaxSteps      int      `json:"max_steps,omitempty"`
}

type continueSessionRequest struct {
	ExtraSteps int `json:"extra_steps,omitempty"`
}

type autoModeRequest struct {
	Enabled         bool   `json:"enabled"`
	DurationMinutes int    `json:"duration_minutes,omitempty"`
	Level           string `json:"level,omitempty"`
}

type submitApprovalRequest struct {
	Action          ai.ApprovalAction `json:"action"`
	ModifiedCommand string            `json:"modified_command,omitempty"`
	RejectReason    string            `json:"reject_reason,omitempty"`
	ConfirmHighRisk bool              `json:"confirm_high_risk,omitempty"`
}

type batchApprovalRequest struct {
	SessionID    string                `json:"session_id,omitempty"`
	Action       ai.ApprovalAction     `json:"action,omitempty"`
	RejectReason string                `json:"reject_reason,omitempty"`
	Decisions    []ai.ApprovalDecision `json:"decisions,omitempty"`
}

// extractMessageReasoningContent reads human-readable thinking text from an
// assistant message's BlocksJSON without mutating stored data or exposing
// provider signatures, encrypted blocks, or raw BlocksJSON.
func extractMessageReasoningContent(m *store.Message) string {
	if m == nil || m.Role != store.RoleAssistant {
		return ""
	}
	return ai.ExtractReasoningFromBlocksJSON(m.BlocksJSON)
}

// extractMessageAttachments reads image and text_log attachment metadata directly
// from msg.BlocksJSON without extra SQL JOINs, keeping history queries single-table.
func extractMessageAttachments(m *store.Message) []MessageAttachmentDTO {
	if m == nil || strings.TrimSpace(m.BlocksJSON) == "" {
		return nil
	}
	var env wire.MessageBlocksEnvelope
	if err := json.Unmarshal([]byte(m.BlocksJSON), &env); err != nil || len(env.Blocks) == 0 {
		return nil
	}
	var out []MessageAttachmentDTO
	for _, blk := range env.Blocks {
		attID := strings.TrimSpace(blk.AttachmentID)
		if attID == "" {
			continue
		}
		switch blk.Type {
		case wire.BlockTypeImage:
			out = append(out, MessageAttachmentDTO{
				ID:        attID,
				Kind:      store.AttachmentKindImage,
				MIMEType:  blk.MIMEType,
				Filename:  blk.Filename,
				SizeBytes: blk.SizeBytes,
				Width:     blk.Width,
				Height:    blk.Height,
				URL:       attachmentDownloadURL(m.SessionID, attID),
			})
		case wire.BlockTypeLogAttachment:
			mode := blk.HydrationMode
			if mode == "" {
				mode = computeLogHydrationMode(blk.SizeBytes, blk.LineCount)
			}
			out = append(out, MessageAttachmentDTO{
				ID:             attID,
				Kind:           store.AttachmentKindTextLog,
				MIMEType:       blk.MIMEType,
				Filename:       blk.Filename,
				SizeBytes:      blk.SizeBytes,
				Encoding:       blk.Encoding,
				LineCount:      blk.LineCount,
				RedactionCount: blk.RedactionCount,
				HydrationMode:  mode,
				URL:            attachmentDownloadURL(m.SessionID, attID),
			})
		}
	}
	return out
}

func toMessageAttachmentDTOs(sessionID string, atts []*store.SessionAttachment) []MessageAttachmentDTO {
	out := make([]MessageAttachmentDTO, 0, len(atts))
	for _, att := range atts {
		if att == nil {
			continue
		}
		kind := att.Kind
		if kind == "" {
			kind = store.AttachmentKindImage
		}
		dto := MessageAttachmentDTO{
			ID:        att.ID,
			Kind:      kind,
			MIMEType:  att.MIMEType,
			Filename:  att.OriginalFilename,
			SizeBytes: att.SizeBytes,
			Width:     att.Width,
			Height:    att.Height,
			URL:       attachmentDownloadURL(sessionID, att.ID),
		}
		if kind == store.AttachmentKindTextLog {
			dto.Encoding = att.Encoding
			dto.LineCount = att.LineCount
			dto.RedactionCount = att.RedactionCount
			dto.HydrationMode = computeLogHydrationMode(att.SizeBytes, att.LineCount)
		}
		out = append(out, dto)
	}
	return out
}

func toMessageResponses(msgs []*store.Message) []MessageResponse {
	out := make([]MessageResponse, 0, len(msgs))
	for _, m := range msgs {
		if m == nil {
			continue
		}
		out = append(out, MessageResponse{
			ID:               m.ID,
			SessionID:        m.SessionID,
			Role:             m.Role,
			Content:          m.Content,
			ReasoningContent: extractMessageReasoningContent(m),
			ToolCallsJSON:    m.ToolCallsJSON,
			Attachments:      extractMessageAttachments(m),
			Handoff:          extractMessageHandoffMeta(m),
			CreatedAt:        m.CreatedAt,
		})
	}
	return out
}

func webTriggerToApprovalMode(trigger store.TriggerType, status string) string {
	switch trigger {
	case store.TriggerL1Auto:
		return string(store.ExternalApprovalModeNoneL1)
	case store.TriggerApproved:
		return "web_approved"
	case store.TriggerModified:
		return "web_modified"
	case store.TriggerAutoMode:
		return "web_auto_mode"
	case store.TriggerAutoModeLLMReview:
		return "web_auto_mode_llm_review"
	case store.TriggerRejected:
		if strings.EqualFold(strings.TrimSpace(status), "blocked") {
			return string(store.ExternalApprovalModeBlocked)
		}
		return "web_rejected"
	default:
		if strings.TrimSpace(string(trigger)) != "" {
			return string(trigger)
		}
		return ""
	}
}

func toExecutionResponseAt(c *store.CommandExecution, now time.Time) CommandExecutionResponse {
	durationMS := c.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	resp := CommandExecutionResponse{
		ID:              c.ID,
		SessionID:       c.SessionID,
		MessageID:       c.MessageID,
		NodeID:          c.NodeID,
		OriginalCommand: c.OriginalCommand,
		FinalCommand:    c.FinalCommand,
		RiskLevel:       c.RiskLevel,
		TriggerType:     c.TriggerType,
		RejectReason:    c.RejectReason,
		Status:          c.Status,
		ExitCode:        c.ExitCode,
		OutputText:      c.OutputText,
		Truncated:       c.Truncated,
		DurationMS:      durationMS,
		StartedAt:       c.StartedAt,
		CreatedAt:       c.CreatedAt,
		OriginKind:      "web_session",
		ToolName:        "execute_command",
		ApprovalMode:    webTriggerToApprovalMode(c.TriggerType, c.Status),
		ReviewSource:    c.ReviewSource,
		ReviewDecision:  c.ReviewDecision,
		ReviewModel:     c.ReviewModel,
		ReviewReason:    c.ReviewReason,
		ReviewLatencyMS: c.ReviewLatencyMS,
	}
	if store.IsRunningExecutionStatus(c.Status) {
		elapsed := now.Sub(c.EffectiveStartedAt()).Milliseconds()
		if elapsed < 0 {
			elapsed = 0
		}
		resp.ElapsedMS = &elapsed
	}
	return resp
}

func toExecutionResponsesAt(execs []*store.CommandExecution, now time.Time) []CommandExecutionResponse {
	out := make([]CommandExecutionResponse, 0, len(execs))
	for _, c := range execs {
		if c == nil {
			continue
		}
		out = append(out, toExecutionResponseAt(c, now))
	}
	return out
}

func (s *Server) buildSessionNodes(ctx context.Context, sessionID string) ([]SessionNodeItem, error) {
	bindings, err := s.store.Sessions().ListNodes(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	items := make([]SessionNodeItem, 0, len(bindings))
	for _, b := range bindings {
		if b == nil {
			continue
		}
		item := SessionNodeItem{
			SessionID:  b.SessionID,
			NodeID:     b.NodeID,
			Name:       b.NodeID,
			Status:     store.NodeStatusOffline,
			ColorToken: b.ColorToken,
			AddedAt:    b.AddedAt,
		}
		if node, err := s.store.Nodes().GetByID(ctx, b.NodeID); err == nil && node != nil {
			dto := s.toNodeResponse(node)
			item.Name = dto.Name
			item.Status = dto.Status
			item.ConnectMode = dto.ConnectMode
			item.ViaRelayNodeID = dto.ViaRelayNodeID
		}
		items = append(items, item)
	}
	return items, nil
}

func (s *Server) resolveSessionProvider(ctx context.Context, sess *store.Session) *store.LLMProvider {
	if sess != nil && sess.LLMProviderID != nil && strings.TrimSpace(*sess.LLMProviderID) != "" {
		if p, err := s.store.LLMProviders().GetByID(ctx, strings.TrimSpace(*sess.LLMProviderID)); err == nil && p != nil {
			return p
		}
	}
	if p, err := s.store.LLMProviders().GetDefault(ctx); err == nil && p != nil {
		return p
	}
	return nil
}

func (s *Server) buildSessionResponseFromParts(
	sess *store.Session,
	promptFrozen bool,
	nodes []SessionNodeItem,
	pendingCount int,
	isRunning bool,
	prov *store.LLMProvider,
) SessionResponse {
	if nodes == nil {
		nodes = []SessionNodeItem{}
	}

	stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
	supportsAffinity := providers.SupportsAffinityRoutingForProvider(prov)

	ctxWindow := 128_000
	maxTokens := 0
	if prov != nil {
		cp := *prov
		cp.ApplyDefaults()
		extra, _ := providers.ParseExtraConfig(cp.ExtraConfigJSON)
		ctxWindow = providers.ResolveContextWindow(cp.ProviderType, cp.ModelID, extra)
		maxTokens = extra.MaxTokens
	}
	budget := providers.ComputeContextBudget(stats.LastContextTokens, ctxWindow, maxTokens, sess.RollupAnchorMessageID != "")
	rollupState := &SessionRollupState{
		AnchorMessageID: sess.RollupAnchorMessageID,
		SummaryText:     sess.RollupSummaryText,
		RollupCount:     stats.RollupCount,
		LastRollupAt:    stats.LastRollupAt,
	}

	autoModeUntil := sess.AutoModeUntil
	autoModeLevel := sess.AutoModeLevel
	if !autoModeLevel.IsValid() {
		autoModeLevel = store.AutoModeLevelSmartReadonly
	}
	// L-01: Normalize stale expired auto-mode rows on read so UI/API never
	// displays an active/smart_ops state past auto_mode_until.
	if autoModeUntil == nil || !autoModeUntil.After(s.now()) {
		autoModeUntil = nil
		autoModeLevel = store.AutoModeLevelSmartReadonly
	}

	return SessionResponse{
		ID:                      sess.ID,
		Title:                   sess.Title,
		TitleSource:             sess.TitleSource,
		LLMProviderID:           sess.LLMProviderID,
		AutoModeUntil:           autoModeUntil,
		AutoModeLevel:           autoModeLevel,
		AffinityEpoch:           sess.AffinityEpoch,
		AffinityKey:             wire.DeriveAffinityKey(sess.ID, sess.AffinityEpoch, ai.AffinityMaxKeyRunes),
		SupportsAffinityRouting: supportsAffinity,
		PromptFrozen:            promptFrozen,
		CacheStats:              stats,
		ContextBudget:           &budget,
		RollupState:             rollupState,
		ForkedFromSessionID:     sess.ForkedFromSessionID,
		ForkedFromMessageID:     sess.ForkedFromMessageID,
		ForkedFromTitle:         sess.ForkedFromTitle,
		CreatedAt:               sess.CreatedAt,
		UpdatedAt:               sess.UpdatedAt,
		Nodes:                   nodes,
		PendingApprovalsCount:   pendingCount,
		IsRunning:               isRunning,
	}
}

func (s *Server) buildSessionResponse(ctx context.Context, sess *store.Session) (SessionResponse, error) {
	nodes, err := s.buildSessionNodes(ctx, sess.ID)
	if err != nil {
		return SessionResponse{}, err
	}
	pendingCount := 0
	if s.orchestrator != nil {
		pendingCount = len(s.orchestrator.ListPendingApprovals(sess.ID))
	}
	prov := s.resolveSessionProvider(ctx, sess)
	return s.buildSessionResponseFromParts(
		sess,
		strings.TrimSpace(sess.SystemPromptSnapshot) != "",
		nodes,
		pendingCount,
		s.isAsyncSessionRunning(sess.ID),
		prov,
	), nil
}

func pickNextColorToken(used map[string]bool) string {
	for _, c := range sessionColorTokens {
		if !used[c] {
			used[c] = true
			return c
		}
	}
	return sessionColorTokens[len(used)%len(sessionColorTokens)]
}

func dedupeNodeIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (s *Server) writeSystemDividerMessage(ctx context.Context, sessionID, content, blocksJSON string) error {
	msgID, err := generateResourceID("msg")
	if err != nil {
		return fmt.Errorf("generate system message id: %w", err)
	}
	return s.store.Messages().Create(ctx, &store.Message{
		ID:            msgID,
		SessionID:     sessionID,
		Role:          store.RoleSystem,
		Content:       content,
		ToolCallsJSON: "[]",
		BlocksJSON:    blocksJSON,
		CreatedAt:     s.now(),
	})
}

// handleListSessions is implemented in sessions_search.go with filtering,
// pagination, and O(1) batched node/provider hydration.

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req createSessionRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	nodeIDs := dedupeNodeIDs(req.NodeIDs)
	if len(nodeIDs) > MaxSessionNodes {
		writeAPIError(w, http.StatusBadRequest, "a session can bind at most 10 nodes")
		return
	}

	// Verify all requested nodes exist before creating the session.
	for _, nid := range nodeIDs {
		if _, err := s.store.Nodes().GetByID(r.Context(), nid); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "referenced node not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to validate node")
			return
		}
	}

	var providerID *string
	if pid := strings.TrimSpace(req.LLMProviderID); pid != "" {
		provider, err := s.store.LLMProviders().GetByID(r.Context(), pid)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "referenced llm provider not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to validate llm provider")
			return
		}
		if err := validateProviderReadyForSession(provider); err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
		providerID = &pid
	}

	title := strings.TrimSpace(req.Title)
	titleSource := store.SessionTitleSourceManual
	if title == "" || title == DefaultSessionTitle {
		title = DefaultSessionTitle
		titleSource = store.SessionTitleSourceDefault
	}

	sessID, err := generateResourceID("sess")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate session id")
		return
	}

	now := s.now()
	sess := &store.Session{
		ID:            sessID,
		Title:         title,
		TitleSource:   titleSource,
		LLMProviderID: providerID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.store.Sessions().Create(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create session")
		return
	}

	if len(nodeIDs) > 0 {
		usedColors := make(map[string]bool, len(nodeIDs))
		bindings := make([]*store.SessionNode, 0, len(nodeIDs))
		for _, nid := range nodeIDs {
			bindings = append(bindings, &store.SessionNode{
				SessionID:  sessID,
				NodeID:     nid,
				ColorToken: pickNextColorToken(usedColors),
				AddedAt:    now,
			})
		}
		if err := s.store.Sessions().ReplaceNodes(r.Context(), sessID, bindings); err != nil {
			_ = s.store.Sessions().Delete(r.Context(), sessID)
			writeAPIError(w, http.StatusInternalServerError, "failed to bind session nodes")
			return
		}
	}

	resp, err := s.buildSessionResponse(r.Context(), sess)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load created session")
		return
	}
	writeAPIJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	sessResp, err := s.buildSessionResponse(r.Context(), sess)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load session nodes")
		return
	}

	msgs, err := s.store.Messages().ListBySession(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load session messages")
		return
	}
	execs, err := s.store.CommandExecutions().ListBySession(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load command executions")
		return
	}

	pending := make([]ai.PendingApproval, 0)
	if s.orchestrator != nil {
		if list := s.orchestrator.ListPendingApprovals(id); len(list) > 0 {
			pending = list
		}
	}

	now := s.now()
	writeAPIJSON(w, http.StatusOK, SessionDetailResponse{
		Session:          sessResp,
		Nodes:            sessResp.Nodes,
		Messages:         toMessageResponses(msgs),
		Executions:       toExecutionResponsesAt(execs, now),
		PendingApprovals: pending,
		IsRunning:        sessResp.IsRunning,
		ServerTime:       now,
	})
}

func (s *Server) handleUpdateSession(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	var req updateSessionRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	titleUpdated := false
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeAPIError(w, http.StatusBadRequest, "session title cannot be empty")
			return
		}
		sess.Title = title
		sess.TitleSource = store.SessionTitleSourceManual
		titleUpdated = true
	}
	if req.LLMProviderID != nil {
		pid := strings.TrimSpace(*req.LLMProviderID)
		if pid == "" {
			sess.LLMProviderID = nil
		} else {
			provider, err := s.store.LLMProviders().GetByID(r.Context(), pid)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeAPIError(w, http.StatusNotFound, "referenced llm provider not found")
					return
				}
				writeAPIError(w, http.StatusInternalServerError, "failed to validate llm provider")
				return
			}
			if err := validateProviderReadyForSession(provider); err != nil {
				writeAPIError(w, http.StatusBadRequest, err.Error())
				return
			}
			sess.LLMProviderID = &pid
		}
	}

	now := s.now()
	sess.UpdatedAt = now
	if err := s.store.Sessions().Update(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to update session")
		return
	}
	if req.LLMProviderID != nil && s.orchestrator != nil {
		s.orchestrator.ResetAffinityBreaker(id)
	}
	if titleUpdated {
		updatedAt := now
		s.sse.PublishAIEvent(ai.Event{
			Type:        ai.EventSessionTitleUpdated,
			SessionID:   id,
			Timestamp:   now,
			Title:       sess.Title,
			TitleSource: store.SessionTitleSourceManual,
			UpdatedAt:   &updatedAt,
		})
	}
	if fresh, err := s.store.Sessions().GetByID(r.Context(), id); err == nil && fresh != nil {
		sess = fresh
	}

	resp, err := s.buildSessionResponse(r.Context(), sess)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load updated session")
		return
	}
	writeAPIJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAutoTitleSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}
	if err := s.validateSessionProviderReady(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	if _, err := s.orchestrator.GenerateSessionTitle(r.Context(), id, ai.RunOptions{
		EventSink: s.sse.PublishAIEvent,
	}); err != nil {
		switch {
		case errors.Is(err, ai.ErrSessionNotFound), errors.Is(err, store.ErrNotFound):
			writeAPIError(w, http.StatusNotFound, "session not found")
		case errors.Is(err, ai.ErrSessionEmptyForTitle):
			writeAPIError(w, http.StatusBadRequest, "当前会话暂无对话内容，无法生成标题")
		case errors.Is(err, ai.ErrAutoTitleInProgress):
			writeAPIError(w, http.StatusConflict, "当前会话正在生成标题，请稍候")
		case errors.Is(err, ai.ErrAutoTitleConflict):
			writeAPIError(w, http.StatusConflict, "标题在生成期间已被修改，已保留最新标题")
		case errors.Is(err, ai.ErrNoLLMClient):
			writeAPIError(w, http.StatusServiceUnavailable, "尚未配置可用的 LLM 模型，无法生成标题")
		case errors.Is(err, oauth.ErrOAuthNotConnected):
			writeAPIError(w, http.StatusBadRequest, msgCodexOAuthNotConnected)
		case errors.Is(err, providers.ErrCredentialDecrypt), errors.Is(err, oauth.ErrCredentialCrypto):
			writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
		case errors.Is(err, wire.ErrAuth):
			writeAPIError(w, http.StatusBadGateway, "LLM 模型鉴权失败，请检查模型配置后重试")
		case errors.Is(err, wire.ErrRateLimit):
			writeAPIError(w, http.StatusTooManyRequests, "LLM 模型请求过于频繁，请稍后重试")
		case errors.Is(err, context.DeadlineExceeded):
			writeAPIError(w, http.StatusGatewayTimeout, "AI 生成标题超时，请稍后重试")
		case errors.Is(err, context.Canceled), errors.Is(err, ai.ErrAborted):
			writeAPIError(w, http.StatusServiceUnavailable, "标题生成已取消")
		default:
			writeAPIError(w, http.StatusBadGateway, "AI 生成标题失败，请稍后重试")
		}
		return
	}

	fresh, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load updated session")
		return
	}
	resp, err := s.buildSessionResponse(r.Context(), fresh)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to build updated session response")
		return
	}
	writeAPIJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	if _, err := s.store.Sessions().GetByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	if s.orchestrator != nil {
		_ = s.orchestrator.AbortSession(r.Context(), id)
	}

	deleteFn := func(ctx context.Context) ([]string, error) {
		var boundIDs []string
		if existing, listErr := s.store.Sessions().ListNodes(ctx, id); listErr == nil {
			for _, b := range existing {
				boundIDs = append(boundIDs, b.NodeID)
			}
		}
		if err := s.store.Sessions().Delete(ctx, id); err != nil {
			return nil, err
		}
		return boundIDs, nil
	}
	var delErr error
	if s.orchestrator != nil {
		delErr = s.orchestrator.MutateSessionScopeDynamic(r.Context(), id, deleteFn)
	} else {
		_, delErr = deleteFn(r.Context())
	}
	if delErr != nil {
		if errors.Is(delErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to delete session")
		return
	}

	if s.attachments != nil {
		if rmErr := s.attachments.DeleteSessionDir(context.Background(), id); rmErr != nil {
			slog.Warn("delete session attachment directory failed; background gc will reconcile",
				"session_id", id,
				"err", rmErr,
			)
		}
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

func (s *Server) handleReplaceSessionNodes(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	var req replaceSessionNodesRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	nodeIDs := dedupeNodeIDs(req.NodeIDs)
	if len(nodeIDs) > MaxSessionNodes {
		writeAPIError(w, http.StatusBadRequest, "a session can bind at most 10 nodes")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	newSet := make(map[string]struct{}, len(nodeIDs))
	nodeNames := make(map[string]string, len(nodeIDs))
	nodeObjs := make(map[string]*store.Node, len(nodeIDs))
	for _, nid := range nodeIDs {
		node, err := s.store.Nodes().GetByID(r.Context(), nid)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "referenced node not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to validate node")
			return
		}
		newSet[nid] = struct{}{}
		nodeNames[nid] = node.Name
		nodeObjs[nid] = node
	}

	now := s.now()
	var (
		addedNames   []string
		removedNames []string
		addedInfos   []ai.NodeContextInfo
		removedPairs [][2]string
		removedIDs   []string
	)

	// R-09: Read existing session bindings, compute removedIDs, and replace nodes
	// atomically inside the per-session scope write barrier so stale snapshots
	// cannot race with concurrent node mutations or command dispatches.
	replaceFn := func(ctx context.Context) ([]string, error) {
		existing, err := s.store.Sessions().ListNodes(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("load current session nodes: %w", err)
		}
		existingMap := make(map[string]*store.SessionNode, len(existing))
		for _, b := range existing {
			existingMap[b.NodeID] = b
		}
		usedColors := make(map[string]bool)
		for _, nid := range nodeIDs {
			if prev, ok := existingMap[nid]; ok && prev.ColorToken != "" {
				usedColors[prev.ColorToken] = true
			}
		}

		nextBindings := make([]*store.SessionNode, 0, len(nodeIDs))
		addedNames = nil
		removedNames = nil
		addedInfos = nil
		removedPairs = nil
		removedIDs = nil

		for _, nid := range nodeIDs {
			if prev, ok := existingMap[nid]; ok {
				color := prev.ColorToken
				if color == "" {
					color = pickNextColorToken(usedColors)
				}
				nextBindings = append(nextBindings, &store.SessionNode{
					SessionID:  id,
					NodeID:     nid,
					ColorToken: color,
					AddedAt:    prev.AddedAt,
				})
			} else {
				nextBindings = append(nextBindings, &store.SessionNode{
					SessionID:  id,
					NodeID:     nid,
					ColorToken: pickNextColorToken(usedColors),
					AddedAt:    now,
				})
				addedNames = append(addedNames, nodeNames[nid])
				addedInfos = append(addedInfos, ai.NodeContextFromStore(nodeObjs[nid]))
			}
		}
		for _, prev := range existing {
			if _, kept := newSet[prev.NodeID]; !kept {
				name := prev.NodeID
				if node, err := s.store.Nodes().GetByID(ctx, prev.NodeID); err == nil && node != nil {
					name = node.Name
				}
				removedNames = append(removedNames, name)
				removedPairs = append(removedPairs, [2]string{prev.NodeID, name})
				removedIDs = append(removedIDs, prev.NodeID)
			}
		}

		if err := s.store.Sessions().ReplaceNodes(ctx, id, nextBindings); err != nil {
			return nil, err
		}
		return removedIDs, nil
	}
	var replaceErr error
	if s.orchestrator != nil {
		replaceErr = s.orchestrator.MutateSessionScopeDynamic(r.Context(), id, replaceFn)
	} else {
		_, replaceErr = replaceFn(r.Context())
	}
	if replaceErr != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to update session nodes")
		return
	}

	// H-01 / H-02: Cascade-cancel any in-flight subagent triage commands for nodes
	// removed from this session immediately after the scope write barrier commits.
	if s.triageEngine != nil && len(removedIDs) > 0 {
		for _, removedNodeID := range removedIDs {
			delivered, cancelErr := s.triageEngine.CancelBySessionNode(r.Context(), id, removedNodeID)
			if cancelErr != nil {
				slog.Warn("replace session nodes: triage EXEC_CANCEL delivery reported error",
					"session_id", id,
					"node_id", removedNodeID,
					"delivered", delivered,
					"err", cancelErr,
				)
			}
		}
	}

	var dividerParts []string
	if len(addedNames) > 0 {
		dividerParts = append(dividerParts, fmt.Sprintf("已将节点 %s 加入本次排障", strings.Join(addedNames, "、")))
	}
	if len(removedNames) > 0 {
		dividerParts = append(dividerParts, fmt.Sprintf("已将节点 %s 移出本次排障", strings.Join(removedNames, "、")))
	}
	if len(dividerParts) > 0 {
		blocksJSON := ""
		if strings.TrimSpace(sess.SystemPromptSnapshot) != "" {
			blocksJSON = ai.BuildScopeChangeDeltaBlocksJSON(addedInfos, removedPairs)
		}
		if err := s.writeSystemDividerMessage(r.Context(), id, "— "+strings.Join(dividerParts, "；")+" —", blocksJSON); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to record scope change message")
			return
		}
		if strings.TrimSpace(sess.SystemPromptSnapshot) != "" {
			_ = ai.SyncFrozenMetaNodeChanges(r.Context(), s.store, id, addedInfos, removedIDs, now)
		}
		_ = s.store.Sessions().TouchUpdatedAt(r.Context(), id, now)
	}

	nodes, err := s.buildSessionNodes(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load updated session nodes")
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"nodes":      nodes,
	})
}

func (s *Server) handleAddSessionNodes(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	var req addSessionNodesRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	candidates := append([]string(nil), req.NodeIDs...)
	if strings.TrimSpace(req.NodeID) != "" {
		candidates = append(candidates, req.NodeID)
	}
	toAdd := dedupeNodeIDs(candidates)
	if len(toAdd) == 0 {
		writeAPIError(w, http.StatusBadRequest, "node_id or node_ids is required")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	nodeNames := make(map[string]string, len(toAdd))
	nodeObjs := make(map[string]*store.Node, len(toAdd))
	for _, nid := range toAdd {
		node, err := s.store.Nodes().GetByID(r.Context(), nid)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "referenced node not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to validate node")
			return
		}
		nodeNames[nid] = node.Name
		nodeObjs[nid] = node
	}

	errMaxSessionNodes := errors.New("max session nodes exceeded")
	now := s.now()
	var addedNames []string
	var addedInfos []ai.NodeContextInfo

	addFn := func(ctx context.Context) error {
		existing, err := s.store.Sessions().ListNodes(ctx, id)
		if err != nil {
			return fmt.Errorf("load session nodes: %w", err)
		}
		existingSet := make(map[string]struct{}, len(existing))
		usedColors := make(map[string]bool, len(existing))
		for _, b := range existing {
			existingSet[b.NodeID] = struct{}{}
			if b.ColorToken != "" {
				usedColors[b.ColorToken] = true
			}
		}

		var newIDs []string
		for _, nid := range toAdd {
			if _, already := existingSet[nid]; already {
				continue
			}
			newIDs = append(newIDs, nid)
		}
		if len(existing)+len(newIDs) > MaxSessionNodes {
			return errMaxSessionNodes
		}

		addedNames = nil
		addedInfos = nil
		for _, nid := range newIDs {
			sn := &store.SessionNode{
				SessionID:  id,
				NodeID:     nid,
				ColorToken: pickNextColorToken(usedColors),
				AddedAt:    now,
			}
			if err := s.store.Sessions().AddNode(ctx, sn); err != nil {
				return fmt.Errorf("add node to session: %w", err)
			}
			addedNames = append(addedNames, nodeNames[nid])
			addedInfos = append(addedInfos, ai.NodeContextFromStore(nodeObjs[nid]))
		}
		return nil
	}

	var addErr error
	if s.orchestrator != nil {
		addErr = s.orchestrator.MutateSessionScope(r.Context(), id, nil, addFn)
	} else {
		addErr = addFn(r.Context())
	}
	if addErr != nil {
		if errors.Is(addErr, errMaxSessionNodes) {
			writeAPIError(w, http.StatusBadRequest, "a session can bind at most 10 nodes")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to add node to session")
		return
	}

	if len(addedNames) > 0 {
		blocksJSON := ""
		if strings.TrimSpace(sess.SystemPromptSnapshot) != "" {
			blocksJSON = ai.BuildScopeChangeDeltaBlocksJSON(addedInfos, nil)
		}
		if err := s.writeSystemDividerMessage(r.Context(), id, fmt.Sprintf("— 已将节点 %s 加入本次排障 —", strings.Join(addedNames, "、")), blocksJSON); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to record scope change message")
			return
		}
		if strings.TrimSpace(sess.SystemPromptSnapshot) != "" {
			_ = ai.SyncFrozenMetaNodeChanges(r.Context(), s.store, id, addedInfos, nil, now)
		}
		_ = s.store.Sessions().TouchUpdatedAt(r.Context(), id, now)
	}

	nodes, err := s.buildSessionNodes(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load updated session nodes")
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"nodes":      nodes,
	})
}

func (s *Server) handleRemoveSessionNode(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	nodeID := strings.TrimSpace(r.PathValue("nodeId"))
	if id == "" || nodeID == "" {
		writeAPIError(w, http.StatusBadRequest, "session id and node id are required")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	nodeName := nodeID
	if node, err := s.store.Nodes().GetByID(r.Context(), nodeID); err == nil && node != nil {
		nodeName = node.Name
	}

	removeFn := func(ctx context.Context) error {
		return s.store.Sessions().RemoveNode(ctx, id, nodeID)
	}
	var removeErr error
	if s.orchestrator != nil {
		removeErr = s.orchestrator.MutateSessionScope(r.Context(), id, []string{nodeID}, removeFn)
	} else {
		removeErr = removeFn(r.Context())
	}
	if removeErr != nil {
		if errors.Is(removeErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "node is not bound to session")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to remove node from session")
		return
	}

	// H-01 / H-02: Cascade-cancel any in-flight subagent triage commands targeting
	// the removed node in this session immediately after DB removal commits.
	if s.triageEngine != nil {
		delivered, cancelErr := s.triageEngine.CancelBySessionNode(r.Context(), id, nodeID)
		if cancelErr != nil {
			slog.Warn("remove session node: triage EXEC_CANCEL delivery reported error",
				"session_id", id,
				"node_id", nodeID,
				"delivered", delivered,
				"err", cancelErr,
			)
		}
	}

	now := s.now()
	blocksJSON := ""
	if strings.TrimSpace(sess.SystemPromptSnapshot) != "" {
		blocksJSON = ai.BuildNodeRemovedDeltaBlocksJSON(nodeID, nodeName)
	}
	if err := s.writeSystemDividerMessage(r.Context(), id, fmt.Sprintf("— 已将节点 %s 移出本次排障 —", nodeName), blocksJSON); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to record scope change message")
		return
	}
	if strings.TrimSpace(sess.SystemPromptSnapshot) != "" {
		_ = ai.SyncFrozenMetaNodeChanges(r.Context(), s.store, id, nil, []string{nodeID}, now)
	}
	_ = s.store.Sessions().TouchUpdatedAt(r.Context(), id, now)

	nodes, err := s.buildSessionNodes(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load updated session nodes")
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"nodes":      nodes,
	})
}

func (s *Server) handleListSessionMessages(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	if _, err := s.store.Sessions().GetByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	msgs, err := s.store.Messages().ListBySession(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load messages")
		return
	}
	execs, err := s.store.CommandExecutions().ListBySession(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load command executions")
		return
	}

	now := s.now()
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"messages":    toMessageResponses(msgs),
		"executions":  toExecutionResponsesAt(execs, now),
		"is_running":  s.isAsyncSessionRunning(id),
		"server_time": now,
	})
}

func (s *Server) acquireSessionForkFence(sessionID string) (func(), error) {
	sessionID = strings.TrimSpace(sessionID)
	s.runsMu.Lock()
	if s.closing {
		s.runsMu.Unlock()
		return nil, ai.ErrAborted
	}
	if _, busy := s.sessionRuns[sessionID]; busy {
		s.runsMu.Unlock()
		return nil, ai.ErrSessionRunning
	}
	if s.forkingSessions == nil {
		s.forkingSessions = make(map[string]int)
	}
	s.forkingSessions[sessionID]++
	s.runsMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.runsMu.Lock()
			if s.forkingSessions[sessionID] <= 1 {
				delete(s.forkingSessions, sessionID)
			} else {
				s.forkingSessions[sessionID]--
			}
			s.runsMu.Unlock()
		})
	}, nil
}

func (s *Server) tryStartAsyncSessionRun(sessionID string, fn func(ctx context.Context)) error {
	s.runsMu.Lock()
	if s.closing {
		s.runsMu.Unlock()
		return ai.ErrAborted
	}
	if s.forkingSessions[sessionID] > 0 {
		s.runsMu.Unlock()
		return ai.ErrSessionForking
	}
	if _, busy := s.sessionRuns[sessionID]; busy {
		s.runsMu.Unlock()
		return ai.ErrSessionBusy
	}
	s.sessionRuns[sessionID] = struct{}{}
	s.bgWG.Add(1)
	s.runsMu.Unlock()

	go func() {
		defer s.bgWG.Done()
		defer func() {
			s.runsMu.Lock()
			delete(s.sessionRuns, sessionID)
			s.runsMu.Unlock()
		}()
		fn(s.baseCtx)
	}()
	return nil
}

func (s *Server) turnEventSink() func(ai.Event) {
	// If the caller injected an external SSEBroker, assume Orchestrator.EventSink
	// is already wired to that broker to avoid duplicate SSE frames.
	// If Server created its own SSEBroker, attach PublishAIEvent on each run.
	if s.ownsSSE {
		return s.sse.PublishAIEvent
	}
	return nil
}

func (s *Server) reserveAsyncSessionSlot(sessionID string) (*ai.SessionRunReservation, error) {
	s.runsMu.Lock()
	if s.closing {
		s.runsMu.Unlock()
		return nil, ai.ErrAborted
	}
	if s.forkingSessions[sessionID] > 0 {
		s.runsMu.Unlock()
		return nil, ai.ErrSessionForking
	}
	if _, busy := s.sessionRuns[sessionID]; busy {
		s.runsMu.Unlock()
		return nil, ai.ErrSessionBusy
	}
	s.sessionRuns[sessionID] = struct{}{}
	s.bgWG.Add(1)
	s.runsMu.Unlock()

	reservation, err := s.orchestrator.ReserveSessionRun(sessionID)
	if err != nil {
		s.runsMu.Lock()
		delete(s.sessionRuns, sessionID)
		s.runsMu.Unlock()
		s.bgWG.Done()
		return nil, err
	}
	return reservation, nil
}

func (s *Server) releaseAsyncSessionSlot(sessionID string, reservation *ai.SessionRunReservation) {
	if s.orchestrator != nil && reservation != nil {
		s.orchestrator.ReleaseSessionRun(reservation)
	}
	s.runsMu.Lock()
	delete(s.sessionRuns, sessionID)
	s.runsMu.Unlock()
	s.bgWG.Done()
}

func (s *Server) resolveSessionMaxStepsLimit(ctx context.Context, sess *store.Session) int {
	if configuredSteps, ok := ai.LoadAIMaxStepsConfigured(ctx, s.store); ok {
		return configuredSteps
	}
	limit := ai.DefaultAIMaxSteps
	if prov := s.resolveSessionProvider(ctx, sess); prov != nil && prov.MaxToolSteps > 0 {
		limit = prov.MaxToolSteps
	}
	if limit <= 0 {
		limit = ai.DefaultAIMaxSteps
	}
	if limit > ai.MaxAllowedToolSteps {
		limit = ai.MaxAllowedToolSteps
	}
	return limit
}

func (s *Server) handlePostSessionMessage(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	var req postMessageRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" && len(req.AttachmentIDs) == 0 {
		writeAPIError(w, http.StatusBadRequest, "message content or attachments is required")
		return
	}

	maxPerMessage := s.attachmentMaxPerMessage()
	if len(req.AttachmentIDs) > 0 {
		if len(req.AttachmentIDs) > maxPerMessage {
			writeAPIErrorCode(w, http.StatusBadRequest, "too_many_attachments", fmt.Sprintf("a message can include at most %d attachments", maxPerMessage))
			return
		}
		seen := make(map[string]struct{}, len(req.AttachmentIDs))
		for _, attID := range req.AttachmentIDs {
			trimmed := strings.TrimSpace(attID)
			if trimmed == "" || trimmed != attID {
				writeAPIErrorCode(w, http.StatusBadRequest, "duplicate_attachment_id", "attachment_ids must not contain empty or invalid ids")
				return
			}
			if _, dup := seen[attID]; dup {
				writeAPIErrorCode(w, http.StatusBadRequest, "duplicate_attachment_id", "duplicate attachment id in attachment_ids")
				return
			}
			seen[attID] = struct{}{}
		}
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}
	if err := s.validateSessionProviderReady(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.MaxSteps < 0 || req.MaxSteps > ai.MaxAllowedToolSteps {
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("max_steps must be between 1 and %d", ai.MaxAllowedToolSteps))
		return
	}
	if maxLimit := s.resolveSessionMaxStepsLimit(r.Context(), sess); req.MaxSteps > maxLimit {
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("max_steps cannot exceed active provider limit (%d)", maxLimit))
		return
	}

	// Synchronously verify model vision support unless every requested attachment
	// is confirmed to be a text_log belonging to this session (fail-closed: images,
	// legacy empty kinds, and unresolved IDs still pass through the vision gate).
	if len(req.AttachmentIDs) > 0 && s.cfg.Attachments.VisionSupportChecker != nil {
		atts, listErr := s.store.Attachments().ListByIDs(r.Context(), id, req.AttachmentIDs)
		if listErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to load attachments")
			return
		}
		allConfirmedTextLogs := len(atts) == len(req.AttachmentIDs)
		if allConfirmedTextLogs {
			for _, att := range atts {
				if att == nil || att.Kind != store.AttachmentKindTextLog {
					allConfirmedTextLogs = false
					break
				}
			}
		}
		if !allConfirmedTextLogs {
			supported, verr := s.cfg.Attachments.VisionSupportChecker(r.Context(), sess)
			if verr != nil {
				writeAPIError(w, http.StatusInternalServerError, "failed to verify model vision capability")
				return
			}
			if !supported {
				writeAPIErrorCode(w, http.StatusBadRequest, "vision_not_supported", "active model does not support image input")
				return
			}
		}
	}

	// Step 1: Atomically reserve the session execution slot BEFORE any DB write.
	reservation, err := s.reserveAsyncSessionSlot(id)
	if err != nil {
		switch {
		case errors.Is(err, ai.ErrSessionForking):
			writeAPIError(w, http.StatusConflict, "session is currently being forked")
		case errors.Is(err, ai.ErrSessionBusy):
			writeAPIError(w, http.StatusConflict, "session already has an active run")
		default:
			writeAPIError(w, http.StatusServiceUnavailable, "server is shutting down")
		}
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			s.releaseAsyncSessionSlot(id, reservation)
		}
	}()

	// Step 2: Synchronously validate attachments, verify files on disk, and
	// atomically insert the user message + bind attachments in one SQLite Tx.
	userMsg, boundAtts, err := s.orchestrator.PrepareUserMessage(
		r.Context(),
		id,
		content,
		req.AttachmentIDs,
		maxPerMessage,
		s.attachments,
	)
	if err != nil {
		switch {
		case errors.Is(err, ai.ErrTooManyAttachments):
			writeAPIErrorCode(w, http.StatusBadRequest, "too_many_attachments", fmt.Sprintf("a message can include at most %d attachments", maxPerMessage))
		case errors.Is(err, ai.ErrDuplicateAttachmentID):
			writeAPIErrorCode(w, http.StatusBadRequest, "duplicate_attachment_id", "attachment_ids contains empty or duplicate ids")
		case errors.Is(err, ai.ErrSessionNotFound):
			writeAPIError(w, http.StatusNotFound, "session not found")
		case errors.Is(err, ai.ErrAttachmentNotFound):
			writeAPIErrorCode(w, http.StatusNotFound, "attachment_not_found", "attachment not found")
		case errors.Is(err, ai.ErrAttachmentAlreadyBound):
			writeAPIErrorCode(w, http.StatusConflict, "attachment_already_bound", "attachment is already bound to another message")
		case errors.Is(err, ai.ErrAttachmentFileMissing):
			writeAPIErrorCode(w, http.StatusGone, "attachment_file_missing", "attachment file is no longer available on storage")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to persist session message")
		}
		return
	}

	// Step 3: Hand off the reserved slot directly to the background goroutine
	// with zero unlock/re-lock gap.
	handedOff = true
	go func() {
		defer s.bgWG.Done()
		defer func() {
			s.runsMu.Lock()
			delete(s.sessionRuns, id)
			s.runsMu.Unlock()
		}()
		_, runErr := s.orchestrator.RunPreparedTurn(s.baseCtx, reservation, id, userMsg.ID, ai.RunOptions{
			MaxSteps:  req.MaxSteps,
			EventSink: s.turnEventSink(),
		})
		s.publishPreLoopRunError(id, runErr)
	}()

	writeAPIJSON(w, http.StatusAccepted, map[string]any{
		"accepted":    true,
		"session_id":  id,
		"status":      "running",
		"message_id":  userMsg.ID,
		"attachments": toMessageAttachmentDTOs(id, boundAtts),
	})
}

func (s *Server) handleContinueSession(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	var req continueSessionRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}
	if err := s.validateSessionProviderReady(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.ExtraSteps < 0 || req.ExtraSteps > ai.MaxAllowedToolSteps {
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("extra_steps must be between 1 and %d", ai.MaxAllowedToolSteps))
		return
	}
	if maxLimit := s.resolveSessionMaxStepsLimit(r.Context(), sess); req.ExtraSteps > maxLimit {
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("extra_steps cannot exceed active provider limit (%d)", maxLimit))
		return
	}
	if err := s.orchestrator.ValidateContinueEligible(id); err != nil {
		switch {
		case errors.Is(err, ai.ErrSessionNotPaused):
			writeAPIError(w, http.StatusConflict, "session is not paused at step limit")
		case errors.Is(err, ai.ErrContinueLimitExceeded):
			writeAPIError(w, http.StatusConflict, "session has reached the maximum continue limit")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to validate continue eligibility")
		}
		return
	}

	err = s.tryStartAsyncSessionRun(id, func(runCtx context.Context) {
		_, runErr := s.orchestrator.ContinueTurn(runCtx, id, req.ExtraSteps, ai.RunOptions{
			EventSink: s.turnEventSink(),
		})
		s.publishPreLoopRunError(id, runErr)
	})
	if err != nil {
		switch {
		case errors.Is(err, ai.ErrSessionForking):
			writeAPIError(w, http.StatusConflict, "session is currently being forked")
		case errors.Is(err, ai.ErrSessionBusy):
			writeAPIError(w, http.StatusConflict, "session already has an active run")
		default:
			writeAPIError(w, http.StatusServiceUnavailable, "server is shutting down")
		}
		return
	}

	writeAPIJSON(w, http.StatusAccepted, map[string]any{
		"accepted":   true,
		"session_id": id,
		"status":     "running",
	})
}

func (s *Server) handleSummarizeSession(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}
	if err := s.validateSessionProviderReady(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	err = s.tryStartAsyncSessionRun(id, func(runCtx context.Context) {
		_, runErr := s.orchestrator.SummarizeTurn(runCtx, id, ai.RunOptions{
			EventSink: s.turnEventSink(),
		})
		s.publishPreLoopRunError(id, runErr)
	})
	if err != nil {
		switch {
		case errors.Is(err, ai.ErrSessionForking):
			writeAPIError(w, http.StatusConflict, "session is currently being forked")
		case errors.Is(err, ai.ErrSessionBusy):
			writeAPIError(w, http.StatusConflict, "session already has an active run")
		default:
			writeAPIError(w, http.StatusServiceUnavailable, "server is shutting down")
		}
		return
	}

	writeAPIJSON(w, http.StatusAccepted, map[string]any{
		"accepted":   true,
		"session_id": id,
		"status":     "running",
	})
}

func (s *Server) handleAbortSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	if _, err := s.store.Sessions().GetByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}

	if err := s.orchestrator.AbortSession(r.Context(), id); err != nil {
		if errors.Is(err, ai.ErrNoActiveRun) {
			writeAPIError(w, http.StatusConflict, "session has no active run")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to abort session")
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": id,
	})
}

func (s *Server) handleCancelSessionTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	taskID := strings.TrimSpace(r.PathValue("taskId"))
	if id == "" || taskID == "" {
		writeAPIError(w, http.StatusBadRequest, "session id and task id are required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	if err := s.orchestrator.CancelTask(r.Context(), id, taskID); err != nil {
		switch {
		case errors.Is(err, ai.ErrNoActiveRun):
			writeAPIError(w, http.StatusConflict, "session has no active run")
		case errors.Is(err, hub.ErrTaskNotFound):
			writeAPIError(w, http.StatusNotFound, "running task not found")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to cancel task")
		}
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": id,
		"task_id":    taskID,
	})
}

func (s *Server) handleSessionAutoMode(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	var req autoModeRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	level := store.AutoModeLevelSmartReadonly
	if rawLevel := strings.TrimSpace(req.Level); rawLevel != "" {
		cand := store.AutoModeLevel(rawLevel)
		if !cand.IsValid() {
			writeAPIError(w, http.StatusBadRequest, "invalid auto_mode level; must be smart_readonly or smart_ops")
			return
		}
		level = cand
	}

	if req.Enabled {
		dur := ai.DefaultAutoModeDuration
		if req.DurationMinutes > 0 {
			if req.DurationMinutes > 240 {
				writeAPIError(w, http.StatusBadRequest, "duration_minutes must be at most 240")
				return
			}
			dur = time.Duration(req.DurationMinutes) * time.Minute
		}

		var (
			until          time.Time
			effectiveLevel = level
			reconciled     int
		)
		if s.orchestrator != nil {
			var err error
			until, effectiveLevel, reconciled, err = s.orchestrator.EnableAutoModeWithLevel(r.Context(), id, dur, level)
			if err != nil {
				switch {
				case errors.Is(err, ai.ErrSessionNotFound):
					writeAPIError(w, http.StatusNotFound, "session not found")
				case errors.Is(err, ai.ErrInvalidConfig):
					writeAPIError(w, http.StatusBadRequest, "invalid auto mode configuration")
				default:
					writeAPIError(w, http.StatusInternalServerError, "failed to enable auto mode")
				}
				return
			}
			if s.ownsSSE {
				enabled := true
				serverTime := s.now().UTC()
				s.sse.PublishAIEvent(ai.Event{
					Type:          ai.EventAutoModeChanged,
					SessionID:     id,
					Timestamp:     serverTime,
					Enabled:       &enabled,
					AutoUntil:     &until,
					AutoModeLevel: effectiveLevel,
					ServerTime:    &serverTime,
				})
			}
		} else {
			now := s.now().UTC()
			until = now.Add(dur)
			if err := s.store.Sessions().SetAutoMode(r.Context(), id, &until, level, now); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeAPIError(w, http.StatusNotFound, "session not found")
					return
				}
				writeAPIError(w, http.StatusInternalServerError, "failed to enable auto mode")
				return
			}
			enabled := true
			serverTime := now
			s.sse.PublishAIEvent(ai.Event{
				Type:          ai.EventAutoModeChanged,
				SessionID:     id,
				Timestamp:     now,
				Enabled:       &enabled,
				AutoUntil:     &until,
				AutoModeLevel: level,
				ServerTime:    &serverTime,
			})
		}

		serverTime := s.now().UTC()
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"session_id":               id,
			"enabled":                  true,
			"auto_mode_until":          until.UTC(),
			"auto_mode_level":          effectiveLevel,
			"server_time":              serverTime,
			"reconciled_pending_count": reconciled,
		})
		return
	}

	// Disable auto mode.
	if s.orchestrator != nil {
		if err := s.orchestrator.DisableAutoMode(r.Context(), id); err != nil {
			if errors.Is(err, ai.ErrSessionNotFound) {
				writeAPIError(w, http.StatusNotFound, "session not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to disable auto mode")
			return
		}
		if s.ownsSSE {
			enabled := false
			serverTime := s.now().UTC()
			s.sse.PublishAIEvent(ai.Event{
				Type:          ai.EventAutoModeChanged,
				SessionID:     id,
				Timestamp:     serverTime,
				Enabled:       &enabled,
				AutoUntil:     nil,
				AutoModeLevel: store.AutoModeLevelSmartReadonly,
				ServerTime:    &serverTime,
			})
		}
	} else {
		now := s.now().UTC()
		if err := s.store.Sessions().SetAutoMode(r.Context(), id, nil, store.AutoModeLevelSmartReadonly, now); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "session not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to disable auto mode")
			return
		}
		enabled := false
		serverTime := now
		s.sse.PublishAIEvent(ai.Event{
			Type:          ai.EventAutoModeChanged,
			SessionID:     id,
			Timestamp:     now,
			Enabled:       &enabled,
			AutoUntil:     nil,
			AutoModeLevel: store.AutoModeLevelSmartReadonly,
			ServerTime:    &serverTime,
		})
	}

	serverTime := s.now().UTC()
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"session_id":               id,
		"enabled":                  false,
		"auto_mode_until":          nil,
		"auto_mode_level":          store.AutoModeLevelSmartReadonly,
		"server_time":              serverTime,
		"reconciled_pending_count": 0,
	})
}

func (s *Server) isAsyncSessionRunning(sessionID string) bool {
	s.runsMu.Lock()
	_, busy := s.sessionRuns[sessionID]
	s.runsMu.Unlock()
	if busy {
		return true
	}
	if s.orchestrator != nil && s.orchestrator.IsSessionRunning(sessionID) {
		return true
	}
	return false
}

func (s *Server) handleRotateSessionAffinity(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}

	if s.isAsyncSessionRunning(id) {
		writeAPIError(w, http.StatusConflict, "会话正在运行中，请等待本轮结束或中止后再执行手动换路")
		return
	}

	var (
		newEpoch int
		affKey   string
		err      error
	)

	if s.orchestrator != nil {
		newEpoch, affKey, err = s.orchestrator.RotateSessionAffinity(r.Context(), id, ai.EpochBumpReasonManualRotate)
		if err != nil {
			switch {
			case errors.Is(err, ai.ErrSessionNotFound):
				writeAPIError(w, http.StatusNotFound, "session not found")
			case errors.Is(err, ai.ErrSessionBusy):
				writeAPIError(w, http.StatusConflict, "会话正在运行中，请等待本轮结束或中止后再执行手动换路")
			case errors.Is(err, ai.ErrAffinityNotSupported):
				writeAPIError(w, http.StatusBadRequest, "当前直连模型渠道不使用亲和路由键，不支持手动换路")
			default:
				writeAPIError(w, http.StatusInternalServerError, "failed to rotate session affinity")
			}
			return
		}
		if s.ownsSSE {
			supported := true
			s.sse.PublishAIEvent(ai.Event{
				Type:                    ai.EventSessionAffinityChanged,
				SessionID:               id,
				Timestamp:               s.now(),
				AffinityEpoch:           &newEpoch,
				AffinityKey:             affKey,
				SupportsAffinityRouting: &supported,
				Reason:                  ai.EpochBumpReasonManualRotate,
			})
		}
	} else {
		sess, loadErr := s.store.Sessions().GetByID(r.Context(), id)
		if loadErr != nil {
			if errors.Is(loadErr, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "session not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to load session")
			return
		}
		prov := s.resolveSessionProvider(r.Context(), sess)
		if !providers.SupportsAffinityRoutingForProvider(prov) {
			writeAPIError(w, http.StatusBadRequest, "当前直连模型渠道不使用亲和路由键，不支持手动换路")
			return
		}
		now := s.now()
		stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
		stats.LastEpochBumpReason = ai.EpochBumpReasonManualRotate
		stats.LastEpochBumpedAt = &now
		newEpoch, err = s.store.Sessions().BumpAffinityEpoch(r.Context(), id, store.MarshalSessionCacheStats(stats), now)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to rotate session affinity")
			return
		}
		affKey = wire.DeriveAffinityKey(id, newEpoch, ai.AffinityMaxKeyRunes)
		supported := true
		s.sse.PublishAIEvent(ai.Event{
			Type:                    ai.EventSessionAffinityChanged,
			SessionID:               id,
			Timestamp:               now,
			AffinityEpoch:           &newEpoch,
			AffinityKey:             affKey,
			SupportsAffinityRouting: &supported,
			Reason:                  ai.EpochBumpReasonManualRotate,
			CacheStats:              &stats,
		})
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"session_id":     id,
		"affinity_epoch": newEpoch,
		"affinity_key":   affKey,
		"reason":         ai.EpochBumpReasonManualRotate,
	})
}

func (s *Server) handleCompactSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}
	if s.isAsyncSessionRunning(id) {
		writeAPIError(w, http.StatusConflict, "会话正在运行中，请等待本轮结束或中止后再执行上下文压缩")
		return
	}

	sess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load session")
		return
	}
	if err := s.validateSessionProviderReady(r.Context(), sess); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := s.orchestrator.CompactSession(r.Context(), id, ai.RunOptions{
		EventSink: s.turnEventSink(),
	})
	if err != nil {
		switch {
		case errors.Is(err, ai.ErrSessionNotFound):
			writeAPIError(w, http.StatusNotFound, "session not found")
		case errors.Is(err, ai.ErrSessionBusy):
			writeAPIError(w, http.StatusConflict, "会话正在运行中，请等待本轮结束或中止后再执行上下文压缩")
		case errors.Is(err, ai.ErrNoSafeRollupCut), errors.Is(err, ai.ErrRollupNotEligible):
			writeAPIError(w, http.StatusBadRequest, "当前会话历史上下文不足或处于单个原子工具调用组内，暂无可安全压缩的归档切点")
		case errors.Is(err, ai.ErrNoLLMClient):
			writeAPIError(w, http.StatusBadRequest, "尚未配置可用的 LLM 模型，无法执行上下文归档压缩")
		case errors.Is(err, oauth.ErrOAuthNotConnected):
			writeAPIError(w, http.StatusBadRequest, msgCodexOAuthNotConnected)
		default:
			writeAPIError(w, http.StatusInternalServerError, "上下文压缩归档失败，请稍后重试")
		}
		return
	}

	updatedSess, err := s.store.Sessions().GetByID(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load compacted session")
		return
	}
	sessResp, err := s.buildSessionResponse(r.Context(), updatedSess)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to build session response")
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"session_id":              res.SessionID,
		"anchor_message_id":       res.AnchorMessageID,
		"summary_text":            res.SummaryText,
		"archived_messages_count": res.ArchivedMessagesCount,
		"kept_messages_count":     res.KeptMessagesCount,
		"estimated_before_tokens": res.EstimatedBeforeTokens,
		"estimated_after_tokens":  res.EstimatedAfterTokens,
		"saved_tokens":            res.SavedTokens,
		"rollup_count":            res.RollupCount,
		"affinity_epoch":          res.AffinityEpoch,
		"affinity_key":            res.AffinityKey,
		"affinity_bumped":         res.AffinityBumped,
		"cache_stats":             res.CacheStats,
		"context_budget":          res.ContextBudget,
		"session":                 sessResp,
	})
}

// --- Approvals ---

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	approvals := make([]ai.PendingApproval, 0)
	if s.orchestrator != nil {
		if list := s.orchestrator.ListPendingApprovals(sessionID); len(list) > 0 {
			approvals = list
		}
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"approvals": approvals,
	})
}

func (s *Server) handleSubmitApproval(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	taskID := strings.TrimSpace(r.PathValue("taskId"))
	if taskID == "" {
		writeAPIError(w, http.StatusBadRequest, "task id is required")
		return
	}
	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	var req submitApprovalRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	dec := ai.ApprovalDecision{
		TaskID:          taskID,
		Action:          req.Action,
		ModifiedCommand: req.ModifiedCommand,
		RejectReason:    req.RejectReason,
		ConfirmHighRisk: req.ConfirmHighRisk,
	}
	if err := s.orchestrator.SubmitApproval(r.Context(), dec); err != nil {
		switch {
		case errors.Is(err, ai.ErrL3ConfirmationRequired):
			writeAPIError(w, http.StatusBadRequest, "L3 red-line command requires explicit high-risk confirmation")
		case errors.Is(err, ai.ErrInvalidApproval):
			writeAPIError(w, http.StatusBadRequest, "invalid approval decision")
		case errors.Is(err, ai.ErrApprovalNotFound):
			writeAPIError(w, http.StatusNotFound, "pending approval not found")
		case errors.Is(err, ai.ErrNodeRemovedFromScope):
			writeAPIError(w, http.StatusConflict, "target node has been removed from session scope; pending approval has been revoked")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to submit approval")
		}
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"task_id": taskID,
		"action":  req.Action,
	})
}

func (s *Server) handleBatchApproval(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if s.orchestrator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai orchestrator is not configured")
		return
	}

	var req batchApprovalRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Build a lookup map of all currently pending approvals to enforce L3 red-line safety.
	allPending := s.orchestrator.ListPendingApprovals("")
	pendingByTask := make(map[string]ai.PendingApproval, len(allPending))
	for _, p := range allPending {
		pendingByTask[p.TaskID] = p
	}

	// Mode 1: explicit list of decisions `{decisions: [...]}`.
	if len(req.Decisions) > 0 {
		// Pre-validate every decision BEFORE applying any to keep batch L3 rejection atomic.
		var sessionID string
		uniformSession := true
		uniformAction := req.Decisions[0].Action
		uniformRejectReason := req.Decisions[0].RejectReason
		seenTasks := make(map[string]struct{}, len(req.Decisions))

		for _, dec := range req.Decisions {
			tid := strings.TrimSpace(dec.TaskID)
			if tid == "" {
				writeAPIError(w, http.StatusBadRequest, "each decision must include task_id")
				return
			}
			seenTasks[tid] = struct{}{}

			if dec.Action != ai.ApprovalActionApprove && dec.Action != ai.ApprovalActionModify && dec.Action != ai.ApprovalActionReject {
				writeAPIError(w, http.StatusBadRequest, "invalid approval action in batch")
				return
			}

			pending, exists := pendingByTask[tid]
			if !exists {
				writeAPIError(w, http.StatusNotFound, "pending approval not found")
				return
			}

			// Enforce hard invariant: L3 red-line commands can NEVER be batch approved.
			if dec.Action == ai.ApprovalActionApprove && pending.RiskLevel == guard.RiskLevelL3 {
				writeAPIError(w, http.StatusBadRequest, "L3 red-line commands cannot be batch approved")
				return
			}
			if dec.Action == ai.ApprovalActionModify {
				modCmd := strings.TrimSpace(dec.ModifiedCommand)
				if modCmd == "" {
					writeAPIError(w, http.StatusBadRequest, "modified_command is required for modify action")
					return
				}
				if s.guard.Evaluate(modCmd).Level == guard.RiskLevelL3 {
					writeAPIError(w, http.StatusBadRequest, "L3 red-line commands cannot be batch approved")
					return
				}
			}

			if sessionID == "" {
				sessionID = pending.SessionID
			} else if sessionID != pending.SessionID {
				uniformSession = false
			}
			if dec.Action != uniformAction || dec.RejectReason != uniformRejectReason {
				uniformSession = false
			}
		}

		// If the batch matches all pending items of a single session with uniform approve/reject,
		// delegate directly to Orchestrator.SubmitBatchApproval.
		if uniformSession && (uniformAction == ai.ApprovalActionApprove || uniformAction == ai.ApprovalActionReject) {
			sessionPending := s.orchestrator.ListPendingApprovals(sessionID)
			if len(sessionPending) == len(seenTasks) {
				applied, skippedL3, err := s.orchestrator.SubmitBatchApproval(r.Context(), sessionID, uniformAction, uniformRejectReason)
				if err != nil {
					writeAPIError(w, http.StatusInternalServerError, "failed to submit batch approval")
					return
				}
				if applied == nil {
					applied = []string{}
				}
				if skippedL3 == nil {
					skippedL3 = []string{}
				}
				writeAPIJSON(w, http.StatusOK, map[string]any{
					"ok":         true,
					"applied":    applied,
					"skipped_l3": skippedL3,
				})
				return
			}
		}

		applied := make([]string, 0, len(req.Decisions))
		for _, dec := range req.Decisions {
			dec.TaskID = strings.TrimSpace(dec.TaskID)
			// Never allow ConfirmHighRisk bypass inside batch approvals.
			dec.ConfirmHighRisk = false
			if err := s.orchestrator.SubmitApproval(r.Context(), dec); err != nil {
				switch {
				case errors.Is(err, ai.ErrL3ConfirmationRequired):
					writeAPIError(w, http.StatusBadRequest, "L3 red-line commands cannot be batch approved")
				case errors.Is(err, ai.ErrInvalidApproval):
					writeAPIError(w, http.StatusBadRequest, "invalid approval decision")
				case errors.Is(err, ai.ErrApprovalNotFound):
					writeAPIError(w, http.StatusNotFound, "pending approval not found")
				case errors.Is(err, ai.ErrNodeRemovedFromScope):
					writeAPIError(w, http.StatusConflict, "target node has been removed from session scope; pending approval has been revoked")
				default:
					writeAPIError(w, http.StatusInternalServerError, "failed to submit batch approval")
				}
				return
			}
			applied = append(applied, dec.TaskID)
		}

		writeAPIJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"applied":    applied,
			"skipped_l3": []string{},
		})
		return
	}

	// Mode 2: session-wide batch `{session_id, action, reject_reason?}`.
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		writeAPIError(w, http.StatusBadRequest, "decisions or session_id is required")
		return
	}
	if req.Action != ai.ApprovalActionApprove && req.Action != ai.ApprovalActionReject {
		writeAPIError(w, http.StatusBadRequest, "batch action must be approve or reject")
		return
	}

	if req.Action == ai.ApprovalActionApprove {
		for _, p := range s.orchestrator.ListPendingApprovals(sessionID) {
			if p.RiskLevel == guard.RiskLevelL3 {
				writeAPIError(w, http.StatusBadRequest, "L3 red-line commands cannot be batch approved")
				return
			}
		}
	}

	applied, skippedL3, err := s.orchestrator.SubmitBatchApproval(r.Context(), sessionID, req.Action, req.RejectReason)
	if err != nil {
		if errors.Is(err, ai.ErrInvalidApproval) {
			writeAPIError(w, http.StatusBadRequest, "invalid batch approval request")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to submit batch approval")
		return
	}
	if applied == nil {
		applied = []string{}
	}
	if skippedL3 == nil {
		skippedL3 = []string{}
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"applied":    applied,
		"skipped_l3": skippedL3,
	})
}

func validateProviderReadyForSession(provider *store.LLMProvider) error {
	if provider == nil {
		return nil
	}
	cp := *provider
	cp.ApplyDefaults()
	if cp.AuthType == store.AuthTypeOAuthCodex && strings.TrimSpace(cp.OAuthTokensEncrypted) == "" {
		return errors.New(msgCodexOAuthNotConnected)
	}
	return nil
}

func (s *Server) validateSessionProviderReady(ctx context.Context, sess *store.Session) error {
	if sess == nil {
		return nil
	}
	var provider *store.LLMProvider
	if sess.LLMProviderID != nil && strings.TrimSpace(*sess.LLMProviderID) != "" {
		p, err := s.store.LLMProviders().GetByID(ctx, strings.TrimSpace(*sess.LLMProviderID))
		if err == nil {
			provider = p
		}
	}
	if provider == nil {
		if p, err := s.store.LLMProviders().GetDefault(ctx); err == nil {
			provider = p
		}
	}
	return validateProviderReadyForSession(provider)
}

func (s *Server) publishPreLoopRunError(sessionID string, runErr error) {
	if runErr == nil || errors.Is(runErr, ai.ErrAborted) || errors.Is(runErr, context.Canceled) {
		return
	}
	var msg string
	switch {
	case errors.Is(runErr, ai.ErrNoLLMClient):
		msg = "no LLM provider configured"
	case errors.Is(runErr, oauth.ErrOAuthNotConnected):
		msg = msgCodexOAuthNotConnected
	case errors.Is(runErr, providers.ErrCredentialDecrypt), errors.Is(runErr, oauth.ErrCredentialCrypto):
		msg = msgDecryptCredentialsFailed
	default:
		return
	}
	s.sse.PublishAIEvent(ai.Event{
		Type:      ai.EventRunError,
		SessionID: sessionID,
		Timestamp: s.now(),
		Error:     msg,
	})
}

func decodeOptionalJSONBody(body io.Reader, dst any) error {
	if body == nil {
		return nil
	}
	err := decodeJSONBody(body, dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
