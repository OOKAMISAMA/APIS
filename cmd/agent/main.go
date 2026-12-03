// Command agent is the entry point for the APIS managed node agent.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/agent/executor"
	"github.com/OOKAMISAMA/APIS/internal/agent/relay"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// defaultAgentVersion can be overridden at build time via:
// -ldflags="-X main.defaultAgentVersion=v1.0.0"
var defaultAgentVersion = "1.0.0"

// errSPKIPinMismatch is returned when none of the verified peer leaf or
// intermediate CA certificates match the configured tls.server_spki_sha256 pins.
var errSPKIPinMismatch = errors.New("agent tls: server certificate SPKI SHA-256 pin mismatch")

type agentRunOptions struct {
	ConfigPath             string
	ConfigFlagExplicit     bool
	AllowInsecureTransport bool
	AllowEnvOverride       bool
}

func main() {
	var (
		configPath             = flag.String("config", defaultAgentConfigPath, "Path to apis-agent config.yaml")
		logLevel               = flag.String("log-level", envOrDefault("APIS_LOG_LEVEL", "info"), "Log level (debug, info, warn, error)")
		allowInsecureTransport = flag.Bool("allow-insecure-transport", false, "Allow plaintext ws:// and http:// server URLs (INSECURE: testing/local dev only)")
		allowEnvOverride       = flag.Bool("allow-env-override", false, "Allow APIS_AGENT_CONFIG/APIS_SERVER_URL/APIS_SERVER_ADDR/APIS_CA_FILE/APIS_RELAY_VIA_ADDR env vars to override config.yaml (INSECURE: testing/container dev only)")
	)
	flag.Parse()

	configFlagExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			configFlagExplicit = true
		}
	})

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(*logLevel),
	}))

	opts := agentRunOptions{
		ConfigPath:             *configPath,
		ConfigFlagExplicit:     configFlagExplicit,
		AllowInsecureTransport: *allowInsecureTransport,
		AllowEnvOverride:       *allowEnvOverride,
	}
	if err := run(logger, opts); err != nil {
		logger.Error("apis-agent exited with error", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, opts agentRunOptions) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWithContext(ctx, logger, opts)
}

func runWithContext(ctx context.Context, logger *slog.Logger, opts agentRunOptions) error {
	effectiveConfigPath, envReport := resolveAgentConfigPath(opts.ConfigPath, opts.ConfigFlagExplicit, opts.AllowEnvOverride)

	cfg, cfgEnvReport, err := loadAgentConfig(effectiveConfigPath, opts.AllowEnvOverride)
	envReport.merge(cfgEnvReport)
	if err != nil {
		logEnvOverrideAudit(logger, opts.AllowEnvOverride, envReport, effectiveConfigPath, nil)
		return err
	}
	logEnvOverrideAudit(logger, opts.AllowEnvOverride, envReport, effectiveConfigPath, cfg)

	if opts.AllowInsecureTransport {
		logger.Warn("SECURITY AUDIT: --allow-insecure-transport is enabled; plaintext ws:// and http:// transport is permitted without TLS server authentication",
			"audit_event", "allow_insecure_transport_enabled",
			"node_id", cfg.Auth.NodeID,
			"server_url", cfg.Server.URL,
		)
	}

	if strings.TrimSpace(cfg.TLS.CAFile) != "" && cfg.TLS.AppendSystemCA {
		logger.Warn("SECURITY AUDIT: tls.append_system_ca is enabled alongside tls.ca_file; OS system root CAs are trusted in addition to custom CA file",
			"audit_event", "tls_append_system_ca_enabled",
			"node_id", cfg.Auth.NodeID,
			"ca_file", cfg.TLS.CAFile,
		)
	}

	tlsCfg, err := buildTLSConfig(cfg.TLS)
	if err != nil {
		return err
	}

	var activeRelay *relay.Relay
	if cfg.Relay.Enabled {
		r, rerr := relay.New(relay.Config{
			Enabled:        true,
			ListenAddr:     cfg.Relay.ListenAddr,
			ServerAddr:     cfg.Server.Addr,
			MaxConnections: cfg.Relay.MaxConnections,
			Logger:         logger.With("component", "relay"),
		})
		if rerr != nil {
			return fmt.Errorf("init relay: %w", rerr)
		}
		if serr := r.Start(ctx); serr != nil {
			return fmt.Errorf("start relay: %w", serr)
		}
		activeRelay = r
		logger.Info("directional L4 TLS relay started",
			"listen_addr", r.Addr().String(),
			"target_server_addr", r.TargetAddr(),
		)
		defer func() {
			if cerr := activeRelay.Close(); cerr != nil {
				logger.Warn("close relay failed", "err", cerr)
			}
		}()
	}

	exec := executor.New(executor.Config{
		Logger: logger.With("component", "executor"),
	})

	metrics := newHostMetricsCollector()
	version := cfg.Agent.Version
	if version == "" {
		version = defaultAgentVersion
	}

	internalIP := cfg.Agent.InternalIP
	if internalIP == "" {
		internalIP = detectInternalIP(cfg.Relay.ListenAddr)
	}

	nodeID := cfg.Auth.NodeID
	cli, err := client.New(client.Config{
		ServerURL:              cfg.Server.URL,
		NodeID:                 nodeID,
		NodeSecret:             cfg.Auth.NodeSecret,
		ServerPublicKeys:       cfg.Auth.ServerPublicKey,
		AgentVersion:           version,
		OSInfo:                 detectOSInfo(),
		Arch:                   runtime.GOARCH,
		InternalIP:             internalIP,
		ViaRelayNodeID:         cfg.RelayVia.NodeID,
		RelayListenAddr:        cfg.Relay.ListenAddr,
		ProxyURL:               cfg.ProxyURL,
		RelayViaAddr:           cfg.RelayVia.Addr,
		TLSConfig:              tlsCfg,
		AllowInsecureTransport: opts.AllowInsecureTransport,
		OnExecReq:              exec.HandleExecReq,
		OnExecCancel:           exec.HandleExecCancel,
		MetricsProvider:        metrics.Collect,
		RunningTasksProvider:   exec.RunningTasks,
		OnModeChange: func(mode client.TransportMode) {
			logger.Info("transport mode changed", "node_id", nodeID, "mode", mode)
		},
		OnAuthSuccess: func(ack protocol.AuthAckPayload) {
			logger.Info("authenticated with central server",
				"node_id", nodeID,
				"heartbeat_interval_sec", ack.HeartbeatIntervalSec,
			)
		},
		Logger: logger.With("component", "client"),
	})
	cfg.Auth.NodeSecret = ""
	if err != nil {
		return fmt.Errorf("init agent client: %w", err)
	}
	exec.SetReporter(cli)

	logger.Info("apis-agent starting",
		"node_id", nodeID,
		"server_url", cfg.Server.URL,
		"allow_insecure_transport", opts.AllowInsecureTransport,
		"allow_env_override", opts.AllowEnvOverride,
		"tls_ca_file_configured", strings.TrimSpace(cfg.TLS.CAFile) != "",
		"tls_append_system_ca", cfg.TLS.AppendSystemCA,
		"tls_spki_pin_count", len(cfg.TLS.ServerSPKISHA256),
		"auth_server_public_key_count", len(cfg.Auth.ServerPublicKey),
		"relay_enabled", cfg.Relay.Enabled,
		"relay_via_addr", cfg.RelayVia.Addr,
		"internal_ip", internalIP,
	)

	runErr := cli.Run(ctx)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if serr := exec.Shutdown(shutdownCtx); serr != nil {
		logger.Warn("executor shutdown error", "err", serr)
	}

	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		return runErr
	}
	logger.Info("apis-agent stopped cleanly")
	return nil
}

func logEnvOverrideAudit(logger *slog.Logger, allowEnvOverride bool, report envOverrideReport, configPath string, cfg *AgentConfig) {
	if logger == nil {
		return
	}
	if allowEnvOverride {
		attrs := []any{
			"audit_event", "allow_env_override_enabled",
			"config_path", configPath,
			"overridden_fields", strings.Join(report.Applied, ","),
		}
		if cfg != nil {
			attrs = append(attrs,
				"node_id", cfg.Auth.NodeID,
				"server_url", cfg.Server.URL,
				"server_addr", cfg.Server.Addr,
				"ca_file", cfg.TLS.CAFile,
				"relay_via_addr", cfg.RelayVia.Addr,
			)
		}
		logger.Warn("SECURITY AUDIT: --allow-env-override is enabled; environment variables may override security-sensitive config.yaml settings", attrs...)
		return
	}
	if len(report.Ignored) > 0 {
		attrs := []any{
			"audit_event", "sensitive_env_override_ignored",
			"config_path", configPath,
			"ignored_env_vars", strings.Join(report.Ignored, ","),
		}
		if cfg != nil {
			attrs = append(attrs, "node_id", cfg.Auth.NodeID)
		}
		logger.Warn("SECURITY AUDIT: ignored security-sensitive environment overrides because --allow-env-override is disabled", attrs...)
	}
}

func buildTLSConfig(cfg AgentTLSConfig) (*tls.Config, error) {
	caFile := strings.TrimSpace(cfg.CAFile)
	var pool *x509.CertPool

	if caFile != "" {
		if cfg.AppendSystemCA {
			sysPool, err := x509.SystemCertPool()
			if err != nil {
				return nil, fmt.Errorf("load system cert pool: %w", err)
			}
			if sysPool == nil {
				pool = x509.NewCertPool()
			} else {
				pool = sysPool
			}
		} else {
			// Strictly isolate trust to the configured private CA file without
			// inheriting OS system root CAs.
			pool = x509.NewCertPool()
		}

		pemBytes, rerr := os.ReadFile(caFile)
		if rerr != nil {
			return nil, fmt.Errorf("read CA file %q: %w", caFile, rerr)
		}
		if ok := pool.AppendCertsFromPEM(pemBytes); !ok {
			return nil, fmt.Errorf("parse CA certificates from %q: no valid PEM blocks found", caFile)
		}
	} else {
		sysPool, err := x509.SystemCertPool()
		if err == nil && sysPool != nil {
			pool = sysPool
		}
	}

	pins, err := parseSPKISHA256Pins(cfg.ServerSPKISHA256)
	if err != nil {
		return nil, err
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}
	if len(pins) > 0 {
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			return verifySPKIPins(cs, pins)
		}
	}
	return tlsCfg, nil
}

func parseSPKISHA256Pins(rawPins []string) ([][sha256.Size]byte, error) {
	if len(rawPins) == 0 {
		return nil, nil
	}
	seen := make(map[[sha256.Size]byte]struct{}, len(rawPins))
	pins := make([][sha256.Size]byte, 0, len(rawPins))
	for i, raw := range rawPins {
		digest, err := parseSPKISHA256Pin(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid tls.server_spki_sha256[%d] (%q): %w", i, raw, err)
		}
		if _, dup := seen[digest]; dup {
			continue
		}
		seen[digest] = struct{}{}
		pins = append(pins, digest)
	}
	return pins, nil
}

func parseSPKISHA256Pin(raw string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	s := strings.TrimSpace(raw)
	if s == "" {
		return zero, errors.New("empty SPKI SHA-256 fingerprint")
	}

	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "sha256//"):
		// Note: standard Base64 includes '/' (value 63), so "sha256/" + "/..."
		// starts with "sha256//". For 32-byte SHA-256 digests, trying the
		// curl-style "sha256//" prefix first and falling back to "sha256/" is
		// mathematically unambiguous (43/44-char lengths never collide).
		if digest, err := decodeSPKIBase64(s[len("sha256//"):]); err == nil {
			return digest, nil
		}
		return decodeSPKIBase64(s[len("sha256/"):])
	case strings.HasPrefix(lower, "sha256/"):
		return decodeSPKIBase64(s[len("sha256/"):])
	case strings.HasPrefix(lower, "sha256:"):
		body := strings.TrimSpace(s[len("sha256:"):])
		if digest, ok := tryDecodeSPKIHex(body); ok {
			return digest, nil
		}
		return decodeSPKIBase64(body)
	default:
		if digest, ok := tryDecodeSPKIHex(s); ok {
			return digest, nil
		}
		return decodeSPKIBase64(s)
	}
}

func tryDecodeSPKIHex(s string) ([sha256.Size]byte, bool) {
	var zero [sha256.Size]byte
	cleaned := strings.ReplaceAll(strings.TrimSpace(s), ":", "")
	if len(cleaned) != sha256.Size*2 {
		return zero, false
	}
	decoded, err := hex.DecodeString(cleaned)
	if err != nil || len(decoded) != sha256.Size {
		return zero, false
	}
	var out [sha256.Size]byte
	copy(out[:], decoded)
	return out, true
}

func decodeSPKIBase64(s string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	val := strings.TrimSpace(s)
	if val == "" {
		return zero, errors.New("empty base64 SPKI SHA-256 digest")
	}
	decoded, err := base64.StdEncoding.DecodeString(val)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(val)
		if err != nil {
			return zero, fmt.Errorf("must be 32-byte base64 or 64-char hex SHA-256 digest: %w", err)
		}
	}
	if len(decoded) != sha256.Size {
		return zero, fmt.Errorf("decoded SPKI digest length = %d bytes, want %d", len(decoded), sha256.Size)
	}
	var out [sha256.Size]byte
	copy(out[:], decoded)
	return out, nil
}

// verifySPKIPins enforces that at least one verified certificate chain contains
// a peer leaf or intermediate CA certificate matching one of the pinned SPKI
// SHA-256 digests. Unverified cs.PeerCertificates are never trusted.
func verifySPKIPins(cs tls.ConnectionState, pins [][sha256.Size]byte) error {
	for _, chain := range cs.VerifiedChains {
		if len(chain) == 0 {
			continue
		}
		// Inspect leaf (index 0) and any intermediate CA certificates (indices 1..len-2).
		// For a self-signed leaf anchored directly in RootCAs (len == 1), inspect index 0.
		limit := len(chain) - 1
		if limit < 1 {
			limit = len(chain)
		}
		for _, cert := range chain[:limit] {
			if cert == nil || len(cert.RawSubjectPublicKeyInfo) == 0 {
				continue
			}
			sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
			for _, pin := range pins {
				if subtle.ConstantTimeCompare(sum[:], pin[:]) == 1 {
					return nil
				}
			}
		}
	}

	leafFP := "<none>"
	if len(cs.VerifiedChains) > 0 && len(cs.VerifiedChains[0]) > 0 && cs.VerifiedChains[0][0] != nil {
		sum := sha256.Sum256(cs.VerifiedChains[0][0].RawSubjectPublicKeyInfo)
		leafFP = "sha256/" + base64.StdEncoding.EncodeToString(sum[:])
	}
	return fmt.Errorf("%w: observed leaf=%s", errSPKIPinMismatch, leafFP)
}

func detectInternalIP(relayListenAddr string) string {
	if strings.TrimSpace(relayListenAddr) != "" {
		if host, _, err := net.SplitHostPort(relayListenAddr); err == nil && host != "" {
			return host
		}
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil {
			continue
		}
		addr, ok := netip.AddrFromSlice(ip4)
		if ok && addr.IsPrivate() {
			return addr.String()
		}
	}
	return ""
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
