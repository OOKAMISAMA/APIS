package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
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
