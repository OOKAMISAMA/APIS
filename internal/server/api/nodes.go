package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

// NodeActiveUpgradeSummary embeds the current non-terminal upgrade status on NodeResponse.
type NodeActiveUpgradeSummary struct {
	UpgradeID     string                   `json:"upgrade_id"`
	BatchID       string                   `json:"batch_id,omitempty"`
	FromVersion   string                   `json:"from_version"`
	TargetVersion string                   `json:"target_version"`
	Status        store.AgentUpgradeStatus `json:"status"`
	ProgressPct   int                      `json:"progress_pct"`
	ErrorCode     string                   `json:"error_code,omitempty"`
	ErrorMessage  string                   `json:"error_message,omitempty"`
	CreatedAt     time.Time                `json:"created_at"`
}

// NodeResponse is the sanitized HTTP representation of a managed node.
// It intentionally omits SecretHash so node credentials are never exposed.
type NodeResponse struct {
	ID              string                         `json:"id"`
	Name            string                         `json:"name"`
	Status          store.NodeStatus               `json:"status"`
	ConnectMode     protocol.ConnectMode           `json:"connect_mode"`
	ViaRelayNodeID  string                         `json:"via_relay_node_id,omitempty"`
	RelayListenAddr string                         `json:"relay_listen_addr,omitempty"`
	InternalIP      string                         `json:"internal_ip,omitempty"`
	PublicIP        string                         `json:"public_ip,omitempty"`
	OSInfo          string                         `json:"os_info,omitempty"`
	AgentVersion    string                         `json:"agent_version,omitempty"`
	AgentCommit     string                         `json:"agent_commit,omitempty"`
	OSName          string                         `json:"os_name,omitempty"`
	Arch            string                         `json:"arch,omitempty"`
	Capabilities    []string                       `json:"capabilities"`
	SelfUpdate      *protocol.SelfUpdateCapability `json:"self_update,omitempty"`
	ActiveUpgrade   *NodeActiveUpgradeSummary      `json:"active_upgrade,omitempty"`
	Tags            []string                       `json:"tags"`
	NodeContext     string                         `json:"node_context"`
	Metrics         *protocol.HeartbeatPayload     `json:"metrics,omitempty"`
	LastHeartbeatAt *time.Time                     `json:"last_heartbeat_at,omitempty"`
	CreatedAt       time.Time                      `json:"created_at"`
	Connected       bool                           `json:"connected"`
	Transport       hub.TransportKind              `json:"transport,omitempty"`
	DownstreamCount int                            `json:"downstream_count"`
	Revoked         bool                           `json:"revoked"`
}

// NodeSummary aggregates live node availability counts across all nodes.
type NodeSummary struct {
	Total     int `json:"total"`
	Online    int `json:"online"`
	Offline   int `json:"offline"`
	RelayLost int `json:"relay_lost"`
}

// NodeListResponse is returned by GET /api/v1/nodes.
type NodeListResponse struct {
	Nodes   []NodeResponse `json:"nodes"`
	Summary NodeSummary    `json:"summary"`
}

// NodeDetailResponse is returned by GET /api/v1/nodes/{id}.
type NodeDetailResponse struct {
	NodeResponse
	Node            NodeResponse   `json:"node"`
	DownstreamNodes []NodeResponse `json:"downstream_nodes"`
}

type updateNodeRequest struct {
	Name        *string   `json:"name,omitempty"`
	Tags        *[]string `json:"tags,omitempty"`
	NodeContext *string   `json:"node_context,omitempty"`
}

func (s *Server) listMergedNodes(ctx context.Context) ([]NodeResponse, error) {
	dbNodes, err := s.store.Nodes().List(ctx, store.NodeFilter{})
	if err != nil {
		return nil, err
	}

	downstreamSets := make(map[string]map[string]struct{})
	merged := make([]NodeResponse, 0, len(dbNodes))
	for _, n := range dbNodes {
		dto := s.toNodeResponse(n)
		if dto.ViaRelayNodeID != "" {
			if downstreamSets[dto.ViaRelayNodeID] == nil {
				downstreamSets[dto.ViaRelayNodeID] = make(map[string]struct{})
			}
			downstreamSets[dto.ViaRelayNodeID][dto.ID] = struct{}{}
		}
		merged = append(merged, dto)
	}

	activeUpgradesByNode := make(map[string]*NodeActiveUpgradeSummary)
	if activeUpgrades, uerr := s.store.AgentUpgrades().ListActive(ctx); uerr == nil {
		for _, u := range activeUpgrades {
			if u.NodeID == nil || *u.NodeID == "" {
				continue
			}
			var batchID string
			if u.BatchID != nil {
				batchID = *u.BatchID
			}
			activeUpgradesByNode[*u.NodeID] = &NodeActiveUpgradeSummary{
				UpgradeID:     u.ID,
				BatchID:       batchID,
				FromVersion:   u.FromVersion,
				TargetVersion: u.TargetVersion,
				Status:        u.Status,
				ProgressPct:   u.ProgressPct,
				ErrorCode:     u.ErrorCode,
				ErrorMessage:  u.ErrorMessage,
				CreatedAt:     u.CreatedAt,
			}
		}
	}

	for i := range merged {
		id := merged[i].ID
		if au, ok := activeUpgradesByNode[id]; ok {
			merged[i].ActiveUpgrade = au
		}
		set := downstreamSets[id]
		if s.hub != nil {
			for _, downID := range s.hub.DownstreamNodes(id) {
				if set == nil {
					set = make(map[string]struct{})
				}
				set[downID] = struct{}{}
			}
		}
		merged[i].DownstreamCount = len(set)
	}

	return merged, nil
}

func (s *Server) toNodeResponse(n *store.Node) NodeResponse {
	tags := parseTagsJSON(n.TagsJSON)
	metrics := parseMetricsJSON(n.MetricsJSON)
	capabilities := parseTagsJSON(n.CapabilitiesJSON)
	selfUpdate := parseSelfUpdateJSON(n.SelfUpdateJSON)

	viaRelay := ""
	if n.ViaRelayNodeID != nil {
		viaRelay = strings.TrimSpace(*n.ViaRelayNodeID)
	}

	dto := NodeResponse{
		ID:              n.ID,
		Name:            n.Name,
		Status:          n.Status,
		ConnectMode:     n.ConnectMode,
		ViaRelayNodeID:  viaRelay,
		RelayListenAddr: n.RelayListenAddr,
		InternalIP:      n.InternalIP,
		PublicIP:        n.PublicIP,
		OSInfo:          n.OSInfo,
		AgentVersion:    n.AgentVersion,
		AgentCommit:     n.AgentCommit,
		OSName:          n.OSName,
		Arch:            n.Arch,
		Capabilities:    capabilities,
		SelfUpdate:      selfUpdate,
		Tags:            tags,
		NodeContext:     n.NodeContext,
		Metrics:         metrics,
		LastHeartbeatAt: n.LastHeartbeatAt,
		CreatedAt:       n.CreatedAt,
		Revoked:         n.SecretHash == hub.RevokedSecretHash,
	}

	if s.hub != nil {
		if live, ok := s.hub.GetNodeState(n.ID); ok {
			dto.Status = live.Status
			dto.Connected = live.Connected
			dto.Transport = live.Transport
			dto.Revoked = live.Revoked || dto.Revoked
			if live.ConnectMode != "" {
				dto.ConnectMode = live.ConnectMode
			}
			if live.ViaRelayNodeID != "" {
				dto.ViaRelayNodeID = live.ViaRelayNodeID
			}
			if live.RelayListenAddr != "" {
				dto.RelayListenAddr = live.RelayListenAddr
			}
			if live.Metrics != nil {
				dto.Metrics = live.Metrics
			}
			if !live.LastHeartbeatAt.IsZero() {
				ts := live.LastHeartbeatAt
				dto.LastHeartbeatAt = &ts
			}
		}
	}

	if dto.Status == "" {
		dto.Status = store.NodeStatusOffline
	}
	return dto
}

func parseTagsJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}
	}
	var tags []string
	if err := json.Unmarshal([]byte(raw), &tags); err != nil || tags == nil {
		return []string{}
	}
	return tags
}

func parseMetricsJSON(raw string) *protocol.HeartbeatPayload {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" || raw == "null" {
		return nil
	}
	var m protocol.HeartbeatPayload
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	return &m
}

func parseSelfUpdateJSON(raw string) *protocol.SelfUpdateCapability {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" || raw == "null" {
		return nil
	}
	var cap protocol.SelfUpdateCapability
	if err := json.Unmarshal([]byte(raw), &cap); err != nil {
		return nil
	}
	return &cap
}

func normalizeTags(tags []string) []string {
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	allNodes, err := s.listMergedNodes(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list nodes")
		return
	}

	summary := NodeSummary{Total: len(allNodes)}
	for _, n := range allNodes {
		switch n.Status {
		case store.NodeStatusOnline:
			summary.Online++
		case store.NodeStatusRelayLost:
			summary.RelayLost++
		default:
			summary.Offline++
		}
	}

	q := r.URL.Query()
	statusFilter := strings.TrimSpace(q.Get("status"))
	searchFilter := strings.ToLower(strings.TrimSpace(q.Get("search")))
	tagFilter := strings.TrimSpace(q.Get("tag"))
	viaRelayFilter := strings.TrimSpace(q.Get("via_relay_node_id"))
	modeFilter := strings.TrimSpace(q.Get("connect_mode"))

	filtered := make([]NodeResponse, 0, len(allNodes))
	for _, n := range allNodes {
		if statusFilter != "" && string(n.Status) != statusFilter {
			continue
		}
		if modeFilter != "" && string(n.ConnectMode) != modeFilter {
			continue
		}
		if viaRelayFilter != "" && n.ViaRelayNodeID != viaRelayFilter {
			continue
		}
		if tagFilter != "" && !containsString(n.Tags, tagFilter) {
			continue
		}
		if searchFilter != "" {
			if !strings.Contains(strings.ToLower(n.Name), searchFilter) &&
				!strings.Contains(strings.ToLower(n.ID), searchFilter) &&
				!strings.Contains(strings.ToLower(n.InternalIP), searchFilter) &&
				!strings.Contains(strings.ToLower(n.PublicIP), searchFilter) {
				continue
			}
		}
		filtered = append(filtered, n)
	}

	writeAPIJSON(w, http.StatusOK, NodeListResponse{
		Nodes:   filtered,
		Summary: summary,
	})
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "node id is required")
		return
	}

	allNodes, err := s.listMergedNodes(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load node")
		return
	}

	var target *NodeResponse
	downstream := make([]NodeResponse, 0)
	for i := range allNodes {
		if allNodes[i].ID == id {
			cp := allNodes[i]
			target = &cp
		} else if allNodes[i].ViaRelayNodeID == id {
			downstream = append(downstream, allNodes[i])
		}
	}

	if target == nil {
		writeAPIError(w, http.StatusNotFound, "node not found")
		return
	}
	target.DownstreamCount = len(downstream)

	writeAPIJSON(w, http.StatusOK, NodeDetailResponse{
		NodeResponse:    *target,
		Node:            *target,
		DownstreamNodes: downstream,
	})
}

func (s *Server) handleUpdateNode(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "node id is required")
		return
	}

	var req updateNodeRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		writeAPIError(w, http.StatusBadRequest, "node name cannot be empty")
		return
	}
	if req.NodeContext != nil && utf8.RuneCountInString(*req.NodeContext) > ai.MaxNodeContextRunes {
		writeAPIError(w, http.StatusBadRequest, "node_context exceeds 4000 characters limit")
		return
	}

	node, err := s.store.Nodes().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "node not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load node")
		return
	}

	if req.Name != nil {
		node.Name = strings.TrimSpace(*req.Name)
	}
	if req.Tags != nil {
		cleaned := normalizeTags(*req.Tags)
		rawTags, err := json.Marshal(cleaned)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode tags")
			return
		}
		node.TagsJSON = string(rawTags)
	}
	if req.NodeContext != nil {
		node.NodeContext = *req.NodeContext
	}

	if err := s.store.Nodes().Update(r.Context(), node); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "node not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to update node")
		return
	}

	dto := s.toNodeResponse(node)
	if s.hub != nil {
		dto.DownstreamCount = len(s.hub.DownstreamNodes(node.ID))
	}
	writeAPIJSON(w, http.StatusOK, dto)
}

func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "node id is required")
		return
	}

	if _, err := s.store.Nodes().GetByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "node not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to lookup node")
		return
	}

	// H-02 deterministic node deletion sequence:
	// 1. FenceNode blocks all new triage dispatches for this node and drains any
	//    microsecond enqueue already past the check (strictly lock-free across I/O).
	// 2. CancelByNodeDetailed synchronously writes EXEC_CANCEL to all in-flight
	//    triage commands BEFORE hub.RevokeNode severs the transport connection.
	//    - If the node is already offline (hub.ErrNodeOffline), deletion proceeds.
	//    - If the node is online and EXEC_CANCEL write fails without ?force=true,
	//      unfence() immediately, do NOT call RevokeNode or delete DB, and return 502.
	//    - If ?force=true is explicitly passed, proceed and surface cancel_warnings.
	// 3. hub.RevokeNode disconnects the active agent.
	// 4. MutateGlobalNodeDeleteScope + DB delete (unfence on error so the node
	//    can resume if deletion fails).
	forceDelete := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("force")), "true")
	var (
		unfence      func()
		cancelReport triage.NodeCancelReport
	)
	if s.triageEngine != nil {
		unfence = s.triageEngine.FenceNode(id)
		cancelReport = s.triageEngine.CancelByNodeDetailed(r.Context(), id)
		if cancelReport.Undelivered > 0 {
			if !forceDelete {
				unfence()
				slog.Warn("delete node rejected: failed to confirm EXEC_CANCEL delivery on online node",
					"node_id", id,
					"delivered_cancels", cancelReport.Delivered,
					"undelivered_cancels", cancelReport.Undelivered,
					"err", cancelReport.UndeliveredErr,
				)
				writeAPIJSON(w, http.StatusBadGateway, map[string]any{
					"error_code":          "TRIAGE_CANCEL_DELIVERY_FAILED",
					"error":               "failed to deliver EXEC_CANCEL to in-flight triage commands on online node; retry or pass ?force=true to force deletion",
					"node_id":             id,
					"delivered_cancels":   cancelReport.Delivered,
					"undelivered_cancels": cancelReport.Undelivered,
					"cancel_warnings":     cancelReport.Warnings,
					"detail":              cancelReport.UndeliveredErr.Error(),
				})
				return
			}
			slog.Warn("delete node forced despite EXEC_CANCEL delivery failures",
				"node_id", id,
				"delivered_cancels", cancelReport.Delivered,
				"undelivered_cancels", cancelReport.Undelivered,
				"err", cancelReport.UndeliveredErr,
			)
		}
	}

	// Kick active agent session after in-flight triage commands received EXEC_CANCEL.
	if s.hub != nil {
		if err := s.hub.RevokeNode(r.Context(), id); err != nil && !errors.Is(err, hub.ErrNodeNotFound) {
			if unfence != nil {
				unfence()
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to disconnect active node")
			return
		}
	} else if s.registration != nil && s.registration.revoker != nil {
		if err := s.registration.revoker.RevokeNode(r.Context(), id); err != nil && !errors.Is(err, hub.ErrNodeNotFound) {
			if unfence != nil {
				unfence()
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to disconnect active node")
			return
		}
	}

	// R-09: Enumerate all affected sessions in a single atomic snapshot (ordered by
	// immutable session_id, independent of mutable updated_at) and acquire per-session
	// write barriers inside the exclusive global scope-membership lock so neither
	// concurrent session-node additions nor concurrent message updates can slip past
	// the barrier before node deletion cascades.
	listAffectedFn := func(ctx context.Context) ([]string, error) {
		return s.store.Sessions().ListIDsByNode(ctx, id)
	}

	deleteFn := func(ctx context.Context) error {
		return s.store.Nodes().Delete(ctx, id)
	}
	var delErr error
	if s.orchestrator != nil {
		delErr = s.orchestrator.MutateGlobalNodeDeleteScope(r.Context(), id, listAffectedFn, deleteFn)
	} else {
		delErr = deleteFn(r.Context())
	}
	if delErr != nil {
		if unfence != nil {
			unfence()
		}
		if errors.Is(delErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "node not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to delete node")
		return
	}

	// Node deletion cascades to cancel any pending external approvals for this node.
	// Unconditionally broadcast after releasing the global scope barrier to avoid pre-check races.
	s.broadcastExternalApprovalChanged(r.Context(), "")

	resp := map[string]any{
		"ok": true,
		"id": id,
	}
	if cancelReport.Undelivered > 0 {
		resp["forced"] = true
		resp["delivered_cancels"] = cancelReport.Delivered
		resp["undelivered_cancels"] = cancelReport.Undelivered
		resp["cancel_warnings"] = cancelReport.Warnings
	}
	writeAPIJSON(w, http.StatusOK, resp)
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}
