package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// Client manages the agent's outbound connection to the APIS central server,
// supporting WSS with half-open TCP detection, exponential backoff with jitter,
// proxy/relay dialing, and automatic fallback to HTTPS long polling.
type Client struct {
	cfg          Config
	pollURL      string
	reportURL    string
	wsHTTPClient *http.Client
	lpHTTPClient *http.Client

	mu       sync.RWMutex
	mode     TransportMode
	wss      *wssSession
	longPoll *longPollSession
}

// New validates cfg and constructs a ready-to-run Client.
func New(cfg Config) (*Client, error) {
	serverURL, pollURL, reportURL, err := cfg.applyDefaultsAndValidate()
	if err != nil {
		return nil, err
	}

	wsHTTPClient, lpHTTPClient, err := buildHTTPClients(&cfg, serverURL)
	if err != nil {
		return nil, err
	}

	return &Client{
		cfg:          cfg,
		pollURL:      pollURL,
		reportURL:    reportURL,
		wsHTTPClient: wsHTTPClient,
		lpHTTPClient: lpHTTPClient,
		mode:         TransportDisconnected,
	}, nil
}

// TransportMode returns the client's current active transport mode.
func (c *Client) TransportMode() TransportMode {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mode
}

// PollURL returns the resolved HTTPS long-polling GET endpoint URL.
func (c *Client) PollURL() string {
	return c.pollURL
}

// ReportURL returns the resolved HTTPS long-polling POST endpoint URL.
func (c *Client) ReportURL() string {
	return c.reportURL
}

// Run maintains the connection to the central server until ctx is cancelled or
// the server revokes this node's credentials (returning protocol.ErrRevoked).
func (c *Client) Run(ctx context.Context) error {
	backoff := NewBackoff(
		c.cfg.BackoffBase,
		c.cfg.BackoffMax,
		c.cfg.BackoffJitterFraction,
		c.cfg.JitterRand,
	)

	consecutiveWSSFailures := 0
	useLongPoll := false

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		if !useLongPoll {
			dialFailed, err := c.runWSSSession(ctx, backoff)
			if errors.Is(err, protocol.ErrRevoked) {
				c.cfg.Logger.Error("node credentials revoked; stopping client", "node_id", c.cfg.NodeID)
				return protocol.ErrRevoked
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if dialFailed {
				consecutiveWSSFailures++
				c.cfg.Logger.Warn("WSS dial/upgrade failed",
					"node_id", c.cfg.NodeID,
					"consecutive_failures", consecutiveWSSFailures,
					"threshold", c.cfg.WSSFallbackFailureCount,
					"err", err,
				)
				if consecutiveWSSFailures >= c.cfg.WSSFallbackFailureCount {
					useLongPoll = true
					c.cfg.Logger.Warn("falling back to HTTPS long polling",
						"node_id", c.cfg.NodeID,
						"poll_url", c.pollURL,
						"report_url", c.reportURL,
					)
					continue
				}
			} else {
				consecutiveWSSFailures = 0
				c.cfg.Logger.Warn("WSS session ended; will reconnect",
					"node_id", c.cfg.NodeID,
					"err", err,
				)
			}
		} else {
			err := c.runLongPollSession(ctx, backoff)
			if errors.Is(err, protocol.ErrRevoked) {
				c.cfg.Logger.Error("node credentials revoked during long polling; stopping client", "node_id", c.cfg.NodeID)
				return protocol.ErrRevoked
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.cfg.Logger.Warn("HTTPS long polling session ended; will retry",
				"node_id", c.cfg.NodeID,
				"err", err,
			)
		}

		delay := backoff.Next()
		if !sleepWithContext(ctx, delay) {
			return ctx.Err()
		}
	}
}

// SendExecStream sends an EXEC_STREAM payload over the currently active
// transport (WSS frame or HTTPS POST /report). No mutex is held during I/O.
func (c *Client) SendExecStream(ctx context.Context, payload protocol.ExecStreamPayload) error {
	return c.sendOutbound(ctx, protocol.TypeExecStream, payload)
}

// SendExecDone sends an EXEC_DONE payload over the currently active transport
// (WSS frame or HTTPS POST /report). No mutex is held during I/O.
func (c *Client) SendExecDone(ctx context.Context, payload protocol.ExecDonePayload) error {
	return c.sendOutbound(ctx, protocol.TypeExecDone, payload)
}

func (c *Client) sendOutbound(ctx context.Context, msgType protocol.MessageType, payload any) error {
	data, err := c.marshalNewEnvelope(msgType, payload)
	if err != nil {
		return err
	}

	// Snapshot active transport state without holding any lock across I/O.
	c.mu.RLock()
	mode := c.mode
	wss := c.wss
	lp := c.longPoll
	c.mu.RUnlock()

	switch mode {
	case TransportWSS:
		if wss == nil {
			return ErrNotConnected
		}
		return wss.send(ctx, data)
	case TransportLongPoll:
		if lp == nil {
			return ErrNotConnected
		}
		_, err := c.postReport(ctx, data, lp)
		return err
	default:
		return ErrNotConnected
	}
}

func (c *Client) setWSSSession(sess *wssSession) {
	c.mu.Lock()
	changed := c.mode != TransportWSS
	c.mode = TransportWSS
	c.wss = sess
	c.longPoll = nil
	cb := c.cfg.OnModeChange
	c.mu.Unlock()

	if changed && cb != nil {
		cb(TransportWSS)
	}
}

func (c *Client) clearWSSSession(sess *wssSession) {
	c.mu.Lock()
	var changed bool
	if c.wss == sess {
		c.wss = nil
		if c.mode != TransportDisconnected {
			c.mode = TransportDisconnected
			changed = true
		}
	}
	cb := c.cfg.OnModeChange
	c.mu.Unlock()

	if changed && cb != nil {
		cb(TransportDisconnected)
	}
}

func (c *Client) setLongPollSession(sess *longPollSession) {
	c.mu.Lock()
	changed := c.mode != TransportLongPoll
	c.mode = TransportLongPoll
	c.wss = nil
	c.longPoll = sess
	cb := c.cfg.OnModeChange
	c.mu.Unlock()

	if changed && cb != nil {
		cb(TransportLongPoll)
	}
}

func (c *Client) clearLongPollSession(sess *longPollSession) {
	c.mu.Lock()
	var changed bool
	if c.longPoll == sess {
		c.longPoll = nil
		if c.mode != TransportDisconnected {
			c.mode = TransportDisconnected
			changed = true
		}
	}
	cb := c.cfg.OnModeChange
	c.mu.Unlock()

	if changed && cb != nil {
		cb(TransportDisconnected)
	}
}

func (c *Client) buildAuthReqPayload() protocol.AuthReqPayload {
	return protocol.AuthReqPayload{
		NodeID:          c.cfg.NodeID,
		NodeSecret:      c.cfg.NodeSecret,
		AgentVersion:    c.cfg.AgentVersion,
		OSInfo:          c.cfg.OSInfo,
		Arch:            c.cfg.Arch,
		InternalIP:      c.cfg.InternalIP,
		ConnectMode:     c.cfg.ConnectMode,
		ViaRelayNodeID:  c.cfg.ViaRelayNodeID,
		RelayListenAddr: c.cfg.RelayListenAddr,
	}
}

func (c *Client) buildHeartbeatPayload(ctx context.Context) protocol.HeartbeatPayload {
	var m Metrics
	if c.cfg.MetricsProvider != nil {
		m = c.cfg.MetricsProvider(ctx)
	}
	var running []string
	if c.cfg.RunningTasksProvider != nil {
		running = c.cfg.RunningTasksProvider(ctx)
	}
	if running == nil {
		running = []string{}
	}
	return protocol.HeartbeatPayload{
		CPUPct:       m.CPUPct,
		MemPct:       m.MemPct,
		DiskPct:      m.DiskPct,
		Load1m:       m.Load1m,
		UptimeSec:    m.UptimeSec,
		RunningTasks: running,
	}
}

func (c *Client) effectiveHeartbeatInterval(ack protocol.AuthAckPayload) time.Duration {
	if c.cfg.HeartbeatIntervalOverride > 0 {
		return c.cfg.HeartbeatIntervalOverride
	}
	if ack.HeartbeatIntervalSec > 0 {
		return time.Duration(ack.HeartbeatIntervalSec) * time.Second
	}
	return time.Duration(protocol.DefaultHeartbeatIntervalSec) * time.Second
}

func (c *Client) marshalNewEnvelope(msgType protocol.MessageType, payload any) ([]byte, error) {
	now := c.cfg.Now()
	env, err := protocol.NewEnvelope(newMsgID(now), msgType, now.UnixMilli(), payload)
	if err != nil {
		return nil, fmt.Errorf("agent client: create %s envelope: %w", msgType, err)
	}
	data, err := protocol.MarshalEnvelope(env)
	if err != nil {
		return nil, fmt.Errorf("agent client: marshal %s envelope: %w", msgType, err)
	}
	return data, nil
}

// dispatchInbound handles server-initiated command envelopes asynchronously
// using the client's outer Run context so in-flight commands survive transient
// transport reconnects.
func (c *Client) dispatchInbound(runCtx context.Context, env *protocol.Envelope) {
	if env == nil {
		return
	}
	switch env.Type {
	case protocol.TypeExecReq:
		var req protocol.ExecReqPayload
		if err := env.DecodePayload(&req); err != nil {
			c.cfg.Logger.Warn("failed to decode EXEC_REQ payload", "msg_id", env.MsgID, "err", err)
			return
		}
		if c.cfg.OnExecReq != nil {
			go c.cfg.OnExecReq(runCtx, req)
		}

	case protocol.TypeExecCancel:
		var cancelReq protocol.ExecCancelPayload
		if err := env.DecodePayload(&cancelReq); err != nil {
			c.cfg.Logger.Warn("failed to decode EXEC_CANCEL payload", "msg_id", env.MsgID, "err", err)
			return
		}
		if c.cfg.OnExecCancel != nil {
			go c.cfg.OnExecCancel(runCtx, cancelReq)
		}

	default:
		c.cfg.Logger.Debug("ignoring unexpected inbound message type", "type", env.Type, "msg_id", env.MsgID)
	}
}

func newMsgID(now time.Time) string {
	var b [12]byte
	ts := uint64(now.UnixMilli())
	b[0] = byte(ts >> 40)
	b[1] = byte(ts >> 32)
	b[2] = byte(ts >> 24)
	b[3] = byte(ts >> 16)
	b[4] = byte(ts >> 8)
	b[5] = byte(ts)
	_, _ = rand.Read(b[6:])
	return hex.EncodeToString(b[:])
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// httpErrorBody captures error JSON returned by Hub HTTP endpoints.
type httpErrorBody struct {
	ErrorCode protocol.ErrorCode `json:"error_code"`
	Error     string             `json:"error"`
}

func parseHTTPError(statusCode int, body []byte) error {
	if len(body) > 0 {
		var errBody httpErrorBody
		if err := json.Unmarshal(body, &errBody); err == nil {
			if errBody.ErrorCode == protocol.ErrCodeRevoked || errBody.Error == string(protocol.ErrCodeRevoked) {
				return protocol.ErrRevoked
			}
			if statusCode == http.StatusUnauthorized || errBody.ErrorCode == protocol.ErrCodeAuthFailed {
				if errBody.Error != "" {
					return fmt.Errorf("%w: %s", ErrAuthFailed, errBody.Error)
				}
				return ErrAuthFailed
			}
		}

		// Also support an AUTH_ACK envelope wrapped in a non-200 HTTP response.
		if env, err := protocol.UnmarshalEnvelope(body); err == nil && env.Type == protocol.TypeAuthAck {
			var ack protocol.AuthAckPayload
			if err := env.DecodePayload(&ack); err == nil {
				if ack.IsRevoked() {
					return protocol.ErrRevoked
				}
				if !ack.OK {
					return fmt.Errorf("%w: %s (%s)", ErrAuthFailed, ack.Error, ack.ErrorCode)
				}
			}
		}
	}

	if statusCode == http.StatusUnauthorized {
		return ErrAuthFailed
	}
	return fmt.Errorf("agent client: server returned HTTP %d", statusCode)
}
