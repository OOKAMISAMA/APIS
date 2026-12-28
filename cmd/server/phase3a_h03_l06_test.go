package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/cron"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// TestH03_ExecuteOrderedShutdown_StrictOrderAndStoreCloseGuard verifies H-03 in cmd/server:
//   - Subsystems shut down in strict dependency order:
//     HTTP -> Cron -> apiSrv/execBus/upgradeMgr/releaseSyncer/orch/triage -> Notify -> Hub/Broker -> SQLiteStore.
//   - When Cron or Notify returns ErrShutdownIncomplete, st.Close() is strictly SKIPPED
//     and executeOrderedShutdown returns a non-nil error wrapping ErrShutdownIncomplete.
//   - When Cron or Notify returns an ordinary timeout (worker confirmed exited),
//     st.Close() IS invoked and executeOrderedShutdown returns nil.
func TestH03_ExecuteOrderedShutdown_StrictOrderAndStoreCloseGuard(t *testing.T) {
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("strict_dependency_order_and_clean_sqlite_close", func(t *testing.T) {
		var order []string
		rec := func(step string) { order = append(order, step) }

		err := executeOrderedShutdown(discardLogger, shutdownHooks{
			HTTPServer:         func(ctx context.Context) error { rec("http"); return nil },
			CronShutdown:       func(ctx context.Context) error { rec("cron"); return nil },
			APIServerClose:     func() error { rec("api"); return nil },
			ExecBusClose:       func() error { rec("execbus"); return nil },
			UpgradeMgrClose:    func() error { rec("upgrade"); return nil },
			ReleaseSyncerClose: func() error { rec("release_syncer"); return nil },
			OrchestratorClose:  func() error { rec("orch"); return nil },
			TriageEngineClose:  func() error { rec("triage"); return nil },
			CleanupTempAttDir:  func() error { rec("tmp_att"); return nil },
			TransportPoolClose: func() error { rec("transport_pool"); return nil },
			UsageShutdown:      func(ctx context.Context) error { rec("usage"); return nil },
			StopNodeNotifyHook: func() { rec("stop_node_notify") },
			NotifyShutdown:     func(ctx context.Context) error { rec("notify"); return nil },
			HubClose:           func() error { rec("hub"); return nil },
			BrokerClose:        func() { rec("broker") },
			StoreClose:         func() error { rec("sqlite_close"); return nil },
		}, shutdownBudgets{HTTP: time.Second, Cron: time.Second, Usage: time.Second, Notify: time.Second})
		if err != nil {
			t.Fatalf("executeOrderedShutdown unexpected err: %v", err)
		}

		want := []string{
			"http", "cron", "api", "execbus", "upgrade", "release_syncer",
			"orch", "triage", "tmp_att", "transport_pool",
			"usage",
			"stop_node_notify", "notify", "hub", "broker", "sqlite_close",
		}
		if !reflect.DeepEqual(order, want) {
			t.Fatalf("shutdown order mismatch:\n got: %v\nwant: %v", order, want)
		}
	})

	t.Run("skips_sqlite_close_when_notify_returns_ErrShutdownIncomplete", func(t *testing.T) {
		var storeClosed atomic.Bool
		err := executeOrderedShutdown(discardLogger, shutdownHooks{
			CronShutdown: func(ctx context.Context) error { return nil },
			NotifyShutdown: func(ctx context.Context) error {
				return fmt.Errorf("stuck writer: %w", notify.ErrShutdownIncomplete)
			},
			StoreClose: func() error {
				storeClosed.Store(true)
				return nil
			},
		}, shutdownBudgets{HTTP: time.Second, Cron: time.Second, Notify: time.Second})
		if !errors.Is(err, notify.ErrShutdownIncomplete) {
			t.Fatalf("expected ErrShutdownIncomplete, got %v", err)
		}
		if storeClosed.Load() {
			t.Fatal("H-03 VIOLATION: StoreClose MUST be skipped when NotifyShutdown returns ErrShutdownIncomplete")
		}
	})

	t.Run("skips_sqlite_close_when_cron_returns_ErrShutdownIncomplete", func(t *testing.T) {
		var storeClosed atomic.Bool
		err := executeOrderedShutdown(discardLogger, shutdownHooks{
			CronShutdown: func(ctx context.Context) error {
				return fmt.Errorf("stuck cron writer: %w", cron.ErrShutdownIncomplete)
			},
			NotifyShutdown: func(ctx context.Context) error { return nil },
			StoreClose: func() error {
				storeClosed.Store(true)
				return nil
			},
		}, shutdownBudgets{HTTP: time.Second, Cron: time.Second, Notify: time.Second})
		if !errors.Is(err, cron.ErrShutdownIncomplete) {
			t.Fatalf("expected cron.ErrShutdownIncomplete, got %v", err)
		}
		if storeClosed.Load() {
			t.Fatal("H-03 VIOLATION: StoreClose MUST be skipped when CronShutdown returns ErrShutdownIncomplete")
		}
	})

	t.Run("closes_sqlite_when_timeout_aborted_cleanly_without_incomplete_error", func(t *testing.T) {
		var storeClosed atomic.Bool
		err := executeOrderedShutdown(discardLogger, shutdownHooks{
			CronShutdown:   func(ctx context.Context) error { return fmt.Errorf("aborted cleanly: %w", context.DeadlineExceeded) },
			NotifyShutdown: func(ctx context.Context) error { return fmt.Errorf("aborted cleanly: %w", context.DeadlineExceeded) },
			StoreClose: func() error {
				storeClosed.Store(true)
				return nil
			},
		}, shutdownBudgets{HTTP: time.Second, Cron: time.Second, Notify: time.Second})
		if err != nil {
			t.Fatalf("expected nil when workers exited cleanly after timeout, got %v", err)
		}
		if !storeClosed.Load() {
			t.Fatal("expected StoreClose to run when all background writers confirmed exited")
		}
	})
}

type mainGatedStore struct {
	store.Store
	notifyRepo *mainGatedNotifyRepo
}

func (s *mainGatedStore) Notifications() store.NotificationRepository {
	return s.notifyRepo
}

type mainGatedNotifyRepo struct {
	store.NotificationRepository
	entered     chan struct{}
	enteredOnce sync.Once
	release     <-chan struct{}
	mu          sync.Mutex
	errs        []error
}

func (r *mainGatedNotifyRepo) RecordDeliveryResult(ctx context.Context, d *store.NotificationDelivery) error {
	r.enteredOnce.Do(func() { close(r.entered) })
	<-r.release
	err := r.NotificationRepository.RecordDeliveryResult(context.Background(), d)
	if err != nil {
		r.mu.Lock()
		r.errs = append(r.errs, err)
		r.mu.Unlock()
	}
	return err
}

// TestH03_Round2_MainShutdownGuardSkipsStoreCloseOnGatedNotifyWorker integrates
// a real notify.Dispatcher backed by a gated store ignoring ctx cancellation with
// executeOrderedShutdown, verifying that st.Close() is skipped and the delayed
// write never observes "database is closed".
func TestH03_Round2_MainShutdownGuardSkipsStoreCloseOnGatedNotifyWorker(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 3)
	}
	enc, err := store.NewEncryptor(key)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}

	reqStarted := make(chan struct{})
	releaseSrv := make(chan struct{})
	var startOnce sync.Once
	stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(reqStarted) })
		select {
		case <-r.Context().Done():
		case <-releaseSrv:
		}
	}))
	defer func() {
		close(releaseSrv)
		stalledSrv.Close()
	}()

	targetEnc, err := enc.Encrypt(stalledSrv.URL + "/hook")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	now := time.Now().UTC()
	if err := st.Notifications().CreateChannel(ctx, &store.NotificationChannel{
		ID:                  "nch_main_h03",
		Name:                "Main H03 Gate",
		ChannelType:         store.NotificationChannelGenericWebhook,
		TargetEncrypted:     targetEnc,
		TargetMasked:        notify.MaskURL(stalledSrv.URL + "/hook"),
		ExtraConfigJSON:     `{}`,
		EventsJSON:          `["cron_triage.alert"]`,
		AllowedPrivateCIDRs: "127.0.0.0/8",
		DebounceSec:         300,
		Enabled:             true,
		CreatedAt:           now,
		UpdatedAt:           now,
	}); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	releasePersist := make(chan struct{})
	gatedRepo := &mainGatedNotifyRepo{
		NotificationRepository: st.Notifications(),
		entered:                make(chan struct{}),
		release:                releasePersist,
	}
	disp, err := notify.NewDispatcher(notify.DispatcherConfig{
		Store:       &mainGatedStore{Store: st, notifyRepo: gatedRepo},
		Encryptor:   enc,
		Sender:      notify.NewSender(),
		RetryDelays: []time.Duration{5 * time.Second},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(context.Background())

	disp.EmitCronTriageAlert(ctx, notify.CronTriageAlertPayload{
		TriageID:    "trg_main_h03",
		CronJobID:   "crn_main_h03",
		CronJobName: "Main H03 Job",
		Severity:    "critical",
	})
	select {
	case <-reqStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled HTTP request")
	}

	var stClosedByShutdown atomic.Bool
	shutErr := executeOrderedShutdown(
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		shutdownHooks{
			NotifyShutdown: disp.Shutdown,
			StoreClose: func() error {
				stClosedByShutdown.Store(true)
				return st.Close()
			},
		},
		shutdownBudgets{
			HTTP:   100 * time.Millisecond,
			Cron:   100 * time.Millisecond,
			Notify: 100 * time.Millisecond,
		},
	)

	if !errors.Is(shutErr, notify.ErrShutdownIncomplete) {
		t.Fatalf("expected executeOrderedShutdown to return notify.ErrShutdownIncomplete, got %v", shutErr)
	}
	if stClosedByShutdown.Load() {
		t.Fatal("H-03 VIOLATION: executeOrderedShutdown called st.Close() despite ErrShutdownIncomplete")
	}

	// Now release the blocked mock store write; because st.Close() was skipped,
	// the write completes against the still-open SQLite DB with ZERO "database is closed" errors.
	close(releasePersist)
	// Confirm worker finishes cleanly before test cleanup closes st.
	doneCtx, doneCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer doneCancel()
	if err := disp.Shutdown(doneCtx); err != nil {
		t.Fatalf("final drain after releasing gate: %v", err)
	}

	gatedRepo.mu.Lock()
	defer gatedRepo.mu.Unlock()
	for _, pe := range gatedRepo.errs {
		if strings.Contains(strings.ToLower(pe.Error()), "database is closed") {
			t.Fatalf("H-03 VIOLATION: observed database is closed error: %v", pe)
		}
	}
}

// TestL06_StartupOrphanCircuitBreakerEmitsCronTriageAlert verifies L-06 end-to-end
// at the cmd/server startup integration boundary:
//   - A cron job with consecutive_failures=4 and 1 orphaned running run trips
//     the circuit breaker during startup MarkOrphanedRunningAsFailedDetailed.
//   - emitOrphanedCronCircuitBreakerAlerts dispatches a cron_triage.alert
//     notification via notify.Dispatcher containing the trusted Origin triage_url
//     and circuit-breaker pause context.
func TestL06_StartupOrphanCircuitBreakerEmitsCronTriageAlert(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 21)
	}
	enc, err := store.NewEncryptor(key)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:         "node_prod_01",
		Name:       "prod-web-01",
		SecretHash: store.HashNodeSecret("secret-prod-01"),
		Status:     store.NodeStatusOnline,
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("Create node: %v", err)
	}

	nextRun := now.Add(15 * time.Minute)
	if err := st.CronJobs().Create(ctx, &store.CronTriageJob{
		ID:                  "crn_startup_break",
		Name:                "Nightly Disk Check",
		CronExpr:            "*/15 * * * *",
		Timezone:            "UTC",
		NodeIDsJSON:         `["node_prod_01"]`,
		SkillSlugsJSON:      `[]`,
		Objective:           "Inspect root disk usage",
		MaxSteps:            6,
		TimeoutSec:          120,
		NotifyMinSeverity:   store.CronNotifyMinWarning,
		Enabled:             true,
		ConsecutiveFailures: 4,
		NextRunAt:           &nextRun,
		CreatedAt:           now,
		UpdatedAt:           now,
	}); err != nil {
		t.Fatalf("Create cron job: %v", err)
	}

	if err := st.Triage().CreateRun(ctx, &store.TriageRun{
		ID:          "trg_startup_orphan_5",
		OriginKind:  store.TriageOriginCron,
		ActorLabel:  "cron:Nightly Disk Check",
		CronJobID:   "crn_startup_break",
		NodeIDsJSON: `["node_prod_01"]`,
		Objective:   "Inspect root disk usage",
		Status:      store.TriageRunStatusRunning,
		MaxSteps:    6,
		StartedAt:   now,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Capture outbound webhook payload from notify.Dispatcher.
	receivedCh := make(chan map[string]any, 1)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		select {
		case receivedCh <- decoded:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	targetEnc, err := enc.Encrypt(hookSrv.URL + "/webhook")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if err := st.Notifications().CreateChannel(ctx, &store.NotificationChannel{
		ID:                  "nch_l06_hook",
		Name:                "Ops Webhook",
		ChannelType:         store.NotificationChannelGenericWebhook,
		TargetEncrypted:     targetEnc,
		TargetMasked:        notify.MaskURL(hookSrv.URL + "/webhook"),
		ExtraConfigJSON:     `{}`,
		EventsJSON:          `["cron_triage.alert"]`,
		AllowedPrivateCIDRs: "127.0.0.0/8",
		DebounceSec:         300,
		Enabled:             true,
		CreatedAt:           now,
		UpdatedAt:           now,
	}); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	// Simulate startup orphan recovery.
	recovered, cronEvents, err := st.Triage().MarkOrphanedRunningAsFailedDetailed(
		ctx,
		"server_restarted",
		now.Add(30*time.Second),
		cron.DefaultCircuitBreakerThreshold,
	)
	if err != nil {
		t.Fatalf("MarkOrphanedRunningAsFailedDetailed: %v", err)
	}
	if recovered != 1 || len(cronEvents) != 1 || !cronEvents[0].CircuitBroken {
		t.Fatalf("expected 1 circuit-broken orphan cron event, got recovered=%d events=%+v", recovered, cronEvents)
	}

	baseURLResolver := func(context.Context) string { return "https://apis.example.com" }
	disp, err := notify.NewDispatcher(notify.DispatcherConfig{
		Store:           st,
		Encryptor:       enc,
		Sender:          notify.NewSender(),
		BaseURLResolver: baseURLResolver,
		RetryDelays:     []time.Duration{time.Millisecond},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(context.Background())

	emitted := emitOrphanedCronCircuitBreakerAlerts(
		ctx,
		st,
		disp,
		baseURLResolver,
		cronEvents,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if emitted != 1 {
		t.Fatalf("emitted = %d, want 1", emitted)
	}

	var payload map[string]any
	select {
	case payload = <-receivedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cron_triage.alert webhook delivery after startup orphan circuit break")
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if err := disp.Shutdown(shutCtx); err != nil {
		t.Fatalf("disp.Shutdown: %v", err)
	}

	if gotType, _ := payload["event_type"].(string); gotType != notify.EventCronTriageAlert {
		t.Fatalf("webhook event_type = %q, want %q", gotType, notify.EventCronTriageAlert)
	}
	wantURL := "https://apis.example.com/audit?tab=triage&run=trg_startup_orphan_5"
	if gotURL, _ := payload["url"].(string); gotURL != wantURL {
		t.Fatalf("webhook top-level url = %q, want %q", gotURL, wantURL)
	}
	inner, _ := payload["payload"].(map[string]any)
	if inner == nil {
		t.Fatalf("expected nested payload map in webhook body, got %+v", payload)
	}
	if gotTriageURL, _ := inner["triage_url"].(string); gotTriageURL != wantURL {
		t.Fatalf("webhook payload.triage_url = %q, want %q", gotTriageURL, wantURL)
	}
	if gotJobID, _ := inner["cron_job_id"].(string); gotJobID != "crn_startup_break" {
		t.Fatalf("webhook payload.cron_job_id = %q, want crn_startup_break", gotJobID)
	}
	if paused, _ := inner["circuit_breaker_paused"].(bool); !paused {
		t.Fatalf("webhook payload.circuit_breaker_paused = %v, want true", inner["circuit_breaker_paused"])
	}
	if reason, _ := inner["reason"].(string); reason != cron.LastErrorCircuitBreakerPaused {
		t.Fatalf("webhook payload.reason = %q, want %q", reason, cron.LastErrorCircuitBreakerPaused)
	}

	// Verify delivery audit row persisted with success status.
	deliveries, total, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{
		ChannelID: "nch_l06_hook",
		Status:    store.NotificationDeliverySuccess,
	})
	if err != nil || total != 1 || len(deliveries) != 1 {
		t.Fatalf("expected 1 successful delivery audit row, got len=%d total=%d err=%v", len(deliveries), total, err)
	}
}
