package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type staticResolver struct {
	records map[string][]netip.Addr
}

func (r *staticResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := r.records[strings.ToLower(strings.TrimSpace(host))]; ok {
		return addrs, nil
	}
	return nil, fmt.Errorf("no such host %q", host)
}

func newTestStoreAndEncryptor(t *testing.T) (*store.SQLiteStore, *store.Encryptor) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "notify_test.db")
	st, err := store.OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	key := bytes.Repeat([]byte{0x42}, 32)
	enc, err := store.NewEncryptor(key)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	return st, enc
}

func createEncryptedChannel(
	t *testing.T,
	st store.Store,
	enc *store.Encryptor,
	id, name string,
	chType store.NotificationChannelType,
	rawTarget, rawSecret, extraJSON, eventsJSON, cidrs string,
	debounceSec int,
) *store.NotificationChannel {
	t.Helper()
	targetEnc, err := enc.Encrypt(rawTarget)
	if err != nil {
		t.Fatalf("encrypt target: %v", err)
	}
	var secretEnc string
	if rawSecret != "" {
		secretEnc, err = enc.Encrypt(rawSecret)
		if err != nil {
			t.Fatalf("encrypt secret: %v", err)
		}
	}
	now := time.Now().UTC()
	ch := &store.NotificationChannel{
		ID:                  id,
		Name:                name,
		ChannelType:         chType,
		TargetEncrypted:     targetEnc,
		TargetMasked:        MaskTarget(chType, rawTarget),
		SecretEncrypted:     secretEnc,
		HasSecret:           rawSecret != "",
		ExtraConfigJSON:     extraJSON,
		EventsJSON:          eventsJSON,
		AllowedPrivateCIDRs: cidrs,
		DebounceSec:         debounceSec,
		Enabled:             true,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := st.Notifications().CreateChannel(context.Background(), ch); err != nil {
		t.Fatalf("CreateChannel %s: %v", id, err)
	}
	return ch
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

// TestP3A01_SSRFRedirectsAllowlistAndRedaction validates P3A-01:
//   - IMDS (169.254.169.254, ::ffff:169.254.169.254, metadata.google.internal),
//     loopback without allowlist, RFC1918 without allowlist, and 3xx redirects are
//     100% blocked without retries.
//   - Valid private CIDR allowlist permits private targets (including HTTP loopback)
//     while Layer 1 IMDS/link-local remains permanently unbypassable.
//   - Stored credentials use v1: AES-256-GCM; target_masked, delivery error_message,
//     and TestChannel results never leak Bark keys, Telegram tokens, DingTalk signs,
//     or webhook path/query tokens/secrets.
func TestP3A01_SSRFRedirectsAllowlistAndRedaction(t *testing.T) {
	ctx := context.Background()
	st, enc := newTestStoreAndEncryptor(t)

	// 1. Local server returning 200 OK and another returning 302 -> IMDS.
	var imdsPivotHits atomic.Int32
	pivotTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imdsPivotHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer pivotTarget.Close()

	var redirectHits atomic.Int32
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/iam/secret-location", http.StatusFound)
	}))
	defer redirectSrv.Close()

	var okHits atomic.Int32
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer okSrv.Close()

	sender := NewSender()
	sender.ProxyFunc = func(*http.Request) (*url.URL, error) { return nil, nil }
	sender.Resolver = &staticResolver{
		records: map[string][]netip.Addr{
			"imds-alias.example.com":    {netip.MustParseAddr("169.254.169.254")},
			"private-lan.example.com":   {netip.MustParseAddr("10.10.10.10")},
			"loopback-dns.example.com":  {netip.MustParseAddr("127.0.0.1")},
		},
	}

	makeReq := func(rawURL string) *RenderedRequest {
		return &RenderedRequest{
			Method:        http.MethodPost,
			URL:           rawURL,
			Headers:       http.Header{"Content-Type": {"application/json"}},
			Body:          []byte(`{"ping":true}`),
			RedactSecrets: collectURLSecrets(rawURL),
		}
	}

	// Hard-blocked destinations must fail non-retryably with exact netguard sentinel errors.
	blockedCases := []struct {
		name    string
		url     string
		cidrs   []string
		wantErr error
	}{
		{"aws_imds_v4", "http://169.254.169.254/latest/meta-data/", nil, netguard.ErrBlockedIP},
		{"aws_imds_v4_even_with_cidr", "http://169.254.169.254/latest/meta-data/", []string{"169.254.0.0/16"}, netguard.ErrBlockedIP},
		{"imds_ipv4_mapped_v6", "http://[::ffff:169.254.169.254]/latest/meta-data/", []string{"169.254.0.0/16"}, netguard.ErrBlockedIP},
		{"gcp_metadata_host", "http://metadata.google.internal/computeMetadata/v1/", []string{"169.254.0.0/16"}, netguard.ErrBlockedHost},
		{"dns_rebind_to_imds", "http://imds-alias.example.com/hook", []string{"169.254.0.0/16"}, netguard.ErrBlockedIP},
		{"loopback_without_allowlist", okSrv.URL + "/hook/secret-token", nil, netguard.ErrPrivateNetworkNotAllowed},
		{"rfc1918_without_allowlist", "http://10.1.2.3/webhook", nil, netguard.ErrPrivateNetworkNotAllowed},
		{"dns_to_rfc1918_without_allowlist", "http://private-lan.example.com/webhook", nil, netguard.ErrPrivateNetworkNotAllowed},
	}
	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			out := sender.Send(ctx, makeReq(tc.url), tc.cidrs)
			if out.Success {
				t.Fatalf("expected SSRF target %s to be blocked, but succeeded", tc.url)
			}
			if out.Retryable {
				t.Fatalf("expected SSRF block for %s to be non-retryable", tc.url)
			}
			if !errors.Is(out.Err, tc.wantErr) {
				t.Fatalf("expected error %v for %s, got %v", tc.wantErr, tc.url, out.Err)
			}
		})
	}
	if okHits.Load() != 0 {
		t.Fatalf("loopback server without allowlist was unexpectedly hit %d times", okHits.Load())
	}

	// 2. Allowlisted loopback CIDR permits HTTP loopback delivery.
	okOut := sender.Send(ctx, makeReq(okSrv.URL+"/hook/ok"), []string{"127.0.0.0/8"})
	if !okOut.Success || okOut.HTTPStatus != http.StatusOK || okHits.Load() != 1 {
		t.Fatalf("expected allowlisted loopback send to succeed, got %+v (hits=%d)", okOut, okHits.Load())
	}

	// 3. 3xx redirect must be explicitly blocked, NOT followed, NOT retried, and Location NOT leaked.
	redirOut := sender.Send(ctx, makeReq(redirectSrv.URL+"/start"), []string{"127.0.0.0/8"})
	if redirOut.Success || redirOut.Retryable || !errors.Is(redirOut.Err, ErrRedirectBlocked) || redirOut.HTTPStatus != http.StatusFound {
		t.Fatalf("expected explicit non-retryable 302 redirect block, got %+v", redirOut)
	}
	if redirectHits.Load() != 1 || imdsPivotHits.Load() != 0 {
		t.Fatalf("expected redirect server hit once and pivot hit 0 times, got (%d, %d)", redirectHits.Load(), imdsPivotHits.Load())
	}
	if strings.Contains(redirOut.ErrorMessage, "169.254.169.254") || strings.Contains(redirOut.ErrorMessage, "secret-location") {
		t.Fatalf("redirect error leaked Location header: %q", redirOut.ErrorMessage)
	}

	// 4. Strict CIDR validation rejects bare IPs and hostnames.
	if _, err := ParseAllowedPrivateCIDRs("127.0.0.1"); !errors.Is(err, ErrInvalidCIDR) {
		t.Fatalf("expected bare IP to fail CIDR parsing, got %v", err)
	}
	if _, err := ParseAllowedPrivateCIDRs("internal.local"); !errors.Is(err, ErrInvalidCIDR) {
		t.Fatalf("expected hostname to fail CIDR parsing, got %v", err)
	}

	// 5. AES-256-GCM storage & full credential redaction across *url.Error and upstream error body.
	echoErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		// Deliberately echo full request URL & query to simulate hostile/leaky upstream error bodies.
		_, _ = fmt.Fprintf(w, "upstream rejected request to %s?%s", r.URL.Path, r.URL.RawQuery)
	}))
	defer echoErrSrv.Close()

	disp, err := NewDispatcher(DispatcherConfig{
		Store:       st,
		Encryptor:   enc,
		Sender:      sender,
		RetryDelays: []time.Duration{time.Millisecond},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	// Test all sensitive channel types against both leaky 400 response AND *url.Error (closed port / blocked).
	barkSecret := "BarkSuperSecretKey987654"
	tgToken := "123456789:AAH_SuperSecretTelegramBotTokenXYZ"
	dtToken := "dt_access_token_secret_999"
	dtSecret := "SEC_dingtalk_signing_secret_888"
	whPathTok := "wh_path_secret_777"
	whQueryTok := "wh_query_secret_666"
	whSignSecret := "wh_hmac_secret_555"

	channels := []struct {
		id         string
		chType     store.NotificationChannelType
		target     string
		secret     string
		extra      string
		cidrs      string
		mustHide   []string
	}{
		{
			id:       "nch_bark_leak",
			chType:   store.NotificationChannelBark,
			target:   echoErrSrv.URL + "/" + barkSecret,
			extra:    `{}`,
			cidrs:    "127.0.0.0/8",
			mustHide: []string{barkSecret},
		},
		{
			id:       "nch_tg_leak",
			chType:   store.NotificationChannelTelegram,
			target:   echoErrSrv.URL + "/bot" + tgToken,
			extra:    `{"chat_id":"10001"}`,
			cidrs:    "127.0.0.0/8",
			mustHide: []string{tgToken},
		},
		{
			id:       "nch_dt_leak",
			chType:   store.NotificationChannelDingTalk,
			target:   echoErrSrv.URL + "/robot/send?access_token=" + dtToken,
			secret:   dtSecret,
			extra:    `{}`,
			cidrs:    "127.0.0.0/8",
			mustHide: []string{dtToken, dtSecret, "sign="},
		},
		{
			id:       "nch_wh_leak",
			chType:   store.NotificationChannelGenericWebhook,
			target:   echoErrSrv.URL + "/hooks/" + whPathTok + "?token=" + whQueryTok,
			secret:   whSignSecret,
			extra:    `{}`,
			cidrs:    "127.0.0.0/8",
			mustHide: []string{whPathTok, whQueryTok, whSignSecret},
		},
		{
			id:       "nch_tg_urlerr",
			chType:   store.NotificationChannelTelegram,
			target:   "http://127.0.0.1:1/bot" + tgToken, // blocked by PolicyStrict (no CIDR) -> returns *url.Error
			extra:    `{"chat_id":"10001"}`,
			cidrs:    "",
			mustHide: []string{tgToken},
		},
	}

	for _, tc := range channels {
		ch := createEncryptedChannel(t, st, enc, tc.id, tc.id, tc.chType, tc.target, tc.secret, tc.extra, `["cron_triage.alert"]`, tc.cidrs, 300)
		// Assert DB stores v1: AES-GCM ciphertext.
		stored, err := st.Notifications().GetChannelByID(ctx, tc.id)
		if err != nil {
			t.Fatalf("GetChannelByID %s: %v", tc.id, err)
		}
		if !strings.HasPrefix(stored.TargetEncrypted, "v1:") {
			t.Fatalf("channel %s target_encrypted missing v1: prefix: %q", tc.id, stored.TargetEncrypted)
		}
		if tc.secret != "" && !strings.HasPrefix(stored.SecretEncrypted, "v1:") {
			t.Fatalf("channel %s secret_encrypted missing v1: prefix: %q", tc.id, stored.SecretEncrypted)
		}
		// Assert TargetMasked never leaks secrets.
		for _, forbidden := range tc.mustHide {
			if forbidden == "sign=" {
				continue
			}
			if strings.Contains(ch.TargetMasked, forbidden) {
				t.Fatalf("channel %s TargetMasked leaked %q: %q", tc.id, forbidden, ch.TargetMasked)
			}
		}

		res, err := disp.TestChannel(ctx, tc.id)
		if err != nil {
			t.Fatalf("TestChannel %s returned unexpected error: %v", tc.id, err)
		}
		if res.Status != store.NotificationDeliveryFailed {
			t.Fatalf("expected TestChannel %s to fail, got %+v", tc.id, res)
		}
		for _, forbidden := range tc.mustHide {
			if forbidden == "sign=" {
				// Ensure no unredacted sign=<value> remains (sign=[REDACTED] is fine).
				if strings.Contains(res.ErrorMessage, "sign=") && !strings.Contains(res.ErrorMessage, "sign=[REDACTED]") {
					t.Fatalf("channel %s TestChannel error leaked dingtalk sign: %q", tc.id, res.ErrorMessage)
				}
				continue
			}
			if strings.Contains(res.ErrorMessage, forbidden) {
				t.Fatalf("channel %s TestChannel error leaked %q: %q", tc.id, forbidden, res.ErrorMessage)
			}
		}

		// Also verify persisted notification_deliveries.error_message never leaks secrets.
		deliveries, _, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{ChannelID: tc.id})
		if err != nil || len(deliveries) != 1 {
			t.Fatalf("ListDeliveries %s = (%d, %v), want 1", tc.id, len(deliveries), err)
		}
		for _, forbidden := range tc.mustHide {
			if forbidden == "sign=" {
				continue
			}
			if strings.Contains(deliveries[0].ErrorMessage, forbidden) {
				t.Fatalf("channel %s persisted delivery error leaked %q: %q", tc.id, forbidden, deliveries[0].ErrorMessage)
			}
		}
	}

	// Direct unit check on RedactError with *url.Error carrying DingTalk sign & Bark key.
	dtSign := ComputeDingTalkSignature(dtSecret, 1735100000000)
	rawURLErr := &url.Error{
		Op:  "Post",
		URL: fmt.Sprintf("https://oapi.dingtalk.com/robot/send?access_token=%s&timestamp=1735100000000&sign=%s", dtToken, url.QueryEscape(dtSign)),
		Err: fmt.Errorf("dial tcp: secret=%s key=%s", dtSecret, barkSecret),
	}
	redacted := RedactError(rawURLErr, dtToken, dtSecret, dtSign, barkSecret)
	for _, s := range []string{dtToken, dtSecret, dtSign, url.QueryEscape(dtSign), barkSecret} {
		if strings.Contains(redacted, s) {
			t.Fatalf("RedactError leaked %q in %q", s, redacted)
		}
	}
}

// TestP3A02_TemplatesHMACQueueOverflowDebounceAndRetry validates P3A-02:
//   - HMAC-SHA256 signature verification on generic_webhook + all 5 channel templates.
//   - Bounded queue (256) overflow returns non-blockingly and logs slog.Warn.
//   - Node status alert 300s debounce suppresses duplicates and skips OldStatus == NewStatus.
//   - Retry policy: 4xx (except 408/429) never retries; 408/429/5xx retries up to 3 times.
func TestP3A02_TemplatesHMACQueueOverflowDebounceAndRetry(t *testing.T) {
	ctx := context.Background()
	st, enc := newTestStoreAndEncryptor(t)

	type capturedReq struct {
		path    string
		query   url.Values
		headers http.Header
		body    []byte
	}
	var (
		mu       sync.Mutex
		captured = make(map[string][]capturedReq)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured[r.URL.Path] = append(captured[r.URL.Path], capturedReq{
			path:    r.URL.Path,
			query:   r.URL.Query(),
			headers: r.Header.Clone(),
			body:    body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	sender := NewSender()
	sender.ProxyFunc = func(*http.Request) (*url.URL, error) { return nil, nil }

	var (
		clockMu sync.Mutex
		nowTime = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}
	advanceNow := func(d time.Duration) {
		clockMu.Lock()
		nowTime = nowTime.Add(d)
		clockMu.Unlock()
	}

	whSecret := "super-secret-hmac-key"
	feishuSecret := "feishu-sign-secret"
	dtSecret := "dingtalk-sign-secret"
	tgToken := "987654321:ABCdefGHIjklMNOpqrSTUvwxYZ123456"

	createEncryptedChannel(t, st, enc, "nch_wh", "Webhook", store.NotificationChannelGenericWebhook,
		srv.URL+"/generic", whSecret, `{}`, `["external_approval.pending","node.status_alert"]`, "127.0.0.0/8", 300)
	createEncryptedChannel(t, st, enc, "nch_bark", "Bark", store.NotificationChannelBark,
		srv.URL+"/bark/MyDeviceKey", "", `{"group":"APIS-Ops"}`, `["external_approval.pending"]`, "127.0.0.0/8", 300)
	createEncryptedChannel(t, st, enc, "nch_feishu", "Feishu", store.NotificationChannelFeishu,
		srv.URL+"/feishu", feishuSecret, `{}`, `["external_approval.pending"]`, "127.0.0.0/8", 300)
	createEncryptedChannel(t, st, enc, "nch_dt", "DingTalk", store.NotificationChannelDingTalk,
		srv.URL+"/dingtalk/robot/send?access_token=dt_tok_123", dtSecret, `{}`, `["external_approval.pending"]`, "127.0.0.0/8", 300)
	createEncryptedChannel(t, st, enc, "nch_tg", "Telegram", store.NotificationChannelTelegram,
		srv.URL+"/tg/bot"+tgToken, "", `{"chat_id":"-10012345"}`, `["external_approval.pending"]`, "127.0.0.0/8", 300)

	disp, err := NewDispatcher(DispatcherConfig{
		Store:                st,
		Encryptor:            enc,
		Sender:               sender,
		RetryDelays:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
		DeliveryGCInterval:   time.Hour,
		Now:                  getNow,
		BaseURLResolver:      func(context.Context) string { return "https://apis.example.com" },
		OfflineGraceResolver: func(context.Context) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(ctx)
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	})

	// 1. Dispatch external_approval.pending to all 5 channels and verify each payload & signature.
	ok := disp.EmitExternalApprovalPending(ctx, ExternalApprovalPayload{
		ExecID:         "ext_123",
		ActorLabel:     "claude-bot",
		NodeID:         "node_1",
		NodeName:       "prod-web-01 <east & 1>",
		CommandPreview: "systemctl restart nginx",
		GuardRule:      "L2_SERVICE_MUTATION",
		ExpiresAt:      getNow().Add(5 * time.Minute),
	})
	if !ok {
		t.Fatalf("EmitExternalApprovalPending returned false")
	}

	waitForCondition(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured["/generic"]) == 1 &&
			len(captured["/bark/MyDeviceKey"]) == 1 &&
			len(captured["/feishu"]) == 1 &&
			len(captured["/dingtalk/robot/send"]) == 1 &&
			len(captured["/tg/bot"+tgToken+"/sendMessage"]) == 1
	})

	mu.Lock()
	whReq := captured["/generic"][0]
	barkReq := captured["/bark/MyDeviceKey"][0]
	feishuReq := captured["/feishu"][0]
	dtReq := captured["/dingtalk/robot/send"][0]
	tgReq := captured["/tg/bot"+tgToken+"/sendMessage"][0]
	mu.Unlock()

	// Verify generic_webhook headers + HMAC-SHA256 signature.
	if whReq.headers.Get(HeaderEvent) != EventExternalApprovalPending {
		t.Fatalf("X-APIS-Event = %q", whReq.headers.Get(HeaderEvent))
	}
	if !strings.HasPrefix(whReq.headers.Get(HeaderDelivery), store.NotificationDeliveryIDPrefix) {
		t.Fatalf("X-APIS-Delivery = %q", whReq.headers.Get(HeaderDelivery))
	}
	tsHeader := whReq.headers.Get(HeaderTimestamp)
	sigHeader := whReq.headers.Get(HeaderSignature)
	if !VerifyWebhookSignature(whSecret, tsHeader, whReq.body, sigHeader) {
		t.Fatalf("VerifyWebhookSignature failed for header %q", sigHeader)
	}
	// Independently verify HMAC-SHA256 using stdlib crypto/hmac.
	mac := hmac.New(sha256.New, []byte(whSecret))
	mac.Write([]byte(tsHeader + "." + string(whReq.body)))
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if sigHeader != wantSig {
		t.Fatalf("X-APIS-Signature = %q, want %q", sigHeader, wantSig)
	}
	if VerifyWebhookSignature("wrong-secret", tsHeader, whReq.body, sigHeader) {
		t.Fatalf("VerifyWebhookSignature unexpectedly succeeded with wrong secret")
	}

	// Verify Bark payload.
	var barkBody map[string]any
	if err := json.Unmarshal(barkReq.body, &barkBody); err != nil {
		t.Fatalf("unmarshal bark body: %v", err)
	}
	if barkBody["group"] != "APIS-Ops" || barkBody["level"] != "timeSensitive" || barkBody["url"] != "https://apis.example.com/audit?tab=external-approvals&approval=ext_123" {
		t.Fatalf("unexpected bark payload: %+v", barkBody)
	}

	// Verify Feishu signature.
	var feishuBody map[string]any
	if err := json.Unmarshal(feishuReq.body, &feishuBody); err != nil {
		t.Fatalf("unmarshal feishu body: %v", err)
	}
	fsTS, _ := feishuBody["timestamp"].(string)
	fsSign, _ := feishuBody["sign"].(string)
	if fsTS == "" || fsSign != ComputeFeishuSignature(feishuSecret, fsTS) {
		t.Fatalf("feishu signature mismatch: ts=%q sign=%q", fsTS, fsSign)
	}

	// Verify DingTalk query signature.
	dtTSStr := dtReq.query.Get("timestamp")
	dtTS, err := strconv.ParseInt(dtTSStr, 10, 64)
	if err != nil {
		t.Fatalf("invalid dingtalk timestamp %q: %v", dtTSStr, err)
	}
	dtMac := hmac.New(sha256.New, []byte(dtSecret))
	dtMac.Write([]byte(fmt.Sprintf("%d\n%s", dtTS, dtSecret)))
	wantDTSign := base64.StdEncoding.EncodeToString(dtMac.Sum(nil))
	if dtReq.query.Get("sign") != wantDTSign {
		t.Fatalf("dingtalk sign = %q, want %q", dtReq.query.Get("sign"), wantDTSign)
	}

	// Verify Telegram HTML escaping.
	var tgBody map[string]any
	if err := json.Unmarshal(tgReq.body, &tgBody); err != nil {
		t.Fatalf("unmarshal telegram body: %v", err)
	}
	if tgBody["chat_id"] != "-10012345" || tgBody["parse_mode"] != "HTML" {
		t.Fatalf("unexpected telegram body: %+v", tgBody)
	}
	tgText, _ := tgBody["text"].(string)
	if strings.Contains(tgText, "<east & 1>") || !strings.Contains(tgText, "&lt;east &amp; 1&gt;") {
		t.Fatalf("expected telegram text to HTML-escape node name, got: %q", tgText)
	}

	// 2. Node status alert debounce (300s window) & OldStatus == NewStatus filtering.
	if disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "n_meta",
		NodeName:  "meta-node",
		OldStatus: "online",
		NewStatus: "online",
	}) {
		t.Fatalf("expected OldStatus == NewStatus to be ignored")
	}

	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "n_flaky",
		NodeName:  "flaky-01",
		OldStatus: "online",
		NewStatus: "offline",
		Reason:    "heartbeat timeout",
	})
	// Wait until the first node.status_alert delivery row is persisted in SQLite
	// (which strictly follows markDebounced) BEFORE advancing the fake clock.
	waitForCondition(t, 2*time.Second, func() bool {
		rows, _, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{
			ChannelID: "nch_wh",
			EventType: EventNodeStatusAlert,
			Status:    store.NotificationDeliverySuccess,
		})
		return err == nil && len(rows) == 1
	})
	mu.Lock()
	firstAlertCount := len(captured["/generic"])
	mu.Unlock()
	if firstAlertCount != 2 {
		t.Fatalf("expected 2 generic requests after first node alert, got %d", firstAlertCount)
	}

	// Second offline within 300s (120s later) must be suppressed -> 0 extra HTTP requests, 1 suppressed delivery row.
	advanceNow(120 * time.Second)
	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "n_flaky",
		NodeName:  "flaky-01",
		OldStatus: "online",
		NewStatus: "offline",
		Reason:    "heartbeat timeout again",
	})
	waitForCondition(t, 2*time.Second, func() bool {
		rows, _, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{
			ChannelID: "nch_wh",
			Status:    store.NotificationDeliverySuppressed,
		})
		return err == nil && len(rows) == 1
	})
	mu.Lock()
	genericCount := len(captured["/generic"])
	mu.Unlock()
	if genericCount != 2 {
		t.Fatalf("expected debounced node alert NOT to send HTTP request, got %d requests", genericCount)
	}

	// After 301s total from first send, offline alert sends again.
	advanceNow(181 * time.Second)
	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "n_flaky",
		NodeName:  "flaky-01",
		OldStatus: "online",
		NewStatus: "offline",
	})
	waitForCondition(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured["/generic"]) == 3
	})

	// 3. Queue overflow (256) is strictly non-blocking and emits slog.Warn.
	var logBuf bytes.Buffer
	warnLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	overflowDisp, err := NewDispatcher(DispatcherConfig{
		Store:         st,
		Encryptor:     enc,
		QueueCapacity: DefaultQueueCapacity,
		Logger:        warnLogger,
	})
	if err != nil {
		t.Fatalf("NewDispatcher overflow: %v", err)
	}
	for i := 0; i < DefaultQueueCapacity; i++ {
		if !overflowDisp.Emit(Event{EventType: EventCronTriageAlert, EntityID: fmt.Sprintf("e_%d", i)}) {
			t.Fatalf("expected queue slot %d to accept event", i)
		}
	}
	startOverflow := time.Now()
	for i := 0; i < 64; i++ {
		if overflowDisp.Emit(Event{EventType: EventCronTriageAlert, EntityID: fmt.Sprintf("overflow_%d", i)}) {
			t.Fatalf("expected overflow event %d to be dropped when queue is full", i)
		}
	}
	elapsed := time.Since(startOverflow)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("64 full-queue Emits took %v, expected non-blocking", elapsed)
	}
	if !strings.Contains(logBuf.String(), "notify queue full") {
		t.Fatalf("expected slog.Warn on full queue drop, got: %q", logBuf.String())
	}

	// 4. Retry matrix: 400 -> 1 attempt (no retry); 500 -> 4 attempts (initial + 3 retries);
	// 429 -> retries and succeeds; 408 -> retries and succeeds; >4KiB body capped cleanly.
	var (
		c400 atomic.Int32
		c500 atomic.Int32
		c429 atomic.Int32
		c408 atomic.Int32
	)
	retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/400":
			c400.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(bytes.Repeat([]byte("A"), 16*1024)) // > 4 KiB
		case "/500":
			c500.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("server error"))
		case "/429":
			if c429.Add(1) < 3 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/408":
			if c408.Add(1) < 2 {
				w.WriteHeader(http.StatusRequestTimeout)
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer retrySrv.Close()

	stRetry, encRetry := newTestStoreAndEncryptor(t)
	createEncryptedChannel(t, stRetry, encRetry, "nch_400", "400", store.NotificationChannelGenericWebhook,
		retrySrv.URL+"/400", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)
	createEncryptedChannel(t, stRetry, encRetry, "nch_500", "500", store.NotificationChannelGenericWebhook,
		retrySrv.URL+"/500", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)
	createEncryptedChannel(t, stRetry, encRetry, "nch_429", "429", store.NotificationChannelGenericWebhook,
		retrySrv.URL+"/429", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)
	createEncryptedChannel(t, stRetry, encRetry, "nch_408", "408", store.NotificationChannelGenericWebhook,
		retrySrv.URL+"/408", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)

	retryDisp, err := NewDispatcher(DispatcherConfig{
		Store:       stRetry,
		Encryptor:   encRetry,
		Sender:      sender,
		RetryDelays: []time.Duration{2 * time.Millisecond, 4 * time.Millisecond, 6 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("NewDispatcher retry: %v", err)
	}
	retryDisp.Start(ctx)
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = retryDisp.Shutdown(shutCtx)
	}()

	retryDisp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
		TriageID:    "trg_retry_1",
		CronJobID:   "crn_1",
		CronJobName: "Disk Watch",
		Severity:    "critical",
		SummaryPreview: "disk almost full",
	})

	waitForCondition(t, 3*time.Second, func() bool {
		_, total, err := stRetry.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{})
		return err == nil && total == 4
	})

	if c400.Load() != 1 {
		t.Fatalf("400 attempts = %d, want 1 (no retries for non-408/429 4xx)", c400.Load())
	}
	if c500.Load() != 4 {
		t.Fatalf("500 attempts = %d, want 4 (1 initial + 3 retries)", c500.Load())
	}
	if c429.Load() != 3 {
		t.Fatalf("429 attempts = %d, want 3 (succeeded on retry #2)", c429.Load())
	}
	if c408.Load() != 2 {
		t.Fatalf("408 attempts = %d, want 2 (succeeded on retry #1)", c408.Load())
	}

	// Verify 400 error message was safely bounded (<= MaxErrorMessageBytes) despite 16 KiB response body.
	d400, _, err := stRetry.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{ChannelID: "nch_400"})
	if err != nil || len(d400) != 1 || len(d400[0].ErrorMessage) > MaxErrorMessageBytes {
		t.Fatalf("unexpected 400 delivery record: %+v (err=%v)", d400, err)
	}
	d500, _, err := stRetry.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{ChannelID: "nch_500"})
	if err != nil || len(d500) != 1 || d500[0].Attempts != 4 || d500[0].Status != store.NotificationDeliveryFailed {
		t.Fatalf("unexpected 500 delivery record: %+v (err=%v)", d500, err)
	}
	d429, _, err := stRetry.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{ChannelID: "nch_429"})
	if err != nil || len(d429) != 1 || d429[0].Attempts != 3 || d429[0].Status != store.NotificationDeliverySuccess {
		t.Fatalf("unexpected 429 delivery record: %+v (err=%v)", d429, err)
	}

	// 5. Verify Dispatcher.RunDeliveryGC prunes aged rows cleanly.
	oldTime := time.Now().UTC().Add(-20 * 24 * time.Hour)
	if err := stRetry.Notifications().CreateDelivery(ctx, &store.NotificationDelivery{
		ID:          "ndl_aged_gc",
		ChannelID:   "nch_429",
		ChannelName: "429",
		EventType:   EventCronTriageAlert,
		Status:      store.NotificationDeliverySuccess,
		Attempts:    1,
		HTTPStatus:  200,
		CreatedAt:   oldTime,
	}); err != nil {
		t.Fatalf("CreateDelivery aged: %v", err)
	}
	pruned, err := retryDisp.RunDeliveryGC(ctx)
	if err != nil || pruned != 1 {
		t.Fatalf("RunDeliveryGC = (%d, %v), want (1, nil)", pruned, err)
	}
}

type panicOnceNotificationRepo struct {
	store.NotificationRepository
	panicOnCall atomic.Int32
}

func (r *panicOnceNotificationRepo) ListEnabledChannelsByEvent(ctx context.Context, eventType string) ([]*store.NotificationChannel, error) {
	if r.panicOnCall.Add(1) == 1 {
		panic("injected notify worker panic")
	}
	return r.NotificationRepository.ListEnabledChannelsByEvent(ctx, eventType)
}

type panicOnceStore struct {
	store.Store
	notif *panicOnceNotificationRepo
}

func (s *panicOnceStore) Notifications() store.NotificationRepository {
	return s.notif
}

// TestP3A08_PanicRecoveryAndGracefulShutdownNoLeak validates P3A-08:
//   - A panic inside event handling is recovered without crashing the worker, and
//     subsequent events continue to be delivered normally.
//   - Shutdown cancels in-flight retry backoff promptly and exits cleanly with no
//     goroutine leaks under -race.
func TestP3A08_PanicRecoveryAndGracefulShutdownNoLeak(t *testing.T) {
	ctx := context.Background()
	st, enc := newTestStoreAndEncryptor(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Second event triggers 500 -> enters long retry backoff so we can verify prompt Shutdown.
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	createEncryptedChannel(t, st, enc, "nch_p8", "P8", store.NotificationChannelGenericWebhook,
		srv.URL+"/hook", "", `{}`, `["cron_triage.alert"]`, "127.0.0.0/8", 300)

	wrappedStore := &panicOnceStore{
		Store: st,
		notif: &panicOnceNotificationRepo{NotificationRepository: st.Notifications()},
	}

	sender := NewSender()
	sender.ProxyFunc = func(*http.Request) (*url.URL, error) { return nil, nil }

	var errLog bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&errLog, &slog.HandlerOptions{Level: slog.LevelError}))

	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()

	disp, err := NewDispatcher(DispatcherConfig{
		Store:       wrappedStore,
		Encryptor:   enc,
		Sender:      sender,
		RetryDelays: []time.Duration{30 * time.Second}, // long backoff to verify ctx cancellation
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(ctx)

	// Event 1 triggers injected panic -> must be recovered without killing worker.
	disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
		TriageID:    "trg_panic",
		CronJobID:   "crn_p8",
		CronJobName: "Panic Test",
		Severity:    "warning",
	})
	// Event 2 must still be processed by the recovered worker!
	disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
		TriageID:    "trg_after_panic",
		CronJobID:   "crn_p8",
		CronJobName: "After Panic",
		Severity:    "warning",
	})

	waitForCondition(t, 2*time.Second, func() bool {
		return hits.Load() >= 1
	})
	if !strings.Contains(errLog.String(), "notify event handler panic recovered") {
		t.Fatalf("expected panic recovery error log, got: %q", errLog.String())
	}

	// Event 3 hits HTTP 500 and enters 30s backoff; two-phase Shutdown waits up
	// to shutCtx (250ms), then aborts the backoff promptly in Phase 2 and returns
	// context.DeadlineExceeded with zero goroutine leaks.
	disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
		TriageID:    "trg_backoff",
		CronJobID:   "crn_p8",
		CronJobName: "Backoff Cancel",
		Severity:    "critical",
	})
	waitForCondition(t, 2*time.Second, func() bool {
		return hits.Load() >= 2
	})

	shutStart := time.Now()
	shutCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	shutErr := disp.Shutdown(shutCtx)
	if !errors.Is(shutErr, context.DeadlineExceeded) {
		t.Fatalf("expected drain timeout error (DeadlineExceeded) during 30s backoff, got: %v", shutErr)
	}
	if elapsed := time.Since(shutStart); elapsed > 1500*time.Millisecond {
		t.Fatalf("Shutdown took %v, expected prompt Phase 2 abort after 250ms drain window", elapsed)
	}

	// Emit after Shutdown must return false cleanly.
	if disp.Emit(Event{EventType: EventCronTriageAlert, EntityID: "after_shutdown"}) {
		t.Fatalf("expected Emit after Shutdown to return false")
	}

	// Allow httptest server idle conns to settle and verify no worker goroutine leak.
	srv.CloseClientConnections()
	waitForCondition(t, 2*time.Second, func() bool {
		return runtime.NumGoroutine() <= baselineGoroutines+2
	})
}
