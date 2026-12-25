// Command server is the entry point for the APIS central control server.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/cron"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
	"github.com/OOKAMISAMA/APIS/internal/server/upgrade"
	"github.com/OOKAMISAMA/APIS/scripts"
	webui "github.com/OOKAMISAMA/APIS/web"
)

const fallbackDownloadsDir = "/app/downloads"

type serverRunOptions struct {
	ListenAddr          string
	DBPath              string
	SigningKeyPath      string
	ExtraPublicKey      string
	WebDir              string
	DownloadsDir        string
	AgentReleaseBaseURL string
}

var allowedDownloadAssets = map[string]struct{}{
	"apis-agent-linux-amd64": {},
	"apis-agent-linux-arm64": {},
	"agent-manifest.json":    {},
	"SHA256SUMS":             {},
	"SHA256SUMS.sig":         {},
	"install-agent.sh":       {},
}

func main() {
	var (
		listenAddr          = flag.String("listen", envOrDefault("APIS_LISTEN_ADDR", ":8080"), "HTTP listen address")
		dbPath              = flag.String("db", envOrDefault("APIS_DB_PATH", "./data/apis.db"), "SQLite database file path")
		signingKeyPath      = flag.String("signing-key", strings.TrimSpace(os.Getenv("APIS_SIGNING_KEY_FILE")), "Optional path to persisted Ed25519 server signing key (default: <db-dir>/.server-signing.key)")
		webDir              = flag.String("web-dir", strings.TrimSpace(os.Getenv("APIS_WEB_DIR")), "Optional built frontend SPA directory (overrides go:embed web/dist)")
		downloadsDir        = flag.String("downloads-dir", envOrDefault("APIS_DOWNLOADS_DIR", "./downloads"), "Directory holding hosted Agent release binaries and SHA256SUMS")
		agentReleaseBaseURL = flag.String("agent-release-base-url", strings.TrimSpace(os.Getenv("APIS_AGENT_RELEASE_BASE_URL")), "Optional upstream release base URL for 302 fallback when Agent binaries are not hosted locally")
		logLevel            = flag.String("log-level", envOrDefault("APIS_LOG_LEVEL", "info"), "Log level (debug, info, warn, error)")
		healthcheck         = flag.Bool("healthcheck", false, "Probe local /api/v1/health endpoint and exit 0 if healthy")
		showVersion         = flag.Bool("version", false, "Print version information and exit")
		showVersionJSON     = flag.Bool("version-json", false, "Print version information as JSON and exit")
	)
	flag.Parse()

	if *showVersionJSON {
		if err := writeVersionJSON(os.Stdout, buildinfo.Current()); err != nil {
			fmt.Fprintf(os.Stderr, "encode version json failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if *showVersion {
		fmt.Fprintln(os.Stdout, buildinfo.FormatLine("apis-server", buildinfo.Current()))
		os.Exit(0)
	}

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
		SigningKeyPath:      *signingKeyPath,
		ExtraPublicKey:      strings.TrimSpace(os.Getenv("APIS_SERVER_EXTRA_PUBLIC_KEY")),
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
	serverStartedAt := time.Now().UTC()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if opts.DBPath != ":memory:" && !strings.HasPrefix(opts.DBPath, "file:") {
		if dir := filepath.Dir(opts.DBPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("create db directory %q: %w", dir, err)
			}
		}
	}

	llmNetCfg, err := resolveLLMNetGuardConfig()
	if err != nil {
		return err
	}
	logger.Info("llm outbound SSRF policy ready",
		"policy", string(llmNetCfg.Policy),
		"allowed_private_hosts_count", len(llmNetCfg.AllowedPrivateHosts),
	)

	masterKey, err := resolveMasterKey(opts.DBPath)
	if err != nil {
		return err
	}
	encryptor, err := store.NewEncryptor(masterKey)
	if err != nil {
		return fmt.Errorf("init secret encryptor: %w", err)
	}

	signingPrivKey, serverPubKeys, err := resolveServerSigningKey(opts.DBPath, opts.SigningKeyPath, opts.ExtraPublicKey)
	if err != nil {
		return err
	}
	logger.Info("server Ed25519 command signing key ready",
		"server_signing_public_key", serverPubKeys[0],
		"pinned_public_key_count", len(serverPubKeys),
	)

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

	if recovered, rerr := st.CommandExecutions().MarkStaleRunningInterrupted(ctx, time.Now().UTC()); rerr != nil {
		logger.Warn("recover stale running command executions failed", "err", rerr)
	} else if recovered > 0 {
		logger.Info("recovered stale running command executions on startup", "count", recovered)
	}

	if recoveredTriage, terr := st.Triage().MarkOrphanedRunningAsFailed(ctx, "server_restarted", time.Now().UTC()); terr != nil {
		logger.Warn("recover orphaned running triage runs failed", "err", terr)
	} else if recoveredTriage > 0 {
		logger.Info("recovered orphaned running triage runs on startup", "count", recoveredTriage)
	}

	broker := api.NewSSEBroker()
	defer broker.Close()

	allowLegacyUpgradeSigV1 := parseBoolEnv("APIS_ALLOW_LEGACY_UPGRADE_SIG_V1", true)
	logger.Info("agent upgrade signature policy ready",
		"allow_legacy_v1_fallback", allowLegacyUpgradeSigV1,
	)

	registerCfg := api.RegisterConfig{
		DefaultServerAddr: strings.TrimSpace(os.Getenv("APIS_DEFAULT_SERVER_ADDR")),
		DefaultServerURL:  strings.TrimSpace(os.Getenv("APIS_DEFAULT_SERVER_URL")),
		ServerPublicKeys:  serverPubKeys,
	}
	baseURLResolver := api.NewTrustedBaseURLResolver(st, registerCfg)

	var onNodeStatusNotify atomic.Pointer[func(hub.NodeStatusEvent)]

	h, err := hub.New(st, hub.Config{
		DisableLegacyUpgradeSigV1: !allowLegacyUpgradeSigV1,
		SigningPrivateKey:         signingPrivKey,
		Logger:                    logger.With("component", "hub"),
		OnNodeStatus: func(ev hub.NodeStatusEvent) {
			logger.Info("node status changed",
				"node_id", ev.NodeID,
				"old_status", ev.OldStatus,
				"new_status", ev.NewStatus,
				"reason", ev.Reason,
			)
			broker.PublishNodeStatus(ev)
			if fnPtr := onNodeStatusNotify.Load(); fnPtr != nil && *fnPtr != nil {
				(*fnPtr)(ev)
			}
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

	notifyDispatcher, err := notify.NewDispatcher(notify.DispatcherConfig{
		Store:           st,
		Encryptor:       encryptor,
		BaseURLResolver: baseURLResolver,
		Logger:          logger.With("component", "notify"),
	})
	if err != nil {
		return fmt.Errorf("init notification dispatcher: %w", err)
	}
	// Run with a dedicated shutdown lifecycle controlled strictly by Shutdown()
	// so in-flight triage/execbus shutdown steps can still enqueue before Dispatcher
	// drains and exits ahead of Hub and SQLiteStore (H-03 independent 8s budget).
	const (
		httpShutdownBudget   = 8 * time.Second
		cronShutdownBudget   = 8 * time.Second
		notifyShutdownBudget = 8 * time.Second
	)
	notifyDispatcher.Start(context.Background())
	defer func() {
		onNodeStatusNotify.Store(nil)
		shutCtx, cancel := context.WithTimeout(context.Background(), notifyShutdownBudget)
		defer cancel()
		if cerr := notifyDispatcher.Shutdown(shutCtx); cerr != nil {
			logger.Warn("shutdown notification dispatcher failed", "err", cerr)
		}
	}()
	nodeNotifyFn := api.NewNodeStatusNotifyHandler(st, notifyDispatcher)
	onNodeStatusNotify.Store(&nodeNotifyFn)

	guardEngine := guard.NewDefault()

	llmTransportPool, err := netguard.NewTransportPool(llmNetCfg)
	if err != nil {
		return fmt.Errorf("init llm transport pool: %w", err)
	}
	defer llmTransportPool.Close()

	codexOAuthMgr, err := oauth.NewCodexOAuthManager(
		ctx,
		st.LLMProviders(),
		encryptor,
		llmNetCfg,
		logger.With("component", "codex-oauth"),
		oauth.WithTransportPool(llmTransportPool),
	)
	if err != nil {
		return fmt.Errorf("init codex oauth manager: %w", err)
	}

	llmClientFactory, err := providers.NewClientFactory(
		llmNetCfg,
		encryptor,
		codexOAuthMgr,
		providers.WithTransportPool(llmTransportPool),
	)
	if err != nil {
		return fmt.Errorf("init llm client factory: %w", err)
	}

	llmModelFetcher, err := providers.NewModelFetcher(
		llmNetCfg,
		providers.WithModelFetcherTransportPool(llmTransportPool),
	)
	if err != nil {
		return fmt.Errorf("init llm model fetcher: %w", err)
	}

	attCfg := resolveAttachmentConfig(opts.DBPath)
	attDir := attCfg.Dir
	var ownedTmpAttDir string
	if attDir == "" {
		tmpDir, mkErr := os.MkdirTemp("", "apis-attachments-*")
		if mkErr != nil {
			return fmt.Errorf("create temp attachments dir: %w", mkErr)
		}
		attDir = tmpDir
		ownedTmpAttDir = tmpDir
		defer func() {
			if rmErr := os.RemoveAll(ownedTmpAttDir); rmErr != nil {
				logger.Warn("cleanup temp attachments dir failed", "dir", ownedTmpAttDir, "err", rmErr)
			}
		}()
	}
	attStore, err := attachments.NewLocalStore(attDir)
	if err != nil {
		return fmt.Errorf("init attachment store: %w", err)
	}
	attCfg.Dir = attDir
	attCfg.Store = attStore
	logger.Info("session attachment storage configured",
		"dir", attCfg.Dir,
		"max_bytes", attCfg.MaxBytes,
		"max_per_message", attCfg.MaxPerMessage,
		"max_per_session", attCfg.MaxPerSession,
		"max_total_bytes", attCfg.MaxTotalBytes,
		"draft_ttl", attCfg.DraftTTL.String(),
		"gc_interval", attCfg.GCInterval.String(),
	)

	triageEngine, err := triage.NewEngine(triage.Config{
		Store:           st,
		Dispatcher:      triage.NewHubDispatcher(h),
		Guard:           guardEngine,
		ProviderFactory: llmClientFactory,
		Logger:          logger.With("component", "triage"),
	})
	if err != nil {
		return fmt.Errorf("init autonomous triage engine: %w", err)
	}
	defer func() {
		if cerr := triageEngine.Close(); cerr != nil {
			logger.Warn("close autonomous triage engine failed", "err", cerr)
		}
	}()

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:                    st,
		Attachments:              attStore,
		Dispatcher:               ai.NewHubDispatcher(h),
		Guard:                    guardEngine,
		SubagentRunner:           api.NewTriageSubagentRunner(triageEngine),
		ProviderFactory:          llmClientFactory,
		MasterKey:                masterKey,
		MaxAttachmentsPerMessage: attCfg.MaxPerMessage,
		EventSink:                broker.PublishAIEvent,
		Logger:                   logger.With("component", "ai"),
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

	disableOnlineReleaseSync := parseBoolEnv("APIS_DISABLE_ONLINE_RELEASE_SYNC", false)
	githubRepo, err := releases.ValidateGitHubRepo(os.Getenv("APIS_GITHUB_REPO"))
	if err != nil {
		return fmt.Errorf("validate github release repo config: %w", err)
	}
	githubToken := strings.TrimSpace(os.Getenv("APIS_GITHUB_TOKEN"))
	releasePubKey := strings.TrimSpace(os.Getenv("APIS_RELEASE_SIGNING_PUBLIC_KEY"))

	releaseCatalog := releases.NewCatalog(releases.Config{
		PrimaryDir:        opts.DownloadsDir,
		FallbackDir:       fallbackDownloadsDir,
		ReleasePublicKey:  releasePubKey,
		OnlineSyncEnabled: !disableOnlineReleaseSync,
		GitHubRepo:        githubRepo,
	})
	releaseSyncer, err := releases.NewGitHubSyncer(releases.GitHubSyncConfig{
		Enabled:          !disableOnlineReleaseSync,
		Catalog:          releaseCatalog,
		TargetDir:        opts.DownloadsDir,
		GitHubRepo:       githubRepo,
		GitHubToken:      githubToken,
		ReleasePublicKey: releasePubKey,
	})
	if err != nil {
		return fmt.Errorf("init github release syncer: %w", err)
	}
	defer releaseSyncer.Close()

	relSnap := releaseCatalog.Current()
	logger.Info("agent release catalog initialized",
		"ready", relSnap.Ready,
		"source", relSnap.Source,
		"target_version", relSnap.TargetVersion,
		"signed", relSnap.Signed,
		"assets", len(relSnap.Assets),
		"warnings", len(relSnap.Warnings),
		"online_sync_enabled", releaseSyncer.Enabled(),
		"github_repo", releaseSyncer.GitHubRepo(),
		"github_token_configured", githubToken != "",
	)

	upgradeMgr, err := upgrade.NewManager(upgrade.Config{
		Store:            st,
		Hub:              h,
		Catalog:          releaseCatalog,
		OnUpgradeUpdated: broker.PublishNodeUpgradeUpdated,
		Logger:           logger.With("component", "upgrade"),
	})
	if err != nil {
		return fmt.Errorf("init agent upgrade manager: %w", err)
	}
	defer func() {
		if cerr := upgradeMgr.Close(); cerr != nil {
			logger.Warn("close agent upgrade manager failed", "err", cerr)
		}
	}()
	h.SetUpgradeCallbacks(upgradeMgr.HubCallbacks())

	execBus, err := execbus.New(execbus.Config{
		Store:             st,
		Dispatcher:        execbus.NewHubDispatcher(h),
		Guard:             guardEngine,
		OnApprovalChanged: api.NewExternalApprovalChangeHandler(st, broker),
		OnApprovalPending: api.NewExternalApprovalPendingNotifyHandler(st, notifyDispatcher),
		Logger:            logger.With("component", "execbus"),
	})
	if err != nil {
		return fmt.Errorf("init external execution bus: %w", err)
	}
	defer func() {
		if cerr := execBus.Close(); cerr != nil {
			logger.Warn("close external execution bus failed", "err", cerr)
		}
	}()
	if expired, rerr := execBus.ReapOnce(ctx); rerr != nil {
		logger.Warn("initial external approval reap failed", "err", rerr)
	} else if expired > 0 {
		logger.Info("expired stale pending external approvals on startup", "count", expired)
	}
	execBus.StartReaper(ctx)

	cronScheduler, err := cron.NewScheduler(cron.Config{
		Store:           st,
		Engine:          triageEngine,
		NodeStates:      h,
		Notifier:        notifyDispatcher,
		BaseURLResolver: baseURLResolver,
		Logger:          logger.With("component", "cron"),
	})
	if err != nil {
		return fmt.Errorf("init cron triage scheduler: %w", err)
	}
	cronScheduler.Start(context.Background())
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), cronShutdownBudget)
		defer cancel()
		if cerr := cronScheduler.Shutdown(shutCtx); cerr != nil {
			logger.Warn("shutdown cron triage scheduler failed", "err", cerr)
		}
	}()

	apiSrv, err := api.NewServer(api.ServerConfig{
		Store:            st,
		Hub:              h,
		Guard:            guardEngine,
		Orchestrator:     orch,
		ExecBus:          execBus,
		TriageEngine:     triageEngine,
		NotifyDispatcher: notifyDispatcher,
		CronScheduler:    cronScheduler,
		SSEBroker:        broker,
		Attachments:      attCfg,
		ReleaseCatalog:   releaseCatalog,
		ReleaseSyncer:    releaseSyncer,
		UpgradeManager:   upgradeMgr,
		StartedAt:        serverStartedAt,
		RegisterConfig:   registerCfg,
		MasterKey:             masterKey,
		Encryptor:             encryptor,
		NetGuardConfig:        llmNetCfg,
		LLMClientFactory:      llmClientFactory,
		LLMModelFetcher:       llmModelFetcher,
		CodexOAuthManager:     codexOAuthMgr,
		JWTSecret:             jwtSecret,
		InitialAdminPassword:  os.Getenv("APIS_INITIAL_ADMIN_PASSWORD"),
		CookieSecure:          parseBoolEnv("APIS_COOKIE_SECURE", false),
		TrustProxyHeaders:     parseBoolEnv("APIS_TRUST_PROXY_HEADERS", false),
		TrustedProxyCIDRs:     parseCSVEnv("APIS_TRUSTED_PROXY_CIDRS"),
		TrustedClientIPHeader: strings.TrimSpace(os.Getenv("APIS_CLIENT_IP_HEADER")),
		AllowedOrigins:        parseCSVEnv("APIS_ALLOWED_ORIGINS"),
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
		// H-03: Give HTTP, Cron, and Notify (in defer) separate bounded budgets
		// so a slow HTTP drain never starves Cron or Notify drainage ahead of SQLite close.
		httpCtx, httpCancel := context.WithTimeout(context.Background(), httpShutdownBudget)
		if serr := httpSrv.Shutdown(httpCtx); serr != nil {
			logger.Warn("http server graceful shutdown error", "err", serr)
		}
		httpCancel()

		cronCtx, cronCancel := context.WithTimeout(context.Background(), cronShutdownBudget)
		if cerr := cronScheduler.Shutdown(cronCtx); cerr != nil {
			logger.Warn("cron scheduler graceful shutdown error", "err", cerr)
		}
		cronCancel()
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
			switch name {
			case "SHA256SUMS", "SHA256SUMS.sig":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
			case "agent-manifest.json":
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
			default:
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

func resolveLLMNetGuardConfig() (netguard.Config, error) {
	cfg, err := netguard.ConfigFromEnv()
	if err != nil {
		if errors.Is(err, netguard.ErrInvalidPolicy) {
			return netguard.Config{}, fmt.Errorf(
				"invalid %s=%q: valid values are %q, %q, %q: %w",
				netguard.EnvSSRFPolicy,
				strings.TrimSpace(os.Getenv(netguard.EnvSSRFPolicy)),
				netguard.PolicyBalanced,
				netguard.PolicyStrict,
				netguard.PolicyAllowPrivate,
				err,
			)
		}
		if errors.Is(err, netguard.ErrInvalidAllowlistEntry) {
			return netguard.Config{}, fmt.Errorf(
				"invalid %s: %w",
				netguard.EnvAllowedPrivateHosts,
				err,
			)
		}
		return netguard.Config{}, fmt.Errorf("resolve llm netguard config: %w", err)
	}
	return cfg, nil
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

// resolveServerSigningKey loads or initializes the central server's Ed25519
// signing keypair persisted at <data-dir>/.server-signing.key (strict 0600)
// and returns the private key plus 1..2 canonical Base64 public keys (only
// public keys are ever exposed externally).
func resolveServerSigningKey(dbPath, explicitKeyPath, extraPubKeyRaw string) (ed25519.PrivateKey, []string, error) {
	keyFile := strings.TrimSpace(explicitKeyPath)
	if keyFile == "" && dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		keyFile = filepath.Join(filepath.Dir(dbPath), ".server-signing.key")
	}

	var privKey ed25519.PrivateKey
	if keyFile != "" {
		info, statErr := os.Stat(keyFile)
		if statErr == nil {
			if info.IsDir() {
				return nil, nil, fmt.Errorf("server signing key path %q is a directory", keyFile)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
				return nil, nil, fmt.Errorf("server signing key %q has overly permissive mode %04o; require 0600", keyFile, info.Mode().Perm())
			}
			raw, err := os.ReadFile(keyFile)
			if err != nil {
				return nil, nil, fmt.Errorf("read server signing key %q: %w", keyFile, err)
			}
			seed, err := hex.DecodeString(strings.TrimSpace(string(raw)))
			if err != nil || len(seed) != ed25519.SeedSize {
				return nil, nil, fmt.Errorf("invalid server signing key %q: expected %d-byte hex Ed25519 seed (refusing to overwrite)", keyFile, ed25519.SeedSize)
			}
			privKey = ed25519.NewKeyFromSeed(seed)
		} else if errors.Is(statErr, os.ErrNotExist) {
			if dir := filepath.Dir(keyFile); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return nil, nil, fmt.Errorf("create signing key directory %q: %w", dir, err)
				}
			}
			seed := make([]byte, ed25519.SeedSize)
			if _, err := rand.Read(seed); err != nil {
				return nil, nil, fmt.Errorf("generate Ed25519 signing seed: %w", err)
			}
			if err := writeSecretFileAtomic(keyFile, []byte(hex.EncodeToString(seed)+"\n"), 0o600); err != nil {
				return nil, nil, fmt.Errorf("persist server signing key %q: %w", keyFile, err)
			}
			privKey = ed25519.NewKeyFromSeed(seed)
		} else {
			return nil, nil, fmt.Errorf("stat server signing key %q: %w", keyFile, statErr)
		}
	} else {
		_, ephemeralPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, nil, fmt.Errorf("generate ephemeral Ed25519 signing key: %w", err)
		}
		privKey = ephemeralPriv
	}

	pubKey, ok := privKey.Public().(ed25519.PublicKey)
	if !ok {
		return nil, nil, fmt.Errorf("derive Ed25519 public key: %w", protocol.ErrInvalidPrivateKey)
	}
	primaryPubB64, err := protocol.EncodeServerPublicKey(pubKey)
	if err != nil {
		return nil, nil, fmt.Errorf("encode Ed25519 public key: %w", err)
	}

	rawPubKeys := []string{primaryPubB64}
	if extra := strings.TrimSpace(extraPubKeyRaw); extra != "" {
		rawPubKeys = append(rawPubKeys, extra)
	}
	parsedPubs, err := protocol.ParseServerPublicKeys(rawPubKeys)
	if err != nil {
		return nil, nil, fmt.Errorf("validate server signing public keys: %w", err)
	}
	canonicalPubs := make([]string, 0, len(parsedPubs))
	for _, pub := range parsedPubs {
		encoded, err := protocol.EncodeServerPublicKey(pub)
		if err != nil {
			return nil, nil, fmt.Errorf("canonicalize server public key: %w", err)
		}
		canonicalPubs = append(canonicalPubs, encoded)
	}
	return privKey, canonicalPubs, nil
}

func writeSecretFileAtomic(targetPath string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	var randSuffix [8]byte
	if _, err := rand.Read(randSuffix[:]); err != nil {
		return fmt.Errorf("generate temp suffix: %w", err)
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.tmp.%s", filepath.Base(targetPath), hex.EncodeToString(randSuffix[:])))

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("create temp key file %q: %w", tmpPath, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := f.Chmod(perm); err != nil {
			_ = f.Close()
			return fmt.Errorf("chmod temp key file %q: %w", tmpPath, err)
		}
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp key file %q: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp key file %q: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp key file %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("rename temp key file to %q: %w", targetPath, err)
	}
	cleanup = false
	if runtime.GOOS != "windows" {
		if err := os.Chmod(targetPath, perm); err != nil {
			return fmt.Errorf("chmod key file %q: %w", targetPath, err)
		}
	}
	return nil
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

func parseCSVEnv(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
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

func parseIntEnv(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func parseInt64Env(key string, fallback int64, allowZero bool) (int64, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback, false
	}
	if v < 0 || (!allowZero && v == 0) {
		return fallback, false
	}
	return v, true
}

func parseDurationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func resolveAttachmentConfig(dbPath string) api.AttachmentConfig {
	attDir := strings.TrimSpace(os.Getenv("APIS_ATTACHMENTS_DIR"))
	if attDir == "" && dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		baseDir := filepath.Dir(dbPath)
		if baseDir == "" {
			baseDir = "."
		}
		attDir = filepath.Join(baseDir, "attachments")
	}

	maxBytes, _ := parseInt64Env("APIS_ATTACHMENT_MAX_BYTES", attachments.DefaultMaxBytes, false)
	maxTotalBytes, maxTotalSet := parseInt64Env("APIS_ATTACHMENT_MAX_TOTAL_BYTES", attachments.DefaultMaxTotalBytes, true)

	return api.AttachmentConfig{
		Dir:              attDir,
		MaxBytes:         maxBytes,
		MaxPerMessage:    parseIntEnv("APIS_ATTACHMENT_MAX_PER_MESSAGE", attachments.DefaultMaxPerMessage),
		MaxPerSession:    parseIntEnv("APIS_ATTACHMENT_MAX_PER_SESSION", attachments.DefaultMaxPerSession),
		MaxTotalBytes:    maxTotalBytes,
		MaxTotalBytesSet: maxTotalSet,
		DraftTTL:         parseDurationEnv("APIS_ATTACHMENT_DRAFT_TTL", attachments.DefaultDraftTTL),
		GCInterval:       parseDurationEnv("APIS_ATTACHMENT_GC_INTERVAL", attachments.DefaultGCInterval),
	}
}

func writeVersionJSON(w io.Writer, info buildinfo.Info) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(info)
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
