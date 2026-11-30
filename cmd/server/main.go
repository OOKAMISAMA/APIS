// Command server is the entry point for the APIS central control server.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func main() {
	var (
		listenAddr = flag.String("listen", envOrDefault("APIS_LISTEN_ADDR", ":8080"), "HTTP listen address")
		dbPath     = flag.String("db", envOrDefault("APIS_DB_PATH", "./data/apis.db"), "SQLite database file path")
		webDir     = flag.String("web-dir", strings.TrimSpace(os.Getenv("APIS_WEB_DIR")), "Optional built frontend SPA directory")
		logLevel   = flag.String("log-level", envOrDefault("APIS_LOG_LEVEL", "info"), "Log level (debug, info, warn, error)")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(*logLevel),
	}))

	if err := run(logger, *listenAddr, *dbPath, *webDir); err != nil {
		logger.Error("apis-server exited with error", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, listenAddr, dbPath, webDir string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("create db directory %q: %w", dir, err)
			}
		}
	}

	masterKey, err := resolveMasterKey(dbPath)
	if err != nil {
		return err
	}

	var jwtSecret []byte
	if raw := strings.TrimSpace(os.Getenv("APIS_JWT_SECRET")); raw != "" {
		jwtSecret = []byte(raw)
	}

	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open sqlite store: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			logger.Warn("close sqlite store failed", "err", cerr)
		}
	}()

	broker := api.NewSSEBroker()
	defer broker.Close()

	h, err := hub.New(st, hub.Config{
		OnNodeStatus: func(ev hub.NodeStatusEvent) {
			logger.Info("node status changed",
				"node_id", ev.NodeID,
				"old_status", ev.OldStatus,
				"new_status", ev.NewStatus,
				"reason", ev.Reason,
			)
			broker.PublishNodeStatus(ev)
		},
	})
	if err != nil {
		return fmt.Errorf("init agent hub: %w", err)
	}
	defer func() {
		if cerr := h.Close(); cerr != nil {
			logger.Warn("close agent hub failed", "err", cerr)
		}
	}()

	guardEngine := guard.NewDefault()

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      st,
		Dispatcher: ai.NewHubDispatcher(h),
		Guard:      guardEngine,
		MasterKey:  masterKey,
		EventSink:  broker.PublishAIEvent,
	})
	if err != nil {
		return fmt.Errorf("init ai orchestrator: %w", err)
	}
	defer func() {
		if cerr := orch.Close(); cerr != nil {
			logger.Warn("close ai orchestrator failed", "err", cerr)
		}
	}()

	hbPollInterval := 5 * time.Second
	if raw := strings.TrimSpace(os.Getenv("APIS_HEARTBEAT_POLL_INTERVAL")); raw != "" {
		if d, perr := time.ParseDuration(raw); perr == nil && d > 0 {
			hbPollInterval = d
		}
	}

	apiSrv, err := api.NewServer(api.ServerConfig{
		Store:        st,
		Hub:          h,
		Guard:        guardEngine,
		Orchestrator: orch,
		SSEBroker:    broker,
		RegisterConfig: api.RegisterConfig{
			DefaultServerAddr: strings.TrimSpace(os.Getenv("APIS_DEFAULT_SERVER_ADDR")),
			DefaultServerURL:  strings.TrimSpace(os.Getenv("APIS_DEFAULT_SERVER_URL")),
		},
		MasterKey:             masterKey,
		JWTSecret:             jwtSecret,
		InitialAdminPassword:  os.Getenv("APIS_INITIAL_ADMIN_PASSWORD"),
		CookieSecure:          parseBoolEnv("APIS_COOKIE_SECURE", false),
		TrustProxyHeaders:     parseBoolEnv("APIS_TRUST_PROXY_HEADERS", true),
		HeartbeatPollInterval: hbPollInterval,
	})
	if err != nil {
		return fmt.Errorf("init api server: %w", err)
	}
	defer func() {
		if cerr := apiSrv.Close(); cerr != nil {
			logger.Warn("close api server failed", "err", cerr)
		}
	}()

	mux := http.NewServeMux()
	apiSrv.RegisterRoutes(mux)

	if webDir != "" {
		absWeb, err := filepath.Abs(webDir)
		if err != nil {
			return fmt.Errorf("resolve web dir %q: %w", webDir, err)
		}
		if info, statErr := os.Stat(absWeb); statErr != nil || !info.IsDir() {
			return fmt.Errorf("web dir %q is not a readable directory", absWeb)
		}
		mux.Handle("/", newSPAHandler(absWeb))
		logger.Info("serving frontend static assets", "web_dir", absWeb)
	}

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           apiSrv.AuthMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("apis-server listening", "addr", listenAddr, "db", dbPath)
		if serr := httpSrv.ListenAndServe(); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- serr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining connections")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if serr := httpSrv.Shutdown(shutdownCtx); serr != nil {
			logger.Warn("http server graceful shutdown error", "err", serr)
		}
		return nil
	case serr := <-errCh:
		return serr
	}
}

func resolveMasterKey(dbPath string) ([]byte, error) {
	if raw := strings.TrimSpace(os.Getenv("APIS_MASTER_KEY")); raw != "" {
		decoded, err := hex.DecodeString(raw)
		if err != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("APIS_MASTER_KEY must be a 64-character hex string (32 bytes)")
		}
		return decoded, nil
	}

	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		keyFile := filepath.Join(filepath.Dir(dbPath), ".master.key")
		if raw, err := os.ReadFile(keyFile); err == nil {
			decoded, derr := hex.DecodeString(strings.TrimSpace(string(raw)))
			if derr == nil && len(decoded) == 32 {
				return decoded, nil
			}
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate master key: %w", err)
		}
		if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("persist master key %q: %w", keyFile, err)
		}
		return key, nil
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate ephemeral master key: %w", err)
	}
	return key, nil
}

func newSPAHandler(rootDir string) http.Handler {
	cleanRoot := filepath.Clean(rootDir)
	indexPath := filepath.Join(cleanRoot, "index.html")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}

		rel := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), string(filepath.Separator))
		if rel != "" && rel != "." {
			candidate := filepath.Join(cleanRoot, rel)
			if strings.HasPrefix(candidate, cleanRoot+string(filepath.Separator)) {
				if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
					http.ServeFile(w, r, candidate)
					return
				}
			}
		}
		http.ServeFile(w, r, indexPath)
	})
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseBoolEnv(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return v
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
