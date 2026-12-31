package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch1_ConsoleURLTemplates_NoDoubleSlashAndEmptyDegradesToPlainText(t *testing.T) {
	now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)

	channels := []*store.NotificationChannel{
		{ID: "c1", Name: "Webhook", ChannelType: store.NotificationChannelGenericWebhook, ExtraConfigJSON: `{}`},
		{ID: "c2", Name: "Bark", ChannelType: store.NotificationChannelBark, ExtraConfigJSON: `{"group":"APIS"}`},
		{ID: "c3", Name: "Feishu", ChannelType: store.NotificationChannelFeishu, ExtraConfigJSON: `{}`},
		{ID: "c4", Name: "DingTalk", ChannelType: store.NotificationChannelDingTalk, ExtraConfigJSON: `{}`},
		{ID: "c5", Name: "Telegram", ChannelType: store.NotificationChannelTelegram, ExtraConfigJSON: `{"chat_id":"-100999"}`},
	}

	targetFor := func(ch *store.NotificationChannel) string {
		switch ch.ChannelType {
		case store.NotificationChannelTelegram:
			return "123456:token_test"
		default:
			return "https://hooks.example.com/notify"
		}
	}

	// 1. With valid console_url (joined cleanly without double slashes).
	eventsWithURL := []struct {
		name    string
		ev      Event
		wantURL string
	}{
		{
			name: "node_offline",
			ev: Event{
				EventType: EventNodeStatusAlert,
				NodeStatusAlert: &NodeStatusAlertPayload{
					NodeID:    "n1",
					NodeName:  "web-01",
					OldStatus: "online",
					NewStatus: "offline",
					NodesURL:  "https://console.example.com/nodes",
				},
			},
			wantURL: "https://console.example.com/nodes",
		},
		{
			name: "external_approval",
			ev: Event{
				EventType: EventExternalApprovalPending,
				ExternalApproval: &ExternalApprovalPayload{
					ExecID:         "ext_1",
					ActorLabel:     "bot",
					NodeID:         "n1",
					NodeName:       "web-01",
					CommandPreview: "systemctl restart nginx",
					ApprovalURL:    "https://console.example.com/audit?tab=external-approvals&approval=ext_1",
				},
			},
			wantURL: "https://console.example.com/audit?tab=external-approvals&approval=ext_1",
		},
		{
			name: "cron_triage",
			ev: Event{
				EventType: EventCronTriageAlert,
				CronTriageAlert: &CronTriageAlertPayload{
					TriageID:       "trg_1",
					CronJobID:      "crn_1",
					CronJobName:    "nightly",
					Severity:       "critical",
					SummaryPreview: "disk high",
					HandoffURL:     "https://console.example.com/workbench?session=s1",
					TriageURL:      "https://console.example.com/audit?tab=triage&run=trg_1",
				},
			},
			wantURL: "https://console.example.com/workbench?session=s1",
		},
	}

	for _, tc := range eventsWithURL {
		for _, ch := range channels {
			req, err := RenderTemplate(ch, targetFor(ch), "", tc.ev, "deliv_1", now)
			if err != nil {
				t.Fatalf("%s/%s RenderTemplate: %v", tc.name, ch.ChannelType, err)
			}
			// Decode JSON-escaped \u0026 and HTML-escaped &amp; for URL substring verification.
			normalizedBody := strings.ReplaceAll(string(req.Body), `\u0026`, `&`)
			normalizedBody = strings.ReplaceAll(normalizedBody, `&amp;`, `&`)
			if !strings.Contains(normalizedBody, tc.wantURL) {
				t.Fatalf("%s/%s missing expected console URL %q in body: %s", tc.name, ch.ChannelType, tc.wantURL, string(req.Body))
			}
			if strings.Contains(normalizedBody, "console.example.com//") {
				t.Fatalf("%s/%s contains double slash in body: %s", tc.name, ch.ChannelType, string(req.Body))
			}
		}
	}

	// 2. When console_url is empty (or relative/unsafe URL passed), links MUST be omitted cleanly.
	eventsEmptyURL := []Event{
		{
			EventType: EventNodeStatusAlert,
			NodeStatusAlert: &NodeStatusAlertPayload{
				NodeID:    "n1",
				NodeName:  "web-01",
				OldStatus: "online",
				NewStatus: "offline",
				NodesURL:  "",
			},
		},
		{
			EventType: EventExternalApprovalPending,
			ExternalApproval: &ExternalApprovalPayload{
				ExecID:         "ext_2",
				ActorLabel:     "bot",
				NodeID:         "n1",
				NodeName:       "web-01",
				CommandPreview: "systemctl restart nginx",
				ApprovalURL:    "javascript:alert(1)",
			},
		},
		{
			EventType: EventCronTriageAlert,
			CronTriageAlert: &CronTriageAlertPayload{
				TriageID:       "trg_2",
				CronJobID:      "crn_2",
				CronJobName:    "nightly",
				Severity:       "warning",
				SummaryPreview: "cpu high",
				TriageURL:      "/audit?tab=triage&run=trg_2", // relative path must be stripped
			},
		},
	}

	for idx, ev := range eventsEmptyURL {
		for _, ch := range channels {
			req, err := RenderTemplate(ch, targetFor(ch), "", ev, "deliv_empty", now)
			if err != nil {
				t.Fatalf("empty#%d/%s RenderTemplate: %v", idx, ch.ChannelType, err)
			}
			body := string(req.Body)
			for _, forbidden := range []string{"javascript:", "在 APIS 中查看详情", "排障轨迹", "<a href=", `"/audit?tab=triage`} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("empty#%d/%s should omit jump links, found %q in body: %s", idx, ch.ChannelType, forbidden, body)
				}
			}
			if ch.ChannelType == store.NotificationChannelGenericWebhook || ch.ChannelType == store.NotificationChannelBark {
				var parsed map[string]any
				if err := json.Unmarshal(req.Body, &parsed); err != nil {
					t.Fatalf("unmarshal %s: %v", ch.ChannelType, err)
				}
				if u, ok := parsed["url"]; ok && u != "" {
					t.Fatalf("empty#%d/%s should omit url field, got %v", idx, ch.ChannelType, u)
				}
			}
		}
	}
}

func TestBatch1_DispatcherConsoleURLTrailingSlashStripped(t *testing.T) {
	ctx := context.Background()
	st, enc := newTestStoreAndEncryptor(t)

	var (
		mu   sync.Mutex
		body string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = string(raw)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	createEncryptedChannel(t, st, enc, "nch_slash", "Slash Test", store.NotificationChannelGenericWebhook,
		srv.URL+"/hook", "", `{}`, `["node.status_alert"]`, "127.0.0.0/8", 0)

	disp, err := NewDispatcher(DispatcherConfig{
		Store:                st,
		Encryptor:            enc,
		RetryDelays:          []time.Duration{5 * time.Millisecond},
		BaseURLResolver:      func(context.Context) string { return "https://console.example.com///" },
		OfflineGraceResolver: func(context.Context) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(ctx)
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	}()

	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "n_slash",
		NodeName:  "edge-1",
		OldStatus: "online",
		NewStatus: "offline",
	})

	waitForCondition(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return body != ""
	})

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(body, `"https://console.example.com/nodes"`) {
		t.Fatalf("expected clean console_url/nodes, got: %s", body)
	}
	if strings.Contains(body, "console.example.com//") {
		t.Fatalf("found double slash in body: %s", body)
	}
}
