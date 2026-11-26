package client

import (
	"context"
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
		if resp != nil && resp.Body != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusForbidden {
				if parsed := parseHTTPError(resp.StatusCode, body); errors.Is(parsed, protocol.ErrRevoked) {
					return false, protocol.ErrRevoked
				}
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

	authData, err := c.marshalNewEnvelope(protocol.TypeAuthReq, c.buildAuthReqPayload())
	if err != nil {
		return protocol.AuthAckPayload{}, err
	}

	if err := conn.Write(authCtx, websocket.MessageText, authData); err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: write AUTH_REQ: %w", err)
	}

	msgType, data, err := conn.Read(authCtx)
	if err != nil {
		var closeErr websocket.CloseError
		if errors.As(err, &closeErr) && closeErr.Reason == string(protocol.ErrCodeRevoked) {
			return protocol.AuthAckPayload{}, protocol.ErrRevoked
		}
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: read AUTH_ACK: %w", err)
	}
	if msgType != websocket.MessageText {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: unexpected AUTH_ACK frame type %v", msgType)
	}

	env, err := protocol.UnmarshalEnvelope(data)
	if err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: decode AUTH_ACK envelope: %w", err)
	}
	if env.Type != protocol.TypeAuthAck {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: expected %s, got %s", protocol.TypeAuthAck, env.Type)
	}

	var ack protocol.AuthAckPayload
	if err := env.DecodePayload(&ack); err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: decode AUTH_ACK payload: %w", err)
	}
	if ack.IsRevoked() {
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
