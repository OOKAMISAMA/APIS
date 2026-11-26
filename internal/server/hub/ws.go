package hub

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

type wsSession struct {
	nodeID    string
	conn      *websocket.Conn
	sendCh    chan *protocol.Envelope
	done      chan struct{}
	closeOnce sync.Once
}

func newWSSession(nodeID string, conn *websocket.Conn, queueSize int) *wsSession {
	return &wsSession{
		nodeID: nodeID,
		conn:   conn,
		sendCh: make(chan *protocol.Envelope, queueSize),
		done:   make(chan struct{}),
	}
}

func (s *wsSession) close(_ websocket.StatusCode, _ string) {
	s.closeOnce.Do(func() {
		close(s.done)
		// Use CloseNow so a silent or half-open peer can never block the Hub
		// sweep loop, revocation, or shutdown for coder/websocket's 5s close handshake.
		_ = s.conn.CloseNow()
	})
}

func (s *wsSession) enqueue(env *protocol.Envelope) error {
	select {
	case <-s.done:
		return ErrNodeOffline
	default:
	}
	select {
	case s.sendCh <- env:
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

	// Step 1: Enforce AuthTimeout for the first AUTH_REQ frame.
	authCtx, authCancel := context.WithTimeout(r.Context(), h.cfg.AuthTimeout)
	msgType, data, err := conn.Read(authCtx)
	authCancel()
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	if msgType != websocket.MessageText {
		_ = conn.CloseNow()
		return
	}

	env, err := protocol.UnmarshalEnvelope(data)
	if err != nil || env.Type != protocol.TypeAuthReq {
		_ = conn.CloseNow()
		return
	}

	var authReq protocol.AuthReqPayload
	if err := env.DecodePayload(&authReq); err != nil {
		_ = conn.CloseNow()
		return
	}

	// Step 2: Authenticate against SQLite (outside all Hub locks).
	node, err := h.authenticateNodeCredentials(r.Context(), authReq.NodeID, authReq.NodeSecret)
	if err != nil {
		ackPayload := protocol.AuthAckPayload{
			OK:         false,
			ServerTime: h.cfg.Now().UnixMilli(),
		}
		if errors.Is(err, ErrNodeRevoked) {
			ackPayload.ErrorCode = protocol.ErrCodeRevoked
			ackPayload.Error = "credentials revoked"
		} else {
			ackPayload.ErrorCode = protocol.ErrCodeAuthFailed
			ackPayload.Error = "authentication failed"
		}
		h.writeSingleWSFrame(r.Context(), conn, protocol.TypeAuthAck, ackPayload)
		closeAfterAuthReject(conn, ackPayload.ErrorCode)
		return
	}

	// Step 3: Prepare wsSession and pre-enqueue AUTH_ACK so it is strictly the
	// very first outbound frame written before any concurrent EXEC_REQ.
	sess := newWSSession(node.ID, conn, h.cfg.SendQueueSize)
	ackEnv, err := protocol.NewEnvelope(newMessageID(), protocol.TypeAuthAck, h.cfg.Now().UnixMilli(), protocol.AuthAckPayload{
		OK:                   true,
		HeartbeatIntervalSec: h.heartbeatIntervalSec(),
		ServerTime:           h.cfg.Now().UnixMilli(),
	})
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	sess.sendCh <- ackEnv

	if err := h.activateAuthenticatedNode(r.Context(), node, authReq, TransportWSS, sess); err != nil {
		if errors.Is(err, ErrNodeRevoked) {
			h.writeSingleWSFrame(r.Context(), conn, protocol.TypeAuthAck, protocol.AuthAckPayload{
				OK:         false,
				ErrorCode:  protocol.ErrCodeRevoked,
				Error:      "credentials revoked",
				ServerTime: h.cfg.Now().UnixMilli(),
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
		}
	}
}

func (h *Hub) wsWriteLoop(sess *wsSession) {
	for {
		select {
		case <-sess.done:
			return
		case <-h.closedCh:
			return
		case env := <-sess.sendCh:
			data, err := protocol.MarshalEnvelope(env)
			if err != nil {
				continue
			}
			writeCtx, cancel := context.WithTimeout(h.ctx, h.cfg.WriteTimeout)
			err = sess.conn.Write(writeCtx, websocket.MessageText, data)
			cancel()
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
