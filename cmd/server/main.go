// Command server is the entry point for the APIS central control server.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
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
	"github.com/OOKAMISAMA/APIS/scripts"
	webui "github.com/OOKAMISAMA/APIS/web"
)

const fallbackDownloadsDir = "/app/downloads"

type serverRunOptions struct {
	ListenAddr          string
	DBPath              string
	WebDir              string
	DownloadsDir        string
	AgentReleaseBaseURL string
}

var allowedDownloadAssets = map[string]struct{}{
	"apis-agent-linux-amd64": {},
	"apis-agent-linux-arm64": {},
	"SHA256SUMS":             {},
	"install-agent.sh":       {},
}

func main() {
	var (
		listenAddr          = flag.String("listen", envOrDefault("APIS_LISTEN_ADDR", ":8080"), "HTTP listen address")
		dbPath              = flag.String("db", envOrDefault("APIS_DB_PATH", "./data/apis.db"), "SQLite database file path")
		webDir              = flag.String("web-dir", strings.TrimSpace(os.Getenv("APIS_WEB_DIR")), "Optional built frontend SPA directory (overrides go:embed web/dist)")
		downloadsDir        = flag.String("downloads-dir", envOrDefault("APIS_DOWNLOADS_DIR", "./downloads"), "Directory holding hosted Agent release binaries and SHA256SUMS")
		agentReleaseBaseURL = flag.String("agent-release-base-url", strings.TrimSpace(os.Getenv("APIS_AGENT_RELEASE_BASE_URL")), "Optional upstream release base URL for 302 fallback when Agent binaries are not hosted locally")
		logLevel            = flag.String("log-level", envOrDefault("APIS_LOG_LEVEL", "info"), "Log level (debug, info, warn, error)")
		healthcheck         = flag.Bool("healthcheck", false, "Probe local /api/v1/health endpoint and exit 0 if healthy")
	)
	flag.Parse()

	if *healthcheck {
		if err := runHealthcheck(healthcheckURL(*listenAddr)); err != nil {
			fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(*logLevel),
	}))

	opts := serverRunOptions{
		ListenAddr:          *listenAddr,
		DBPath:              *dbPath,
		WebDir:              *webDir,
		DownloadsDir:        *downloadsDir,
		AgentReleaseBaseURL: *agentReleaseBaseURL,
	}

	if err := run(logger, opts); err != nil {
		logger.Error("apis-server exited with error", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, opts serverRunOptions) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if opts.DBPath != ":memory:" && !strings.HasPrefix(opts.DBPath, "file:") {
		if dir := filepath.Dir(opts.DBPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("create db directory %q: %w", dir, err)
			}
		}
	}

	masterKey, err := resolveMasterKey(opts.DBPath)
	if err != nil {
		return err
	}

	var jwtSecret []byte
	if raw := strings.TrimSpace(os.Getenv("APIS_JWT_SECRET")); raw != "" {
		jwtSecret = []byte(raw)
	}

	st, err := store.OpenSQLite(ctx, opts.DBPath)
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

	assetDirs := resolveDownloadDirs(opts.DownloadsDir)
	registerReleaseAssetRoutes(mux, assetDirs, opts.AgentReleaseBaseURL)
	logger.Info("release asset endpoints mounted",
		"downloads_dirs", assetDirs,
		"release_base_url_configured", strings.TrimSpace(opts.AgentReleaseBaseURL) != "",
	)

	spaFS, spaSource, err := resolveWebFS(opts.WebDir)
	if err != nil {
		return err
	}
	if spaFS != nil {
		mux.Handle("/", newSPAHandler(spaFS))
		logger.Info("serving frontend static assets", "source", spaSource)
	} else {
		logger.Info("frontend static assets not mounted (run with -web-dir or build with -tags embed_web)")
	}

	httpSrv := &http.Server{
		Addr:              opts.ListenAddr,
		Handler:           apiSrv.AuthMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("apis-server listening", "addr", opts.ListenAddr, "db", opts.DBPath)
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

func resolveWebFS(webDir string) (fs.FS, string, error) {
	if strings.TrimSpace(webDir) != "" {
		absWeb, err := filepath.Abs(webDir)
		if err != nil {
			return nil, "", fmt.Errorf("resolve web dir %q: %w", webDir, err)
		}
		info, statErr := os.Stat(absWeb)
		if statErr != nil || !info.IsDir() {
			return nil, "", fmt.Errorf("web dir %q is not a readable directory", absWeb)
		}
		return os.DirFS(absWeb), "dir:" + absWeb, nil
	}
	if embedded, ok := webui.DistFS(); ok {
		return embedded, "embedded:web/dist", nil
	}
	return nil, "", nil
}

func resolveDownloadDirs(primary string) []string {
	dirs := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	add := func(d string) {
		trimmed := strings.TrimSpace(d)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		dirs = append(dirs, cleaned)
	}
	add(primary)
	add(fallbackDownloadsDir)
	return dirs
}

func registerReleaseAssetRoutes(mux *http.ServeMux, downloadDirs []string, releaseBaseURL string) {
	baseURL := strings.TrimRight(strings.TrimSpace(releaseBaseURL), "/")

	serveInstallScript := func(w http.ResponseWriter, r *http.Request) {
		if p, ok := findLocalDownloadFile(downloadDirs, "install-agent.sh"); ok {
			if raw, err := os.ReadFile(p); err == nil {
				writeInstallScript(w, r, raw)
				return
			}
		}
		writeInstallScript(w, r, scripts.InstallAgentScript)
	}

	mux.HandleFunc("GET /install.sh", serveInstallScript)
	mux.HandleFunc("GET /install-agent.sh", serveInstallScript)

	mux.HandleFunc("GET /downloads/{filename}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("filename")
		if _, allowed := allowedDownloadAssets[name]; !allowed {
			http.Error(w, "release asset not found", http.StatusNotFound)
			return
		}

		if name == "install-agent.sh" {
			serveInstallScript(w, r)
			return
		}

		if localPath, ok := findLocalDownloadFile(downloadDirs, name); ok {
			if name == "SHA256SUMS" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
			} else {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
				w.Header().Set("Cache-Control", "public, max-age=300")
			}
			http.ServeFile(w, r, localPath)
			return
		}

		if baseURL != "" {
			http.Redirect(w, r, baseURL+"/"+name, http.StatusFound)
			return
		}

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w,
			"release asset %q is not available on this server.\n"+
				"Place Agent binaries and SHA256SUMS in APIS_DOWNLOADS_DIR or configure APIS_AGENT_RELEASE_BASE_URL.\n",
			name,
		)
	})
}

func writeInstallScript(w http.ResponseWriter, r *http.Request, raw []byte) {
	normalized := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(normalized)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(normalized)
	}
}

func findLocalDownloadFile(dirs []string, filename string) (string, bool) {
	if filename == "" || strings.ContainsAny(filename, `/\`) || filename == "." || filename == ".." {
		return "", false
	}
	for _, dir := range dirs {
		candidate := filepath.Join(dir, filename)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

func healthcheckURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return "http://127.0.0.1:8080/api/v1/health"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/api/v1/health"
}

func runHealthcheck(targetURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("create healthcheck request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("probe %s: %w", targetURL, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("probe %s returned HTTP %d", targetURL, resp.StatusCode)
	}
	return nil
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

func newSPAHandler(fsys fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/downloads/") {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if cleanPath != "" && cleanPath != "." {
			if serveFSFile(w, r, fsys, cleanPath) {
				return
			}
		}

		if !serveFSFile(w, r, fsys, "index.html") {
			http.NotFound(w, r)
		}
	})
}

func serveFSFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string) bool {
	if !fs.ValidPath(name) {
		return false
	}
	info, err := fs.Stat(fsys, name)
	if err != nil || info.IsDir() {
		return false
	}
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return false
	}

	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if name == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
	} else if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}

	http.ServeContent(w, r, path.Base(name), info.ModTime(), bytes.NewReader(data))
	return true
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
