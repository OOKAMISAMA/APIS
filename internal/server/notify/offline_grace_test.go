package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
