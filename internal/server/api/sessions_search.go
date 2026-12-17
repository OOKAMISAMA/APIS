package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultSessionListLimit     = 50
	maxSessionListLimit         = 200
	defaultSessionSearchLimit   = 20
	maxSessionSearchLimit       = 50
	defaultSearchHitsPerSession = 3
	maxSearchHitsPerSession     = 10
	maxSessionSearchQueryRunes  = 200
	maxSessionSearchTerms       = 8
)

// SessionListResponse is returned by GET /api/v1/sessions (backwards-compatible with
// legacy clients that only inspect the top-level `sessions` array).
type SessionListResponse struct {
	Sessions   []SessionResponse `json:"sessions"`
	Total      int               `json:"total"`
	Limit      int               `json:"limit"`
	Offset     int               `json:"offset"`
	HasMore    bool              `json:"has_more"`
	ServerTime time.Time         `json:"server_time"`
}

// SessionSearchHitResponse is the HTTP representation of one matched item inside a session.
type SessionSearchHitResponse struct {
	MatchType       store.SearchMatchType  `json:"match_type"`
	CommandField    string                 `json:"command_field,omitempty"`
	SessionID       string                 `json:"session_id"`
	MessageID       *string                `json:"message_id"`
	ExecutionID     *string                `json:"execution_id"`
	NodeID          string                 `json:"node_id,omitempty"`
	NodeName        string                 `json:"node_name,omitempty"`
	Snippet         string                 `json:"snippet"`
	SnippetSegments []store.SnippetSegment `json:"snippet_segments"`
	CreatedAt       time.Time              `json:"created_at"`
	Score           float64                `json:"score"`
}

// SessionSearchGroupResponse aggregates search hits belonging to a single session.
type SessionSearchGroupResponse struct {
	SessionID             string                     `json:"session_id"`
	SessionTitle          string                     `json:"session_title"`
	SessionUpdatedAt      time.Time                  `json:"session_updated_at"`
	Nodes                 []SessionNodeItem          `json:"nodes"`
	PendingApprovalsCount int                        `json:"pending_approvals_count"`
	MatchCount            int                        `json:"match_count"`
	Matches               []SessionSearchHitResponse `json:"matches"`
}

// SessionSearchResponse is returned by GET /api/v1/sessions/search.
type SessionSearchResponse struct {
	Query                 string                       `json:"query"`
	Terms                 []string                     `json:"terms"`
	Sort                  store.SearchSortMode         `json:"sort"`
	IncludeCommands       bool                         `json:"include_commands"`
	IncludeOutput         bool                         `json:"include_output"`
	Items                 []SessionSearchGroupResponse `json:"items"`
	TotalSessions         int                          `json:"total_sessions"`
	TotalHits             int                          `json:"total_hits"`
	Limit                 int                          `json:"limit"`
	Offset                int                          `json:"offset"`
	HasMore               bool                         `json:"has_more"`
	CandidatesCapped      bool                         `json:"candidates_capped"`
	OutputScanTruncated   bool                         `json:"output_scan_truncated"`
	OutputScanLimitReason string                       `json:"output_scan_limit_reason,omitempty"`
	ServerTime            time.Time                    `json:"server_time"`
}

func parseStrictBoolQuery(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func (s *Server) snapshotRunningSessions() map[string]struct{} {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	out := make(map[string]struct{}, len(s.sessionRuns))
	for sid := range s.sessionRuns {
		out[sid] = struct{}{}
	}
	return out
}

func (s *Server) snapshotPendingApprovals() (map[string]int, []string) {
	counts := make(map[string]int)
	if s.orchestrator == nil {
		return counts, nil
	}
	all := s.orchestrator.ListPendingApprovals("")
	ids := make([]string, 0, len(all))
	for _, p := range all {
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" {
			continue
		}
		if counts[sid] == 0 {
			ids = append(ids, sid)
		}
		counts[sid]++
	}
	return counts, ids
}

func (s *Server) loadSessionNodeItemsBatch(
	ctx context.Context,
	sessionIDs []string,
	extraNodeIDs []string,
) (map[string][]SessionNodeItem, map[string]NodeResponse, error) {
	bindingsBySession, err := s.store.Sessions().ListNodesBySessionIDs(ctx, sessionIDs)
	if err != nil {
		return nil, nil, err
	}

	nodeIDSet := make(map[string]struct{}, len(extraNodeIDs))
	nodeIDs := make([]string, 0, len(extraNodeIDs))
	addNodeID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := nodeIDSet[id]; ok {
			return
		}
		nodeIDSet[id] = struct{}{}
		nodeIDs = append(nodeIDs, id)
	}
	for _, list := range bindingsBySession {
		for _, b := range list {
			if b != nil {
				addNodeID(b.NodeID)
			}
		}
	}
	for _, id := range extraNodeIDs {
		addNodeID(id)
	}

	nodeDTOMap := make(map[string]NodeResponse, len(nodeIDs))
	if len(nodeIDs) > 0 {
		dbNodes, err := s.store.Nodes().ListByIDs(ctx, nodeIDs)
		if err != nil {
			return nil, nil, err
		}
		for _, n := range dbNodes {
			if n == nil {
				continue
			}
			nodeDTOMap[n.ID] = s.toNodeResponse(n)
		}
	}

	itemsBySession := make(map[string][]SessionNodeItem, len(sessionIDs))
	for _, sid := range sessionIDs {
		bindings := bindingsBySession[sid]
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
			if dto, ok := nodeDTOMap[b.NodeID]; ok {
				item.Name = dto.Name
				item.Status = dto.Status
				item.ConnectMode = dto.ConnectMode
				item.ViaRelayNodeID = dto.ViaRelayNodeID
			}
			items = append(items, item)
		}
		itemsBySession[sid] = items
	}
	return itemsBySession, nodeDTOMap, nil
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	titleQuery := strings.TrimSpace(q.Get("q"))
	if utf8.RuneCountInString(titleQuery) > maxSessionSearchQueryRunes {
		writeAPIErrorCode(w, http.StatusBadRequest, "query_too_long", "search query exceeds 200 characters")
		return
	}
	if len(store.ParseSearchTerms(titleQuery)) > maxSessionSearchTerms {
		writeAPIErrorCode(w, http.StatusBadRequest, "too_many_terms", "search query contains too many terms (max 8)")
		return
	}

	limit := defaultSessionListLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_limit", "invalid limit parameter")
			return
		}
		if parsed > maxSessionListLimit {
			parsed = maxSessionListLimit
		}
		limit = parsed
	}

	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_offset", "invalid offset parameter")
			return
		}
		offset = parsed
	}

	var fromTime, toTime *time.Time
	if rawFrom := strings.TrimSpace(q.Get("from")); rawFrom != "" {
		ts, err := parseFlexibleTime(rawFrom)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_from", "invalid from timestamp")
			return
		}
		fromTime = &ts
	}
	if rawTo := strings.TrimSpace(q.Get("to")); rawTo != "" {
		ts, err := parseFlexibleTime(rawTo)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_to", "invalid to timestamp")
			return
		}
		toTime = &ts
	}
	if fromTime != nil && toTime != nil && fromTime.After(*toTime) {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_time_range", "from timestamp must not be after to timestamp")
		return
	}

	var hasPendingFilter *bool
	if rawPending := strings.TrimSpace(q.Get("has_pending_approvals")); rawPending != "" {
		val, ok := parseStrictBoolQuery(rawPending)
		if !ok {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_boolean", "invalid boolean parameter")
			return
		}
		hasPendingFilter = &val
	}

	pendingCounts, pendingIDs := s.snapshotPendingApprovals()
	runningSessions := s.snapshotRunningSessions()

	// Short-circuit when filtering for pending approvals and none exist in memory.
	if hasPendingFilter != nil && *hasPendingFilter && len(pendingIDs) == 0 {
		writeAPIJSON(w, http.StatusOK, SessionListResponse{
			Sessions:   []SessionResponse{},
			Total:      0,
			Limit:      limit,
			Offset:     offset,
			HasMore:    false,
			ServerTime: s.now(),
		})
		return
	}

	filter := store.SessionFilter{
		TitleQuery: titleQuery,
		NodeID:     strings.TrimSpace(q.Get("node_id")),
		From:       fromTime,
		To:         toTime,
		Limit:      limit,
		Offset:     offset,
	}
	if hasPendingFilter != nil {
		if *hasPendingFilter {
			filter.RequireSessionIDs = true
			filter.IncludeSessionIDs = pendingIDs
		} else if len(pendingIDs) > 0 {
			filter.ExcludeSessionIDs = pendingIDs
		}
	}

	rows, total, err := s.store.Sessions().ListFiltered(ctx, filter)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return
		}
		slog.Error("list sessions failed", "err", err)
		writeAPIErrorCode(w, http.StatusInternalServerError, "sessions_query_failed", "failed to list sessions")
		return
	}

	if len(rows) == 0 {
		writeAPIJSON(w, http.StatusOK, SessionListResponse{
			Sessions:   []SessionResponse{},
			Total:      total,
			Limit:      limit,
			Offset:     offset,
			HasMore:    offset < total,
			ServerTime: s.now(),
		})
		return
	}

	pageSessionIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row != nil && row.Session != nil {
			pageSessionIDs = append(pageSessionIDs, row.ID)
		}
	}

	nodesBySession, _, err := s.loadSessionNodeItemsBatch(ctx, pageSessionIDs, nil)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return
		}
		slog.Error("batch load session nodes failed", "err", err)
		writeAPIErrorCode(w, http.StatusInternalServerError, "sessions_query_failed", "failed to list sessions")
		return
	}

	allProviders, err := s.store.LLMProviders().List(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return
		}
		slog.Error("batch load llm providers failed", "err", err)
		writeAPIErrorCode(w, http.StatusInternalServerError, "sessions_query_failed", "failed to list sessions")
		return
	}
	providerByID := make(map[string]*store.LLMProvider, len(allProviders))
	var defaultProvider *store.LLMProvider
	for _, p := range allProviders {
		if p == nil {
			continue
		}
		providerByID[p.ID] = p
		if p.IsDefault && defaultProvider == nil {
			defaultProvider = p
		}
	}

	out := make([]SessionResponse, 0, len(rows))
	for _, row := range rows {
		if row == nil || row.Session == nil {
			continue
		}
		var prov *store.LLMProvider
		if row.LLMProviderID != nil && strings.TrimSpace(*row.LLMProviderID) != "" {
			prov = providerByID[strings.TrimSpace(*row.LLMProviderID)]
		}
		if prov == nil {
			prov = defaultProvider
		}
		_, isRunning := runningSessions[row.ID]
		out = append(out, s.buildSessionResponseFromParts(
			row.Session,
			row.PromptFrozen,
			nodesBySession[row.ID],
			pendingCounts[row.ID],
			isRunning,
			prov,
		))
	}

	writeAPIJSON(w, http.StatusOK, SessionListResponse{
		Sessions:   out,
		Total:      total,
		Limit:      limit,
		Offset:     offset,
		HasMore:    offset+len(out) < total,
		ServerTime: s.now(),
	})
}

func (s *Server) handleSearchSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	rawQuery := strings.TrimSpace(q.Get("q"))
	if rawQuery == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, "empty_query", "search query q is required")
		return
	}
	if utf8.RuneCountInString(rawQuery) > maxSessionSearchQueryRunes {
		writeAPIErrorCode(w, http.StatusBadRequest, "query_too_long", "search query exceeds 200 characters")
		return
	}
	terms := store.ParseSearchTerms(rawQuery)
	if len(terms) == 0 {
		writeAPIErrorCode(w, http.StatusBadRequest, "empty_query", "search query q is required")
		return
	}
	if len(terms) > maxSessionSearchTerms {
		writeAPIErrorCode(w, http.StatusBadRequest, "too_many_terms", "search query contains too many terms (max 8)")
		return
	}

	includeCommands := false
	if raw := strings.TrimSpace(q.Get("include_commands")); raw != "" {
		val, ok := parseStrictBoolQuery(raw)
		if !ok {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_boolean", "invalid boolean parameter")
			return
		}
		includeCommands = val
	}

	includeOutput := false
	if raw := strings.TrimSpace(q.Get("include_output")); raw != "" {
		val, ok := parseStrictBoolQuery(raw)
		if !ok {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_boolean", "invalid boolean parameter")
			return
		}
		includeOutput = val
	}

	sortMode := store.SearchSortRelevance
	if rawSort := strings.TrimSpace(q.Get("sort")); rawSort != "" {
		candidate := store.SearchSortMode(rawSort)
		if !candidate.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_sort", "sort must be relevance or updated_at")
			return
		}
		sortMode = candidate
	}

	limit := defaultSessionSearchLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_limit", "invalid limit parameter")
			return
		}
		if parsed > maxSessionSearchLimit {
			parsed = maxSessionSearchLimit
		}
		limit = parsed
	}

	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_offset", "invalid offset parameter")
			return
		}
		offset = parsed
	}

	hitsPerSession := defaultSearchHitsPerSession
	if rawHits := strings.TrimSpace(q.Get("hits_per_session")); rawHits != "" {
		parsed, err := strconv.Atoi(rawHits)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_hits_per_session", "invalid hits_per_session parameter")
			return
		}
		if parsed > maxSearchHitsPerSession {
			parsed = maxSearchHitsPerSession
		}
		hitsPerSession = parsed
	}

	var fromTime, toTime *time.Time
	if rawFrom := strings.TrimSpace(q.Get("from")); rawFrom != "" {
		ts, err := parseFlexibleTime(rawFrom)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_from", "invalid from timestamp")
			return
		}
		fromTime = &ts
	}
	if rawTo := strings.TrimSpace(q.Get("to")); rawTo != "" {
		ts, err := parseFlexibleTime(rawTo)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, "invalid_to", "invalid to timestamp")
			return
		}
		toTime = &ts
	}
	if fromTime != nil && toTime != nil && fromTime.After(*toTime) {
		writeAPIErrorCode(w, http.StatusBadRequest, "invalid_time_range", "from timestamp must not be after to timestamp")
		return
	}

	now := s.now()
	page, err := s.store.Sessions().Search(ctx, store.SessionSearchFilter{
		Query:           rawQuery,
		Terms:           terms,
		IncludeCommands: includeCommands,
		IncludeOutput:   includeOutput,
		SessionID:       strings.TrimSpace(q.Get("session_id")),
		NodeID:          strings.TrimSpace(q.Get("node_id")),
		From:            fromTime,
		To:              toTime,
		Sort:            sortMode,
		Limit:           limit,
		Offset:          offset,
		HitsPerSession:  hitsPerSession,
		Now:             now,
		SanitizeOutput:  ai.StripANSI,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return
		}
		slog.Error("search sessions failed", "err", err)
		writeAPIErrorCode(w, http.StatusInternalServerError, "sessions_query_failed", "failed to search sessions")
		return
	}

	pageSessionIDs := make([]string, 0, len(page.Items))
	extraNodeIDs := make([]string, 0)
	for _, g := range page.Items {
		pageSessionIDs = append(pageSessionIDs, g.SessionID)
		for _, h := range g.Matches {
			if h.NodeID != "" {
				extraNodeIDs = append(extraNodeIDs, h.NodeID)
			}
		}
	}

	nodesBySession, nodeDTOMap, err := s.loadSessionNodeItemsBatch(ctx, pageSessionIDs, extraNodeIDs)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return
		}
		slog.Error("batch load search result nodes failed", "err", err)
		writeAPIErrorCode(w, http.StatusInternalServerError, "sessions_query_failed", "failed to search sessions")
		return
	}
	pendingCounts, _ := s.snapshotPendingApprovals()

	respItems := make([]SessionSearchGroupResponse, 0, len(page.Items))
	for _, g := range page.Items {
		hits := make([]SessionSearchHitResponse, 0, len(g.Matches))
		for _, h := range g.Matches {
			nodeName := ""
			if h.NodeID != "" {
				if dto, ok := nodeDTOMap[h.NodeID]; ok {
					nodeName = dto.Name
				} else {
					nodeName = h.NodeID
				}
			}
			segs := h.SnippetSegments
			if segs == nil {
				segs = []store.SnippetSegment{}
			}
			hits = append(hits, SessionSearchHitResponse{
				MatchType:       h.MatchType,
				CommandField:    h.CommandField,
				SessionID:       h.SessionID,
				MessageID:       h.MessageID,
				ExecutionID:     h.ExecutionID,
				NodeID:          h.NodeID,
				NodeName:        nodeName,
				Snippet:         h.Snippet,
				SnippetSegments: segs,
				CreatedAt:       h.CreatedAt,
				Score:           h.Score,
			})
		}
		nodes := nodesBySession[g.SessionID]
		if nodes == nil {
			nodes = []SessionNodeItem{}
		}
		respItems = append(respItems, SessionSearchGroupResponse{
			SessionID:             g.SessionID,
			SessionTitle:          g.SessionTitle,
			SessionUpdatedAt:      g.SessionUpdatedAt,
			Nodes:                 nodes,
			PendingApprovalsCount: pendingCounts[g.SessionID],
			MatchCount:            g.MatchCount,
			Matches:               hits,
		})
	}

	respTerms := page.Terms
	if respTerms == nil {
		respTerms = []string{}
	}
	writeAPIJSON(w, http.StatusOK, SessionSearchResponse{
		Query:                 page.Query,
		Terms:                 respTerms,
		Sort:                  page.Sort,
		IncludeCommands:       page.IncludeCommands,
		IncludeOutput:         page.IncludeOutput,
		Items:                 respItems,
		TotalSessions:         page.TotalSessions,
		TotalHits:             page.TotalHits,
		Limit:                 page.Limit,
		Offset:                page.Offset,
		HasMore:               page.HasMore,
		CandidatesCapped:      page.CandidatesCapped,
		OutputScanTruncated:   page.OutputScanTruncated,
		OutputScanLimitReason: page.OutputScanLimitReason,
		ServerTime:            now,
	})
}
