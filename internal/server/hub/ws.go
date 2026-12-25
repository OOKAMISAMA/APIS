package hub

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

type wsOutbound struct {
	env     *protocol.Envelope
	written chan error // optional buffered(1) channel notified once conn.Write completes or session closes
}

type wsSession struct {
	nodeID    string
	conn      *websocket.Conn
	sendCh    chan wsOutbound
	done      chan struct{}
	closeOnce sync.Once
}

func newWSSession(nodeID string, conn *websocket.Conn, queueSize int) *wsSession {
	return &wsSession{
		nodeID: nodeID,
		conn:   conn,
		sendCh: make(chan wsOutbound, queueSize),
		done:   make(chan struct{}),
	}
}

func notifyOutbound(ch chan error, err error) {
	if ch == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
}

func (s *wsSession) drainOutbound(err error) {
	for {
		select {
		case item := <-s.sendCh:
			notifyOutbound(item.written, err)
		default:
			return
		}
	}
}

func (s *wsSession) close(_ websocket.StatusCode, _ string) {
	s.closeOnce.Do(func() {
		close(s.done)
		// Use CloseNow so a silent or half-open peer can never block the Hub
		// sweep loop, revocation, or shutdown for coder/websocket's 5s close handshake.
		_ = s.conn.CloseNow()
		// Drain any queued outbound items awaiting write confirmation so callers
		// unblock promptly with ErrNodeOffline.
		s.drainOutbound(ErrNodeOffline)
	})
}

func (s *wsSession) enqueue(env *protocol.Envelope) error {
	return s.enqueueWithAck(env, nil)
}

func (s *wsSession) enqueueWithAck(env *protocol.Envelope, written chan error) error {
	select {
	case <-s.done:
		return ErrNodeOffline
	default:
	}
	item := wsOutbound{env: env, written: written}
	select {
	case s.sendCh <- item:
		return nil
	case <-s.done:
		return ErrNodeOffline
	default:
		return ErrSendQueueFull
	}
}

func (h *Hub) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(protocol.MaxFrameBytes)

	// Enforce a single AuthTimeout deadline across the entire mutual handshake:
	// AUTH_HELLO -> AUTH_CHALLENGE -> AUTH_REQ -> AUTH_ACK.
	authCtx, authCancel := context.WithTimeout(r.Context(), h.cfg.AuthTimeout)
	defer authCancel()

	// Step 1: Read first frame (MUST be AUTH_HELLO; legacy plaintext AUTH_REQ is rejected).
	msgType, data, err := conn.Read(authCtx)
	if err != nil || msgType != websocket.MessageText {
		_ = conn.CloseNow()
		return
	}

	env, err := protocol.UnmarshalEnvelope(data)
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	if env.Type == protocol.TypeAuthReq {
		h.cfg.Logger.Warn("rejected legacy plaintext AUTH_REQ first frame on WSS",
			"audit_event", "legacy_wss_auth_rejected",
			"remote_addr", r.RemoteAddr,
		)
		h.writeSingleWSFrame(authCtx, conn, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         false,
			ErrorCode:  protocol.ErrCodeAuthUpgradeRequired,
			Error:      "challenge-response authentication required",
			ServerTime: h.cfg.Now().UnixMilli(),
		})
		closeAfterAuthReject(conn, protocol.ErrCodeAuthUpgradeRequired)
		return
	}
	if env.Type != protocol.TypeAuthHello {
		_ = conn.CloseNow()
		return
	}

	var hello protocol.AuthHelloPayload
	if err := env.DecodePayload(&hello); err != nil {
		_ = conn.CloseNow()
		return
	}
	hello.NodeID = strings.TrimSpace(hello.NodeID)
	if protocol.ValidateCanonicalField("node_id", hello.NodeID) != nil || protocol.ValidateNonceHex(hello.ClientNonce) != nil {
		h.writeSingleWSFrame(authCtx, conn, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         false,
			ErrorCode:  protocol.ErrCodeAuthFailed,
			Error:      "authentication failed",
			ServerTime: h.cfg.Now().UnixMilli(),
		})
		closeAfterAuthReject(conn, protocol.ErrCodeAuthFailed)
		return
	}

	// Step 2: Lookup node key K = decodeHex(nodes.secret_hash) outside Hub locks.
	node, authKey, err := h.lookupNodeAuthKey(authCtx, hello.NodeID)
	if err != nil {
		serverTime := h.cfg.Now().UnixMilli()
		ackPayload := protocol.AuthAckPayload{
			OK:         false,
			ServerTime: serverTime,
		}
		if errors.Is(err, ErrNodeRevoked) {
			ackPayload.ErrorCode = protocol.ErrCodeRevoked
			ackPayload.Error = "credentials revoked"
			if sig, serr := protocol.SignWSRevocation(h.signingPrivKey, hello.NodeID, hello.ClientNonce, serverTime); serr == nil {
				ackPayload.ServerSig = sig
			}
		} else {
			ackPayload.ErrorCode = protocol.ErrCodeAuthFailed
			ackPayload.Error = "authentication failed"
		}
		h.writeSingleWSFrame(authCtx, conn, protocol.TypeAuthAck, ackPayload)
		closeAfterAuthReject(conn, ackPayload.ErrorCode)
		return
	}

	// Step 3: Generate server_nonce + server_time and send AUTH_CHALLENGE with server_proof.
	serverNonce, err := protocol.GenerateNonceHex()
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	serverTime := h.cfg.Now().UnixMilli()
	serverProof := protocol.ComputeServerProof(authKey, node.ID, hello.ClientNonce, serverNonce, serverTime)

	challengeEnv, err := protocol.NewEnvelope(newMessageID(), protocol.TypeAuthChallenge, serverTime, protocol.AuthChallengePayload{
		ServerNonce: serverNonce,
		ServerTime:  serverTime,
		ServerProof: serverProof,
	})
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	challengeData, err := protocol.MarshalEnvelope(challengeEnv)
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	if err := conn.Write(authCtx, websocket.MessageText, challengeData); err != nil {
		_ = conn.CloseNow()
		return
	}

	// Step 4: Read AUTH_REQ and verify client_proof in constant time.
	msgType, reqData, err := conn.Read(authCtx)
	if err != nil || msgType != websocket.MessageText {
		_ = conn.CloseNow()
		return
	}
	reqEnv, err := protocol.UnmarshalEnvelope(reqData)
	if err != nil || reqEnv.Type != protocol.TypeAuthReq {
		_ = conn.CloseNow()
		return
	}
	var authReq protocol.AuthReqPayload
	if err := reqEnv.DecodePayload(&authReq); err != nil {
		_ = conn.CloseNow()
		return
	}
	if strings.TrimSpace(authReq.NodeID) != node.ID ||
		!protocol.VerifyClientProof(authKey, node.ID, hello.ClientNonce, serverNonce, serverTime, authReq.ClientProof) {
		h.writeSingleWSFrame(authCtx, conn, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         false,
			ErrorCode:  protocol.ErrCodeAuthFailed,
			Error:      "authentication failed",
			ServerTime: h.cfg.Now().UnixMilli(),
		})
		closeAfterAuthReject(conn, protocol.ErrCodeAuthFailed)
		return
	}
	authCancel()

	// Step 5: Prepare wsSession and pre-enqueue AUTH_ACK so it is strictly the
	// very first outbound frame written before any concurrent EXEC_REQ.
	sess := newWSSession(node.ID, conn, h.cfg.SendQueueSize)
	ackEnv, err := protocol.NewEnvelope(newMessageID(), protocol.TypeAuthAck, h.cfg.Now().UnixMilli(), protocol.AuthAckPayload{
		OK:                   true,
		HeartbeatIntervalSec: h.heartbeatIntervalSec(),
		ServerTime:           h.cfg.Now().UnixMilli(),
		AuthMode:             protocol.AuthModeChallengeV1,
	})
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	sess.sendCh <- wsOutbound{env: ackEnv}

	meta := hello.AgentMeta
	if len(meta.Capabilities) == 0 && len(hello.Capabilities) > 0 {
		meta.Capabilities = append([]string(nil), hello.Capabilities...)
	}
	if err := h.activateAuthenticatedNode(r.Context(), node, meta, TransportWSS, sess); err != nil {
		if errors.Is(err, ErrNodeRevoked) {
			revokeTime := h.cfg.Now().UnixMilli()
			revokeSig, _ := protocol.SignWSRevocation(h.signingPrivKey, node.ID, hello.ClientNonce, revokeTime)
			h.writeSingleWSFrame(r.Context(), conn, protocol.TypeAuthAck, protocol.AuthAckPayload{
				OK:         false,
				ErrorCode:  protocol.ErrCodeRevoked,
				Error:      "credentials revoked",
				ServerTime: revokeTime,
				ServerSig:  revokeSig,
			})
			closeAfterAuthReject(conn, protocol.ErrCodeRevoked)
			return
		}
		_ = conn.CloseNow()
		return
	}

	var writeWG sync.WaitGroup
	writeWG.Add(1)
	go func() {
		defer writeWG.Done()
		h.wsWriteLoop(sess)
	}()

	defer func() {
		sess.close(websocket.StatusNormalClosure, "connection closed")
		writeWG.Wait()
		h.handleWSDisconnect(node.ID, sess)
	}()

	// Step 4: Read loop for HEARTBEAT, EXEC_STREAM, and EXEC_DONE.
	for {
		mt, frame, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if mt != websocket.MessageText {
			continue
		}

		inEnv, err := protocol.UnmarshalEnvelope(frame)
		if err != nil {
			continue
		}

		switch inEnv.Type {
		case protocol.TypeHeartbeat:
			var hb protocol.HeartbeatPayload
			if err := inEnv.DecodePayload(&hb); err != nil {
				continue
			}
			if err := h.handleHeartbeat(r.Context(), node.ID, hb, TransportWSS); err != nil {
				if errors.Is(err, ErrNodeRevoked) {
					return
				}
				continue
			}
			ack, err := protocol.NewEnvelope(newMessageID(), protocol.TypeHeartbeatAck, h.cfg.Now().UnixMilli(), protocol.HeartbeatAckPayload{
				ServerTime: h.cfg.Now().UnixMilli(),
			})
			if err == nil {
				_ = sess.enqueue(ack)
			}

		case protocol.TypeExecStream:
			var stream protocol.ExecStreamPayload
			if err := inEnv.DecodePayload(&stream); err != nil {
				continue
			}
			h.handleExecStream(node.ID, stream)

		case protocol.TypeExecDone:
			var done protocol.ExecDonePayload
			if err := inEnv.DecodePayload(&done); err != nil {
				continue
			}
			h.handleExecDone(node.ID, done)

		case protocol.TypeUpgradeStatus:
			var upgStatus protocol.UpgradeStatusPayload
			if err := inEnv.DecodePayload(&upgStatus); err != nil {
				continue
			}
			h.handleUpgradeStatus(node.ID, upgStatus)
		}
	}
}

func (h *Hub) wsWriteLoop(sess *wsSession) {
	defer sess.drainOutbound(ErrNodeOffline)
	for {
		select {
		case <-sess.done:
			return
		case <-h.closedCh:
			return
		case item := <-sess.sendCh:
			data, err := protocol.MarshalEnvelope(item.env)
			if err != nil {
				notifyOutbound(item.written, err)
				continue
			}
			writeCtx, cancel := context.WithTimeout(h.ctx, h.cfg.WriteTimeout)
			err = sess.conn.Write(writeCtx, websocket.MessageText, data)
			cancel()
			notifyOutbound(item.written, err)
			if err != nil {
				sess.close(websocket.StatusGoingAway, "write failed")
				return
			}
		}
	}
}

func (h *Hub) writeSingleWSFrame(ctx context.Context, conn *websocket.Conn, msgType protocol.MessageType, payload any) {
	env, err := protocol.NewEnvelope(newMessageID(), msgType, h.cfg.Now().UnixMilli(), payload)
	if err != nil {
		return
	}
	data, err := protocol.MarshalEnvelope(env)
	if err != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, h.cfg.WriteTimeout)
	defer cancel()
	_ = conn.Write(writeCtx, websocket.MessageText, data)
}

func closeAfterAuthReject(conn *websocket.Conn, code protocol.ErrorCode) {
	if err := conn.Close(websocket.StatusPolicyViolation, string(code)); err != nil {
		_ = conn.CloseNow()
	}
}
