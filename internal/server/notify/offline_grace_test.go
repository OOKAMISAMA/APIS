package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type capturedNodeAlert struct {
	NodeID    string
	OldStatus string
	NewStatus string
}

func setupOfflineGraceHarness(
	t *testing.T,
	grace time.Duration,
	isOnline func(nodeID string) bool,
) (*Dispatcher, func() []capturedNodeAlert, context.CancelFunc) {
	t.Helper()
	st, enc := newTestStoreAndEncryptor(t)

	var (
		mu     sync.Mutex
		alerts []capturedNodeAlert
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var env struct {
			Payload NodeStatusAlertPayload `json:"payload"`
		}
		if err := json.Unmarshal(raw, &env); err == nil {
			mu.Lock()
			alerts = append(alerts, capturedNodeAlert{
				NodeID:    env.Payload.NodeID,
				OldStatus: env.Payload.OldStatus,
				NewStatus: env.Payload.NewStatus,
			})
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	createEncryptedChannel(t, st, enc, "nch_grace", "Grace Hook", store.NotificationChannelGenericWebhook,
		srv.URL+"/hook", "", `{}`, `["node.status_alert"]`, "127.0.0.0/8", 0)

	runCtx, cancel := context.WithCancel(context.Background())
	disp, err := NewDispatcher(DispatcherConfig{
		Store:                st,
		Encryptor:            enc,
		RetryDelays:          []time.Duration{5 * time.Millisecond},
		DeliveryGCInterval:   time.Hour,
		BaseURLResolver:      func(context.Context) string { return "https://console.example.com" },
		OfflineGraceResolver: func(context.Context) time.Duration { return grace },
		IsNodeOnline:         isOnline,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(runCtx)
	t.Cleanup(func() {
		cancel()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutCancel()
		_ = disp.Shutdown(shutCtx)
	})

	getAlerts := func() []capturedNodeAlert {
		mu.Lock()
		defer mu.Unlock()
		out := make([]capturedNodeAlert, len(alerts))
		copy(out, alerts)
		return out
	}
	return disp, getAlerts, cancel
}

func TestBatch1_OfflineGrace_ReconnectWithinGraceProducesZeroNotifications(t *testing.T) {
	disp, getAlerts, _ := setupOfflineGraceHarness(t, 120*time.Millisecond, nil)
	ctx := context.Background()

	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_flap",
		NodeName:  "flap-01",
		OldStatus: "online",
		NewStatus: "offline",
		Reason:    "agent_upgrade_restart",
	})

	// Reconnect well within grace period.
	time.Sleep(30 * time.Millisecond)
	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_flap",
		NodeName:  "flap-01",
		OldStatus: "offline",
		NewStatus: "online",
		Reason:    "reconnected",
	})

	// Wait past grace period to confirm neither offline nor recovery alert fires.
	time.Sleep(200 * time.Millisecond)
	if got := getAlerts(); len(got) != 0 {
		t.Fatalf("expected 0 offline and 0 recovery alerts for in-grace reconnect, got %+v", got)
	}
}

func TestBatch1_OfflineGrace_ExceedsGraceThenRecoversProducesOneOfflineOneRecovery(t *testing.T) {
	var online atomic.Bool
	disp, getAlerts, _ := setupOfflineGraceHarness(t, 60*time.Millisecond, func(nodeID string) bool {
		return online.Load()
	})
	ctx := context.Background()

	online.Store(false)
	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_down",
		NodeName:  "down-01",
		OldStatus: "online",
		NewStatus: "offline",
		Reason:    "heartbeat_timeout",
	})

	// Wait for 1 offline alert after grace expires.
	waitForCondition(t, 2*time.Second, func() bool {
		return len(getAlerts()) == 1
	})
	first := getAlerts()[0]
	if first.NodeID != "node_down" || first.NewStatus != "offline" {
		t.Fatalf("unexpected first alert: %+v", first)
	}

	// Node comes back online -> MUST dispatch exactly 1 recovery notification.
	online.Store(true)
	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_down",
		NodeName:  "down-01",
		OldStatus: "offline",
		NewStatus: "online",
		Reason:    "reconnected",
	})

	waitForCondition(t, 2*time.Second, func() bool {
		return len(getAlerts()) == 2
	})
	second := getAlerts()[1]
	if second.NodeID != "node_down" || second.NewStatus != "online" {
		t.Fatalf("unexpected recovery alert: %+v", second)
	}

	// Duplicate online event after alerted state was cleared MUST NOT send another recovery alert.
	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_down",
		NodeName:  "down-01",
		OldStatus: "offline",
		NewStatus: "online",
	})
	time.Sleep(80 * time.Millisecond)
	if got := getAlerts(); len(got) != 2 {
		t.Fatalf("expected exactly 2 alerts total (1 offline + 1 recovery), got %+v", got)
	}
}

func TestBatch1_OfflineGrace_ZeroGraceDispatchesImmediately(t *testing.T) {
	disp, getAlerts, _ := setupOfflineGraceHarness(t, 0, nil)
	ctx := context.Background()

	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_zero",
		NodeName:  "zero-01",
		OldStatus: "online",
		NewStatus: "offline",
	})
	waitForCondition(t, 2*time.Second, func() bool {
		return len(getAlerts()) == 1
	})
	if getAlerts()[0].NewStatus != "offline" {
		t.Fatalf("expected immediate offline alert, got %+v", getAlerts()[0])
	}

	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_zero",
		NodeName:  "zero-01",
		OldStatus: "offline",
		NewStatus: "online",
	})
	waitForCondition(t, 2*time.Second, func() bool {
		return len(getAlerts()) == 2
	})
	if getAlerts()[1].NewStatus != "online" {
		t.Fatalf("expected recovery alert after immediate offline, got %+v", getAlerts()[1])
	}
}

func TestBatch1_OfflineGrace_SecondaryOnlineCheckSuppressesStaleTimer(t *testing.T) {
	// Simulate a case where the node is already reported online by Hub live state
	// even if the recovery event hasn't arrived yet when the grace timer fires.
	disp, getAlerts, _ := setupOfflineGraceHarness(t, 50*time.Millisecond, func(nodeID string) bool {
		return nodeID == "node_already_up"
	})
	ctx := context.Background()

	disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_already_up",
		NodeName:  "already-up",
		OldStatus: "online",
		NewStatus: "offline",
	})

	time.Sleep(150 * time.Millisecond)
	if got := getAlerts(); len(got) != 0 {
		t.Fatalf("expected secondary IsNodeOnline check to suppress offline alert, got %+v", got)
	}
}

func TestBatch1_OfflineGrace_ConcurrentFlappingAndGracefulShutdownRaceFree(t *testing.T) {
	// 1. Concurrent disconnect/reconnect flapping across many nodes under -race.
	disp, getAlerts, cancel := setupOfflineGraceHarness(t, 40*time.Millisecond, nil)
	ctx := context.Background()

	const numNodes = 12
	var wg sync.WaitGroup
	for i := 0; i < numNodes; i++ {
		nodeID := fmt.Sprintf("node_race_%02d", i)
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for round := 0; round < 20; round++ {
				disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
					NodeID:    id,
					NodeName:  id,
					OldStatus: "online",
					NewStatus: "offline",
					Reason:    "flap",
				})
				time.Sleep(2 * time.Millisecond)
				disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
					NodeID:    id,
					NodeName:  id,
					OldStatus: "offline",
					NewStatus: "online",
					Reason:    "flap_recover",
				})
			}
		}(nodeID)
	}
	wg.Wait()

	// Every goroutine ended in "online" within 2ms (< 40ms grace); wait past grace.
	time.Sleep(120 * time.Millisecond)
	if got := getAlerts(); len(got) != 0 {
		t.Fatalf("expected 0 alerts after rapid in-grace flapping, got %d: %+v", len(got), got)
	}

	// 2. Graceful shutdown: schedule pending offline timers for many nodes, then
	// cancel context BEFORE grace expires -> MUST stop all timers and emit 0 alerts.
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("node_shutdown_%02d", i)
		disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
			NodeID:    id,
			NodeName:  id,
			OldStatus: "online",
			NewStatus: "offline",
			Reason:    "server_shutting_down",
		})
	}
	cancel()

	// Wait well past the 40ms grace period to verify no alert storm occurs.
	time.Sleep(150 * time.Millisecond)
	if got := getAlerts(); len(got) != 0 {
		t.Fatalf("expected 0 alerts after context cancellation (no offline storm), got %d: %+v", len(got), got)
	}
}

// TestF01_RecoveryNotificationBypassesChannelDebounce verifies F-01:
// with channel DebounceSec > 0 (300s), when the same node goes through:
//   offline alert #1 -> recovery alert #1 -> (offline cooldown expires) ->
//   offline alert #2 -> recovery #2 (still inside 300s from recovery #1),
// the second recovery notification MUST NOT be suppressed and MUST be delivered.
func TestF01_RecoveryNotificationBypassesChannelDebounce(t *testing.T) {
	ctx := context.Background()
	st, enc := newTestStoreAndEncryptor(t)

	var (
		mu     sync.Mutex
		alerts []capturedNodeAlert
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var env struct {
			Payload NodeStatusAlertPayload `json:"payload"`
		}
		if err := json.Unmarshal(raw, &env); err == nil {
			mu.Lock()
			alerts = append(alerts, capturedNodeAlert{
				NodeID:    env.Payload.NodeID,
				OldStatus: env.Payload.OldStatus,
				NewStatus: env.Payload.NewStatus,
			})
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	createEncryptedChannel(t, st, enc, "nch_debounce_recovery", "Recovery Debounce Hook", store.NotificationChannelGenericWebhook,
		srv.URL+"/hook", "", `{}`, `["node.status_alert"]`, "127.0.0.0/8", 300)

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advanceNow := func(delta time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(delta)
		clockMu.Unlock()
	}

	runCtx, cancel := context.WithCancel(context.Background())
	disp, err := NewDispatcher(DispatcherConfig{
		Store:                st,
		Encryptor:            enc,
		RetryDelays:          []time.Duration{5 * time.Millisecond},
		DeliveryGCInterval:   time.Hour,
		BaseURLResolver:      func(context.Context) string { return "https://console.example.com" },
		OfflineGraceResolver: func(context.Context) time.Duration { return 0 },
		Now:                  nowFn,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(runCtx)
	t.Cleanup(func() {
		cancel()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutCancel()
		_ = disp.Shutdown(shutCtx)
	})

	waitSuccessRows := func(want int) {
		t.Helper()
		waitForCondition(t, 2*time.Second, func() bool {
			rows, _, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{
				ChannelID: "nch_debounce_recovery",
				EventType: EventNodeStatusAlert,
				Status:    store.NotificationDeliverySuccess,
			})
			return err == nil && len(rows) == want
		})
	}

	// Round 1: t=0s offline -> delivered & offline debounce recorded.
	if !disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_f01",
		NodeName:  "f01-01",
		OldStatus: "online",
		NewStatus: "offline",
		Reason:    "disconnect_1",
	}) {
		t.Fatalf("round 1 offline enqueue failed")
	}
	waitSuccessRows(1)

	// Round 1: t=60s recovery -> delivered (bypasses cooldown).
	advanceNow(60 * time.Second)
	if !disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_f01",
		NodeName:  "f01-01",
		OldStatus: "offline",
		NewStatus: "online",
		Reason:    "recover_1",
	}) {
		t.Fatalf("round 1 recovery enqueue failed")
	}
	waitSuccessRows(2)

	// Round 2: t=305s (305s since offline #1 > 300s debounce, but only 245s since recovery #1 < 300s!).
	advanceNow(245 * time.Second)
	if !disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_f01",
		NodeName:  "f01-01",
		OldStatus: "online",
		NewStatus: "offline",
		Reason:    "disconnect_2",
	}) {
		t.Fatalf("round 2 offline enqueue failed")
	}
	waitSuccessRows(3)

	// Round 2: t=315s (only 255s since recovery #1 -> STILL within 300s recovery window).
	// MUST NOT be suppressed; MUST be delivered cleanly.
	advanceNow(10 * time.Second)
	if !disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
		NodeID:    "node_f01",
		NodeName:  "f01-01",
		OldStatus: "offline",
		NewStatus: "online",
		Reason:    "recover_2",
	}) {
		t.Fatalf("round 2 recovery enqueue failed")
	}
	waitSuccessRows(4)

	suppressed, _, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{
		ChannelID: "nch_debounce_recovery",
		EventType: EventNodeStatusAlert,
		Status:    store.NotificationDeliverySuppressed,
	})
	if err != nil {
		t.Fatalf("ListDeliveries suppressed: %v", err)
	}
	if len(suppressed) != 0 {
		t.Fatalf("expected 0 suppressed deliveries, got %d", len(suppressed))
	}

	mu.Lock()
	got := append([]capturedNodeAlert(nil), alerts...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("expected 4 delivered alerts, got %d: %+v", len(got), got)
	}
	wantStatuses := []string{"offline", "online", "offline", "online"}
	for i, want := range wantStatuses {
		if got[i].NodeID != "node_f01" || got[i].NewStatus != want {
			t.Fatalf("alert[%d] = %+v, want node_f01/%s", i, got[i], want)
		}
	}
}

type queueDropCounterHandler struct {
	drops *atomic.Int32
}

func (h *queueDropCounterHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *queueDropCounterHandler) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "notify queue full") {
		h.drops.Add(1)
	}
	return nil
}
func (h *queueDropCounterHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *queueDropCounterHandler) WithGroup(string) slog.Handler      { return h }

// TestF04_FullQueueOfflineDropRollsBackAlertedOfflinePreventsOrphanRecovery verifies F-04:
// when the notification queue is full and drops an offline alert (both immediate grace==0
// and delayed grace>0 paths), alertedOffline MUST be rolled back for the matching generation
// so a subsequent recovery transition does NOT send an orphaned recovery notification.
func TestF04_FullQueueOfflineDropRollsBackAlertedOfflinePreventsOrphanRecovery(t *testing.T) {
	cases := []struct {
		name  string
		grace time.Duration
	}{
		{name: "immediate_grace_zero", grace: 0},
		{name: "expired_grace_timer", grace: 35 * time.Millisecond},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, enc := newTestStoreAndEncryptor(t)

			var (
				mu             sync.Mutex
				nodeAlerts     []capturedNodeAlert
				firstHit       = make(chan struct{})
				firstHitOnce   sync.Once
				releaseWebhook = make(chan struct{})
				releaseOnce    sync.Once
				drops          atomic.Int32
			)
			unblock := func() {
				releaseOnce.Do(func() { close(releaseWebhook) })
			}
			t.Cleanup(unblock)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var env struct {
					EventType string                 `json:"event_type"`
					Payload   NodeStatusAlertPayload `json:"payload"`
				}
				if err := json.Unmarshal(raw, &env); err == nil {
					if env.EventType == EventCronTriageAlert {
						firstHitOnce.Do(func() { close(firstHit) })
						<-releaseWebhook
					} else if env.EventType == EventNodeStatusAlert {
						mu.Lock()
						nodeAlerts = append(nodeAlerts, capturedNodeAlert{
							NodeID:    env.Payload.NodeID,
							OldStatus: env.Payload.OldStatus,
							NewStatus: env.Payload.NewStatus,
						})
						mu.Unlock()
					}
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			createEncryptedChannel(t, st, enc, "nch_f04", "F04 Hook", store.NotificationChannelGenericWebhook,
				srv.URL+"/hook", "", `{}`, `["node.status_alert","cron_triage.alert"]`, "127.0.0.0/8", 0)

			runCtx, cancel := context.WithCancel(context.Background())
			disp, err := NewDispatcher(DispatcherConfig{
				Store:                st,
				Encryptor:            enc,
				QueueCapacity:        1,
				RetryDelays:          []time.Duration{5 * time.Millisecond},
				DeliveryGCInterval:   time.Hour,
				OfflineGraceResolver: func(context.Context) time.Duration { return tc.grace },
				Logger:               slog.New(&queueDropCounterHandler{drops: &drops}),
			})
			if err != nil {
				cancel()
				t.Fatalf("NewDispatcher: %v", err)
			}
			disp.Start(runCtx)
			t.Cleanup(func() {
				unblock()
				cancel()
				shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer shutCancel()
				_ = disp.Shutdown(shutCtx)
			})

			// 1. Block the single worker on filler #1, then occupy the 1-slot queue with filler #2.
			if !disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
				TriageID:    "trg_block_1",
				CronJobID:   "crn_f04",
				CronJobName: "Blocker",
				Severity:    "warning",
			}) {
				t.Fatalf("failed to emit blocker #1")
			}
			select {
			case <-firstHit:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for worker to block on filler #1")
			}
			if !disp.EmitCronTriageAlert(ctx, CronTriageAlertPayload{
				TriageID:    "trg_block_2",
				CronJobID:   "crn_f04",
				CronJobName: "Queue Filler",
				Severity:    "warning",
			}) {
				t.Fatalf("failed to fill 1-slot queue with filler #2")
			}

			// 2. Trigger node offline while the queue is completely full.
			enqueued := disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
				NodeID:    "node_f04_drop",
				NodeName:  "f04-node",
				OldStatus: "online",
				NewStatus: "offline",
				Reason:    "heartbeat_timeout",
			})
			if tc.grace == 0 {
				if enqueued {
					t.Fatalf("expected immediate offline emit to return false when queue is full")
				}
			} else {
				if !enqueued {
					t.Fatalf("expected grace offline scheduling to return true")
				}
				// Wait for the grace timer to fire, hit full queue drop, and finish rollback.
				waitForCondition(t, 2*time.Second, func() bool {
					return drops.Load() >= 1
				})
				// Give rollbackFailedOfflineEnqueue a moment to remove the empty state entry.
				waitForCondition(t, 2*time.Second, func() bool {
					disp.offlineGrace.mu.Lock()
					_, exists := disp.offlineGrace.states["node_f04_drop"]
					disp.offlineGrace.mu.Unlock()
					return !exists
				})
			}

			// 3. Unblock the worker so the queue drains completely.
			unblock()
			waitForCondition(t, 2*time.Second, func() bool {
				rows, _, err := st.Notifications().ListDeliveries(ctx, store.NotificationDeliveryFilter{
					ChannelID: "nch_f04",
					EventType: EventCronTriageAlert,
					Status:    store.NotificationDeliverySuccess,
				})
				return err == nil && len(rows) == 2
			})

			// 4. Node comes back online -> MUST NOT emit an orphaned recovery notification.
			if disp.EmitNodeStatusAlert(ctx, NodeStatusAlertPayload{
				NodeID:    "node_f04_drop",
				NodeName:  "f04-node",
				OldStatus: "offline",
				NewStatus: "online",
				Reason:    "reconnected",
			}) {
				t.Fatalf("expected recovery after dropped offline alert to be suppressed (no orphan recovery)")
			}

			time.Sleep(80 * time.Millisecond)
			mu.Lock()
			got := append([]capturedNodeAlert(nil), nodeAlerts...)
			mu.Unlock()
			if len(got) != 0 {
				t.Fatalf("expected 0 node status alerts (no orphan recovery), got %+v", got)
			}
		})
	}
}
