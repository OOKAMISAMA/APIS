package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/coder/websocket"
)

const wssSendQueueSize = 64

type wssWriteReq struct {
	ctx  context.Context
	data []byte
	err  chan error
}

type wssSession struct {
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	sendCh chan wssWriteReq

	errOnce  sync.Once
	firstErr error
}

func newWSSSession(parent context.Context, conn *websocket.Conn) *wssSession {
	ctx, cancel := context.WithCancel(parent)
	return &wssSession{
		conn:   conn,
		ctx:    ctx,
		cancel: cancel,
		sendCh: make(chan wssWriteReq, wssSendQueueSize),
	}
}

func (s *wssSession) fail(err error) {
	if err != nil {
		s.errOnce.Do(func() {
			s.firstErr = err
		})
	}
	s.cancel()
	_ = s.conn.CloseNow()
}

func (s *wssSession) err() error {
	return s.firstErr
}

func (s *wssSession) send(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.ctx.Err() != nil {
		return ErrNotConnected
	}

	req := wssWriteReq{
		ctx:  ctx,
		data: data,
		err:  make(chan error, 1),
	}

	select {
	case s.sendCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return ErrNotConnected
	}

	select {
	case err := <-req.err:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		select {
		case err := <-req.err:
			return err
		default:
			return ErrNotConnected
		}
	}
}

// runWSSSession dials WSS, performs AUTH_REQ/AUTH_ACK, and runs the active
// read/write/heartbeat loops until disconnection, half-open detection,
// revocation, or context cancellation.
//
// dialFailed is true only when TCP/TLS/HTTP Upgrade dialing itself failed
// (used to count consecutive WSS failures toward HTTPS long-polling fallback).
func (c *Client) runWSSSession(ctx context.Context, backoff *Backoff) (dialFailed bool, err error) {
	dialCtx, dialCancel := context.WithTimeout(ctx, c.cfg.DialTimeout)
	conn, resp, err := websocket.Dial(dialCtx, c.cfg.ServerURL, &websocket.DialOptions{
		HTTPClient: c.wsHTTPClient,
	})
	dialCancel()
	if err != nil {
		if resp != nil {
			var body []byte
			if resp.Body != nil {
				body, _ = io.ReadAll(io.LimitReader(resp.Body, 64*1024))
				_ = resp.Body.Close()
			}
			if resp.StatusCode == http.StatusForbidden {
				// An HTTP 403 before WebSocket upgrade cannot carry a client_nonce-bound
				// Ed25519 revocation signature. Never trigger permanent exit here.
				var errBody httpErrorBody
				if len(body) > 0 && json.Unmarshal(body, &errBody) == nil &&
					(errBody.ErrorCode == protocol.ErrCodeRevoked || errBody.Error == string(protocol.ErrCodeRevoked)) {
					c.cfg.Logger.Error("CRITICAL: rejected unsigned HTTP 403 ERR_REVOKED during WSS upgrade; refusing permanent exit",
						"severity", "CRITICAL",
						"audit_event", "unsigned_wss_http_revocation_rejected",
						"node_id", c.cfg.NodeID,
						"server_url", c.cfg.ServerURL,
					)
					return false, fmt.Errorf("%w: %w: unsigned HTTP 403 ERR_REVOKED on WSS upgrade", ErrServerAuthFailed, ErrRevocationSignatureInvalid)
				}
			}
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				loc := resp.Header.Get("Location")
				c.cfg.Logger.Warn("WSS handshake received unexpected 3xx redirect; aborting without following",
					"node_id", c.cfg.NodeID,
					"server_url", c.cfg.ServerURL,
					"status_code", resp.StatusCode,
					"location", loc,
				)
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return true, fmt.Errorf("%w: WSS dial %q returned HTTP %d (location=%q)", ErrRedirectBlocked, c.cfg.ServerURL, resp.StatusCode, loc)
			}
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return true, fmt.Errorf("agent client: dial WSS %q: %w", c.cfg.ServerURL, err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	conn.SetReadLimit(protocol.MaxFrameBytes)

	ack, err := c.authenticateWSS(ctx, conn)
	if err != nil {
		_ = conn.CloseNow()
		return false, err
	}

	backoff.Reset()
	heartbeatInterval := c.effectiveHeartbeatInterval(ack)

	sess := newWSSSession(ctx, conn)
	c.setWSSSession(sess)
	if c.cfg.OnAuthSuccess != nil {
		c.cfg.OnAuthSuccess(ack)
	}
	defer func() {
		sess.cancel()
		if ctx.Err() != nil {
			_ = conn.Close(websocket.StatusNormalClosure, "client shutdown")
		} else {
			_ = conn.CloseNow()
		}
		c.clearWSSSession(sess)
	}()

	var unacked atomic.Int32
	var wg sync.WaitGroup

	// Single-writer goroutine: serializes all WebSocket writes without holding
	// any mutex across network I/O.
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.wssWriterLoop(sess)
	}()

	// Read loop: processes HEARTBEAT_ACK and dispatches EXEC_REQ / EXEC_CANCEL.
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.wssReadLoop(ctx, sess, &unacked)
	}()

	// Heartbeat loop: sends periodic HEARTBEAT frames and detects half-open TCP.
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.wssHeartbeatLoop(ctx, sess, heartbeatInterval, &unacked)
	}()

	wg.Wait()

	if sessErr := sess.err(); sessErr != nil {
		return false, sessErr
	}
	return false, ctx.Err()
}

func (c *Client) authenticateWSS(ctx context.Context, conn *websocket.Conn) (protocol.AuthAckPayload, error) {
	authCtx, cancel := context.WithTimeout(ctx, c.cfg.AuthTimeout)
	defer cancel()

	// Step 1: Generate 32-byte random client_nonce and send AUTH_HELLO (ZERO plaintext secret).
	clientNonce, err := protocol.GenerateNonceHex()
	if err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: generate client_nonce: %w", err)
	}
	helloData, err := c.marshalNewEnvelope(protocol.TypeAuthHello, c.buildAuthHelloPayload(clientNonce))
	if err != nil {
		return protocol.AuthAckPayload{}, err
	}
	if err := conn.Write(authCtx, websocket.MessageText, helloData); err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: write AUTH_HELLO: %w", err)
	}

	// Step 2: Read server AUTH_CHALLENGE (reject AUTH_ACK ok=true downgrade attacks).
	msgType, challengeRaw, err := conn.Read(authCtx)
	if err != nil {
		var closeErr websocket.CloseError
		if errors.As(err, &closeErr) && closeErr.Reason == string(protocol.ErrCodeRevoked) {
			c.cfg.Logger.Error("CRITICAL: ignored unsigned WSS CloseReason ERR_REVOKED during handshake; backing off to verify revocation on reconnect",
				"severity", "CRITICAL",
				"audit_event", "unsigned_ws_close_revocation_ignored",
				"node_id", c.cfg.NodeID,
				"server_url", c.cfg.ServerURL,
			)
			return protocol.AuthAckPayload{}, fmt.Errorf("%w: %w: unsigned WS close reason ERR_REVOKED", ErrServerAuthFailed, ErrRevocationSignatureInvalid)
		}
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: read AUTH_CHALLENGE: %w", err)
	}
	if msgType != websocket.MessageText {
		_ = conn.CloseNow()
		c.cfg.Logger.Error("CRITICAL: unexpected non-text frame during WSS authentication handshake; disconnecting",
			"severity", "CRITICAL",
			"audit_event", "server_auth_unexpected_frame",
			"node_id", c.cfg.NodeID,
			"frame_type", msgType,
		)
		return protocol.AuthAckPayload{}, fmt.Errorf("%w: unexpected AUTH_CHALLENGE frame type %v", ErrServerAuthFailed, msgType)
	}

	challengeEnv, err := protocol.UnmarshalEnvelope(challengeRaw)
	if err != nil {
		_ = conn.CloseNow()
		c.cfg.Logger.Error("CRITICAL: malformed envelope received instead of AUTH_CHALLENGE; disconnecting",
			"severity", "CRITICAL",
			"audit_event", "server_auth_malformed_challenge",
			"node_id", c.cfg.NodeID,
			"err", err,
		)
		return protocol.AuthAckPayload{}, fmt.Errorf("%w: decode AUTH_CHALLENGE envelope: %w", ErrServerAuthFailed, err)
	}

	if challengeEnv.Type == protocol.TypeAuthAck {
		var earlyAck protocol.AuthAckPayload
		if decErr := challengeEnv.DecodePayload(&earlyAck); decErr != nil {
			_ = conn.CloseNow()
			return protocol.AuthAckPayload{}, fmt.Errorf("%w: decode early AUTH_ACK: %w", ErrServerAuthFailed, decErr)
		}
		if earlyAck.IsRevoked() {
			if verr := c.verifyWSRevocation(earlyAck, clientNonce); verr != nil {
				_ = conn.CloseNow()
				return earlyAck, verr
			}
			_ = conn.Close(websocket.StatusNormalClosure, "revoked")
			return earlyAck, protocol.ErrRevoked
		}
		if earlyAck.OK {
			_ = conn.CloseNow()
			c.cfg.Logger.Error("CRITICAL: server attempted authentication downgrade by sending AUTH_ACK ok=true without AUTH_CHALLENGE; disconnecting immediately",
				"severity", "CRITICAL",
				"audit_event", "server_auth_downgrade_attempt",
				"node_id", c.cfg.NodeID,
				"server_url", c.cfg.ServerURL,
			)
			return earlyAck, fmt.Errorf("%w: server sent AUTH_ACK ok=true without AUTH_CHALLENGE", ErrServerAuthFailed)
		}
		return earlyAck, fmt.Errorf("%w: %s (%s)", ErrAuthFailed, earlyAck.Error, earlyAck.ErrorCode)
	}

	if challengeEnv.Type != protocol.TypeAuthChallenge {
		_ = conn.CloseNow()
		c.cfg.Logger.Error("CRITICAL: unexpected message type instead of AUTH_CHALLENGE; suspected unauthorized server; disconnecting immediately",
			"severity", "CRITICAL",
			"audit_event", "server_auth_unexpected_frame",
			"node_id", c.cfg.NodeID,
			"server_url", c.cfg.ServerURL,
			"got_type", challengeEnv.Type,
		)
		return protocol.AuthAckPayload{}, fmt.Errorf("%w: expected %s, got %s", ErrServerAuthFailed, protocol.TypeAuthChallenge, challengeEnv.Type)
	}

	var challenge protocol.AuthChallengePayload
	if err := challengeEnv.DecodePayload(&challenge); err != nil {
		_ = conn.CloseNow()
		c.cfg.Logger.Error("CRITICAL: failed to decode AUTH_CHALLENGE payload; disconnecting immediately",
			"severity", "CRITICAL",
			"audit_event", "server_auth_malformed_challenge",
			"node_id", c.cfg.NodeID,
			"err", err,
		)
		return protocol.AuthAckPayload{}, fmt.Errorf("%w: decode AUTH_CHALLENGE payload: %w", ErrServerAuthFailed, err)
	}

	// Step 3: Validate server_nonce, ±5m clock skew, and server_proof (constant-time).
	if err := protocol.ValidateNonceHex(challenge.ServerNonce); err != nil {
		_ = conn.CloseNow()
		c.cfg.Logger.Error("CRITICAL: invalid server_nonce in AUTH_CHALLENGE; disconnecting immediately",
			"severity", "CRITICAL",
			"audit_event", "server_auth_invalid_nonce",
			"node_id", c.cfg.NodeID,
			"server_url", c.cfg.ServerURL,
		)
		return protocol.AuthAckPayload{}, fmt.Errorf("%w: invalid server_nonce: %w", ErrServerAuthFailed, err)
	}

	localNowMs := c.cfg.Now().UnixMilli()
	if err := protocol.ValidateClockSkew(localNowMs, challenge.ServerTime, c.cfg.AuthClockSkew); err != nil {
		_ = conn.CloseNow()
		c.cfg.Logger.Error("CRITICAL: AUTH_CHALLENGE server_time exceeds allowed clock skew; disconnecting immediately",
			"severity", "CRITICAL",
			"audit_event", "server_auth_clock_skew",
			"node_id", c.cfg.NodeID,
			"server_url", c.cfg.ServerURL,
			"local_time_ms", localNowMs,
			"server_time_ms", challenge.ServerTime,
			"max_skew_ms", c.cfg.AuthClockSkew.Milliseconds(),
		)
		return protocol.AuthAckPayload{}, fmt.Errorf("%w: %w: %w", ErrServerAuthFailed, ErrClockSkew, err)
	}

	if !protocol.VerifyServerProof(c.authKey, c.cfg.NodeID, clientNonce, challenge.ServerNonce, challenge.ServerTime, challenge.ServerProof) {
		_ = conn.CloseNow()
		c.cfg.Logger.Error("CRITICAL: server_proof verification failed; suspected unauthorized central server; disconnecting immediately",
			"severity", "CRITICAL",
			"audit_event", "server_proof_mismatch",
			"node_id", c.cfg.NodeID,
			"server_url", c.cfg.ServerURL,
		)
		return protocol.AuthAckPayload{}, fmt.Errorf("%w: server_proof mismatch", ErrServerAuthFailed)
	}

	// Step 4: Server identity cryptographically verified; compute and send client_proof.
	clientProof := protocol.ComputeClientProof(c.authKey, c.cfg.NodeID, clientNonce, challenge.ServerNonce, challenge.ServerTime)
	authReqData, err := c.marshalNewEnvelope(protocol.TypeAuthReq, protocol.AuthReqPayload{
		NodeID:      c.cfg.NodeID,
		ClientProof: clientProof,
	})
	if err != nil {
		return protocol.AuthAckPayload{}, err
	}
	if err := conn.Write(authCtx, websocket.MessageText, authReqData); err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: write AUTH_REQ: %w", err)
	}

	// Step 5: Read terminal AUTH_ACK.
	msgType, ackRaw, err := conn.Read(authCtx)
	if err != nil {
		var closeErr websocket.CloseError
		if errors.As(err, &closeErr) && closeErr.Reason == string(protocol.ErrCodeRevoked) {
			c.cfg.Logger.Error("CRITICAL: ignored unsigned WSS CloseReason ERR_REVOKED awaiting AUTH_ACK; backing off to verify revocation on reconnect",
				"severity", "CRITICAL",
				"audit_event", "unsigned_ws_close_revocation_ignored",
				"node_id", c.cfg.NodeID,
				"server_url", c.cfg.ServerURL,
			)
			return protocol.AuthAckPayload{}, fmt.Errorf("%w: %w: unsigned WS close reason ERR_REVOKED", ErrServerAuthFailed, ErrRevocationSignatureInvalid)
		}
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: read AUTH_ACK: %w", err)
	}
	if msgType != websocket.MessageText {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: unexpected AUTH_ACK frame type %v", msgType)
	}

	ackEnv, err := protocol.UnmarshalEnvelope(ackRaw)
	if err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: decode AUTH_ACK envelope: %w", err)
	}
	if ackEnv.Type != protocol.TypeAuthAck {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: expected %s, got %s", protocol.TypeAuthAck, ackEnv.Type)
	}

	var ack protocol.AuthAckPayload
	if err := ackEnv.DecodePayload(&ack); err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: decode AUTH_ACK payload: %w", err)
	}
	if ack.IsRevoked() {
		if verr := c.verifyWSRevocation(ack, clientNonce); verr != nil {
			_ = conn.CloseNow()
			return ack, verr
		}
		_ = conn.Close(websocket.StatusNormalClosure, "revoked")
		return ack, protocol.ErrRevoked
	}
	if !ack.OK {
		return ack, fmt.Errorf("%w: %s (%s)", ErrAuthFailed, ack.Error, ack.ErrorCode)
	}
	return ack, nil
}

func (c *Client) wssWriterLoop(sess *wssSession) {
	for {
		select {
		case <-sess.ctx.Done():
			return
		case req := <-sess.sendCh:
			if err := req.ctx.Err(); err != nil {
				req.err <- err
				continue
			}

			writeCtx, cancelWrite := context.WithCancel(sess.ctx)
			stopAfter := context.AfterFunc(req.ctx, cancelWrite)
			err := sess.conn.Write(writeCtx, websocket.MessageText, req.data)
			stopAfter()
			cancelWrite()

			req.err <- err
			if err != nil {
				sess.fail(fmt.Errorf("agent client: write WSS frame: %w", err))
				return
			}
		}
	}
}

func (c *Client) wssReadLoop(runCtx context.Context, sess *wssSession, unacked *atomic.Int32) {
	for {
		msgType, data, err := sess.conn.Read(sess.ctx)
		if err != nil {
			if sess.ctx.Err() == nil {
				var closeErr websocket.CloseError
				if errors.As(err, &closeErr) && closeErr.Reason == string(protocol.ErrCodeRevoked) {
					c.cfg.Logger.Error("CRITICAL: ignored unsigned WSS CloseReason ERR_REVOKED on active session; will reconnect to verify signed revocation",
						"severity", "CRITICAL",
						"audit_event", "unsigned_ws_close_revocation_ignored",
						"node_id", c.cfg.NodeID,
						"server_url", c.cfg.ServerURL,
					)
				}
				sess.fail(fmt.Errorf("agent client: read WSS frame: %w", err))
			}
			return
		}
		if msgType != websocket.MessageText {
			c.cfg.Logger.Warn("ignoring non-text WSS frame", "frame_type", msgType)
			continue
		}

		env, err := protocol.UnmarshalEnvelope(data)
		if err != nil {
			c.cfg.Logger.Warn("failed to unmarshal inbound WSS envelope", "err", err)
			continue
		}

		if env.Type == protocol.TypeHeartbeatAck {
			unacked.Store(0)
			continue
		}

		c.dispatchInbound(runCtx, env)
	}
}

func (c *Client) wssHeartbeatLoop(runCtx context.Context, sess *wssSession, interval time.Duration, unacked *atomic.Int32) {
	sendHeartbeat := func() bool {
		if int(unacked.Load()) >= c.cfg.MaxMissedHeartbeatAcks {
			c.cfg.Logger.Warn("half-open WSS connection detected; closing",
				"node_id", c.cfg.NodeID,
				"missed_acks", unacked.Load(),
			)
			sess.fail(ErrHalfOpen)
			return false
		}

		data, err := c.marshalNewEnvelope(protocol.TypeHeartbeat, c.buildHeartbeatPayload(runCtx))
		if err != nil {
			sess.fail(err)
			return false
		}

		unacked.Add(1)
		writeCtx, cancel := context.WithTimeout(sess.ctx, interval)
		err = sess.send(writeCtx, data)
		cancel()
		if err != nil {
			if sess.ctx.Err() == nil {
				sess.fail(fmt.Errorf("agent client: send HEARTBEAT: %w", err))
			}
			return false
		}
		return true
	}

	// Send an initial heartbeat immediately after auth so the server receives
	// current running_tasks (critical for mid-command reconnect grace periods)
	// and initial metrics without waiting a full interval.
	if !sendHeartbeat() {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-sess.ctx.Done():
			return
		case <-ticker.C:
			if !sendHeartbeat() {
				return
			}
		}
	}
}
