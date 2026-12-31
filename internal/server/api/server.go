package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/cron"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/mcp"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
	"github.com/OOKAMISAMA/APIS/internal/server/upgrade"
)

// CodexOAuthService defines the OAuth lifecycle operations required by the API
// server and providers.ClientFactory. *oauth.CodexOAuthManager satisfies this
// interface directly.
type CodexOAuthService interface {
	providers.CodexTokenProvider
	StartPKCEFlow(providerID string) (*oauth.PKCEFlowStartResult, error)
	ExchangeCallback(ctx context.Context, flowID, callbackInput string) (*oauth.ExchangeResult, error)
	ExchangeCode(ctx context.Context, flowID, code, state string) (*oauth.ExchangeResult, error)
	ConsumePendingOAuth(id string) (*oauth.PendingOAuthCredentials, error)
	ManualRefresh(ctx context.Context, providerID string) (*oauth.ExchangeResult, error)
	RevokeProvider(ctx context.Context, providerID string) error
	ApplyOAuthCredentials(ctx context.Context, providerID, tokensEncrypted, accountID string, expiresAt *time.Time) error
	RebindPendingCredentialsForOrigin(creds *oauth.PendingOAuthCredentials, baseURL string) (string, error)
	RunExclusive(ctx context.Context, providerID string, revokeFlows bool, fn func() error) error
	CleanupProvider(providerID string)
}

var _ CodexOAuthService = (*oauth.CodexOAuthManager)(nil)

// UsageHealthProvider exposes lock-free health metrics for the asynchronous
// token usage ledger recorder. *usage.AsyncRecorder satisfies this interface.
type UsageHealthProvider interface {
	Health() usage.HealthSnapshot
}

var _ UsageHealthProvider = (*usage.AsyncRecorder)(nil)

// ServerConfig configures the APIS HTTP REST API and unified SSE gateway.
type ServerConfig struct {
	Store            store.Store
	Hub              *hub.Hub
	Guard            *guard.Engine
	Orchestrator     *ai.Orchestrator
	ExecBus          *execbus.Bus
	TriageEngine     *triage.Engine
	NotifyDispatcher    *notify.Dispatcher
	CronScheduler       *cron.Scheduler
	UsageHealthProvider UsageHealthProvider
	SSEBroker           *SSEBroker

	// RegistrationService may be injected; if nil, NewServer initializes one using Store, Hub, and RegisterConfig.
	RegistrationService *RegistrationService
	RegisterConfig      RegisterConfig

	// MasterKey is the 32-byte key used for AES-256-GCM encryption of LLM API keys.
	// If Encryptor is provided directly, Encryptor takes precedence.
	MasterKey []byte
	Encryptor *store.Encryptor

	// Auth and rate-limiting settings.
	JWTSecret             []byte
	JWTTTL                time.Duration
	InitialAdminPassword  string
	CookieSecure          bool
	TrustProxyHeaders     bool
	TrustedProxyCIDRs     []string
	TrustedClientIPHeader string
	AllowedOrigins        []string
	LoginRateLimitMax              int
	LoginRateLimitWindow           time.Duration
	MaxPasswordVerifyConcurrency   int
	ServiceTokenRateLimitMax       int
	ServiceTokenRateLimitWindow    time.Duration
	ServiceTokenRateLimitLockout   time.Duration

	// SSE settings.
	SSEPingInterval       time.Duration
	SSEWriteTimeout       time.Duration
	SSEMaxConnections     int
	HeartbeatPollInterval time.Duration

	// Session image attachments storage, quotas, and GC.
	Attachments AttachmentConfig

	// Multi-protocol LLM components (optional; sensible defaults constructed when nil).
	NetGuardConfig    netguard.Config
	LLMClientFactory  *providers.ClientFactory
	LLMModelFetcher   *providers.ModelFetcher
	CodexOAuthManager CodexOAuthService

	// Optional HTTP client used for LLM provider connectivity testing.
	LLMTestHTTPClient *http.Client
	// Optional override for LLM provider connectivity testing in tests.
	LLMTestFunc func(ctx context.Context, cfg ai.ClientConfig) (*ai.ConnectionTestResult, error)

	// ReleaseCatalog indexes hosted local/builtin Agent release binaries.
	// If nil, NewServer initializes an empty catalog.
	ReleaseCatalog *releases.Catalog
	// ReleaseSyncer handles admin-triggered manual GitHub Releases synchronization.
	// When nil or disabled, POST /api/v1/system/agent-releases/sync returns 403 and
	// GET /api/v1/system/version reports online_sync_enabled=false.
	ReleaseSyncer *releases.GitHubSyncer
	// UpgradeManager manages remote Agent self-update orchestration.
	// If nil and Hub != nil, NewServer creates and wires a default manager.
	UpgradeManager *upgrade.Manager
	// StartedAt records central server startup timestamp for uptime reporting.
	StartedAt time.Time

	// Optional clock override for deterministic tests.
	Now func() time.Time
}

// Server serves all APIS REST APIs, admin JWT auth, node registration/management,
// AI session orchestration, audit queries, settings, and the unified SSE stream.
type Server struct {
	cfg           ServerConfig
	store         store.Store
	hub           *hub.Hub
	guard         *guard.Engine
	orchestrator  *ai.Orchestrator
	registration  *RegistrationService
	encryptor     *store.Encryptor
	clientFactory *providers.ClientFactory
	modelFetcher  *providers.ModelFetcher
	oauthMgr      CodexOAuthService
	ownedPool        *netguard.TransportPool
	auth             *authManager
	serviceTokenAuth *serviceTokenAuth
	sse              *SSEBroker
	ownsSSE          bool
	execBus          *execbus.Bus
	ownsExecBus      bool
	triageEngine         *triage.Engine
	ownsTriageEngine     bool
	notifyDispatcher     *notify.Dispatcher
	ownsNotifyDispatcher bool
	cronScheduler        *cron.Scheduler
	ownsCronScheduler    bool
	usageHealth          UsageHealthProvider
	externalSvc          *mcp.Service
	mcpHandler       *mcp.Handler
	approvalChangedFn func(ctx context.Context, execID string)
	attachments      attachments.AttachmentStore
	ownedAttDir   string
	uploadSem      chan struct{}
	releases       *releases.Catalog
	releaseSyncer  *releases.GitHubSyncer
	upgrades       *upgrade.Manager
	ownsUpgrades   bool
	startedAt      time.Time
	nowFn         func() time.Time

	baseCtx    context.Context
	baseCancel context.CancelFunc

	runsMu          sync.Mutex
	closing         bool
	sessionRuns     map[string]struct{}
	forkingSessions map[string]int
	bgWG            sync.WaitGroup

	// lastHeartbeats tracks last published heartbeat timestamp per node for Hub polling.
	hbMu           sync.Mutex
	lastHeartbeats map[string]time.Time
}

// NewServer constructs a fully wired APIS HTTP API & SSE server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("new api server: nil store: %w", ErrInvalidRequest)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	guardEngine := cfg.Guard
	if guardEngine == nil {
		guardEngine = guard.NewDefault()
	}

	enc := cfg.Encryptor
	if enc == nil && len(cfg.MasterKey) > 0 {
		var err error
		enc, err = store.NewEncryptor(cfg.MasterKey)
		if err != nil {
			return nil, fmt.Errorf("new api server init encryptor: %w", err)
		}
	}

	regSvc := cfg.RegistrationService
	if regSvc == nil {
		var revoker NodeRevoker
		if cfg.Hub != nil {
			revoker = cfg.Hub
		}
		regCfg := cfg.RegisterConfig
		if regCfg.Now == nil {
			regCfg.Now = nowFn
		}
		if len(regCfg.ServerPublicKeys) == 0 && cfg.Hub != nil {
			if pub := cfg.Hub.ServerPublicKeyBase64(); pub != "" {
				regCfg.ServerPublicKeys = []string{pub}
			}
		}
		var err error
		regSvc, err = NewRegistrationService(cfg.Store, revoker, regCfg)
		if err != nil {
			return nil, fmt.Errorf("new api server init registration service: %w", err)
		}
	}

	authMgr, err := newAuthManager(cfg.Store, cfg, nowFn)
	if err != nil {
		return nil, fmt.Errorf("new api server init auth: %w", err)
	}
	stAuth := newServiceTokenAuth(cfg.Store, authMgr, cfg, nowFn)

	broker := cfg.SSEBroker
	ownsSSE := false
	if broker == nil {
		broker = NewSSEBroker()
		ownsSSE = true
	}
	if cfg.SSEMaxConnections > 0 {
		broker.SetMaxSubscribers(cfg.SSEMaxConnections)
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())

	netCfg := cfg.NetGuardConfig
	if netCfg.Policy == "" {
		netCfg.Policy = netguard.PolicyBalanced
	}

	cleanupOnErr := func() {
		baseCancel()
		stAuth.close()
		if ownsSSE {
			broker.Close()
		}
	}

	var ownedPool *netguard.TransportPool
	needPool := cfg.LLMTestHTTPClient == nil &&
		((cfg.CodexOAuthManager == nil && enc != nil) || cfg.LLMClientFactory == nil || cfg.LLMModelFetcher == nil)
	if needPool {
		ownedPool, err = netguard.NewTransportPool(netCfg)
		if err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("new api server init transport pool: %w", err)
		}
	}

	cleanupOnErrFull := func() {
		if ownedPool != nil {
			ownedPool.Close()
		}
		cleanupOnErr()
	}

	oauthMgr := cfg.CodexOAuthManager
	if oauthMgr == nil && enc != nil {
		var oauthOpts []oauth.CodexManagerOption
		if ownedPool != nil {
			oauthOpts = append(oauthOpts, oauth.WithTransportPool(ownedPool))
		}
		oauthMgr, err = oauth.NewCodexOAuthManager(baseCtx, cfg.Store.LLMProviders(), enc, netCfg, slog.Default(), oauthOpts...)
		if err != nil {
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init codex oauth manager: %w", err)
		}
	}

	clientFactory := cfg.LLMClientFactory
	if clientFactory == nil {
		var factoryOpts []providers.FactoryOption
		if cfg.LLMTestHTTPClient != nil {
			testHTTP := cfg.LLMTestHTTPClient
			factoryOpts = append(factoryOpts, providers.WithHTTPClientBuilder(func(store.ProviderType) (*http.Client, error) {
				return testHTTP, nil
			}))
		} else if ownedPool != nil {
			factoryOpts = append(factoryOpts, providers.WithTransportPool(ownedPool))
		}
		clientFactory, err = providers.NewClientFactory(netCfg, enc, oauthMgr, factoryOpts...)
		if err != nil {
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init llm client factory: %w", err)
		}
	}

	modelFetcher := cfg.LLMModelFetcher
	if modelFetcher == nil {
		var fetcherOpts []providers.ModelFetcherOption
		if cfg.LLMTestHTTPClient != nil {
			testHTTP := cfg.LLMTestHTTPClient
			fetcherOpts = append(fetcherOpts, providers.WithModelFetcherHTTPClientBuilder(func(store.ProviderType) (*http.Client, error) {
				return testHTTP, nil
			}))
		} else if ownedPool != nil {
			fetcherOpts = append(fetcherOpts, providers.WithModelFetcherTransportPool(ownedPool))
		}
		modelFetcher, err = providers.NewModelFetcher(netCfg, fetcherOpts...)
		if err != nil {
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init llm model fetcher: %w", err)
		}
	}

	attStore := cfg.Attachments.Store
	ownedAttDir := ""
	if attStore == nil && cfg.Attachments.Dir == "" && cfg.Orchestrator != nil && cfg.Orchestrator.AttachmentStore() != nil {
		attStore = cfg.Orchestrator.AttachmentStore()
	}
	if attStore == nil {
		attDir := cfg.Attachments.Dir
		if attDir == "" {
			tmpDir, mkErr := os.MkdirTemp("", "apis-attachments-*")
			if mkErr != nil {
				cleanupOnErrFull()
				return nil, fmt.Errorf("new api server create temp attachments dir: %w", mkErr)
			}
			attDir = tmpDir
			ownedAttDir = tmpDir
		}
		var stErr error
		attStore, stErr = attachments.NewLocalStore(attDir)
		if stErr != nil {
			if ownedAttDir != "" {
				_ = os.RemoveAll(ownedAttDir)
			}
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init attachments store: %w", stErr)
		}
	}

	uploadConc := cfg.Attachments.MaxUploadConcurrency
	if uploadConc <= 0 {
		uploadConc = attachments.DefaultMaxUploadConcurrency
	}

	releaseCatalog := cfg.ReleaseCatalog
	if releaseCatalog == nil {
		releaseCatalog = releases.NewCatalog(releases.Config{Now: nowFn})
	}
	upgradeMgr := cfg.UpgradeManager
	ownsUpgrades := false
	if upgradeMgr == nil && cfg.Hub != nil {
		upgradeMgr, err = upgrade.NewManager(upgrade.Config{
			Store:            cfg.Store,
			Hub:              cfg.Hub,
			Catalog:          releaseCatalog,
			OnUpgradeUpdated: broker.PublishNodeUpgradeUpdated,
			Now:              nowFn,
		})
		if err != nil {
			if ownedAttDir != "" {
				_ = os.RemoveAll(ownedAttDir)
			}
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init upgrade manager: %w", err)
		}
		ownsUpgrades = true
		cfg.Hub.SetUpgradeCallbacks(upgradeMgr.HubCallbacks())
	}
	startedAt := cfg.StartedAt.UTC()
	if startedAt.IsZero() {
		startedAt = nowFn().UTC()
	}

	approvalChangedFn := newExternalApprovalChangeHandlerWithClock(cfg.Store, broker, nowFn)
	consoleURLResolver := NewConsoleBaseURLResolver(cfg.Store)

	var isNodeOnlineFn func(nodeID string) bool
	if cfg.Hub != nil {
		h := cfg.Hub
		isNodeOnlineFn = func(nodeID string) bool {
			st, ok := h.GetNodeState(nodeID)
			return ok && st.Status == store.NodeStatusOnline
		}
	}

	notifyDispatcher := cfg.NotifyDispatcher
	ownsNotifyDispatcher := false
	if notifyDispatcher == nil && enc != nil && cfg.Store != nil {
		notifyDispatcher, err = notify.NewDispatcher(notify.DispatcherConfig{
			Store:           cfg.Store,
			Encryptor:       enc,
			BaseURLResolver: consoleURLResolver,
			IsNodeOnline:    isNodeOnlineFn,
			Now:             nowFn,
		})
		if err != nil {
			if ownsUpgrades && upgradeMgr != nil {
				_ = upgradeMgr.Close()
			}
			if ownedAttDir != "" {
				_ = os.RemoveAll(ownedAttDir)
			}
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init notify dispatcher: %w", err)
		}
		ownsNotifyDispatcher = true
		notifyDispatcher.Start(baseCtx)
	}

	execBus := cfg.ExecBus
	ownsExecBus := false
	if execBus == nil && cfg.Hub != nil && cfg.Store != nil && guardEngine != nil {
		execBus, err = execbus.New(execbus.Config{
			Store:             cfg.Store,
			Dispatcher:        execbus.NewHubDispatcher(cfg.Hub),
			Guard:             guardEngine,
			OnApprovalChanged: approvalChangedFn,
			OnApprovalPending: NewExternalApprovalPendingNotifyHandler(cfg.Store, notifyDispatcher),
			Now:               nowFn,
		})
		if err != nil {
			if ownsNotifyDispatcher && notifyDispatcher != nil {
				shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = notifyDispatcher.Shutdown(shutCtx)
				shutCancel()
			}
			if ownsUpgrades && upgradeMgr != nil {
				_ = upgradeMgr.Close()
			}
			if ownedAttDir != "" {
				_ = os.RemoveAll(ownedAttDir)
			}
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init execbus: %w", err)
		}
		ownsExecBus = true
		execBus.StartReaper(baseCtx)
	}

	triageEngine := cfg.TriageEngine
	ownsTriageEngine := false
	if triageEngine == nil && cfg.Hub != nil && cfg.Store != nil && guardEngine != nil {
		triageEngine, err = triage.NewEngine(triage.Config{
			Store:           cfg.Store,
			Dispatcher:      triage.NewHubDispatcher(cfg.Hub),
			Guard:           guardEngine,
			ProviderFactory: clientFactory,
			Now:             nowFn,
		})
		if err != nil {
			if ownsExecBus && execBus != nil {
				_ = execBus.Close()
			}
			if ownsNotifyDispatcher && notifyDispatcher != nil {
				shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = notifyDispatcher.Shutdown(shutCtx)
				shutCancel()
			}
			if ownsUpgrades && upgradeMgr != nil {
				_ = upgradeMgr.Close()
			}
			if ownedAttDir != "" {
				_ = os.RemoveAll(ownedAttDir)
			}
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init triage engine: %w", err)
		}
		ownsTriageEngine = true
	}

	cronScheduler := cfg.CronScheduler
	ownsCronScheduler := false
	if cronScheduler == nil && triageEngine != nil && cfg.Store != nil {
		var nodeStates cron.NodeStateProvider
		if cfg.Hub != nil {
			nodeStates = cfg.Hub
		}
		cronScheduler, err = cron.NewScheduler(cron.Config{
			Store:           cfg.Store,
			Engine:          triageEngine,
			NodeStates:      nodeStates,
			Notifier:        notifyDispatcher,
			BaseURLResolver: consoleURLResolver,
			Now:             nowFn,
		})
		if err != nil {
			if ownsTriageEngine && triageEngine != nil {
				_ = triageEngine.Close()
			}
			if ownsExecBus && execBus != nil {
				_ = execBus.Close()
			}
			if ownsNotifyDispatcher && notifyDispatcher != nil {
				shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = notifyDispatcher.Shutdown(shutCtx)
				shutCancel()
			}
			if ownsUpgrades && upgradeMgr != nil {
				_ = upgradeMgr.Close()
			}
			if ownedAttDir != "" {
				_ = os.RemoveAll(ownedAttDir)
			}
			cleanupOnErrFull()
			return nil, fmt.Errorf("new api server init cron scheduler: %w", err)
		}
		ownsCronScheduler = true
		cronScheduler.Start(baseCtx)
	}

	// H-02: Wire POST /api/v1/nodes/{id}/revoke to fence and synchronously cancel
	// in-flight triage commands before credential revocation severs the transport.
	if triageEngine != nil && regSvc != nil && regSvc.getBeforeRevokeNode() == nil {
		te := triageEngine
		regSvc.SetBeforeRevokeNode(func(ctx context.Context, nodeID string) (func(), RevokeNodeCancelStats, error) {
			unfence := te.FenceNode(nodeID)
			report := te.CancelByNodeDetailed(ctx, nodeID)
			return unfence, RevokeNodeCancelStats{
				DeliveredCancels:   report.Delivered,
				UndeliveredCancels: report.Undelivered,
				OfflineSkipped:     report.OfflineSkipped,
				CancelWarnings:     report.Warnings,
			}, report.UndeliveredErr
		})
	}

	s := &Server{
		cfg:               cfg,
		store:             cfg.Store,
		hub:               cfg.Hub,
		guard:             guardEngine,
		orchestrator:      cfg.Orchestrator,
		registration:      regSvc,
		encryptor:         enc,
		clientFactory:     clientFactory,
		modelFetcher:      modelFetcher,
		oauthMgr:          oauthMgr,
		ownedPool:         ownedPool,
		auth:              authMgr,
		serviceTokenAuth:  stAuth,
		sse:               broker,
		ownsSSE:           ownsSSE,
		execBus:           execBus,
		ownsExecBus:       ownsExecBus,
		triageEngine:         triageEngine,
		ownsTriageEngine:     ownsTriageEngine,
		notifyDispatcher:     notifyDispatcher,
		ownsNotifyDispatcher: ownsNotifyDispatcher,
		cronScheduler:        cronScheduler,
		ownsCronScheduler:    ownsCronScheduler,
		usageHealth:          cfg.UsageHealthProvider,
		approvalChangedFn:    approvalChangedFn,
		attachments:       attStore,
		ownedAttDir:       ownedAttDir,
		uploadSem:         make(chan struct{}, uploadConc),
		releases:          releaseCatalog,
		releaseSyncer:     cfg.ReleaseSyncer,
		upgrades:          upgradeMgr,
		ownsUpgrades:      ownsUpgrades,
		startedAt:         startedAt,
		nowFn:             nowFn,
		baseCtx:           baseCtx,
		baseCancel:        baseCancel,
		sessionRuns:       make(map[string]struct{}),
		forkingSessions:   make(map[string]int),
		lastHeartbeats:    make(map[string]time.Time),
	}

	externalSvc, err := mcp.NewService(mcp.ServiceConfig{
		Store:           cfg.Store,
		ExecBus:         execBus,
		TriageEngine:    triageEngine,
		ListNodesByIDs:  s.listExternalNodesByIDs,
		ApprovalBaseURL: s.deriveExternalBaseURL,
		SanitizeOutput:  ai.StripANSI,
		Now:             nowFn,
	})
	if err != nil {
		if ownsCronScheduler && cronScheduler != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = cronScheduler.Shutdown(shutCtx)
			shutCancel()
		}
		if ownsTriageEngine && triageEngine != nil {
			_ = triageEngine.Close()
		}
		if ownsExecBus && execBus != nil {
			_ = execBus.Close()
		}
		if ownsNotifyDispatcher && notifyDispatcher != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = notifyDispatcher.Shutdown(shutCtx)
			shutCancel()
		}
		if ownsUpgrades && upgradeMgr != nil {
			_ = upgradeMgr.Close()
		}
		if ownedAttDir != "" {
			_ = os.RemoveAll(ownedAttDir)
		}
		cleanupOnErrFull()
		return nil, fmt.Errorf("new api server init external mcp service: %w", err)
	}
	mcpHandler, err := mcp.NewHandler(externalSvc, ServiceTokenFromContext)
	if err != nil {
		if ownsCronScheduler && cronScheduler != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = cronScheduler.Shutdown(shutCtx)
			shutCancel()
		}
		if ownsTriageEngine && triageEngine != nil {
			_ = triageEngine.Close()
		}
		if ownsExecBus && execBus != nil {
			_ = execBus.Close()
		}
		if ownsNotifyDispatcher && notifyDispatcher != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = notifyDispatcher.Shutdown(shutCtx)
			shutCancel()
		}
		if ownsUpgrades && upgradeMgr != nil {
			_ = upgradeMgr.Close()
		}
		if ownedAttDir != "" {
			_ = os.RemoveAll(ownedAttDir)
		}
		cleanupOnErrFull()
		return nil, fmt.Errorf("new api server init mcp handler: %w", err)
	}
	s.externalSvc = externalSvc
	s.mcpHandler = mcpHandler
	if s.cfg.Attachments.VisionSupportChecker == nil {
		s.cfg.Attachments.VisionSupportChecker = s.defaultSessionVisionSupport
	}

	// Hydrate persisted L1 guard policy if present in settings.
	hydrateCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()
	if err := s.hydrateGuardPolicy(hydrateCtx); err != nil {
		if ownsCronScheduler && cronScheduler != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = cronScheduler.Shutdown(shutCtx)
			shutCancel()
		}
		if ownsTriageEngine && triageEngine != nil {
			_ = triageEngine.Close()
		}
		if ownsExecBus && execBus != nil {
			_ = execBus.Close()
		}
		if ownsNotifyDispatcher && notifyDispatcher != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = notifyDispatcher.Shutdown(shutCtx)
			shutCancel()
		}
		if ownsUpgrades && upgradeMgr != nil {
			_ = upgradeMgr.Close()
		}
		if ownedAttDir != "" {
			_ = os.RemoveAll(ownedAttDir)
		}
		cleanupOnErrFull()
		return nil, fmt.Errorf("new api server hydrate guard policy: %w", err)
	}

	if s.hub != nil && cfg.HeartbeatPollInterval > 0 {
		s.bgWG.Add(1)
		go s.pollHubHeartbeats(cfg.HeartbeatPollInterval)
	}

	s.bgWG.Add(1)
	go s.runAuthMaintenance(defaultAuthCleanupInterval)

	if s.attachments != nil && !cfg.Attachments.DisableBackgroundGC {
		gc := attachments.NewGarbageCollector(attachments.GCConfig{
			DB:           s.store,
			BlobStore:    s.attachments,
			DraftTTL:     cfg.Attachments.DraftTTL,
			Interval:     cfg.Attachments.GCInterval,
			StartupDelay: cfg.Attachments.GCStartupDelay,
			Now:          nowFn,
		})
		s.bgWG.Add(1)
		doneCh := gc.Start(baseCtx)
		go func() {
			defer s.bgWG.Done()
			<-doneCh
		}()
	}

	return s, nil
}

func (s *Server) hydrateGuardPolicy(ctx context.Context) error {
	setting, err := s.store.Settings().Get(ctx, store.SettingKeyL1CustomWhitelist)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	var guardCfg guard.Config
	if err := json.Unmarshal([]byte(setting.ValueJSON), &guardCfg); err != nil {
		return nil
	}
	return s.guard.UpdatePolicy(guardCfg)
}

func (s *Server) runAuthMaintenance(interval time.Duration) {
	defer s.bgWG.Done()
	if interval <= 0 {
		interval = defaultAuthCleanupInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.baseCtx.Done():
			return
		case <-ticker.C:
			now := s.now()
			s.auth.limiter.sweep(now)
			if s.serviceTokenAuth != nil {
				s.serviceTokenAuth.sweep(now)
			}
			cleanupCtx, cancel := context.WithTimeout(s.baseCtx, 5*time.Second)
			s.auth.cleanupExpiredRevocations(cleanupCtx)
			cancel()
		}
	}
}

func (s *Server) pollHubHeartbeats(interval time.Duration) {
	defer s.bgWG.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.baseCtx.Done():
			return
		case <-ticker.C:
			states := s.hub.ListNodeStates()
			for _, st := range states {
				if st.LastHeartbeatAt.IsZero() {
					continue
				}
				s.hbMu.Lock()
				prev := s.lastHeartbeats[st.NodeID]
				changed := st.LastHeartbeatAt.After(prev)
				if changed {
					s.lastHeartbeats[st.NodeID] = st.LastHeartbeatAt
				}
				s.hbMu.Unlock()
				if changed {
					s.sse.PublishNodeHeartbeat(NodeHeartbeatEvent{
						NodeID:          st.NodeID,
						Status:          st.Status,
						Metrics:         st.Metrics,
						LastHeartbeatAt: st.LastHeartbeatAt,
					})
				}
			}
		}
	}
}

// SSEBroker returns the unified SSEBroker managed by this Server.
func (s *Server) SSEBroker() *SSEBroker {
	return s.sse
}

// TriageEngine returns the autonomous L1 triage engine managed by this Server (may be nil).
func (s *Server) TriageEngine() *triage.Engine {
	return s.triageEngine
}

// RegisterRoutes registers all REST API, Agent Hub (if configured), and SSE
// endpoints on mux. Note: callers using RegisterRoutes directly should apply
// Server.AuthMiddleware(mux) or prefer Server.Handler().
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	// 1. Health
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)

	// 2. Auth
	mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)
	mux.HandleFunc("POST /api/v1/auth/setup", s.handleAuthSetup)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("GET /api/v1/auth/me", s.handleAuthMe)
	mux.HandleFunc("POST /api/v1/auth/password", s.handleAuthChangePassword)

	// 3. Nodes & Agent registration / transport
	s.registration.RegisterRoutes(mux)
	if s.hub != nil {
		s.hub.RegisterRoutes(mux)
	}
	mux.HandleFunc("GET /api/v1/nodes", s.handleListNodes)
	mux.HandleFunc("GET /api/v1/nodes/{id}", s.handleGetNode)
	mux.HandleFunc("PATCH /api/v1/nodes/{id}", s.handleUpdateNode)
	mux.HandleFunc("PUT /api/v1/nodes/{id}", s.handleUpdateNode)
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", s.handleDeleteNode)
	mux.HandleFunc("POST /api/v1/nodes/{id}/upgrade", s.handleStartNodeUpgrade)
	mux.HandleFunc("GET /api/v1/upgrades", s.handleListUpgrades)
	mux.HandleFunc("POST /api/v1/upgrades/batch", s.handleStartBatchUpgrade)
	mux.HandleFunc("GET /api/v1/upgrades/batches/{batchId}", s.handleGetUpgradeBatch)
	mux.HandleFunc("POST /api/v1/upgrades/batches/{batchId}/cancel", s.handleCancelUpgradeBatch)
	mux.HandleFunc("POST /api/v1/upgrades/batches/{batchId}/resume", s.handleResumeUpgradeBatch)
	mux.HandleFunc("GET /api/v1/upgrades/{id}", s.handleGetUpgrade)
	mux.HandleFunc("POST /api/v1/upgrades/{id}/cancel", s.handleCancelUpgrade)

	// 4. Sessions, scope, messages & AI orchestration
	mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	mux.HandleFunc("GET /api/v1/sessions/search", s.handleSearchSessions)
	mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleGetSession)
	mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.handleUpdateSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/auto-title", s.handleAutoTitleSession)
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.handleDeleteSession)
	mux.HandleFunc("PUT /api/v1/sessions/{id}/nodes", s.handleReplaceSessionNodes)
	mux.HandleFunc("POST /api/v1/sessions/{id}/nodes", s.handleAddSessionNodes)
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/nodes/{nodeId}", s.handleRemoveSessionNode)
	mux.HandleFunc("GET /api/v1/sessions/{id}/messages", s.handleListSessionMessages)
	mux.HandleFunc("POST /api/v1/sessions/{id}/messages", s.handlePostSessionMessage)
	mux.HandleFunc("POST /api/v1/sessions/{id}/attachments", s.handleUploadSessionAttachment)
	mux.HandleFunc("GET /api/v1/sessions/{id}/attachments/{attachmentId}", s.handleGetSessionAttachment)
	mux.HandleFunc("GET /api/v1/sessions/{id}/attachments/{attachmentId}/preview", s.handlePreviewSessionAttachment)
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/attachments/{attachmentId}", s.handleDeleteSessionAttachment)
	mux.HandleFunc("POST /api/v1/sessions/{id}/continue", s.handleContinueSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/summarize", s.handleSummarizeSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/abort", s.handleAbortSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/tasks/{taskId}/cancel", s.handleCancelSessionTask)
	mux.HandleFunc("POST /api/v1/sessions/{id}/auto-mode", s.handleSessionAutoMode)
	mux.HandleFunc("POST /api/v1/sessions/{id}/affinity/rotate", s.handleRotateSessionAffinity)
	mux.HandleFunc("POST /api/v1/sessions/{id}/compact", s.handleCompactSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/fork", s.handleForkSession)
	mux.HandleFunc("GET /api/v1/sessions/{id}/diagnostics", s.handleGetSessionDiagnostics)

	// 5. Approvals (Web Admin Domain)
	mux.HandleFunc("GET /api/v1/approvals", s.handleListApprovals)
	mux.HandleFunc("POST /api/v1/approvals/batch", s.handleBatchApproval)
	mux.HandleFunc("POST /api/v1/approvals/{taskId}", s.handleSubmitApproval)
	mux.HandleFunc("GET /api/v1/external-approvals", s.handleListExternalApprovals)
	mux.HandleFunc("POST /api/v1/external-approvals/{id}/approve", s.handleApproveExternalApproval)
	mux.HandleFunc("POST /api/v1/external-approvals/{id}/reject", s.handleRejectExternalApproval)

	// 6. Audit logs, Usage Analytics & Autonomous Triage Traces (Web Admin Domain)
	mux.HandleFunc("GET /api/v1/audit", s.handleListAudit)
	mux.HandleFunc("GET /api/v1/audit/{id}", s.handleGetAudit)
	mux.HandleFunc("GET /api/v1/usage/summary", s.handleGetTokenUsageSummary)
	mux.HandleFunc("GET /api/v1/usage/daily", s.handleGetTokenUsageDaily)
	mux.HandleFunc("GET /api/v1/usage/breakdown", s.handleGetTokenUsageBreakdown)
	mux.HandleFunc("GET /api/v1/usage/top-sessions", s.handleGetTokenUsageTopSessions)
	mux.HandleFunc("GET /api/v1/usage/events", s.handleListTokenUsageEvents)
	mux.HandleFunc("GET /api/v1/usage/tools/summary", s.handleGetToolUsageSummary)
	mux.HandleFunc("GET /api/v1/usage/tools/daily", s.handleGetToolUsageDaily)
	mux.HandleFunc("GET /api/v1/usage/tools/guard-funnel", s.handleGetToolGuardFunnel)
	mux.HandleFunc("GET /api/v1/usage/tools/top-commands", s.handleGetToolTopCommands)
	mux.HandleFunc("GET /api/v1/usage/tools/top-errors", s.handleGetToolTopErrors)
	mux.HandleFunc("GET /api/v1/usage/tools/top-nodes", s.handleGetToolTopNodes)
	mux.HandleFunc("GET /api/v1/triages", s.handleListTriages)
	mux.HandleFunc("GET /api/v1/triages/{id}", s.handleGetTriage)
	mux.HandleFunc("POST /api/v1/triages/{id}/cancel", s.handleCancelTriage)
	mux.HandleFunc("POST /api/v1/triages/{id}/handoff", s.handleHandoffTriage)

	// 7. System version, release catalog, settings & LLM providers
	mux.HandleFunc("GET /api/v1/system/version", s.handleGetSystemVersion)
	mux.HandleFunc("POST /api/v1/system/agent-releases/rescan", s.handleRescanAgentReleases)
	mux.HandleFunc("POST /api/v1/system/agent-releases/sync", s.handleSyncAgentReleases)
	mux.HandleFunc("GET /api/v1/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/v1/settings", s.handlePutSettings)
	mux.HandleFunc("PUT /api/v1/settings/cache-warming", s.handlePutSettings)
	mux.HandleFunc("PUT /api/v1/settings/global-context", s.handlePutGlobalContext)
	mux.HandleFunc("PUT /api/v1/settings/security", s.handlePutSecurityPolicy)
	mux.HandleFunc("GET /api/v1/settings/service-tokens", s.handleListServiceTokens)
	mux.HandleFunc("POST /api/v1/settings/service-tokens", s.handleCreateServiceToken)
	mux.HandleFunc("POST /api/v1/settings/service-tokens/{id}/revoke", s.handleRevokeServiceToken)
	mux.HandleFunc("GET /api/v1/settings/llm-providers/presets", s.handleGetLLMProviderPresets)
	mux.HandleFunc("POST /api/v1/settings/llm-providers/models", s.handleFetchLLMProviderModels)
	mux.HandleFunc("POST /api/v1/settings/llm-providers/codex/oauth/start", s.handleCodexOAuthStart)
	mux.HandleFunc("POST /api/v1/settings/llm-providers/codex/oauth/exchange", s.handleCodexOAuthExchange)
	mux.HandleFunc("GET /api/v1/settings/llm-providers", s.handleListLLMProviders)
	mux.HandleFunc("POST /api/v1/settings/llm-providers", s.handleCreateLLMProvider)
	mux.HandleFunc("POST /api/v1/settings/llm-providers/test", s.handleTestRawLLMProvider)
	mux.HandleFunc("PUT /api/v1/settings/llm-providers/{id}", s.handleUpdateLLMProvider)
	mux.HandleFunc("POST /api/v1/settings/llm-providers/{id}/default", s.handleSetDefaultLLMProvider)
	mux.HandleFunc("DELETE /api/v1/settings/llm-providers/{id}", s.handleDeleteLLMProvider)
	mux.HandleFunc("POST /api/v1/settings/llm-providers/{id}/test", s.handleTestSavedLLMProvider)
	mux.HandleFunc("POST /api/v1/settings/llm-providers/{id}/oauth/refresh", s.handleRefreshLLMProviderOAuth)
	mux.HandleFunc("DELETE /api/v1/settings/llm-providers/{id}/oauth", s.handleRevokeLLMProviderOAuth)

	// 7b. Ops Skills library (Web Admin Domain)
	mux.HandleFunc("GET /api/v1/skills", s.handleListSkills)
	mux.HandleFunc("POST /api/v1/skills", s.handleCreateSkill)
	mux.HandleFunc("POST /api/v1/skills/import", s.handleImportSkill)
	mux.HandleFunc("GET /api/v1/skills/{id}", s.handleGetSkill)
	mux.HandleFunc("PUT /api/v1/skills/{id}", s.handleUpdateSkill)
	mux.HandleFunc("PATCH /api/v1/skills/{id}/enabled", s.handleSetSkillEnabled)
	mux.HandleFunc("GET /api/v1/skills/{id}/export", s.handleExportSkill)
	mux.HandleFunc("POST /api/v1/skills/{id}/reset-builtin", s.handleResetBuiltinSkill)
	mux.HandleFunc("DELETE /api/v1/skills/{id}", s.handleDeleteSkill)

	// 7c. Event notification channels & deliveries (Web Admin Domain)
	mux.HandleFunc("GET /api/v1/notifications/channels", s.handleListNotificationChannels)
	mux.HandleFunc("POST /api/v1/notifications/channels", s.handleCreateNotificationChannel)
	mux.HandleFunc("PUT /api/v1/notifications/channels/{id}", s.handleUpdateNotificationChannel)
	mux.HandleFunc("PATCH /api/v1/notifications/channels/{id}/enabled", s.handleSetNotificationChannelEnabled)
	mux.HandleFunc("DELETE /api/v1/notifications/channels/{id}", s.handleDeleteNotificationChannel)
	mux.HandleFunc("POST /api/v1/notifications/channels/{id}/test", s.handleTestNotificationChannel)
	mux.HandleFunc("GET /api/v1/notifications/deliveries", s.handleListNotificationDeliveries)

	// 7d. Scheduled read-only cron triage jobs (Web Admin Domain)
	mux.HandleFunc("GET /api/v1/cron-jobs", s.handleListCronJobs)
	mux.HandleFunc("POST /api/v1/cron-jobs", s.handleCreateCronJob)
	mux.HandleFunc("GET /api/v1/cron-jobs/{id}", s.handleGetCronJob)
	mux.HandleFunc("PUT /api/v1/cron-jobs/{id}", s.handleUpdateCronJob)
	mux.HandleFunc("PATCH /api/v1/cron-jobs/{id}/enabled", s.handleSetCronJobEnabled)
	mux.HandleFunc("DELETE /api/v1/cron-jobs/{id}", s.handleDeleteCronJob)
	mux.HandleFunc("POST /api/v1/cron-jobs/{id}/trigger", s.handleTriggerCronJob)
	mux.HandleFunc("GET /api/v1/cron-jobs/{id}/runs", s.handleListCronJobRuns)

	// 8. Unified SSE event stream
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// 9. External Agent Domain: Streamable HTTP MCP gateway & isomorphic Headless REST API
	if s.mcpHandler != nil {
		mux.Handle("/api/v1/mcp", s.mcpHandler)
	}
	mux.HandleFunc("GET /api/v1/external/nodes", s.handleExternalListNodes)
	mux.HandleFunc("POST /api/v1/external/executions/readonly", s.handleExternalExecReadonly)
	mux.HandleFunc("POST /api/v1/external/executions/mutate", s.handleExternalExecMutate)
	mux.HandleFunc("GET /api/v1/external/executions/{id}", s.handleExternalGetExecStatus)
	mux.HandleFunc("POST /api/v1/external/executions/{id}/cancel", s.handleExternalCancelExec)
	mux.HandleFunc("GET /api/v1/external/search", s.handleExternalSearchHistory)
	mux.HandleFunc("GET /api/v1/external/skills", s.handleExternalListSkills)
	mux.HandleFunc("GET /api/v1/external/skills/{slug}", s.handleExternalGetSkill)
	mux.HandleFunc("POST /api/v1/external/triages", s.handleExternalDelegateTriage)
	mux.HandleFunc("GET /api/v1/external/triages/{id}", s.handleExternalGetTriageStatus)
	mux.HandleFunc("POST /api/v1/external/triages/{id}/cancel", s.handleExternalCancelTriage)
	mux.HandleFunc("GET /api/v1/external/cron-jobs", s.handleExternalListCronJobs)
	mux.HandleFunc("GET /api/v1/external/cron-runs", s.handleExternalListCronRuns)
}

// AuthMiddleware wraps h with APIS route-domain isolation:
//   - Web Admin routes enforce human administrator JWT/Cookie auth and hard-reject Service Tokens (403).
//   - External Agent routes (/api/v1/mcp and /api/v1/external/*) enforce Agent Service Token auth only.
func (s *Server) AuthMiddleware(h http.Handler) http.Handler {
	return s.auth.middlewareWithServiceToken(s.serviceTokenAuth, h)
}

// ServiceTokenAuthMiddleware wraps h with the standalone External Agent Domain
// Service Token authentication guard (for mounting /api/v1/mcp and /api/v1/external/*).
func (s *Server) ServiceTokenAuthMiddleware(h http.Handler) http.Handler {
	return s.serviceTokenAuth.middleware(h)
}

// Handler builds and returns the complete http.Handler with routes and auth middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	return s.AuthMiddleware(mux)
}

// Close cancels background goroutines, shuts down owned SSE subscriptions, and
// waits for in-flight async orchestration tasks to wind down cleanly.
func (s *Server) Close() error {
	s.runsMu.Lock()
	if s.closing {
		s.runsMu.Unlock()
		return nil
	}
	s.closing = true
	s.runsMu.Unlock()

	s.baseCancel()
	if s.ownsCronScheduler && s.cronScheduler != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.cronScheduler.Shutdown(shutCtx)
		shutCancel()
	}
	if s.ownsTriageEngine && s.triageEngine != nil {
		_ = s.triageEngine.Close()
	}
	if s.ownsExecBus && s.execBus != nil {
		_ = s.execBus.Close()
	}
	if s.ownsNotifyDispatcher && s.notifyDispatcher != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.notifyDispatcher.Shutdown(shutCtx)
		shutCancel()
	}
	if s.serviceTokenAuth != nil {
		s.serviceTokenAuth.close()
	}
	if s.ownsUpgrades && s.upgrades != nil {
		_ = s.upgrades.Close()
	}
	if s.ownsSSE {
		s.sse.Close()
	}
	if s.ownedPool != nil {
		s.ownedPool.Close()
	}
	s.bgWG.Wait()
	if s.ownedAttDir != "" {
		_ = os.RemoveAll(s.ownedAttDir)
	}
	return nil
}

func (s *Server) now() time.Time {
	return s.nowFn().UTC()
}

func generateResourceID(prefix string) (string, error) {
	suffix, err := randomHex(10)
	if err != nil {
		return "", err
	}
	return prefix + "_" + suffix, nil
}
