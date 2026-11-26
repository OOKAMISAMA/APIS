package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

type httpErrorResponse struct {
	ErrorCode protocol.ErrorCode `json:"error_code"`
	Error     string             `json:"error"`
}

type pollMessagesResponse struct {
	Messages []*protocol.Envelope `json:"messages"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNodeRevoked) {
		writeJSON(w, http.StatusForbidden, httpErrorResponse{
			ErrorCode: protocol.ErrCodeRevoked,
			Error:     "credentials revoked",
		})
		return
	}
	writeJSON(w, http.StatusUnauthorized, httpErrorResponse{
		ErrorCode: protocol.ErrCodeAuthFailed,
		Error:     "authentication failed",
	})
}

func (h *Hub) handleReport(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	limited := io.LimitReader(r.Body, protocol.MaxFrameBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, httpErrorResponse{
			ErrorCode: protocol.ErrCodeInvalidMessage,
			Error:     "failed to read request body",
		})
		return
	}
	if len(body) > protocol.MaxFrameBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, httpErrorResponse{
			ErrorCode: protocol.ErrCodeFrameTooLarge,
			Error:     "frame exceeds max size",
		})
		return
	}

	env, err := protocol.UnmarshalEnvelope(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, httpErrorResponse{
			ErrorCode: protocol.ErrCodeInvalidMessage,
			Error:     "invalid protocol envelope",
		})
		return
	}

	headerNodeID := strings.TrimSpace(r.Header.Get(HeaderNodeID))
	headerNodeSecret := r.Header.Get(HeaderNodeSecret)

	// Special handling for AUTH_REQ: accept credentials from headers or AUTH_REQ payload.
	if env.Type == protocol.TypeAuthReq {
		var authReq protocol.AuthReqPayload
		if err := env.DecodePayload(&authReq); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid AUTH_REQ payload",
			})
			return
		}
		nodeID := headerNodeID
		nodeSecret := headerNodeSecret
		if nodeID == "" {
			nodeID = strings.TrimSpace(authReq.NodeID)
		} else if authReq.NodeID != "" && strings.TrimSpace(authReq.NodeID) != nodeID {
			writeAuthError(w, ErrAuthFailed)
			return
		}
		if nodeSecret == "" {
			nodeSecret = authReq.NodeSecret
		}

		node, err := h.authenticateNodeCredentials(r.Context(), nodeID, nodeSecret)
		if err != nil {
			writeAuthError(w, err)
			return
		}
		if err := h.activateAuthenticatedNode(r.Context(), node, authReq, TransportLongPoll, nil); err != nil {
			if errors.Is(err, ErrNodeRevoked) {
				writeAuthError(w, ErrNodeRevoked)
				return
			}
			writeJSON(w, http.StatusInternalServerError, httpErrorResponse{
				ErrorCode: protocol.ErrCodeAuthFailed,
				Error:     "failed to activate node session",
			})
			return
		}

		ackEnv, err := protocol.NewEnvelope(newMessageID(), protocol.TypeAuthAck, h.cfg.Now().UnixMilli(), protocol.AuthAckPayload{
			OK:                   true,
			HeartbeatIntervalSec: h.heartbeatIntervalSec(),
			ServerTime:           h.cfg.Now().UnixMilli(),
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		writeJSON(w, http.StatusOK, ackEnv)
		return
	}

	// All other report types strictly require X-APIS-Node-ID and X-APIS-Node-Secret headers.
	node, err := h.authenticateNodeCredentials(r.Context(), headerNodeID, headerNodeSecret)
	if err != nil {
		writeAuthError(w, err)
		return
	}

	switch env.Type {
	case protocol.TypeHeartbeat:
		var hb protocol.HeartbeatPayload
		if err := env.DecodePayload(&hb); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid HEARTBEAT payload",
			})
			return
		}
		if err := h.handleHeartbeat(r.Context(), node.ID, hb, TransportLongPoll); err != nil {
			if errors.Is(err, ErrNodeRevoked) {
				writeAuthError(w, ErrNodeRevoked)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "heartbeat processing failed"})
			return
		}
		ackEnv, err := protocol.NewEnvelope(newMessageID(), protocol.TypeHeartbeatAck, h.cfg.Now().UnixMilli(), protocol.HeartbeatAckPayload{
			ServerTime: h.cfg.Now().UnixMilli(),
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		writeJSON(w, http.StatusOK, ackEnv)

	case protocol.TypeExecStream:
		var stream protocol.ExecStreamPayload
		if err := env.DecodePayload(&stream); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid EXEC_STREAM payload",
			})
			return
		}
		h.handleExecStream(node.ID, stream)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case protocol.TypeExecDone:
		var done protocol.ExecDonePayload
		if err := env.DecodePayload(&done); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid EXEC_DONE payload",
			})
			return
		}
		h.handleExecDone(node.ID, done)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	default:
		writeJSON(w, http.StatusBadRequest, httpErrorResponse{
			ErrorCode: protocol.ErrCodeInvalidMessage,
			Error:     "unsupported message type",
		})
	}
}

func (h *Hub) handlePoll(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.Header.Get(HeaderNodeID))
	nodeSecret := r.Header.Get(HeaderNodeSecret)

	node, err := h.authenticateNodeCredentials(r.Context(), nodeID, nodeSecret)
	if err != nil {
		writeAuthError(w, err)
		return
	}

	timer := time.NewTimer(h.cfg.LongPollTimeout)
	defer timer.Stop()

	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		sess := h.ensureNodeSessionLocked(node.ID)
		if sess.revoked {
			h.mu.Unlock()
			writeAuthError(w, ErrNodeRevoked)
			return
		}
		if sess.wsConn == nil {
			sess.transport = TransportLongPoll
		}
		if len(sess.pollQueue) > 0 {
			msgs := sess.pollQueue
			sess.pollQueue = nil
			h.mu.Unlock()
			writeJSON(w, http.StatusOK, pollMessagesResponse{Messages: msgs})
			return
		}

		h.nextWaiterID++
		waiterID := h.nextWaiterID
		waitCh := make(chan pollWakeup, 1)
		sess.pollWaiters[waiterID] = waitCh
		h.mu.Unlock()

		var wakeup pollWakeup
		var ok bool
		select {
		case <-r.Context().Done():
			h.removePollWaiter(node.ID, waiterID)
			return
		case <-h.closedCh:
			h.removePollWaiter(node.ID, waiterID)
			w.WriteHeader(http.StatusNoContent)
			return
		case <-timer.C:
			h.removePollWaiter(node.ID, waiterID)
			w.WriteHeader(http.StatusNoContent)
			return
		case wakeup, ok = <-waitCh:
			h.removePollWaiter(node.ID, waiterID)
			if !ok {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if wakeup.revoked {
				writeAuthError(w, ErrNodeRevoked)
				return
			}
			// Loop around to drain pollQueue (or keep waiting if another poller drained it).
		}
	}
}

func (h *Hub) removePollWaiter(nodeID string, waiterID uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sess, ok := h.nodes[nodeID]; ok {
		delete(sess.pollWaiters, waiterID)
	}
}
