package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const deprecatedHeaderNodeSecret = "X-APIS-Node-Secret"

type httpErrorResponse struct {
	ErrorCode protocol.ErrorCode `json:"error_code"`
	Error     string             `json:"error"`
	ServerSig string             `json:"server_sig,omitempty"`
}

type pollMessagesResponse struct {
	Messages []*protocol.Envelope `json:"messages"`
}

type longPollAuthContext struct {
	node         *store.Node
	key          [protocol.AuthKeyBytes]byte
	method       string
	path         string
	timestampStr string
	nonce        string
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeSignedJSON(w http.ResponseWriter, authCtx *longPollAuthContext, status int, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal error"}`))
		return err
	}
	proof := protocol.ComputeHTTPResponseProof(
		authCtx.key,
		authCtx.method,
		authCtx.path,
		authCtx.node.ID,
		authCtx.timestampStr,
		authCtx.nonce,
		status,
		raw,
	)
	w.Header().Set(protocol.HeaderServerProof, proof)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, writeErr := w.Write(raw)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return writeErr
}

func notifyPollOutbounds(items []pollOutbound, err error) {
	for _, item := range items {
		notifyOutbound(item.written, err)
	}
}

func deliverPollOutbounds(w http.ResponseWriter, authCtx *longPollAuthContext, items []pollOutbound) {
	msgs := make([]*protocol.Envelope, 0, len(items))
	for _, item := range items {
		msgs = append(msgs, item.env)
	}
	writeErr := writeSignedJSON(w, authCtx, http.StatusOK, pollMessagesResponse{Messages: msgs})
	notifyPollOutbounds(items, writeErr)
}

func drainUnreadPollWakeup(ch chan pollWakeup, err error) {
	select {
	case w, ok := <-ch:
		if ok && len(w.messages) > 0 {
			notifyPollOutbounds(w.messages, err)
		}
	default:
	}
}

func writeSignedNoContent(w http.ResponseWriter, authCtx *longPollAuthContext) {
	proof := protocol.ComputeHTTPResponseProof(
		authCtx.key,
		authCtx.method,
		authCtx.path,
		authCtx.node.ID,
		authCtx.timestampStr,
		authCtx.nonce,
		http.StatusNoContent,
		nil,
	)
	w.Header().Set(protocol.HeaderServerProof, proof)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) writeAuthError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrNodeRevoked):
		resp := httpErrorResponse{
			ErrorCode: protocol.ErrCodeRevoked,
			Error:     "credentials revoked",
		}
		if r != nil && r.URL != nil {
			nodeID := strings.TrimSpace(r.Header.Get(protocol.HeaderNodeID))
			tsStr := strings.TrimSpace(r.Header.Get(protocol.HeaderTimestamp))
			nonce := strings.TrimSpace(r.Header.Get(protocol.HeaderNonce))
			if sig, serr := protocol.SignHTTPRevocation(h.signingPrivKey, r.Method, r.URL.Path, nodeID, tsStr, nonce); serr == nil {
				resp.ServerSig = sig
			}
		}
		writeJSON(w, http.StatusForbidden, resp)
	case errors.Is(err, ErrQueryNotAllowed):
		writeJSON(w, http.StatusBadRequest, httpErrorResponse{
			ErrorCode: protocol.ErrCodeInvalidMessage,
			Error:     "query parameters are not permitted on signed agent endpoints",
		})
	case errors.Is(err, ErrLegacyAuthRejected):
		writeJSON(w, http.StatusUnauthorized, httpErrorResponse{
			ErrorCode: protocol.ErrCodeAuthUpgradeRequired,
			Error:     "legacy plaintext authentication rejected; upgrade agent",
		})
	case errors.Is(err, ErrClockSkew):
		writeJSON(w, http.StatusUnauthorized, httpErrorResponse{
			ErrorCode: protocol.ErrCodeClockSkew,
			Error:     "request timestamp outside allowed clock skew window",
		})
	case errors.Is(err, ErrReplayDetected):
		writeJSON(w, http.StatusUnauthorized, httpErrorResponse{
			ErrorCode: protocol.ErrCodeReplayDetected,
			Error:     "request nonce replay detected",
		})
	default:
		writeJSON(w, http.StatusUnauthorized, httpErrorResponse{
			ErrorCode: protocol.ErrCodeAuthFailed,
			Error:     "authentication failed",
		})
	}
}

// verifyHTTPRequestAuth enforces strict HMAC-SHA256 authentication, ±5m clock
// skew tolerance, and empty query string constraint without yet recording the
// nonce in the replay cache. Callers must subsequently invoke recordHTTPRequestNonce
// before performing side-effecting operations.
func (h *Hub) verifyHTTPRequestAuth(r *http.Request, body []byte) (*longPollAuthContext, time.Time, error) {
	// Reject any unsigned query string smuggling on signed agent endpoints.
	if r.URL != nil && r.URL.RawQuery != "" {
		return nil, time.Time{}, ErrQueryNotAllowed
	}

	// Explicitly reject deprecated plaintext secret header.
	if r.Header.Get(deprecatedHeaderNodeSecret) != "" {
		h.cfg.Logger.Warn("rejected deprecated plaintext X-APIS-Node-Secret header",
			"audit_event", "legacy_longpoll_auth_rejected",
			"path", r.URL.Path,
			"remote_addr", r.RemoteAddr,
		)
		return nil, time.Time{}, ErrLegacyAuthRejected
	}

	nodeID := strings.TrimSpace(r.Header.Get(protocol.HeaderNodeID))
	timestampStr := strings.TrimSpace(r.Header.Get(protocol.HeaderTimestamp))
	nonce := strings.TrimSpace(r.Header.Get(protocol.HeaderNonce))
	signature := strings.TrimSpace(r.Header.Get(protocol.HeaderSignature))

	if protocol.ValidateCanonicalField("node_id", nodeID) != nil ||
		protocol.ValidateCanonicalField("path", r.URL.Path) != nil ||
		timestampStr == "" || nonce == "" || signature == "" {
		return nil, time.Time{}, ErrAuthFailed
	}

	reqTSMs, err := strconv.ParseInt(timestampStr, 10, 64)
	if err != nil {
		return nil, time.Time{}, ErrAuthFailed
	}
	now := h.cfg.Now()
	if err := protocol.ValidateClockSkew(now.UnixMilli(), reqTSMs, h.cfg.AuthClockSkew); err != nil {
		return nil, time.Time{}, ErrClockSkew
	}
	if err := protocol.ValidateNonceHex(nonce); err != nil {
		return nil, time.Time{}, ErrAuthFailed
	}

	node, key, err := h.lookupNodeAuthKey(r.Context(), nodeID)
	if err != nil {
		return nil, time.Time{}, err
	}

	// Verify HMAC BEFORE decoding body or recording nonce so unauthenticated
	// traffic cannot trigger JSON decoding or fill replayCache.
	if !protocol.VerifyHTTPRequestSignature(key, r.Method, r.URL.Path, node.ID, timestampStr, nonce, body, signature) {
		return nil, time.Time{}, ErrAuthFailed
	}

	return &longPollAuthContext{
		node:         node,
		key:          key,
		method:       r.Method,
		path:         r.URL.Path,
		timestampStr: timestampStr,
		nonce:        strings.ToLower(nonce),
	}, now, nil
}

func (h *Hub) recordHTTPRequestNonce(authCtx *longPollAuthContext, now time.Time) error {
	if h.replayCache != nil && !h.replayCache.CheckAndRecord(authCtx.node.ID, authCtx.nonce, now) {
		h.cfg.Logger.Warn("blocked replayed LongPoll request nonce",
			"audit_event", "longpoll_nonce_replay_blocked",
			"node_id", authCtx.node.ID,
			"path", authCtx.path,
		)
		return ErrReplayDetected
	}
	return nil
}

// authenticateHTTPRequest enforces strict HMAC-SHA256 authentication, ±5m clock
// skew tolerance, empty query string constraint, and Nonce anti-replay on
// LongPoll endpoints (/api/v1/agent/report and /api/v1/agent/poll).
func (h *Hub) authenticateHTTPRequest(r *http.Request, body []byte) (*longPollAuthContext, error) {
	authCtx, now, err := h.verifyHTTPRequestAuth(r, body)
	if err != nil {
		return nil, err
	}
	if err := h.recordHTTPRequestNonce(authCtx, now); err != nil {
		return nil, err
	}
	return authCtx, nil
}

func isAllowedReportEnvelopeType(t protocol.MessageType) bool {
	switch t {
	case protocol.TypeAuthReq,
		protocol.TypeHeartbeat,
		protocol.TypeExecStream,
		protocol.TypeExecDone,
		protocol.TypeUpgradeStatus:
		return true
	default:
		return false
	}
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

	// 1. Verify HMAC & clock skew BEFORE decoding untrusted JSON.
	authCtx, now, err := h.verifyHTTPRequestAuth(r, body)
	if err != nil {
		h.writeAuthError(w, r, err)
		return
	}

	// 2. Validate bounded JSON envelope structure & supported report message type
	// BEFORE recording into replayCache so malformed payloads cannot burn quota (SEC-13).
	env, err := protocol.UnmarshalEnvelope(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, httpErrorResponse{
			ErrorCode: protocol.ErrCodeInvalidMessage,
			Error:     "invalid protocol envelope",
		})
		return
	}
	if !isAllowedReportEnvelopeType(env.Type) {
		writeJSON(w, http.StatusBadRequest, httpErrorResponse{
			ErrorCode: protocol.ErrCodeInvalidMessage,
			Error:     "unsupported message type",
		})
		return
	}

	// 3. Enforce per-node + global nonce anti-replay before mutating Hub state.
	if err := h.recordHTTPRequestNonce(authCtx, now); err != nil {
		h.writeAuthError(w, r, err)
		return
	}

	switch env.Type {
	case protocol.TypeAuthReq:
		var authReq protocol.AuthReqPayload
		if err := env.DecodePayload(&authReq); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid AUTH_REQ payload",
			})
			return
		}
		if reqNodeID := strings.TrimSpace(authReq.NodeID); reqNodeID != "" && reqNodeID != authCtx.node.ID {
			h.writeAuthError(w, r, ErrAuthFailed)
			return
		}

		var meta protocol.AgentMeta
		if authReq.AgentMeta != nil {
			meta = *authReq.AgentMeta
		}
		if err := h.activateAuthenticatedNode(r.Context(), authCtx.node, meta, TransportLongPoll, nil); err != nil {
			if errors.Is(err, ErrNodeRevoked) {
				h.writeAuthError(w, r, ErrNodeRevoked)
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
			AuthMode:             protocol.AuthModeLongPollHMACV1,
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		writeSignedJSON(w, authCtx, http.StatusOK, ackEnv)

	case protocol.TypeHeartbeat:
		var hb protocol.HeartbeatPayload
		if err := env.DecodePayload(&hb); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid HEARTBEAT payload",
			})
			return
		}
		if err := h.handleHeartbeat(r.Context(), authCtx.node.ID, hb, TransportLongPoll); err != nil {
			if errors.Is(err, ErrNodeRevoked) {
				h.writeAuthError(w, r, ErrNodeRevoked)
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
		writeSignedJSON(w, authCtx, http.StatusOK, ackEnv)

	case protocol.TypeExecStream:
		var stream protocol.ExecStreamPayload
		if err := env.DecodePayload(&stream); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid EXEC_STREAM payload",
			})
			return
		}
		h.handleExecStream(authCtx.node.ID, stream)
		writeSignedJSON(w, authCtx, http.StatusOK, map[string]bool{"ok": true})

	case protocol.TypeExecDone:
		var done protocol.ExecDonePayload
		if err := env.DecodePayload(&done); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid EXEC_DONE payload",
			})
			return
		}
		h.handleExecDone(authCtx.node.ID, done)
		writeSignedJSON(w, authCtx, http.StatusOK, map[string]bool{"ok": true})

	case protocol.TypeUpgradeStatus:
		var upgStatus protocol.UpgradeStatusPayload
		if err := env.DecodePayload(&upgStatus); err != nil {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid UPGRADE_STATUS payload",
			})
			return
		}
		if !upgStatus.Stage.Valid() || strings.TrimSpace(upgStatus.UpgradeID) == "" {
			writeJSON(w, http.StatusBadRequest, httpErrorResponse{
				ErrorCode: protocol.ErrCodeInvalidMessage,
				Error:     "invalid UPGRADE_STATUS stage or upgrade_id",
			})
			return
		}
		h.handleUpgradeStatus(authCtx.node.ID, upgStatus)
		writeSignedJSON(w, authCtx, http.StatusOK, map[string]bool{"ok": true})

	default:
		writeJSON(w, http.StatusBadRequest, httpErrorResponse{
			ErrorCode: protocol.ErrCodeInvalidMessage,
			Error:     "unsupported message type",
		})
	}
}

func (h *Hub) handlePoll(w http.ResponseWriter, r *http.Request) {
	authCtx, err := h.authenticateHTTPRequest(r, nil)
	if err != nil {
		h.writeAuthError(w, r, err)
		return
	}

	timer := time.NewTimer(h.cfg.LongPollTimeout)
	defer timer.Stop()

	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			writeSignedNoContent(w, authCtx)
			return
		}
		sess := h.ensureNodeSessionLocked(authCtx.node.ID)
		if sess.revoked {
			h.mu.Unlock()
			h.writeAuthError(w, r, ErrNodeRevoked)
			return
		}
		if sess.wsConn == nil {
			sess.transport = TransportLongPoll
		}
		if len(sess.pollQueue) > 0 {
			items := sess.pollQueue
			sess.pollQueue = nil
			h.mu.Unlock()
			deliverPollOutbounds(w, authCtx, items)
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
			h.removePollWaiter(authCtx.node.ID, waiterID)
			drainUnreadPollWakeup(waitCh, ErrNodeOffline)
			return
		case <-h.closedCh:
			h.removePollWaiter(authCtx.node.ID, waiterID)
			drainUnreadPollWakeup(waitCh, ErrHubClosed)
			writeSignedNoContent(w, authCtx)
			return
		case <-timer.C:
			h.removePollWaiter(authCtx.node.ID, waiterID)
			drainUnreadPollWakeup(waitCh, ErrCancelUndelivered)
			writeSignedNoContent(w, authCtx)
			return
		case wakeup, ok = <-waitCh:
			h.removePollWaiter(authCtx.node.ID, waiterID)
			if !ok {
				writeSignedNoContent(w, authCtx)
				return
			}
			if len(wakeup.messages) > 0 {
				deliverPollOutbounds(w, authCtx, wakeup.messages)
				return
			}
			if wakeup.revoked {
				h.writeAuthError(w, r, ErrNodeRevoked)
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
