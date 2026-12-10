package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultAuditLimit = 50
	maxAuditLimit     = 200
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

	filter := store.AuditFilter{
		SessionID:    strings.TrimSpace(q.Get("session_id")),
		NodeID:       strings.TrimSpace(q.Get("node_id")),
		RiskLevel:    store.RiskLevel(strings.TrimSpace(q.Get("risk_level"))),
		TriggerType:  store.TriggerType(strings.TrimSpace(q.Get("trigger_type"))),
		Status:       strings.TrimSpace(q.Get("status")),
		CommandQuery: strings.TrimSpace(q.Get("q")),
		From:         fromTime,
		To:           toTime,
		Limit:        limit,
		Offset:       offset,
	}

	execs, err := s.store.CommandExecutions().ListAudit(r.Context(), filter)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to query audit logs")
		return
	}

	now := s.now()
	writeAPIJSON(w, http.StatusOK, AuditListResponse{
		Items:      toExecutionResponsesAt(execs, now),
		Limit:      limit,
		Offset:     offset,
		ServerTime: now,
	})
}

func (s *Server) handleGetAudit(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "audit id is required")
		return
	}

	execRec, err := s.store.CommandExecutions().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "audit record not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load audit record")
		return
	}

	writeAPIJSON(w, http.StatusOK, toExecutionResponseAt(execRec, s.now()))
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
