package notify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/redact"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// TestC01_MalformedURLNoInfiniteRecursionAndShortSecretRedaction verifies C-01 & L-02:
//   - Direct calls to RedactText / MaskURL with malformed URLs ("http://x/%s",
//     "http:///x", "http://x:abc/") MUST NOT stack-overflow and MUST return
//     "[REDACTED_INVALID_URL]".
//   - Upstream 4xx/5xx error body containing "http://x/%s" is safely redacted.
//   - Template rendering with command preview containing "http://x/%s" is safely redacted.
//   - L-02: Short explicit secrets (<3 bytes) and short sensitive query parameter
//     values (token, secret, sign, key, access_token, apikey, password, auth, sig)
//     are always redacted.
func TestC01_MalformedURLNoInfiniteRecursionAndShortSecretRedaction(t *testing.T) {
	ctx := context.Background()

	// 1. Direct malformed URL redaction (must never stack overflow).
	for _, malformed := range []string{
		"http://x/%s",
		"https://x/%s?token=abc",
		"http:///x",
		"http://x:abc/",
		"http://[::1",
	} {
		masked := MaskURL(malformed)
		if masked != redactedInvalidURL {
			t.Fatalf("MaskURL(%q) = %q, want %q", malformed, masked, redactedInvalidURL)
		}
		redacted := RedactText("prefix " + malformed + " suffix")
		if !strings.Contains(redacted, redactedInvalidURL) || strings.Contains(redacted, "%s") {
			t.Fatalf("RedactText(%q) = %q, expected %q", malformed, redacted, redactedInvalidURL)
		}
	}

	// 2. Upstream 500 error body containing malformed URL "http://x/%s".
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream failed fetching http://x/%s and http:///x and http://x:abc/"))
	}))
	defer errSrv.Close()

	sender := NewSender()
	out := sender.Send(ctx, &RenderedRequest{
		Method:  http.MethodPost,
		URL:     errSrv.URL + "/hook",
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    []byte(`{"ok":true}`),
	}, []string{"127.0.0.0/8"})
	if out.Success || out.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("expected 502 failure outcome, got %+v", out)
	}
	if !strings.Contains(out.ErrorMessage, redactedInvalidURL) || strings.Contains(out.ErrorMessage, "http://x/%s") {
		t.Fatalf("expected malformed URL in upstream error body to be redacted, got %q", out.ErrorMessage)
	}

	// 3. Template rendering with malformed URL in command preview.
	ch := &store.NotificationChannel{
		ID:          "nch_c01",
		Name:        "C01 Test",
		ChannelType: store.NotificationChannelGenericWebhook,
	}
	rendered, err := RenderTemplate(ch, "https://hooks.example.com/apis", "signing-secret-1234", Event{
		EventType: EventExternalApprovalPending,
		ExternalApproval: &ExternalApprovalPayload{
			ExecID:         "ext_c01",
			ActorLabel:     "agent",
			NodeID:         "node_1",
			NodeName:       "web-01",
			CommandPreview: "systemctl restart nginx # http://x/%s http:///x http://x:abc/",
			GuardRule:      "L2_ARG_NOT_ALLOWED",
		},
	}, "ndl_c01", time.Now().UTC())
	if err != nil {
		t.Fatalf("RenderTemplate: %v", err)
	}
	if strings.Contains(string(rendered.Body), "http://x/%s") || !strings.Contains(string(rendered.Body), redactedInvalidURL) {
		t.Fatalf("rendered body did not safely redact malformed URL: %s", string(rendered.Body))
	}

	// 4. L-02: Short explicit secrets (<3 bytes) & short sensitive query params.
	if got := RedactText("echoed ab and xy", "ab"); strings.Contains(got, "ab") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("expected short explicit secret 'ab' to be redacted, got %q", got)
	}
	for _, param := range []string{"token=a", "secret=xy", "sign=1", "key=99", "access_token=z", "apikey=k", "password=p", "auth=a", "sig=s"} {
		got := RedactText("failed with " + param)
		if !strings.Contains(got, "=[REDACTED]") {
			t.Fatalf("expected sensitive query param %q to be redacted, got %q", param, got)
		}
	}
	shortURLSecrets := collectURLSecrets("https://hooks.example.com/cb?token=ab&sig=cd&key=ef")
	gotEcho := RedactText("echoed ab cd ef", shortURLSecrets...)
	for _, leak := range []string{"ab", "cd", "ef"} {
		if strings.Contains(gotEcho, leak) {
			t.Fatalf("collectURLSecrets + RedactText leaked short sensitive query value %q in %q", leak, gotEcho)
		}
	}
}

type sequenceResolver struct {
	mu      sync.Mutex
	calls   int
	answers [][]netip.Addr
}

func (r *sequenceResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := r.calls
	r.calls++
	if idx >= len(r.answers) {
		idx = len(r.answers) - 1
	}
	return r.answers[idx], nil
}

// TestM01_ProxyDisabledAndDNSRebindingBlocked verifies M-01:
// Even when HTTP_PROXY / HTTPS_PROXY are set in the process environment, Sender
// ignores implicit proxies and routes exclusively through netguard's IP-pinned
// directTransport, blocking DNS rebinding across consecutive lookups.
func TestM01_ProxyDisabledAndDNSRebindingBlocked(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"via":"proxy"}`))
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("https_proxy", proxySrv.URL)

	// Resolver simulates DNS rebinding: 1st lookup returns loopback (blocked without allowlist),
	// 2nd lookup returns IMDS (hard-blocked even with allowlist).
	rebindResolver := &sequenceResolver{
		answers: [][]netip.Addr{
			{netip.MustParseAddr("127.0.0.1")},
			{netip.MustParseAddr("169.254.169.254")},
		},
	}

	sender := NewSender()
	sender.Resolver = rebindResolver

	req := &RenderedRequest{
		Method:  http.MethodPost,
		URL:     "http://rebind.example.com/webhook",
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    []byte(`{"test":true}`),
	}

	// Attempt 1 (without allowlist): resolves to 127.0.0.1 -> blocked by PolicyStrict, proxy NEVER hit.
	out1 := sender.Send(context.Background(), req, nil)
	if out1.Success || !errors.Is(out1.Err, netguard.ErrPrivateNetworkNotAllowed) {
		t.Fatalf("attempt 1 expected ErrPrivateNetworkNotAllowed, got %+v", out1)
	}
	// Attempt 2 (with 127.0.0.0/8 allowlist): DNS rebinds to 169.254.169.254 -> hard-blocked with ErrBlockedIP, proxy NEVER hit.
	out2 := sender.Send(context.Background(), req, []string{"127.0.0.0/8"})
	if out2.Success || !errors.Is(out2.Err, netguard.ErrBlockedIP) {
		t.Fatalf("attempt 2 expected ErrBlockedIP on rebind to IMDS, got %+v", out2)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("HTTP_PROXY was contacted %d times; notify Sender MUST ignore implicit env proxies", proxyHits.Load())
	}
}

// TestL01_AllowedPrivateCIDRValidation verifies L-01 strict CIDR range constraints.
func TestL01_AllowedPrivateCIDRValidation(t *testing.T) {
	valid := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.1.0/24",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"127.0.0.1/32",
		"fd00::/8",
		"fd12:3456::/32",
		"::1/128",
	}
	for _, cidr := range valid {
		if _, err := ParseAllowedPrivateCIDRs(cidr); err != nil {
			t.Fatalf("ParseAllowedPrivateCIDRs(%q) unexpected error: %v", cidr, err)
		}
	}

	rejected := []string{
		"0.0.0.0/0",
		"::/0",
		"10.0.0.0/7",
		"172.16.0.0/11",
		"192.168.0.0/15",
		"100.64.0.0/9",
		"8.8.8.0/24",
		"169.254.0.0/16",
		"fc00::/7",
		"fe80::/10",
		"2001:db8::/32",
	}
	for _, cidr := range rejected {
		if _, err := ParseAllowedPrivateCIDRs(cidr); !errors.Is(err, ErrInvalidCIDR) {
			t.Fatalf("ParseAllowedPrivateCIDRs(%q) = %v, want ErrInvalidCIDR", cidr, err)
		}
	}
}

// TestH03_TwoPhaseBoundedDrainAndTimeoutAbort verifies H-03:
//   - Phase 1: Shutdown stops accepting new events and drains all queued events
//     through a slow upstream before returning nil, with zero "database is closed"
//     when SQLite is closed immediately after Shutdown.
//   - Phase 2: When upstream stalls past Shutdown's ctx budget, Shutdown aborts
//     in-flight HTTP delivery, waits for worker exit, returns DeadlineExceeded,
//     and allows clean SQLite Close immediately after.
//   - Concurrent Emit + Shutdown under -race never panics on closed channel.
func TestH03_TwoPhaseBoundedDrainAndTimeoutAbort(t *testing.T) {
	t.Run("phase1_drains_all_queued_events_before_sqlite_close", func(t *testing.T) {
		ctx := context.Background()
		st, enc := newTestStoreAndEncryptor(t)

		var delivered atomic.Int32
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(60 * time.Millisecond)
			delivered.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer slowSrv.Close()

		createEncryptedChannel(t, st, enc, "nch_drain", "Drain", store.NotificationChannelGenericWebhook,
			slowSrv.URL+"/hook", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)

		disp, err := NewDispatcher(DispatcherConfig{
			Store:       st,
			Encryptor:   enc,
			Sender:      NewSender(),
			RetryDelays: []time.Duration{time.Millisecond},
		})
		if err != nil {
			t.Fatalf("NewDispatcher: %v", err)
		}
		disp.Start(context.Background())

		for i := 0; i < 3; i++ {
			if !disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
				TriageID:    fmt.Sprintf("trg_drain_%d", i),
				CronJobID:   "crn_drain",
				CronJobName: "Drain Job",
				Severity:    "warning",
			}) {
				t.Fatalf("expected Emit %d to succeed", i)
			}
		}

		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := disp.Shutdown(shutCtx); err != nil {
			t.Fatalf("expected clean Phase 1 drain, got error: %v", err)
		}
		if disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{TriageID: "trg_after_stop", Severity: "warning"}) {
			t.Fatalf("Emit MUST return false after Shutdown")
		}
		if delivered.Load() != 3 {
			t.Fatalf("expected all 3 queued notifications drained, got %d", delivered.Load())
		}

		rows, total, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{
			ChannelID: "nch_drain",
			Status:    store.NotificationDeliverySuccess,
		})
		if err != nil || total != 3 || len(rows) != 3 {
			t.Fatalf("expected 3 persisted delivery rows after drain, got len=%d total=%d err=%v", len(rows), total, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("st.Close after drain failed: %v", err)
		}
	})

	t.Run("phase2_aborts_stalled_upstream_on_timeout_and_exits_before_sqlite_close", func(t *testing.T) {
		ctx := context.Background()
		st, enc := newTestStoreAndEncryptor(t)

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

		createEncryptedChannel(t, st, enc, "nch_stall", "Stall", store.NotificationChannelGenericWebhook,
			stalledSrv.URL+"/hook", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)

		disp, err := NewDispatcher(DispatcherConfig{
			Store:       st,
			Encryptor:   enc,
			Sender:      NewSender(),
			RetryDelays: []time.Duration{5 * time.Second},
		})
		if err != nil {
			t.Fatalf("NewDispatcher: %v", err)
		}
		disp.Start(context.Background())

		disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
			TriageID:    "trg_stall_1",
			CronJobID:   "crn_stall",
			CronJobName: "Stall Job",
			Severity:    "critical",
		})
		select {
		case <-reqStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stalled HTTP request to start")
		}

		shutStart := time.Now()
		shutCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		shutErr := disp.Shutdown(shutCtx)
		if !errors.Is(shutErr, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded on stalled drain timeout, got %v", shutErr)
		}
		if elapsed := time.Since(shutStart); elapsed > 1500*time.Millisecond {
			t.Fatalf("Phase 2 abort took too long: %v", elapsed)
		}
		// Closing SQLite immediately after Shutdown must succeed cleanly (worker already exited).
		if err := st.Close(); err != nil {
			t.Fatalf("st.Close after aborted Shutdown failed: %v", err)
		}
	})

	t.Run("concurrent_emit_and_shutdown_no_panic_no_race", func(t *testing.T) {
		st, enc := newTestStoreAndEncryptor(t)
		disp, err := NewDispatcher(DispatcherConfig{Store: st, Encryptor: enc})
		if err != nil {
			t.Fatalf("NewDispatcher: %v", err)
		}
		disp.Start(context.Background())

		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 50; i++ {
					disp.Emit(Event{EventType: EventCronTriageAlert, EntityID: fmt.Sprintf("g%d_%d", id, i)})
				}
			}(g)
		}
		time.Sleep(2 * time.Millisecond)
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := disp.Shutdown(shutCtx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		wg.Wait()
	})
}

type spyNotifyStore struct {
	store.Store
	notifyRepo *spyNotifyRepo
}

func (s *spyNotifyStore) Notifications() store.NotificationRepository {
	return s.notifyRepo
}

type spyNotifyRepo struct {
	store.NotificationRepository
	mu              sync.Mutex
	persistErrs     []error
	enteredPersist  chan struct{}
	enteredOnce     sync.Once
	ignoreCtxGate   <-chan struct{}
	onRecordAttempt func()
}

func (r *spyNotifyRepo) RecordDeliveryResult(ctx context.Context, delivery *store.NotificationDelivery) error {
	if r.onRecordAttempt != nil {
		r.onRecordAttempt()
	}
	if r.enteredPersist != nil {
		r.enteredOnce.Do(func() { close(r.enteredPersist) })
	}
	if r.ignoreCtxGate != nil {
		// Deliberately ignore ctx.Done() to simulate an external custom store
		// that refuses to unwind on context cancellation.
		<-r.ignoreCtxGate
		return errors.New("mock store released after gate")
	}
	err := r.NotificationRepository.RecordDeliveryResult(ctx, delivery)
	if err != nil {
		r.mu.Lock()
		r.persistErrs = append(r.persistErrs, err)
		r.mu.Unlock()
	}
	return err
}

func (r *spyNotifyRepo) hasDatabaseClosedError() (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, err := range r.persistErrs {
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "database is closed") {
			return true, err
		}
	}
	return false, nil
}

// TestH03_Round2_SlowHTTPWithSQLiteWALWriteLockInterruptsPersistAndExitsBeforeClose
// reproduces DSH Round-2 Probe 1: slow HTTP upstream + external SQLite connection
// holding a WAL BEGIN IMMEDIATE write lock. Phase 3 persistCancel() MUST interrupt
// the blocked DB write and confirm workerAlive == false BEFORE Shutdown returns,
// allowing st.Close() to succeed with 0 "database is closed" errors.
func TestH03_Round2_SlowHTTPWithSQLiteWALWriteLockInterruptsPersistAndExitsBeforeClose(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "notify_h03_wal.db")
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite(%q): %v", dbPath, err)
	}
	var stClosed atomic.Bool
	t.Cleanup(func() {
		if !stClosed.Load() {
			_ = st.Close()
		}
	})

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 11)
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

	createEncryptedChannel(t, st, enc, "nch_wal_h03", "WAL Lock Channel", store.NotificationChannelGenericWebhook,
		stalledSrv.URL+"/hook", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)

	spyRepo := &spyNotifyRepo{
		NotificationRepository: st.Notifications(),
		enteredPersist:         make(chan struct{}),
	}
	wrappedStore := &spyNotifyStore{Store: st, notifyRepo: spyRepo}

	disp, err := NewDispatcher(DispatcherConfig{
		Store:       wrappedStore,
		Encryptor:   enc,
		Sender:      NewSender(),
		RetryDelays: []time.Duration{5 * time.Second},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	// Keep production defaults (shutdownAbortGrace=2s, shutdownForceWait=6s) to
	// match DSH Round-2 Probe 1 verbatim.
	disp.Start(context.Background())

	if !disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
		TriageID:    "trg_wal_h03",
		CronJobID:   "crn_wal_h03",
		CronJobName: "WAL Lock Job",
		Severity:    "critical",
	}) {
		t.Fatal("EmitCronTriageAlert returned false")
	}

	select {
	case <-reqStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled HTTP upstream to receive request")
	}

	// Open a separate SQLite connection and hold an exclusive WAL write lock (BEGIN IMMEDIATE).
	lockDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open lockDB: %v", err)
	}
	defer func() { _ = lockDB.Close() }()

	lockConn, err := lockDB.Conn(ctx)
	if err != nil {
		t.Fatalf("lockDB.Conn: %v", err)
	}
	if _, err := lockConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = lockConn.Close()
		t.Fatalf("lockConn BEGIN IMMEDIATE: %v", err)
	}
	lockReleased := false
	releaseLock := func() {
		if lockReleased {
			return
		}
		lockReleased = true
		_, _ = lockConn.ExecContext(context.Background(), "ROLLBACK")
		_ = lockConn.Close()
	}
	defer releaseLock()

	shutStart := time.Now()
	shutCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	shutErr := disp.Shutdown(shutCtx)
	elapsed := time.Since(shutStart)

	if !errors.Is(shutErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on WAL-locked Shutdown, got %v", shutErr)
	}
	if errors.Is(shutErr, ErrShutdownIncomplete) {
		t.Fatalf("Phase 3 persistCancel() MUST interrupt SQLite WAL write lock cleanly; got ErrShutdownIncomplete: %v", shutErr)
	}
	// Must have entered persistDelivery and interrupted it well before SQLite's 5s busy_timeout.
	select {
	case <-spyRepo.enteredPersist:
	default:
		t.Fatal("expected worker to enter persistDelivery after HTTP abort")
	}
	if elapsed >= 7*time.Second {
		t.Fatalf("expected Phase 3 shutdown to complete promptly once SQLite busy_timeout unwinds, took %v", elapsed)
	}

	// Strong H-03 invariant: workerAlive MUST be false BEFORE Shutdown returns.
	select {
	case <-disp.workerDone:
	default:
		t.Fatalf("H-03 VIOLATION: workerAlive == true after Shutdown returned (%v)", shutErr)
	}

	// Closing SQLite immediately while lock is still held (and after) must succeed cleanly
	// with zero "database is closed" errors observed by persistDelivery.
	releaseLock()
	stClosed.Store(true)
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close after Phase 3 Shutdown failed: %v", err)
	}
	if hasClosed, dbErr := spyRepo.hasDatabaseClosedError(); hasClosed {
		t.Fatalf("H-03 VIOLATION: captured database is closed error: %v", dbErr)
	}
}

// TestH03_Round2_GatedMockStoreIgnoringCancelReturnsErrShutdownIncomplete
// reproduces DSH Round-2 Probe 2: when a custom store completely ignores
// context cancellation during persistDelivery, Shutdown MUST return an error
// wrapping ErrShutdownIncomplete so callers skip st.Close().
func TestH03_Round2_GatedMockStoreIgnoringCancelReturnsErrShutdownIncomplete(t *testing.T) {
	ctx := context.Background()
	st, enc := newTestStoreAndEncryptor(t)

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

	createEncryptedChannel(t, st, enc, "nch_gate_h03", "Gated Channel", store.NotificationChannelGenericWebhook,
		stalledSrv.URL+"/hook", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)

	releaseGate := make(chan struct{})
	spyRepo := &spyNotifyRepo{
		NotificationRepository: st.Notifications(),
		enteredPersist:         make(chan struct{}),
		ignoreCtxGate:          releaseGate,
	}
	wrappedStore := &spyNotifyStore{Store: st, notifyRepo: spyRepo}

	disp, err := NewDispatcher(DispatcherConfig{
		Store:       wrappedStore,
		Encryptor:   enc,
		Sender:      NewSender(),
		RetryDelays: []time.Duration{5 * time.Second},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.shutdownAbortGrace = 80 * time.Millisecond
	disp.shutdownForceWait = 120 * time.Millisecond
	disp.Start(context.Background())

	// Release gate and wait for worker exit BEFORE t.Cleanup closes st (no goroutine leak).
	t.Cleanup(func() {
		select {
		case <-releaseGate:
		default:
			close(releaseGate)
		}
		select {
		case <-disp.workerDone:
		case <-time.After(2 * time.Second):
		}
	})

	disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
		TriageID:    "trg_gate_h03",
		CronJobID:   "crn_gate_h03",
		CronJobName: "Gated Job",
		Severity:    "critical",
	})
	select {
	case <-reqStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled HTTP request")
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	shutErr := disp.Shutdown(shutCtx)

	select {
	case <-spyRepo.enteredPersist:
	default:
		t.Fatal("expected worker to enter gated persistDelivery")
	}
	if !errors.Is(shutErr, ErrShutdownIncomplete) {
		t.Fatalf("expected ErrShutdownIncomplete when store ignores ctx cancel, got %v", shutErr)
	}
	if !errors.Is(shutErr, context.DeadlineExceeded) {
		t.Fatalf("expected original DeadlineExceeded wrapped alongside ErrShutdownIncomplete, got %v", shutErr)
	}

	// Verify worker is indeed still alive until gate is released, then exits cleanly.
	select {
	case <-disp.workerDone:
		t.Fatal("expected workerDone to remain open while gated mock store is blocked")
	default:
	}

	close(releaseGate)
	select {
	case <-disp.workerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not exit after releasing mock store gate")
	}
}

// TestM02_NotifyAndSharedRedactKernelParity verifies M-02:
// notify.RedactText delegates directly to the shared redact kernel so Telegram bot
// tokens, Feishu hook paths, and query secret params never drift between notify and logs.
func TestM02_NotifyAndSharedRedactKernelParity(t *testing.T) {
	samples := []struct {
		input string
		leaks []string
	}{
		{
			input: "/bot123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw/sendMessage",
			leaks: []string{"123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw"},
		},
		{
			input: "raw token 987654321:BBHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw",
			leaks: []string{"987654321:BBHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw"},
		},
		{
			input: "/open-apis/bot/v2/hook/secretHookID999?signature=QuerySig123&key=QueryKey456&sig=S7",
			leaks: []string{"secretHookID999", "QuerySig123", "QueryKey456", "S7"},
		},
		{
			input: `{"clientSecret":"OAuthSecret999","password":"ab\"cdTail999"}`,
			leaks: []string{"OAuthSecret999", "cdTail999"},
		},
		{
			input: "postgres://appuser:Pa/ssw0rd@10.0.0.5:5432/prod",
			leaks: []string{"Pa/ssw0rd"},
		},
	}

	for _, tc := range samples {
		sharedOut := redact.RedactSecrets(tc.input)
		notifyOut := RedactText(tc.input)
		if sharedOut != notifyOut {
			t.Errorf("rule drift between redact.RedactSecrets and notify.RedactText for %q:\nshared=%q\nnotify=%q", tc.input, sharedOut, notifyOut)
		}
		for _, leak := range tc.leaks {
			if strings.Contains(sharedOut, leak) || strings.Contains(notifyOut, leak) {
				t.Errorf("leaked %q in shared=%q notify=%q", leak, sharedOut, notifyOut)
			}
		}
	}
}
