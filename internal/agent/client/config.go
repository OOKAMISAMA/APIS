package client

import (
	"context"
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
const (
	HeaderNodeID     = "X-APIS-Node-ID"
	HeaderNodeSecret = "X-APIS-Node-Secret"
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
	ErrNotConnected = errors.New("agent client: not connected")
	ErrAuthFailed   = errors.New("agent client: authentication failed")
	ErrHalfOpen     = errors.New("agent client: half-open connection detected")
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

	// Required node authentication credentials.
	NodeID     string
	NodeSecret string

	// Agent metadata sent in AUTH_REQ.
	AgentVersion    string
	OSInfo          string
	Arch            string
	InternalIP      string
	ConnectMode     protocol.ConnectMode
	ViaRelayNodeID  string
	RelayListenAddr string

	// Optional outbound proxy URL (http://, https://, socks5://, socks5h://).
	ProxyURL string

	// Optional L4 blind relay address ("host:port"). When set, TCP dials go to
	// RelayViaAddr while ServerURL's hostname is preserved for TLS SNI and HTTP Host.
	RelayViaAddr string

	// Optional custom TLS config and HTTP client (primarily for tests/custom CAs).
	TLSConfig  *tls.Config
	HTTPClient *http.Client

	// Timeouts and protocol thresholds.
	DialTimeout               time.Duration
	AuthTimeout               time.Duration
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

	// Callbacks for inbound commands, telemetry, and lifecycle observation.
	OnExecReq            func(ctx context.Context, req protocol.ExecReqPayload)
	OnExecCancel         func(ctx context.Context, cancel protocol.ExecCancelPayload)
	MetricsProvider      func(ctx context.Context) Metrics
	RunningTasksProvider func(ctx context.Context) []string
	OnModeChange         func(mode TransportMode)
	OnAuthSuccess        func(ack protocol.AuthAckPayload)

	// Optional logger and clock hooks.
	Logger *slog.Logger
	Now    func() time.Time
}

func (c *Config) applyDefaultsAndValidate() (*url.URL, string, string, error) {
	if strings.TrimSpace(c.ServerURL) == "" {
		return nil, "", "", errors.New("agent client: ServerURL is required")
	}
	parsedServer, err := url.Parse(c.ServerURL)
	if err != nil {
		return nil, "", "", fmt.Errorf("agent client: invalid ServerURL %q: %w", c.ServerURL, err)
	}
	switch strings.ToLower(parsedServer.Scheme) {
	case "ws", "wss", "http", "https":
	default:
		return nil, "", "", fmt.Errorf("agent client: unsupported ServerURL scheme %q", parsedServer.Scheme)
	}
	if parsedServer.Host == "" {
		return nil, "", "", fmt.Errorf("agent client: ServerURL %q missing host", c.ServerURL)
	}
	if strings.TrimSpace(c.NodeID) == "" {
		return nil, "", "", errors.New("agent client: NodeID is required")
	}
	if strings.TrimSpace(c.NodeSecret) == "" {
		return nil, "", "", errors.New("agent client: NodeSecret is required")
	}
	if c.ProxyURL != "" && c.RelayViaAddr != "" {
		return nil, "", "", errors.New("agent client: ProxyURL and RelayViaAddr cannot both be set")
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
		return nil, "", "", fmt.Errorf("agent client: invalid ConnectMode %q", c.ConnectMode)
	}

	if c.DialTimeout <= 0 {
		c.DialTimeout = DefaultDialTimeout
	}
	if c.AuthTimeout <= 0 {
		c.AuthTimeout = time.Duration(protocol.DefaultAuthTimeoutSec) * time.Second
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
	return parsedServer, pollURL, reportURL, nil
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
		pollURL = u.String()
	}

	reportURL := reportOverride
	if reportURL == "" {
		u := base
		u.Path = reportPath
		reportURL = u.String()
	}

	return pollURL, reportURL
}
