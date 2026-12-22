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
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/agent/executor"
	"github.com/OOKAMISAMA/APIS/internal/agent/relay"
	"github.com/OOKAMISAMA/APIS/internal/agent/updater"
	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// defaultAgentVersion is retained for backward compatibility with external build
// scripts using -ldflags="-X main.defaultAgentVersion=...". Prefer injecting
// github.com/OOKAMISAMA/APIS/internal/buildinfo.Version directly.
var defaultAgentVersion = ""

func currentAgentBuildInfo() buildinfo.Info {
	return buildinfo.CurrentWithFallback(defaultAgentVersion)
}

func writeVersionJSON(w io.Writer, info buildinfo.Info) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(info)
}

// errSPKIPinMismatch is returned when none of the verified peer leaf or
// intermediate CA certificates match the configured tls.server_spki_sha256 pins.
var errSPKIPinMismatch = errors.New("agent tls: server certificate SPKI SHA-256 pin mismatch")

type agentRunOptions struct {
	ConfigPath             string
	ConfigFlagExplicit     bool
	AllowInsecureTransport bool
	AllowEnvOverride       bool
	DisableSelfUpdate      bool
}

func main() {
	var (
		configPath             = flag.String("config", defaultAgentConfigPath, "Path to apis-agent config.yaml")
		logLevel               = flag.String("log-level", envOrDefault("APIS_LOG_LEVEL", "info"), "Log level (debug, info, warn, error)")
		allowInsecureTransport = flag.Bool("allow-insecure-transport", false, "Allow plaintext ws:// and http:// server URLs (INSECURE: testing/local dev only)")
		allowEnvOverride       = flag.Bool("allow-env-override", false, "Allow APIS_AGENT_CONFIG/APIS_SERVER_URL/APIS_SERVER_ADDR/APIS_CA_FILE/APIS_RELAY_VIA_ADDR env vars to override config.yaml (INSECURE: testing/container dev only)")
		disableSelfUpdate      = flag.Bool("disable-self-update", false, "Disable central-controlled remote self-update on this node")
		showVersion            = flag.Bool("version", false, "Print version information and exit")
		showVersionJSON        = flag.Bool("version-json", false, "Print version information as JSON and exit")
		checkConfig            = flag.Bool("check-config", false, "Validate config.yaml (including TLS/SPKI/Ed25519/relay settings) and exit without connecting")
	)
	flag.Parse()

	if *showVersionJSON {
		if err := writeVersionJSON(os.Stdout, currentAgentBuildInfo()); err != nil {
			fmt.Fprintf(os.Stderr, "encode version json failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if *showVersion {
		fmt.Fprintln(os.Stdout, buildinfo.FormatLine("apis-agent", currentAgentBuildInfo()))
		os.Exit(0)
	}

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
		DisableSelfUpdate:      *disableSelfUpdate,
	}
	if *checkConfig {
		if err := checkAgentConfig(logger, opts); err != nil {
			fmt.Fprintf(os.Stderr, "config check failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if err := run(logger, opts); err != nil {
		logger.Error("apis-agent exited with error", "err", err)
		os.Exit(1)
	}
}

func checkAgentConfig(logger *slog.Logger, opts agentRunOptions) error {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	effectiveConfigPath, envReport := resolveAgentConfigPath(opts.ConfigPath, opts.ConfigFlagExplicit, opts.AllowEnvOverride)
	cfg, cfgEnvReport, err := loadAgentConfig(effectiveConfigPath, opts.AllowEnvOverride)
	envReport.merge(cfgEnvReport)
	if err != nil {
		return err
	}
	defer func() {
		cfg.Auth.NodeSecret = ""
	}()

	if configuredVer := strings.TrimSpace(cfg.Agent.Version); configuredVer != "" {
		logger.Warn("DEPRECATED: agent.version in config.yaml is ignored; reporting compiled build version",
			"audit_event", "deprecated_agent_version_ignored",
			"node_id", cfg.Auth.NodeID,
			"configured_version", configuredVer,
			"effective_version", currentAgentBuildInfo().Version,
		)
	}

	if err := cfg.Upgrade.Validate(); err != nil {
		return fmt.Errorf("validate upgrade config: %w", err)
	}

	tlsCfg, err := buildTLSConfig(cfg.TLS)
	if err != nil {
		return err
	}

	effectiveRelayListenAddr := ""
	if cfg.Relay.Enabled {
		if _, rerr := relay.New(relay.Config{
			Enabled:        true,
			ListenAddr:     cfg.Relay.ListenAddr,
			ServerAddr:     cfg.Server.Addr,
			MaxConnections: cfg.Relay.MaxConnections,
			Logger:         logger.With("component", "relay"),
		}); rerr != nil {
			return fmt.Errorf("validate relay config: %w", rerr)
		}
		effectiveRelayListenAddr = strings.TrimSpace(cfg.Relay.ListenAddr)
	}

	if _, err := client.New(client.Config{
		ServerURL:              cfg.Server.URL,
		NodeID:                 cfg.Auth.NodeID,
		NodeSecret:             cfg.Auth.NodeSecret,
		ServerPublicKeys:       cfg.Auth.ServerPublicKey,
		AgentVersion:           currentAgentBuildInfo().Version,
		GitCommit:              currentAgentBuildInfo().GitCommit,
		OS:                     runtime.GOOS,
		OSInfo:                 detectOSInfo(),
		Arch:                   runtime.GOARCH,
		ViaRelayNodeID:         cfg.RelayVia.NodeID,
		RelayListenAddr:        effectiveRelayListenAddr,
		ProxyURL:               cfg.ProxyURL,
		RelayViaAddr:           cfg.RelayVia.Addr,
		TLSConfig:              tlsCfg,
		AllowInsecureTransport: opts.AllowInsecureTransport,
		Logger:                 logger.With("component", "client"),
	}); err != nil {
		return fmt.Errorf("validate client config: %w", err)
	}
	return nil
}

func run(logger *slog.Logger, opts agentRunOptions) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWithContext(ctx, logger, opts)
}

func runWithContext(ctx context.Context, logger *slog.Logger, opts agentRunOptions) error {
	agentInfo := currentAgentBuildInfo()
	effectiveConfigPath, envReport := resolveAgentConfigPath(opts.ConfigPath, opts.ConfigFlagExplicit, opts.AllowEnvOverride)

	cfg, cfgEnvReport, err := loadAgentConfig(effectiveConfigPath, opts.AllowEnvOverride)
	envReport.merge(cfgEnvReport)
	if err != nil {
		logEnvOverrideAudit(logger, opts.AllowEnvOverride, envReport, effectiveConfigPath, nil)
		updater.CheckEmergencyStartupRollback(filepath.Dir(effectiveConfigPath), agentInfo.Version, logger.With("component", "watchdog"), err)
		return err
	}
	logEnvOverrideAudit(logger, opts.AllowEnvOverride, envReport, effectiveConfigPath, cfg)

	if err := cfg.Upgrade.Validate(); err != nil {
		updater.CheckEmergencyStartupRollback(updater.ResolveStateDir(effectiveConfigPath, cfg.Upgrade.StateDir), agentInfo.Version, logger.With("component", "watchdog"), err)
		return fmt.Errorf("validate upgrade config: %w", err)
	}

	upgradePolicy := cfg.Upgrade.ToUpdaterPolicy(opts.DisableSelfUpdate)
	probe := updater.ProbeEnvironment(updater.ProbeConfig{
		Policy:     upgradePolicy,
		ConfigPath: effectiveConfigPath,
	})
	if cleaned := updater.CleanupStaleTemps(probe.BinDir, updater.StaleTempMaxAge, time.Now()); cleaned > 0 {
		logger.Info("cleaned stale upgrade temporary files", "bin_dir", probe.BinDir, "count", cleaned)
	}

	agentCtx, agentCancel := context.WithCancel(ctx)
	defer agentCancel()

	watchdog, werr := updater.InitBootWatchdog(updater.WatchdogConfig{
		StateDir:             probe.StateDir,
		CurrentVersion:       agentInfo.Version,
		CurrentBinaryPath:    probe.BinaryPath,
		OnBeforeRollbackExit: agentCancel,
		Logger:               logger.With("component", "watchdog"),
	})
	if werr != nil {
		return fmt.Errorf("upgrade boot watchdog triggered rollback: %w", werr)
	}
	rollbackOnInitErr := func(initErr error) error {
		if watchdog != nil && watchdog.Active() {
			_ = watchdog.Rollback(fmt.Sprintf("startup_init_failed: %v", initErr))
		}
		return initErr
	}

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
		return rollbackOnInitErr(err)
	}

	var activeRelay *relay.Relay
	effectiveRelayListenAddr := ""
	if cfg.Relay.Enabled {
		r, rerr := relay.New(relay.Config{
			Enabled:        true,
			ListenAddr:     cfg.Relay.ListenAddr,
			ServerAddr:     cfg.Server.Addr,
			MaxConnections: cfg.Relay.MaxConnections,
			Logger:         logger.With("component", "relay"),
		})
		if rerr != nil {
			return rollbackOnInitErr(fmt.Errorf("init relay: %w", rerr))
		}
		if serr := r.Start(agentCtx); serr != nil {
			return rollbackOnInitErr(fmt.Errorf("start relay: %w", serr))
		}
		activeRelay = r
		effectiveRelayListenAddr = resolveEffectiveRelayListenAddr(true, r.Addr(), cfg.Relay.ListenAddr)
		logger.Info("directional L4 TLS relay started",
			"listen_addr", effectiveRelayListenAddr,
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
	if configuredVer := strings.TrimSpace(cfg.Agent.Version); configuredVer != "" {
		logger.Warn("DEPRECATED: agent.version in config.yaml is ignored; reporting compiled build version",
			"audit_event", "deprecated_agent_version_ignored",
			"node_id", cfg.Auth.NodeID,
			"configured_version", configuredVer,
			"effective_version", agentInfo.Version,
		)
	}
	version := agentInfo.Version

	internalIP := cfg.Agent.InternalIP
	if internalIP == "" {
		internalIP = detectInternalIP(effectiveRelayListenAddr)
	}

	var (
		restartRequested atomic.Bool
		upd              *updater.Updater
	)

	nodeID := cfg.Auth.NodeID
	cli, err := client.New(client.Config{
		ServerURL:              cfg.Server.URL,
		NodeID:                 nodeID,
		NodeSecret:             cfg.Auth.NodeSecret,
		ServerPublicKeys:       cfg.Auth.ServerPublicKey,
		AgentVersion:           version,
		GitCommit:              agentInfo.GitCommit,
		OS:                     runtime.GOOS,
		OSInfo:                 detectOSInfo(),
		Arch:                   runtime.GOARCH,
		InternalIP:             internalIP,
		ViaRelayNodeID:         cfg.RelayVia.NodeID,
		RelayListenAddr:        effectiveRelayListenAddr,
		Capabilities:           []string{protocol.CapSelfUpdateV1, protocol.CapUpgradeSigV2},
		SelfUpdate:             &probe.Capability,
		ProxyURL:               cfg.ProxyURL,
		RelayViaAddr:           cfg.RelayVia.Addr,
		TLSConfig:              tlsCfg,
		AllowInsecureTransport: opts.AllowInsecureTransport,
		OnExecReq:              exec.HandleExecReq,
		OnExecCancel:           exec.HandleExecCancel,
		OnUpgradeReq: func(cbCtx context.Context, req protocol.UpgradeReqPayload) {
			if upd != nil {
				upd.HandleUpgradeReq(cbCtx, req)
			}
		},
		OnUpgradeCancel: func(cbCtx context.Context, cancelReq protocol.UpgradeCancelPayload) {
			if upd != nil {
				upd.HandleUpgradeCancel(cbCtx, cancelReq)
			}
		},
		RollbackNoticeProvider: watchdog.PendingRollbackNotice,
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
			watchdog.ConfirmAuthSuccess()
		},
		Logger: logger.With("component", "client"),
	})
	cfg.Auth.NodeSecret = ""
	if err != nil {
		return rollbackOnInitErr(fmt.Errorf("init agent client: %w", err))
	}
	exec.SetReporter(cli)

	upd = updater.New(updater.Config{
		Policy:                 upgradePolicy,
		Probe:                  probe,
		CurrentVersion:         version,
		RuntimeOS:              runtime.GOOS,
		RuntimeArch:            runtime.GOARCH,
		EffectiveConfigPath:    effectiveConfigPath,
		AllowInsecureTransport: opts.AllowInsecureTransport,
		Executor:               exec,
		Downloader:             cli,
		Reporter:               cli,
		OnRequestRestart: func() {
			restartRequested.Store(true)
			agentCancel()
		},
		Logger: logger.With("component", "updater"),
	})

	watchdog.Start(agentCtx)

	logger.Info("apis-agent starting",
		"node_id", nodeID,
		"server_url", cfg.Server.URL,
		"allow_insecure_transport", opts.AllowInsecureTransport,
		"allow_env_override", opts.AllowEnvOverride,
		"tls_ca_file_configured", strings.TrimSpace(cfg.TLS.CAFile) != "",
		"tls_append_system_ca", cfg.TLS.AppendSystemCA,
		"tls_spki_pin_count", len(cfg.TLS.ServerSPKISHA256),
		"auth_server_public_key_count", len(cfg.Auth.ServerPublicKey),
		"self_update_supported", probe.Capability.Supported,
		"self_update_reason", probe.Capability.Reason,
		"self_update_runtime_mode", probe.Capability.RuntimeMode,
		"self_update_verify_policy", probe.Capability.VerifyReleaseSig,
		"relay_enabled", cfg.Relay.Enabled,
		"relay_via_addr", cfg.RelayVia.Addr,
		"internal_ip", internalIP,
	)

	runErr := cli.Run(agentCtx)

	if errors.Is(runErr, protocol.ErrRevoked) {
		watchdog.StopForRevocation()
	}

	shutdownTimeout := 10 * time.Second
	if restartRequested.Load() {
		shutdownTimeout = 5 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if serr := exec.Shutdown(shutdownCtx); serr != nil {
		logger.Warn("executor shutdown error", "err", serr)
	}

	if restartRequested.Load() {
		logger.Info("apis-agent exiting cleanly for systemd upgrade restart")
		return nil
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

func resolveEffectiveRelayListenAddr(enabled bool, bound net.Addr, configured string) string {
	if !enabled {
		return ""
	}
	if bound != nil {
		if addr := strings.TrimSpace(bound.String()); addr != "" {
			return addr
		}
	}
	return strings.TrimSpace(configured)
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
