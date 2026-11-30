// Command agent is the entry point for the APIS managed node agent.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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

func main() {
	defaultCfg := "/etc/apis-agent/config.yaml"
	if v := strings.TrimSpace(os.Getenv("APIS_AGENT_CONFIG")); v != "" {
		defaultCfg = v
	}

	var (
		configPath = flag.String("config", defaultCfg, "Path to apis-agent config.yaml")
		logLevel   = flag.String("log-level", envOrDefault("APIS_LOG_LEVEL", "info"), "Log level (debug, info, warn, error)")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(*logLevel),
	}))

	if err := run(logger, *configPath); err != nil {
		logger.Error("apis-agent exited with error", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, configPath string) error {
	cfg, err := loadAgentConfig(configPath)
	if err != nil {
		return err
	}

	tlsCfg, err := buildTLSConfig(cfg.TLS.CAFile)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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

	cli, err := client.New(client.Config{
		ServerURL:            cfg.Server.URL,
		NodeID:               cfg.Auth.NodeID,
		NodeSecret:           cfg.Auth.NodeSecret,
		AgentVersion:         version,
		OSInfo:               detectOSInfo(),
		Arch:                 runtime.GOARCH,
		InternalIP:           internalIP,
		ViaRelayNodeID:       cfg.RelayVia.NodeID,
		RelayListenAddr:      cfg.Relay.ListenAddr,
		ProxyURL:             cfg.ProxyURL,
		RelayViaAddr:         cfg.RelayVia.Addr,
		TLSConfig:            tlsCfg,
		OnExecReq:            exec.HandleExecReq,
		OnExecCancel:         exec.HandleExecCancel,
		MetricsProvider:      metrics.Collect,
		RunningTasksProvider: exec.RunningTasks,
		OnModeChange: func(mode client.TransportMode) {
			logger.Info("transport mode changed", "node_id", cfg.Auth.NodeID, "mode", mode)
		},
		OnAuthSuccess: func(ack protocol.AuthAckPayload) {
			logger.Info("authenticated with central server",
				"node_id", cfg.Auth.NodeID,
				"heartbeat_interval_sec", ack.HeartbeatIntervalSec,
			)
		},
		Logger: logger.With("component", "client"),
	})
	if err != nil {
		return fmt.Errorf("init agent client: %w", err)
	}
	exec.SetReporter(cli)

	logger.Info("apis-agent starting",
		"node_id", cfg.Auth.NodeID,
		"server_url", cfg.Server.URL,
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

func buildTLSConfig(caFile string) (*tls.Config, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if strings.TrimSpace(caFile) != "" {
		pemBytes, rerr := os.ReadFile(caFile)
		if rerr != nil {
			return nil, fmt.Errorf("read CA file %q: %w", caFile, rerr)
		}
		if ok := pool.AppendCertsFromPEM(pemBytes); !ok {
			return nil, fmt.Errorf("parse CA certificates from %q: no valid PEM blocks found", caFile)
		}
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}, nil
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
