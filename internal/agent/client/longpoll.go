package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

type longPollSession struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	revoked    bool
	sessionErr error
}

func newLongPollSession(parent context.Context) *longPollSession {
	ctx, cancel := context.WithCancel(parent)
	return &longPollSession{
		ctx:    ctx,
		cancel: cancel,
	}
}

func (s *longPollSession) fail(err error) {
	s.mu.Lock()
	if errors.Is(err, protocol.ErrRevoked) {
		s.revoked = true
		s.sessionErr = protocol.ErrRevoked
	} else if s.sessionErr == nil && err != nil {
		s.sessionErr = err
	}
	s.mu.Unlock()
	s.cancel()
}

func (s *longPollSession) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked {
		return protocol.ErrRevoked
	}
	return s.sessionErr
}

// pollResponse matches the Hub's GET /api/v1/agent/poll JSON wire contract.
type pollResponse struct {
	Messages []*protocol.Envelope `json:"messages"`
}

func (c *Client) runLongPollSession(ctx context.Context, backoff *Backoff) error {
	// Step A: Authenticate via POST /api/v1/agent/report with AUTH_REQ envelope.
	ack, err := c.authenticateLongPoll(ctx)
	if err != nil {
		return err
	}

	backoff.Reset()
	heartbeatInterval := c.effectiveHeartbeatInterval(ack)

	sess := newLongPollSession(ctx)
	c.setLongPollSession(sess)
	if c.cfg.OnAuthSuccess != nil {
		c.cfg.OnAuthSuccess(ack)
	}
	defer func() {
		sess.cancel()
		c.clearLongPollSession(sess)
	}()

	// Step B: Concurrently run GET /poll loop and POST /report heartbeat loop.
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		c.longPollLoop(ctx, sess)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		c.longPollHeartbeatLoop(ctx, sess, heartbeatInterval)
	}()

	wg.Wait()

	if sessErr := sess.err(); sessErr != nil {
		return sessErr
	}
	return ctx.Err()
}

func (c *Client) authenticateLongPoll(ctx context.Context) (protocol.AuthAckPayload, error) {
	authCtx, cancel := context.WithTimeout(ctx, c.cfg.AuthTimeout)
	defer cancel()

	authData, err := c.marshalNewEnvelope(protocol.TypeAuthReq, c.buildAuthReqPayload())
	if err != nil {
		return protocol.AuthAckPayload{}, err
	}

	body, err := c.postReport(authCtx, authData, nil)
	if err != nil {
		return protocol.AuthAckPayload{}, err
	}

	env, err := protocol.UnmarshalEnvelope(body)
	if err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: decode long-poll AUTH_ACK envelope: %w", err)
	}
	if env.Type != protocol.TypeAuthAck {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: expected %s, got %s", protocol.TypeAuthAck, env.Type)
	}

	var ack protocol.AuthAckPayload
	if err := env.DecodePayload(&ack); err != nil {
		return protocol.AuthAckPayload{}, fmt.Errorf("agent client: decode long-poll AUTH_ACK payload: %w", err)
	}
	if ack.IsRevoked() {
		return ack, protocol.ErrRevoked
	}
	if !ack.OK {
		return ack, fmt.Errorf("%w: %s (%s)", ErrAuthFailed, ack.Error, ack.ErrorCode)
	}
	return ack, nil
}

func (c *Client) longPollLoop(runCtx context.Context, sess *longPollSession) {
	for {
		if sess.ctx.Err() != nil {
			return
		}

		reqCtx, cancel := context.WithTimeout(sess.ctx, c.cfg.LongPollTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.pollURL, nil)
		if err != nil {
			cancel()
			sess.fail(fmt.Errorf("agent client: build poll request: %w", err))
			return
		}
		c.setAuthHeaders(req)

		resp, err := c.lpHTTPClient.Do(req)
		if err != nil {
			cancel()
			if sess.ctx.Err() != nil {
				return
			}
			sess.fail(fmt.Errorf("agent client: GET %q: %w", c.pollURL, err))
			return
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*protocol.MaxFrameBytes))
		_ = resp.Body.Close()
		cancel()

		if readErr != nil {
			if sess.ctx.Err() != nil {
				return
			}
			sess.fail(fmt.Errorf("agent client: read poll response: %w", readErr))
			return
		}

		switch resp.StatusCode {
		case http.StatusNoContent:
			// Idle timeout on server; immediately re-poll.
			continue

		case http.StatusOK:
			if len(bytes.TrimSpace(body)) == 0 {
				continue
			}
			var pr pollResponse
			if err := json.Unmarshal(body, &pr); err != nil {
				sess.fail(fmt.Errorf("agent client: decode poll response: %w", err))
				return
			}
			for _, env := range pr.Messages {
				if env == nil || !env.Type.Valid() {
					continue
				}
				c.dispatchInbound(runCtx, env)
			}

		default:
			parsedErr := parseHTTPError(resp.StatusCode, body)
			sess.fail(parsedErr)
			return
		}
	}
}

func (c *Client) longPollHeartbeatLoop(runCtx context.Context, sess *longPollSession, interval time.Duration) {
	consecutiveFailures := 0

	sendHeartbeat := func() bool {
		data, err := c.marshalNewEnvelope(protocol.TypeHeartbeat, c.buildHeartbeatPayload(runCtx))
		if err != nil {
			sess.fail(err)
			return false
		}

		hbCtx, cancel := context.WithTimeout(sess.ctx, c.cfg.ReportTimeout)
		body, err := c.postReport(hbCtx, data, sess)
		cancel()
		if err != nil {
			if errors.Is(err, protocol.ErrRevoked) || errors.Is(err, ErrAuthFailed) {
				sess.fail(err)
				return false
			}
			if sess.ctx.Err() != nil {
				return false
			}
			consecutiveFailures++
			if consecutiveFailures >= c.cfg.MaxMissedHeartbeatAcks {
				sess.fail(fmt.Errorf("agent client: long-poll heartbeat failed %d times: %w", consecutiveFailures, err))
				return false
			}
			return true
		}

		// Validate HEARTBEAT_ACK envelope when server returns a body.
		if len(bytes.TrimSpace(body)) > 0 {
			if env, err := protocol.UnmarshalEnvelope(body); err != nil {
				c.cfg.Logger.Warn("unexpected long-poll heartbeat response", "err", err)
			} else if env.Type != protocol.TypeHeartbeatAck {
				c.cfg.Logger.Warn("unexpected long-poll heartbeat envelope type", "type", env.Type)
			}
		}

		consecutiveFailures = 0
		return true
	}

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

func (c *Client) postReport(ctx context.Context, data []byte, activeSess *longPollSession) ([]byte, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, c.cfg.ReportTimeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.reportURL, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("agent client: build report request: %w", err)
	}
	c.setAuthHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.lpHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agent client: POST %q: %w", c.reportURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxFrameBytes))
	if err != nil {
		return nil, fmt.Errorf("agent client: read report response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		parsedErr := parseHTTPError(resp.StatusCode, body)
		if errors.Is(parsedErr, protocol.ErrRevoked) && activeSess != nil {
			activeSess.fail(protocol.ErrRevoked)
		}
		return nil, parsedErr
	}

	return body, nil
}

func (c *Client) setAuthHeaders(req *http.Request) {
	req.Header.Set(HeaderNodeID, c.cfg.NodeID)
	req.Header.Set(HeaderNodeSecret, c.cfg.NodeSecret)
}
