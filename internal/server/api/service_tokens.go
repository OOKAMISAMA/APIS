package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

const (
	maxServiceTokenNameRunes = 64

	defaultServiceTokenTTLDaysAPISOOB = 30
	maxServiceTokenTTLDaysAPISOOB     = 365

	defaultServiceTokenTTLDaysDelegated = 7
	maxServiceTokenTTLDaysDelegated     = 30
)

var actorLabelPattern = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{1,64}$`)

// ServiceTokenDTO is the sanitized HTTP representation of an Agent Service Token.
// It never exposes token_hash or the plaintext token.
type ServiceTokenDTO struct {
	ID               string                 `json:"id"`
	Name             string                 `json:"name"`
	ActorLabel       string                 `json:"actor_label"`
	TokenPrefix      string                 `json:"token_prefix"`
	NodeScopeIDs     []string               `json:"node_scope_ids"`
	MaxRiskLevel     store.RiskLevel        `json:"max_risk_level"`
	L2ApprovalPolicy store.L2ApprovalPolicy `json:"l2_approval_policy"`
	Capabilities     []string               `json:"capabilities"`
	AllowedCIDRs     []string               `json:"allowed_cidrs"`
	ExpiresAt        time.Time              `json:"expires_at"`
	RevokedAt        *time.Time             `json:"revoked_at,omitempty"`
	LastUsedAt       *time.Time             `json:"last_used_at,omitempty"`
	LastUsedIP       string                 `json:"last_used_ip,omitempty"`
	CreatedBy        string                 `json:"created_by"`
	CreatedAt        time.Time              `json:"created_at"`
	Status           string                 `json:"status"`
}

// ServiceTokenListResponse is returned by GET /api/v1/settings/service-tokens.
type ServiceTokenListResponse struct {
	Tokens []ServiceTokenDTO `json:"tokens"`
}

// CreateServiceTokenResponse is returned by POST /api/v1/settings/service-tokens.
// RawToken is returned once at creation time and is never persisted or retrievable again.
type CreateServiceTokenResponse struct {
	Token       ServiceTokenDTO `json:"token"`
	RawToken    string          `json:"raw_token"`
	MCPEndpoint string          `json:"mcp_endpoint"`
}

// RevokeServiceTokenResponse is returned by POST /api/v1/settings/service-tokens/{id}/revoke.
type RevokeServiceTokenResponse struct {
	OK                       bool     `json:"ok"`
	ID                       string   `json:"id"`
	Revoked                  bool     `json:"revoked"`
	CanceledPendingApprovals int64    `json:"canceled_pending_approvals"`
	SignaledTriageRuns       int      `json:"signaled_triage_runs,omitempty"`
	CanceledTriageRuns       int      `json:"canceled_triage_runs,omitempty"`
	DeliveredCancels         int      `json:"delivered_cancels,omitempty"`
	FailedCancels            int      `json:"failed_cancels,omitempty"`
	CancelWarnings           []string `json:"cancel_warnings,omitempty"`
}

// cidrListInput accepts either a JSON array of CIDR strings or a comma-separated CIDR string.
type cidrListInput struct {
	values []string
}

func (c *cidrListInput) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		c.values = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []string
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		c.values = list
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err != nil {
		return err
	}
	if strings.TrimSpace(single) == "" {
		c.values = nil
		return nil
	}
	parts := strings.Split(single, ",")
	c.values = make([]string, 0, len(parts))
	for _, p := range parts {
		c.values = append(c.values, p)
	}
	return nil
}

type createServiceTokenRequest struct {
	Name             string                 `json:"name"`
	ActorLabel       string                 `json:"actor_label"`
	NodeScopeIDs     []string               `json:"node_scope_ids"`
	MaxRiskLevel     store.RiskLevel        `json:"max_risk_level,omitempty"`
	L2ApprovalPolicy store.L2ApprovalPolicy `json:"l2_approval_policy,omitempty"`
	Capabilities     *[]string              `json:"capabilities,omitempty"`
	AllowedCIDRs     cidrListInput          `json:"allowed_cidrs,omitempty"`
	ExpiresInDays    *int                   `json:"expires_in_days,omitempty"`
}

func toServiceTokenDTO(tok *store.ServiceToken, now time.Time) ServiceTokenDTO {
	status := "active"
	if tok.RevokedAt != nil {
		status = "revoked"
	} else if !tok.ExpiresAt.After(now) {
		status = "expired"
	}
	return ServiceTokenDTO{
		ID:               tok.ID,
		Name:             tok.Name,
		ActorLabel:       tok.ActorLabel,
		TokenPrefix:      tok.TokenPrefix,
		NodeScopeIDs:     tok.NodeScopeIDs(),
		MaxRiskLevel:     tok.MaxRiskLevel,
		L2ApprovalPolicy: tok.L2ApprovalPolicy,
		Capabilities:     tok.Capabilities(),
		AllowedCIDRs:     tok.AllowedCIDRList(),
		ExpiresAt:        tok.ExpiresAt,
		RevokedAt:        tok.RevokedAt,
		LastUsedAt:       tok.LastUsedAt,
		LastUsedIP:       tok.LastUsedIP,
		CreatedBy:        tok.CreatedBy,
		CreatedAt:        tok.CreatedAt,
		Status:           status,
	}
}

func (s *Server) handleListServiceTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.store.ServiceTokens().List(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list service tokens")
		return
	}
	now := s.now()
	out := make([]ServiceTokenDTO, 0, len(tokens))
	for _, tok := range tokens {
		out = append(out, toServiceTokenDTO(tok, now))
	}
	writeAPIJSON(w, http.StatusOK, ServiceTokenListResponse{Tokens: out})
}

func (s *Server) handleCreateServiceToken(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegisterBodyBytes))
	dec.DisallowUnknownFields()

	var req createServiceTokenRequest
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > maxServiceTokenNameRunes {
		writeAPIError(w, http.StatusBadRequest, "name must be between 1 and 64 characters")
		return
	}

	actorLabel := strings.TrimSpace(req.ActorLabel)
	if !actorLabelPattern.MatchString(actorLabel) {
		writeAPIError(w, http.StatusBadRequest, "actor_label must match ^[a-zA-Z0-9._:/-]{1,64}$")
		return
	}

	nodeScopeIDs, err := normalizeUniqueNonEmptyIDs(req.NodeScopeIDs)
	if err != nil || len(nodeScopeIDs) == 0 {
		writeAPIError(w, http.StatusBadRequest, "node_scope_ids must be a non-empty array of valid node IDs")
		return
	}
	existingNodes, err := s.store.Nodes().ListByIDs(r.Context(), nodeScopeIDs)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to verify node scope")
		return
	}
	if len(existingNodes) != len(nodeScopeIDs) {
		writeAPIError(w, http.StatusBadRequest, "one or more node_scope_ids do not exist")
		return
	}

	maxRisk := store.RiskLevel(strings.TrimSpace(string(req.MaxRiskLevel)))
	if maxRisk == "" {
		maxRisk = store.RiskLevelL1
	}
	if maxRisk != store.RiskLevelL1 && maxRisk != store.RiskLevelL2 {
		writeAPIError(w, http.StatusBadRequest, "max_risk_level must be L1 or L2")
		return
	}

	l2Policy := store.L2ApprovalPolicy(strings.TrimSpace(string(req.L2ApprovalPolicy)))
	if l2Policy == "" {
		l2Policy = store.L2ApprovalPolicyAPISOOB
	}
	if !l2Policy.IsValid() {
		writeAPIError(w, http.StatusBadRequest, "l2_approval_policy must be apis_oob or client_delegated")
		return
	}
	if maxRisk == store.RiskLevelL1 && l2Policy == store.L2ApprovalPolicyClientDelegated {
		writeAPIError(w, http.StatusBadRequest, "l2_approval_policy client_delegated is forbidden when max_risk_level is L1")
		return
	}

	capabilities, err := validateServiceTokenCapabilities(req.Capabilities)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	normalizedCIDRs, err := validateAndNormalizeAllowedCIDRs(req.AllowedCIDRs.values)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	ttlDays, err := validateServiceTokenTTLDays(l2Policy, req.ExpiresInDays)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	nodeScopeJSON, err := json.Marshal(nodeScopeIDs)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode node_scope_ids")
		return
	}
	capsJSON, err := json.Marshal(capabilities)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode capabilities")
		return
	}

	tokenID, err := generateResourceID("st")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate service token id")
		return
	}
	rawToken, tokenPrefix, tokenHash, err := generateServiceTokenRaw()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate service token")
		return
	}

	createdBy := adminUsername
	if claims, ok := claimsFromContext(r.Context()); ok && strings.TrimSpace(claims.Sub) != "" {
		createdBy = claims.Sub
	}

	now := s.now()
	expiresAt := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
	rec := &store.ServiceToken{
		ID:               tokenID,
		Name:             name,
		ActorLabel:       actorLabel,
		TokenHash:        tokenHash,
		TokenPrefix:      tokenPrefix,
		NodeScopeJSON:    string(nodeScopeJSON),
		MaxRiskLevel:     maxRisk,
		L2ApprovalPolicy: l2Policy,
		CapabilitiesJSON: string(capsJSON),
		AllowedCIDRs:     strings.Join(normalizedCIDRs, ","),
		ExpiresAt:        expiresAt,
		CreatedBy:        createdBy,
		CreatedAt:        now,
	}

	if err := s.store.ServiceTokens().Create(r.Context(), rec); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create service token")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeAPIJSON(w, http.StatusCreated, CreateServiceTokenResponse{
		Token:       toServiceTokenDTO(rec, now),
		RawToken:    rawToken,
		MCPEndpoint: s.deriveMCPEndpoint(r.Context()),
	})
}

func (s *Server) handleRevokeServiceToken(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "service token id is required")
		return
	}

	// H-01 / H-02 atomic token revocation sequence:
	// 1. FenceToken blocks any new triage command dispatches under this token and
	//    drains any microsecond enqueue already past the check.
	// 2. Persist token revocation in SQLite (unfence if DB revocation fails).
	// 3. CancelByToken cancels all active triage runs and in-flight commands.
	var unfence func()
	if s.triageEngine != nil {
		unfence = s.triageEngine.FenceToken(id)
	}

	canceledCount, err := s.store.ServiceTokens().Revoke(r.Context(), id, s.now())
	if err != nil {
		if unfence != nil {
			unfence()
		}
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "service token not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to revoke service token")
		return
	}

	var cancelReport triage.TokenCancelReport
	if s.triageEngine != nil {
		cancelReport = s.triageEngine.CancelByTokenDetailed(r.Context(), id)
		if cancelReport.FailedCancels > 0 || cancelReport.Err != nil {
			slog.Warn("revoke service token: remote triage cancel delivery reported failures",
				"service_token_id", id,
				"signaled_triage_runs", cancelReport.SignaledRuns,
				"delivered_cancels", cancelReport.DeliveredCancels,
				"failed_cancels", cancelReport.FailedCancels,
				"err", cancelReport.Err,
			)
		}
	}

	if canceledCount > 0 {
		s.broadcastExternalApprovalChanged(r.Context(), "")
	}

	writeAPIJSON(w, http.StatusOK, RevokeServiceTokenResponse{
		OK:                       true,
		ID:                       id,
		Revoked:                  true,
		CanceledPendingApprovals: canceledCount,
		SignaledTriageRuns:       cancelReport.SignaledRuns,
		CanceledTriageRuns:       cancelReport.SignaledRuns,
		DeliveredCancels:         cancelReport.DeliveredCancels,
		FailedCancels:            cancelReport.FailedCancels,
		CancelWarnings:           cancelReport.Warnings,
	})
}

func (s *Server) deriveExternalBaseURL(ctx context.Context) string {
	if saved, err := loadPersistedAgentServerURL(ctx, s.store); err == nil && saved != "" {
		return saved
	}
	if envOrigin := deriveEnvDefaultAgentServerURL(
		s.cfg.RegisterConfig.DefaultServerURL,
		s.cfg.RegisterConfig.DefaultServerAddr,
	); envOrigin != "" {
		return envOrigin
	}
	return ""
}

func (s *Server) deriveMCPEndpoint(ctx context.Context) string {
	if base := s.deriveExternalBaseURL(ctx); base != "" {
		return base + "/api/v1/mcp"
	}
	return "/api/v1/mcp"
}

func normalizeUniqueNonEmptyIDs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty list")
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			return nil, fmt.Errorf("contains empty id")
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out, nil
}

func validateServiceTokenCapabilities(input *[]string) ([]string, error) {
	if input == nil {
		return []string{store.ServiceTokenCapExecPropose, store.ServiceTokenCapNodesRead}, nil
	}
	if len(*input) == 0 {
		return nil, fmt.Errorf("capabilities must be a non-empty subset of allowed capabilities")
	}
	seen := make(map[string]struct{}, len(*input))
	out := make([]string, 0, len(*input))
	for _, raw := range *input {
		c := strings.TrimSpace(raw)
		if !store.IsValidServiceTokenCapability(c) {
			return nil, fmt.Errorf("unsupported or disallowed capability %q", c)
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	sort.Strings(out)
	return out, nil
}

func validateAndNormalizeAllowedCIDRs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			return nil, fmt.Errorf("allowed_cidrs must not contain empty CIDR entries")
		}
		prefix, err := netip.ParsePrefix(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q in allowed_cidrs", trimmed)
		}
		canonical := normalizePrefix(prefix).String()
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	sort.Strings(out)
	return out, nil
}

func validateServiceTokenTTLDays(policy store.L2ApprovalPolicy, input *int) (int, error) {
	minDays := 1
	defaultDays := defaultServiceTokenTTLDaysAPISOOB
	maxDays := maxServiceTokenTTLDaysAPISOOB
	if policy == store.L2ApprovalPolicyClientDelegated {
		defaultDays = defaultServiceTokenTTLDaysDelegated
		maxDays = maxServiceTokenTTLDaysDelegated
	}
	if input == nil {
		return defaultDays, nil
	}
	if *input < minDays || *input > maxDays {
		return 0, fmt.Errorf("expires_in_days for policy %s must be between %d and %d", policy, minDays, maxDays)
	}
	return *input, nil
}
