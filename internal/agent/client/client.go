package client

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// Client manages the agent's outbound connection to the APIS central server,
// supporting WSS with half-open TCP detection, exponential backoff with jitter,
// proxy/relay dialing, and automatic fallback to HTTPS long polling.
type Client struct {
	cfg           Config
	authKey       [protocol.AuthKeyBytes]byte // K = SHA-256(node_secret); plaintext node_secret is never retained or sent
	serverPubKeys []ed25519.PublicKey         // 1..2 pinned central server Ed25519 public keys
	execReplay    *execReplayCache            // bounded anti-replay cache
	baseOrigin    string                      // trusted "https://<host>" (or "http://<host>" if insecure allowed)
	pollURL       string
	reportURL     string
	wsHTTPClient  *http.Client
	lpHTTPClient  *http.Client

	mu       sync.RWMutex
	mode     TransportMode
	wss      *wssSession
	longPoll *longPollSession
}

// New validates cfg and constructs a ready-to-run Client.
func New(cfg Config) (*Client, error) {
	serverURL, pollURL, reportURL, serverPubKeys, err := cfg.applyDefaultsAndValidate()
	if err != nil {
		return nil, err
	}

	authKey, err := protocol.DeriveAuthKey(cfg.NodeSecret)
	if err != nil {
		return nil, fmt.Errorf("agent client: derive auth key: %w", err)
	}
	// Defense in depth: scrub plaintext node_secret from Client.cfg so transport
	// layers can never accidentally serialize or leak it over the wire.
	cfg.NodeSecret = ""

	wsHTTPClient, lpHTTPClient, err := buildHTTPClients(&cfg, serverURL)
	if err != nil {
		return nil, err
	}

	httpScheme := "https"
	if strings.EqualFold(serverURL.Scheme, "ws") || strings.EqualFold(serverURL.Scheme, "http") {
		httpScheme = "http"
	}
	baseOrigin := httpScheme + "://" + serverURL.Host

	return &Client{
		cfg:           cfg,
		authKey:       authKey,
		serverPubKeys: serverPubKeys,
		execReplay:    newExecReplayCache(cfg.ExecReplayWindow, cfg.ExecReplayMaxEntries),
		baseOrigin:    baseOrigin,
		pollURL:       pollURL,
		reportURL:     reportURL,
		wsHTTPClient:  wsHTTPClient,
		lpHTTPClient:  lpHTTPClient,
		mode:          TransportDisconnected,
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
			if errors.Is(err, ErrServerAuthFailed) {
				// Server authentication failures (forged server_proof, downgrade attack,
				// or server clock skew) MUST NEVER count toward WSS->LongPoll fallback.
				consecutiveWSSFailures = 0
				c.cfg.Logger.Error("CRITICAL: WSS server authentication rejected; refusing LongPoll fallback and backing off",
					"severity", "CRITICAL",
					"audit_event", "wss_server_auth_rejected",
					"node_id", c.cfg.NodeID,
					"err", err,
				)
			} else if dialFailed {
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

// SendUpgradeStatus sends an UPGRADE_STATUS payload over the currently active
// transport (WSS frame or HTTPS POST /report). No mutex is held during I/O.
func (c *Client) SendUpgradeStatus(ctx context.Context, payload protocol.UpgradeStatusPayload) error {
	return c.sendOutbound(ctx, protocol.TypeUpgradeStatus, payload)
}

// DoSignedAgentGET executes an HMAC-SHA256 signed GET request against a
// strictly validated relative path under the pinned central server origin,
// reusing the hardened baseTransport (private CA isolation, SPKI pinning,
// L4 Relay dialing + SNI, explicit ProxyURL, no implicit env proxy, and 3xx blocking).
// Caller MUST close resp.Body when err == nil.
func (c *Client) DoSignedAgentGET(ctx context.Context, relPath string) (*http.Response, error) {
	if err := validateRelativeAgentPath(relPath); err != nil {
		return nil, err
	}
	fullURL := c.baseOrigin + relPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("agent client: build signed GET %q: %w", relPath, err)
	}
	if _, _, err := c.signHTTPRequest(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.lpHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agent client: signed GET %q: %w", relPath, err)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		c.cfg.Logger.Warn("SECURITY WARNING: blocked HTTP redirect on signed agent GET",
			"audit_event", "http_redirect_blocked",
			"node_id", c.cfg.NodeID,
			"path", relPath,
			"status_code", resp.StatusCode,
			"location", loc,
		)
		return nil, fmt.Errorf("%w: GET %q returned HTTP %d (location=%q)", ErrRedirectBlocked, relPath, resp.StatusCode, loc)
	}
	return resp, nil
}

func validateRelativeAgentPath(relPath string) error {
	if !strings.HasPrefix(relPath, "/api/v1/agent/") {
		return fmt.Errorf("%w: path %q must start with /api/v1/agent/", ErrInvalidDownloadPath, relPath)
	}
	if strings.Contains(relPath, "://") ||
		strings.Contains(relPath, "..") ||
		strings.ContainsAny(relPath, `\?#%`) {
		return fmt.Errorf("%w: disallowed characters in %q", ErrInvalidDownloadPath, relPath)
	}
	for i := 0; i < len(relPath); i++ {
		if relPath[i] <= 0x20 || relPath[i] >= 0x7f {
			return fmt.Errorf("%w: control or whitespace byte in %q", ErrInvalidDownloadPath, relPath)
		}
	}
	return nil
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

func (c *Client) buildAgentMeta() protocol.AgentMeta {
	caps := make([]string, 0, len(c.cfg.Capabilities)+1)
	hasV2 := false
	for _, capName := range c.cfg.Capabilities {
		caps = append(caps, capName)
		if capName == protocol.CapUpgradeSigV2 {
			hasV2 = true
		}
	}
	if !hasV2 {
		caps = append(caps, protocol.CapUpgradeSigV2)
	}
	var selfUpdate *protocol.SelfUpdateCapability
	if c.cfg.SelfUpdate != nil {
		cp := *c.cfg.SelfUpdate
		selfUpdate = &cp
	}
	var rolledBackID, rolledBackReason string
	if c.cfg.RollbackNoticeProvider != nil {
		rolledBackID, rolledBackReason = c.cfg.RollbackNoticeProvider()
	}
	return protocol.AgentMeta{
		AgentVersion:        c.cfg.AgentVersion,
		GitCommit:           c.cfg.GitCommit,
		OS:                  c.cfg.OS,
		OSInfo:              c.cfg.OSInfo,
		Arch:                c.cfg.Arch,
		InternalIP:          c.cfg.InternalIP,
		ConnectMode:         c.cfg.ConnectMode,
		ViaRelayNodeID:      c.cfg.ViaRelayNodeID,
		RelayListenAddr:     c.cfg.RelayListenAddr,
		Capabilities:        caps,
		SelfUpdate:          selfUpdate,
		RolledBackUpgradeID: rolledBackID,
		RolledBackReason:    rolledBackReason,
	}
}

func (c *Client) buildAuthHelloPayload(clientNonce string) protocol.AuthHelloPayload {
	meta := c.buildAgentMeta()
	var caps []string
	if len(meta.Capabilities) > 0 {
		caps = append([]string(nil), meta.Capabilities...)
	}
	return protocol.AuthHelloPayload{
		NodeID:       c.cfg.NodeID,
		ClientNonce:  clientNonce,
		AgentMeta:    meta,
		ProtocolVer:  protocol.AuthProtocolV2,
		Capabilities: caps,
	}
}

func (c *Client) buildLongPollAuthReqPayload() protocol.AuthReqPayload {
	meta := c.buildAgentMeta()
	return protocol.AuthReqPayload{
		NodeID:    c.cfg.NodeID,
		AgentMeta: &meta,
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
//
// Security invariant (P1-2): every EXEC_REQ and EXEC_CANCEL MUST pass the
// following checks in strict order before dispatching to Executor callbacks:
//  1. Ed25519 signature verification against locally pinned server_public_key(s);
//  2. IssuedAt timestamp within ±120s window (using injected c.cfg.Now());
//  3. (task_id, nonce) absent from local bounded anti-replay cache.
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
		if err := c.verifyExecReq(env.MsgID, req); err != nil {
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
		if err := c.verifyExecCancel(env.MsgID, cancelReq); err != nil {
			return
		}
		if c.cfg.OnExecCancel != nil {
			go c.cfg.OnExecCancel(runCtx, cancelReq)
		}

	case protocol.TypeUpgradeReq:
		var upgradeReq protocol.UpgradeReqPayload
		if err := env.DecodePayload(&upgradeReq); err != nil {
			c.cfg.Logger.Warn("failed to decode UPGRADE_REQ payload", "msg_id", env.MsgID, "err", err)
			return
		}
		if err := c.verifyUpgradeReq(env.MsgID, upgradeReq); err != nil {
			return
		}
		if c.cfg.OnUpgradeReq != nil {
			go c.cfg.OnUpgradeReq(runCtx, upgradeReq)
		}

	case protocol.TypeUpgradeCancel:
		var cancelReq protocol.UpgradeCancelPayload
		if err := env.DecodePayload(&cancelReq); err != nil {
			c.cfg.Logger.Warn("failed to decode UPGRADE_CANCEL payload", "msg_id", env.MsgID, "err", err)
			return
		}
		if err := c.verifyUpgradeCancel(env.MsgID, cancelReq); err != nil {
			return
		}
		if c.cfg.OnUpgradeCancel != nil {
			go c.cfg.OnUpgradeCancel(runCtx, cancelReq)
		}

	default:
		c.cfg.Logger.Debug("ignoring unexpected inbound message type", "type", env.Type, "msg_id", env.MsgID)
	}
}

func (c *Client) verifyExecReq(msgID string, req protocol.ExecReqPayload) error {
	// Step 1 (MUST run first): Ed25519 signature verification against pinned server_public_key(s).
	if err := protocol.VerifyExecReq(c.serverPubKeys, c.cfg.NodeID, req); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected EXEC_REQ with invalid or missing Ed25519 signature",
			"severity", "CRITICAL",
			"audit_event", "exec_req_signature_invalid",
			"node_id", c.cfg.NodeID,
			"task_id", req.TaskID,
			"msg_id", msgID,
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrExecSignatureInvalid, err)
	}

	// Step 2: Validate IssuedAt freshness within ±120s window using injected clock.
	now := c.cfg.Now()
	if err := protocol.ValidateClockSkew(now.UnixMilli(), req.IssuedAt, c.cfg.ExecSigWindow); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected EXEC_REQ outside allowed issued_at time window",
			"severity", "CRITICAL",
			"audit_event", "exec_req_expired_or_skewed",
			"node_id", c.cfg.NodeID,
			"task_id", req.TaskID,
			"msg_id", msgID,
			"issued_at", req.IssuedAt,
			"local_time_ms", now.UnixMilli(),
			"max_window_ms", c.cfg.ExecSigWindow.Milliseconds(),
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrExecTimestampExpired, err)
	}

	// Step 3: Check & record (task_id, nonce) in local bounded anti-replay cache.
	if c.execReplay == nil || !c.execReplay.CheckAndRecord(req.TaskID, req.Nonce, now) {
		c.cfg.Logger.Error("CRITICAL: rejected replayed EXEC_REQ (task_id, nonce) or replay cache exhausted",
			"severity", "CRITICAL",
			"audit_event", "exec_req_replay_detected",
			"node_id", c.cfg.NodeID,
			"task_id", req.TaskID,
			"msg_id", msgID,
			"nonce", req.Nonce,
		)
		return ErrExecReplayDetected
	}
	return nil
}

func (c *Client) verifyExecCancel(msgID string, cancelReq protocol.ExecCancelPayload) error {
	// Step 1 (MUST run first): Ed25519 signature verification against pinned server_public_key(s).
	if err := protocol.VerifyExecCancel(c.serverPubKeys, c.cfg.NodeID, cancelReq); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected EXEC_CANCEL with invalid or missing Ed25519 signature",
			"severity", "CRITICAL",
			"audit_event", "exec_cancel_signature_invalid",
			"node_id", c.cfg.NodeID,
			"task_id", cancelReq.TaskID,
			"msg_id", msgID,
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrExecSignatureInvalid, err)
	}

	// Step 2: Validate IssuedAt freshness within ±120s window using injected clock.
	now := c.cfg.Now()
	if err := protocol.ValidateClockSkew(now.UnixMilli(), cancelReq.IssuedAt, c.cfg.ExecSigWindow); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected EXEC_CANCEL outside allowed issued_at time window",
			"severity", "CRITICAL",
			"audit_event", "exec_cancel_expired_or_skewed",
			"node_id", c.cfg.NodeID,
			"task_id", cancelReq.TaskID,
			"msg_id", msgID,
			"issued_at", cancelReq.IssuedAt,
			"local_time_ms", now.UnixMilli(),
			"max_window_ms", c.cfg.ExecSigWindow.Milliseconds(),
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrExecTimestampExpired, err)
	}

	// Step 3: Check & record (task_id, nonce) in local bounded anti-replay cache.
	if c.execReplay == nil || !c.execReplay.CheckAndRecord(cancelReq.TaskID, cancelReq.Nonce, now) {
		c.cfg.Logger.Error("CRITICAL: rejected replayed EXEC_CANCEL (task_id, nonce) or replay cache exhausted",
			"severity", "CRITICAL",
			"audit_event", "exec_cancel_replay_detected",
			"node_id", c.cfg.NodeID,
			"task_id", cancelReq.TaskID,
			"msg_id", msgID,
			"nonce", cancelReq.Nonce,
		)
		return ErrExecReplayDetected
	}
	return nil
}

func (c *Client) verifyUpgradeReq(msgID string, req protocol.UpgradeReqPayload) error {
	// Step 1 (MUST run first): Ed25519 signature verification against pinned server_public_key(s).
	if err := protocol.VerifyUpgradeReq(c.serverPubKeys, c.cfg.NodeID, req); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected UPGRADE_REQ with invalid or missing Ed25519 signature",
			"severity", "CRITICAL",
			"audit_event", "upgrade_req_signature_invalid",
			"node_id", c.cfg.NodeID,
			"upgrade_id", req.UpgradeID,
			"msg_id", msgID,
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrUpgradeSignatureInvalid, err)
	}

	// Step 2: Validate IssuedAt freshness (±120s) and ticket expiry bounds.
	now := c.cfg.Now()
	nowMs := now.UnixMilli()
	if err := protocol.ValidateClockSkew(nowMs, req.IssuedAt, c.cfg.ExecSigWindow); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected UPGRADE_REQ outside allowed issued_at time window",
			"severity", "CRITICAL",
			"audit_event", "upgrade_req_expired_or_skewed",
			"node_id", c.cfg.NodeID,
			"upgrade_id", req.UpgradeID,
			"msg_id", msgID,
			"issued_at", req.IssuedAt,
			"local_time_ms", nowMs,
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrUpgradeTimestampExpired, err)
	}
	if req.ExpiresAt <= req.IssuedAt ||
		req.ExpiresAt-req.IssuedAt > int64(protocol.MaxUpgradeExpireSec)*1000 ||
		nowMs > req.ExpiresAt {
		c.cfg.Logger.Error("CRITICAL: rejected expired or invalid-window UPGRADE_REQ",
			"severity", "CRITICAL",
			"audit_event", "upgrade_req_expired",
			"node_id", c.cfg.NodeID,
			"upgrade_id", req.UpgradeID,
			"msg_id", msgID,
			"issued_at", req.IssuedAt,
			"expires_at", req.ExpiresAt,
			"local_time_ms", nowMs,
		)
		return ErrUpgradeTimestampExpired
	}

	// Step 3: Isolated namespace anti-replay cache ("upgrade:" + upgrade_id).
	replayKey := "upgrade:" + req.UpgradeID
	if c.execReplay == nil || !c.execReplay.CheckAndRecord(replayKey, req.Nonce, now) {
		c.cfg.Logger.Error("CRITICAL: rejected replayed UPGRADE_REQ (upgrade_id, nonce) or replay cache exhausted",
			"severity", "CRITICAL",
			"audit_event", "upgrade_req_replay_detected",
			"node_id", c.cfg.NodeID,
			"upgrade_id", req.UpgradeID,
			"msg_id", msgID,
			"nonce", req.Nonce,
		)
		return ErrUpgradeReplayDetected
	}
	return nil
}

func (c *Client) verifyUpgradeCancel(msgID string, cancelReq protocol.UpgradeCancelPayload) error {
	// Step 1: Ed25519 signature verification against pinned server_public_key(s).
	if err := protocol.VerifyUpgradeCancel(c.serverPubKeys, c.cfg.NodeID, cancelReq); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected UPGRADE_CANCEL with invalid or missing Ed25519 signature",
			"severity", "CRITICAL",
			"audit_event", "upgrade_cancel_signature_invalid",
			"node_id", c.cfg.NodeID,
			"upgrade_id", cancelReq.UpgradeID,
			"msg_id", msgID,
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrUpgradeSignatureInvalid, err)
	}

	// Step 2: IssuedAt freshness (±120s).
	now := c.cfg.Now()
	if err := protocol.ValidateClockSkew(now.UnixMilli(), cancelReq.IssuedAt, c.cfg.ExecSigWindow); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected UPGRADE_CANCEL outside allowed issued_at time window",
			"severity", "CRITICAL",
			"audit_event", "upgrade_cancel_expired_or_skewed",
			"node_id", c.cfg.NodeID,
			"upgrade_id", cancelReq.UpgradeID,
			"msg_id", msgID,
			"err", err,
		)
		return fmt.Errorf("%w: %w", ErrUpgradeTimestampExpired, err)
	}

	// Step 3: Isolated namespace anti-replay cache ("upgrade_cancel:" + upgrade_id).
	replayKey := "upgrade_cancel:" + cancelReq.UpgradeID
	if c.execReplay == nil || !c.execReplay.CheckAndRecord(replayKey, cancelReq.Nonce, now) {
		c.cfg.Logger.Error("CRITICAL: rejected replayed UPGRADE_CANCEL (upgrade_id, nonce) or replay cache exhausted",
			"severity", "CRITICAL",
			"audit_event", "upgrade_cancel_replay_detected",
			"node_id", c.cfg.NodeID,
			"upgrade_id", cancelReq.UpgradeID,
			"msg_id", msgID,
			"nonce", cancelReq.Nonce,
		)
		return ErrUpgradeReplayDetected
	}
	return nil
}

func (c *Client) verifyWSRevocation(ack protocol.AuthAckPayload, clientNonce string) error {
	if err := protocol.VerifyWSRevocation(c.serverPubKeys, c.cfg.NodeID, clientNonce, ack.ServerTime, ack.ServerSig); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected unsigned or forged WSS ERR_REVOKED notice; refusing permanent exit",
			"severity", "CRITICAL",
			"audit_event", "forged_ws_revocation_rejected",
			"node_id", c.cfg.NodeID,
			"server_url", c.cfg.ServerURL,
			"err", err,
		)
		return fmt.Errorf("%w: %w: %w", ErrServerAuthFailed, ErrRevocationSignatureInvalid, err)
	}
	localNowMs := c.cfg.Now().UnixMilli()
	if err := protocol.ValidateClockSkew(localNowMs, ack.ServerTime, c.cfg.AuthClockSkew); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected WSS ERR_REVOKED notice with stale server_time; refusing permanent exit",
			"severity", "CRITICAL",
			"audit_event", "forged_ws_revocation_clock_skew",
			"node_id", c.cfg.NodeID,
			"server_url", c.cfg.ServerURL,
			"server_time_ms", ack.ServerTime,
			"local_time_ms", localNowMs,
			"err", err,
		)
		return fmt.Errorf("%w: %w: %w", ErrServerAuthFailed, ErrRevocationSignatureInvalid, err)
	}
	return nil
}

func (c *Client) verifyHTTPRevocation(method, urlPath, reqTS, reqNonce, serverSig string) error {
	if err := protocol.VerifyHTTPRevocation(c.serverPubKeys, method, urlPath, c.cfg.NodeID, reqTS, reqNonce, serverSig); err != nil {
		c.cfg.Logger.Error("CRITICAL: rejected unsigned or forged HTTP ERR_REVOKED notice; refusing permanent exit",
			"severity", "CRITICAL",
			"audit_event", "forged_http_revocation_rejected",
			"node_id", c.cfg.NodeID,
			"method", method,
			"path", urlPath,
			"err", err,
		)
		return fmt.Errorf("%w: %w: %w", ErrServerAuthFailed, ErrRevocationSignatureInvalid, err)
	}
	return nil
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
	ServerSig string             `json:"server_sig,omitempty"`
}

func (c *Client) parseSignedHTTPError(method, urlPath, reqTS, reqNonce string, statusCode int, body []byte) error {
	if len(body) > 0 {
		var errBody httpErrorBody
		if err := json.Unmarshal(body, &errBody); err == nil {
			if errBody.ErrorCode == protocol.ErrCodeRevoked || errBody.Error == string(protocol.ErrCodeRevoked) {
				if verr := c.verifyHTTPRevocation(method, urlPath, reqTS, reqNonce, errBody.ServerSig); verr != nil {
					return verr
				}
				return protocol.ErrRevoked
			}
			if statusCode == http.StatusUnauthorized ||
				errBody.ErrorCode == protocol.ErrCodeAuthFailed ||
				errBody.ErrorCode == protocol.ErrCodeClockSkew ||
				errBody.ErrorCode == protocol.ErrCodeReplayDetected ||
				errBody.ErrorCode == protocol.ErrCodeAuthUpgradeRequired {
				if errBody.Error != "" {
					return fmt.Errorf("%w: %s (%s)", ErrAuthFailed, errBody.Error, errBody.ErrorCode)
				}
				return ErrAuthFailed
			}
		}

		// Also support an AUTH_ACK envelope wrapped in a non-200 HTTP response.
		if env, err := protocol.UnmarshalEnvelope(body); err == nil && env.Type == protocol.TypeAuthAck {
			var ack protocol.AuthAckPayload
			if err := env.DecodePayload(&ack); err == nil {
				if ack.IsRevoked() {
					if verr := c.verifyHTTPRevocation(method, urlPath, reqTS, reqNonce, ack.ServerSig); verr != nil {
						return verr
					}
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
