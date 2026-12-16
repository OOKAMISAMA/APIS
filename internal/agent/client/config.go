package client

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// TransportMode describes the client's current active transport state.
type TransportMode string

const (
	TransportDisconnected TransportMode = "disconnected"
	TransportWSS          TransportMode = "wss"
	TransportLongPoll     TransportMode = "long_poll"
)

// Standard authentication headers used for HTTPS long polling endpoints.
// Aliased from internal/protocol (Single Source of Truth). Plaintext
// X-APIS-Node-Secret is permanently abolished.
const (
	HeaderNodeID      = protocol.HeaderNodeID
	HeaderTimestamp   = protocol.HeaderTimestamp
	HeaderNonce       = protocol.HeaderNonce
	HeaderSignature   = protocol.HeaderSignature
	HeaderServerProof = protocol.HeaderServerProof
)

// Default client timing and backoff settings.
const (
	DefaultDialTimeout           = 10 * time.Second
	DefaultBackoffBase           = 1 * time.Second
	DefaultBackoffMax            = 30 * time.Second
	DefaultBackoffJitterFraction = 0.20
	DefaultLongPollHTTPTimeout   = (protocol.LongPollTimeoutSec + 10) * time.Second
	DefaultReportTimeout         = 10 * time.Second
)

// Sentinel errors returned by Client methods.
var (
	ErrNotConnected               = errors.New("agent client: not connected")
	ErrAuthFailed                 = errors.New("agent client: authentication failed")
	ErrServerAuthFailed           = errors.New("agent client: server authentication proof verification failed")
	ErrClockSkew                  = errors.New("agent client: server clock skew exceeds allowed tolerance")
	ErrHalfOpen                   = errors.New("agent client: half-open connection detected")
	ErrInsecureTransport          = errors.New("agent client: insecure plaintext transport scheme rejected")
	ErrRedirectBlocked            = errors.New("agent client: HTTP redirect blocked")
	ErrMissingServerPublicKey     = errors.New("agent client: auth.server_public_key is required")
	ErrInvalidServerPublicKey     = errors.New("agent client: invalid auth.server_public_key")
	ErrExecSignatureInvalid       = errors.New("agent client: command Ed25519 signature verification failed")
	ErrExecTimestampExpired       = errors.New("agent client: command issued_at outside allowed window")
	ErrExecReplayDetected         = errors.New("agent client: command (task_id, nonce) replay detected")
	ErrUpgradeSignatureInvalid    = errors.New("agent client: upgrade Ed25519 signature verification failed")
	ErrUpgradeTimestampExpired    = errors.New("agent client: upgrade timestamp outside allowed window or expired")
	ErrUpgradeReplayDetected      = errors.New("agent client: upgrade (upgrade_id, nonce) replay detected")
	ErrInvalidDownloadPath        = errors.New("agent client: invalid relative download path")
	ErrRevocationSignatureInvalid = errors.New("agent client: revocation Ed25519 signature verification failed")
)

// Metrics holds host resource utilization reported in HEARTBEAT envelopes.
type Metrics struct {
	CPUPct    float64
	MemPct    float64
	DiskPct   float64
	Load1m    float64
	UptimeSec int64
}

// Config configures a Client instance.
type Config struct {
	// Required server WebSocket endpoint (e.g. "wss://apis.example.com/api/v1/agent/ws").
	ServerURL string

	// Optional explicit overrides for HTTPS long polling endpoints. When empty,
	// they are derived from ServerURL (wss->https, ws->http, trailing /ws -> /poll, /report).
	PollURL   string
	ReportURL string

	// Required node authentication credentials and pinned central server Ed25519
	// public keys (1..2 keys to support seamless key rotation).
	NodeID           string
	NodeSecret       string
	ServerPublicKeys []string

	// Agent metadata sent in AUTH_HELLO (WSS) and AUTH_REQ (LongPoll).
	AgentVersion    string
	GitCommit       string
	OS              string
	OSInfo          string
	Arch            string
	InternalIP      string
	ConnectMode     protocol.ConnectMode
	ViaRelayNodeID  string
	RelayListenAddr string
	Capabilities    []string
	SelfUpdate      *protocol.SelfUpdateCapability

	// Optional outbound proxy URL (http://, https://, socks5://, socks5h://).
	ProxyURL string

	// Optional L4 blind relay address ("host:port"). When set, TCP dials go to
	// RelayViaAddr while ServerURL's hostname is preserved for TLS SNI and HTTP Host.
	RelayViaAddr string

	// Optional custom TLS config and HTTP client (primarily for tests/custom CAs).
	TLSConfig  *tls.Config
	HTTPClient *http.Client

	// AllowInsecureTransport explicitly permits plaintext ws:// and http://
	// transport schemes. Defaults to false (only wss:// and https:// are allowed).
	AllowInsecureTransport bool

	// Timeouts and protocol thresholds.
	DialTimeout               time.Duration
	AuthTimeout               time.Duration
	AuthClockSkew             time.Duration
	ExecSigWindow             time.Duration
	ExecReplayWindow          time.Duration
	ExecReplayMaxEntries      int
	HeartbeatIntervalOverride time.Duration
	MaxMissedHeartbeatAcks    int
	WSSFallbackFailureCount   int
	LongPollTimeout           time.Duration
	ReportTimeout             time.Duration

	// Backoff configuration (default 1s -> 2s -> 4s -> 8s -> 16s -> 30s with ±20% jitter).
	BackoffBase           time.Duration
	BackoffMax            time.Duration
	BackoffJitterFraction float64
	// JitterRand optionally supplies a random float64 in [0.0, 1.0) for deterministic tests.
	JitterRand func() float64

	// Callbacks for inbound commands, upgrades, telemetry, and lifecycle observation.
	OnExecReq              func(ctx context.Context, req protocol.ExecReqPayload)
	OnExecCancel           func(ctx context.Context, cancel protocol.ExecCancelPayload)
	OnUpgradeReq           func(ctx context.Context, req protocol.UpgradeReqPayload)
	OnUpgradeCancel        func(ctx context.Context, cancel protocol.UpgradeCancelPayload)
	RollbackNoticeProvider func() (upgradeID, reason string)
	MetricsProvider        func(ctx context.Context) Metrics
	RunningTasksProvider   func(ctx context.Context) []string
	OnModeChange           func(mode TransportMode)
	OnAuthSuccess          func(ack protocol.AuthAckPayload)

	// Optional logger and clock hooks.
	Logger *slog.Logger
	Now    func() time.Time
}

func (c *Config) applyDefaultsAndValidate() (*url.URL, string, string, []ed25519.PublicKey, error) {
	if strings.TrimSpace(c.ServerURL) == "" {
		return nil, "", "", nil, errors.New("agent client: ServerURL is required")
	}
	parsedServer, err := url.Parse(c.ServerURL)
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("agent client: invalid ServerURL %q: %w", c.ServerURL, err)
	}
	switch strings.ToLower(parsedServer.Scheme) {
	case "wss", "https":
	case "ws", "http":
		if !c.AllowInsecureTransport {
			return nil, "", "", nil, fmt.Errorf("%w: ServerURL %q uses plaintext scheme %q (use wss:// or https://, or explicitly enable AllowInsecureTransport)", ErrInsecureTransport, c.ServerURL, parsedServer.Scheme)
		}
	default:
		return nil, "", "", nil, fmt.Errorf("agent client: unsupported ServerURL scheme %q", parsedServer.Scheme)
	}
	if parsedServer.Host == "" {
		return nil, "", "", nil, fmt.Errorf("agent client: ServerURL %q missing host", c.ServerURL)
	}
	c.NodeID = strings.TrimSpace(c.NodeID)
	if c.NodeID == "" {
		return nil, "", "", nil, errors.New("agent client: NodeID is required")
	}
	if err := protocol.ValidateCanonicalField("node_id", c.NodeID); err != nil {
		return nil, "", "", nil, fmt.Errorf("agent client: invalid NodeID %q: %w", c.NodeID, err)
	}
	if strings.TrimSpace(c.NodeSecret) == "" {
		return nil, "", "", nil, errors.New("agent client: NodeSecret is required")
	}
	if len(c.ServerPublicKeys) == 0 {
		return nil, "", "", nil, fmt.Errorf("%w: configure 1-%d pinned Ed25519 public keys", ErrMissingServerPublicKey, protocol.MaxServerPublicKeys)
	}
	serverPubKeys, err := protocol.ParseServerPublicKeys(c.ServerPublicKeys)
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("%w: %w", ErrInvalidServerPublicKey, err)
	}
	if c.ProxyURL != "" && c.RelayViaAddr != "" {
		return nil, "", "", nil, errors.New("agent client: ProxyURL and RelayViaAddr cannot both be set")
	}

	if c.ConnectMode == "" {
		switch {
		case c.RelayViaAddr != "" || c.ViaRelayNodeID != "":
			c.ConnectMode = protocol.ConnectModeRelay
		case c.ProxyURL != "":
			c.ConnectMode = protocol.ConnectModeProxy
		default:
			c.ConnectMode = protocol.ConnectModeDirect
		}
	} else if !c.ConnectMode.Valid() {
		return nil, "", "", nil, fmt.Errorf("agent client: invalid ConnectMode %q", c.ConnectMode)
	}

	if c.DialTimeout <= 0 {
		c.DialTimeout = DefaultDialTimeout
	}
	if c.AuthTimeout <= 0 {
		c.AuthTimeout = time.Duration(protocol.DefaultAuthTimeoutSec) * time.Second
	}
	if c.AuthClockSkew <= 0 {
		c.AuthClockSkew = time.Duration(protocol.AuthClockSkewSec) * time.Second
	}
	if c.ExecSigWindow <= 0 {
		c.ExecSigWindow = time.Duration(protocol.ExecSigClockSkewSec) * time.Second
	}
	if c.ExecReplayWindow <= 0 {
		c.ExecReplayWindow = time.Duration(protocol.ExecReplayWindowSec) * time.Second
	}
	if minReplay := 2 * c.ExecSigWindow; c.ExecReplayWindow < minReplay {
		c.ExecReplayWindow = minReplay
	}
	if c.ExecReplayMaxEntries <= 0 {
		c.ExecReplayMaxEntries = defaultExecReplayMaxEntries
	}
	if c.MaxMissedHeartbeatAcks <= 0 {
		c.MaxMissedHeartbeatAcks = protocol.MaxMissedHeartbeatAcks
	}
	if c.WSSFallbackFailureCount <= 0 {
		c.WSSFallbackFailureCount = protocol.WSSFallbackFailureCount
	}
	if c.LongPollTimeout <= 0 {
		c.LongPollTimeout = DefaultLongPollHTTPTimeout
	}
	if c.ReportTimeout <= 0 {
		c.ReportTimeout = DefaultReportTimeout
	}
	if c.BackoffBase <= 0 {
		c.BackoffBase = DefaultBackoffBase
	}
	if c.BackoffMax <= 0 {
		c.BackoffMax = DefaultBackoffMax
	}
	if c.BackoffMax < c.BackoffBase {
		c.BackoffMax = c.BackoffBase
	}
	if c.BackoffJitterFraction <= 0 {
		c.BackoffJitterFraction = DefaultBackoffJitterFraction
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if c.Now == nil {
		c.Now = time.Now
	}

	pollURL, reportURL := deriveLongPollURLs(parsedServer, c.PollURL, c.ReportURL)
	if err := validateLongPollURL("PollURL", pollURL, c.AllowInsecureTransport); err != nil {
		return nil, "", "", nil, err
	}
	if err := validateLongPollURL("ReportURL", reportURL, c.AllowInsecureTransport); err != nil {
		return nil, "", "", nil, err
	}
	return parsedServer, pollURL, reportURL, serverPubKeys, nil
}

func validateLongPollURL(fieldName, rawURL string, allowInsecure bool) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("agent client: invalid %s %q: %w", fieldName, rawURL, err)
	}
	if parsed.Host == "" {
		return fmt.Errorf("agent client: %s %q missing host", fieldName, rawURL)
	}
	if parsed.RawQuery != "" {
		return fmt.Errorf("agent client: %s %q must not contain query parameters", fieldName, rawURL)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return nil
	case "http":
		if !allowInsecure {
			return fmt.Errorf("%w: %s %q uses plaintext scheme %q (use https://, or explicitly enable AllowInsecureTransport)", ErrInsecureTransport, fieldName, rawURL, parsed.Scheme)
		}
		return nil
	default:
		return fmt.Errorf("agent client: unsupported %s scheme %q", fieldName, parsed.Scheme)
	}
}

func deriveLongPollURLs(serverURL *url.URL, pollOverride, reportOverride string) (string, string) {
	base := *serverURL
	switch strings.ToLower(base.Scheme) {
	case "wss":
		base.Scheme = "https"
	case "ws":
		base.Scheme = "http"
	}

	trimmedPath := strings.TrimSuffix(base.Path, "/")
	var pollPath, reportPath string
	switch {
	case strings.HasSuffix(trimmedPath, "/ws"):
		prefix := strings.TrimSuffix(trimmedPath, "/ws")
		pollPath = prefix + "/poll"
		reportPath = prefix + "/report"
	case trimmedPath == "":
		pollPath = "/api/v1/agent/poll"
		reportPath = "/api/v1/agent/report"
	default:
		pollPath = trimmedPath + "/poll"
		reportPath = trimmedPath + "/report"
	}

	pollURL := pollOverride
	if pollURL == "" {
		u := base
		u.Path = pollPath
		u.RawQuery = ""
		pollURL = u.String()
	}

	reportURL := reportOverride
	if reportURL == "" {
		u := base
		u.Path = reportPath
		u.RawQuery = ""
		reportURL = u.String()
	}

	return pollURL, reportURL
}
