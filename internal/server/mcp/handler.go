package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// MaxRequestBodyBytes is the hard 1 MiB body limit for POST /api/v1/mcp.
	MaxRequestBodyBytes = 1 << 20
)

// Handler serves the Streamable HTTP MCP endpoint (POST /api/v1/mcp).
type Handler struct {
	service        *Service
	tokenExtractor func(ctx context.Context) (*store.ServiceToken, bool)
}

// NewHandler constructs a Streamable HTTP MCP handler backed by svc and
// tokenExtractor (which retrieves the authenticated *store.ServiceToken from
// request context).
func NewHandler(svc *Service, tokenExtractor func(ctx context.Context) (*store.ServiceToken, bool)) (*Handler, error) {
	if svc == nil {
		return nil, fmt.Errorf("new mcp handler: nil service")
	}
	if tokenExtractor == nil {
		return nil, fmt.Errorf("new mcp handler: nil token extractor")
	}
	return &Handler{
		service:        svc,
		tokenExtractor: tokenExtractor,
	}, nil
}

// ServeHTTP handles HTTP requests routed to /api/v1/mcp.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed; use POST for MCP JSON-RPC requests",
		})
		return
	}

	if !hasApplicationJSONContentType(r.Header.Get("Content-Type")) {
		writeHTTPJSON(w, http.StatusUnsupportedMediaType, map[string]string{
			"error": "Content-Type must be application/json",
		})
		return
	}

	tok, ok := h.tokenExtractor(r.Context())
	if !ok || tok == nil {
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "service token authentication is required",
		})
		return
	}

	defer r.Body.Close()
	limited := http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeHTTPJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"error": "MCP request body exceeds 1 MiB limit",
			})
			return
		}
		writeJSONRPCError(w, json.RawMessage("null"), ErrCodeParseError, "failed to read request body")
		return
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeJSONRPCError(w, json.RawMessage("null"), ErrCodeParseError, "empty JSON-RPC payload")
		return
	}
	if trimmed[0] == '[' {
		writeJSONRPCError(w, json.RawMessage("null"), ErrCodeInvalidRequest, "JSON-RPC batch requests are not supported")
		return
	}
	if trimmed[0] != '{' {
		writeJSONRPCError(w, json.RawMessage("null"), ErrCodeInvalidRequest, "JSON-RPC request must be a JSON object")
		return
	}

	var req JSONRPCRequest
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&req); err != nil {
		writeJSONRPCError(w, json.RawMessage("null"), ErrCodeParseError, "invalid JSON payload")
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeJSONRPCError(w, json.RawMessage("null"), ErrCodeParseError, "unexpected trailing content after JSON object")
		return
	}

	rawID := bytes.TrimSpace(req.ID)
	isNotification := len(rawID) == 0
	respID := rawID
	if isNotification {
		respID = json.RawMessage("null")
	}

	if req.JSONRPC != JSONRPCVersion || strings.TrimSpace(req.Method) == "" {
		writeJSONRPCError(w, respID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	// JSON-RPC notifications (omitted id, including notifications/initialized) return 202 Accepted with empty body.
	if isNotification {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		h.handleInitialize(w, respID, req.Params)

	case "notifications/initialized":
		// Even if a client sends an id by mistake, honor accepted semantics cleanly.
		writeJSONRPCResult(w, respID, map[string]any{})

	case "ping":
		writeJSONRPCResult(w, respID, map[string]any{})

	case "tools/list":
		writeJSONRPCResult(w, respID, ToolsListResult{
			Tools: VisibleToolsForToken(tok),
		})

	case "tools/call":
		h.handleToolsCall(w, r.Context(), respID, tok, req.Params)

	default:
		writeJSONRPCError(w, respID, ErrCodeMethodNotFound, fmt.Sprintf("method %q not found", req.Method))
	}
}

func (h *Handler) handleInitialize(w http.ResponseWriter, id json.RawMessage, rawParams json.RawMessage) {
	var params InitializeParams
	trimmed := bytes.TrimSpace(rawParams)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if trimmed[0] != '{' {
			writeJSONRPCError(w, id, ErrCodeInvalidParams, "initialize params must be a JSON object")
			return
		}
		if err := json.Unmarshal(trimmed, &params); err != nil {
			writeJSONRPCError(w, id, ErrCodeInvalidParams, "invalid initialize params")
			return
		}
	}

	negotiated := PreferredProtocolVersion
	if strings.TrimSpace(params.ProtocolVersion) == LegacyProtocolVersion {
		negotiated = LegacyProtocolVersion
	}

	writeJSONRPCResult(w, id, InitializeResult{
		ProtocolVersion: negotiated,
		Capabilities: ServerCapabilities{
			Tools: ToolsCapability{ListChanged: false},
		},
		ServerInfo: ServerInfo{
			Name:    ServerName,
			Version: buildinfo.Version,
		},
	})
}

func (h *Handler) handleToolsCall(
	w http.ResponseWriter,
	ctx context.Context,
	id json.RawMessage,
	tok *store.ServiceToken,
	rawParams json.RawMessage,
) {
	trimmed := bytes.TrimSpace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		writeJSONRPCError(w, id, ErrCodeInvalidParams, "tools/call params must be a JSON object")
		return
	}

	var params CallToolParams
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&params); err != nil {
		writeJSONRPCError(w, id, ErrCodeInvalidParams, "invalid tools/call params")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeJSONRPCError(w, id, ErrCodeInvalidParams, "unexpected trailing content in tools/call params")
		return
	}

	toolName := strings.TrimSpace(params.Name)
	if !isKnownToolName(toolName) {
		writeJSONRPCError(w, id, ErrCodeInvalidParams, fmt.Sprintf("unknown tool %q", toolName))
		return
	}

	res, invalidParams, err := h.invokeTool(ctx, tok, toolName, params.Arguments)
	if invalidParams {
		writeJSONRPCError(w, id, ErrCodeInvalidParams, "invalid tool arguments")
		return
	}
	if err != nil {
		var se *ServiceError
		if errors.As(err, &se) {
			errPayload := se.ToToolErrorPayload()
			rawText, mErr := json.Marshal(errPayload)
			if mErr != nil {
				writeJSONRPCError(w, id, ErrCodeInternalError, "failed to encode tool error")
				return
			}
			writeJSONRPCResult(w, id, CallToolResult{
				Content: []ToolContent{
					{Type: "text", Text: string(rawText)},
				},
				StructuredContent: errPayload,
				IsError:           true,
			})
			return
		}
		writeJSONRPCError(w, id, ErrCodeInternalError, "internal server error")
		return
	}

	rawText, mErr := json.Marshal(res)
	if mErr != nil {
		writeJSONRPCError(w, id, ErrCodeInternalError, "failed to encode tool result")
		return
	}

	writeJSONRPCResult(w, id, CallToolResult{
		Content: []ToolContent{
			{Type: "text", Text: string(rawText)},
		},
		StructuredContent: res,
		IsError:           false,
	})
}

func hasApplicationJSONContentType(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeHTTPJSON(w, http.StatusOK, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  result,
	})
}

func writeJSONRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	writeHTTPJSON(w, http.StatusOK, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
		},
	})
}

func writeHTTPJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
