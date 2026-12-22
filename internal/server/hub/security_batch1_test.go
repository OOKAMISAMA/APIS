package hub_test

import (
	"context"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch1_SEC04_SelfLoopViaRelayRejectedAndNoCrash(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "evil-node", "sec-evil", protocol.ConnectModeDirect, "", "10.0.0.9:9443")

	h, ts := startTestHubServer(t, st, hub.Config{
		HeartbeatInterval: 100 * time.Millisecond,
		OfflineTimeout:    500 * time.Millisecond,
		SweepInterval:     50 * time.Millisecond,
	})

	ctx := context.Background()
	conn, ack := dialAndAuthWS(t, ctx, wsURL(ts), "evil-node", "sec-evil", protocol.AgentMeta{
		ConnectMode:     protocol.ConnectModeRelay,
		ViaRelayNodeID:  "evil-node", // Self-loop attack!
		RelayListenAddr: "10.0.0.9:9443",
	})
	if !ack.OK {
		t.Fatalf("auth unexpectedly failed: %+v", ack)
	}

	// Self-referential via_relay_node_id MUST be rejected/cleared in both Hub state and DB.
	live, ok := h.GetNodeState("evil-node")
	if !ok {
		t.Fatal("expected evil-node in live state")
	}
	if live.ViaRelayNodeID != "" {
		t.Fatalf("SECURITY FAILURE: self-loop ViaRelayNodeID persisted in Hub memory: %q", live.ViaRelayNodeID)
	}
	if down := h.DownstreamNodes("evil-node"); len(down) != 0 {
		t.Fatalf("SECURITY FAILURE: evil-node registered itself as downstream: %v", down)
	}
	dbNode, err := st.Nodes().GetByID(ctx, "evil-node")
	if err != nil {
		t.Fatalf("get db node: %v", err)
	}
	if dbNode.ViaRelayNodeID != nil && *dbNode.ViaRelayNodeID != "" {
		t.Fatalf("SECURITY FAILURE: self-loop ViaRelayNodeID persisted in DB: %q", *dbNode.ViaRelayNodeID)
	}

	// Disconnecting must complete cleanly without stack overflow or hanging.
	_ = conn.CloseNow()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ns, ok := h.GetNodeState("evil-node"); ok && ns.Status == store.NodeStatusOffline {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("evil-node should transition cleanly to offline after disconnect")
}

func TestBatch1_SEC04_CycleAndNonRelayTargetsRejected(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "relay-a", "sec-a", protocol.ConnectModeDirect, "", "10.0.1.1:9443")
	seedNode(t, st, "relay-b", "sec-b", protocol.ConnectModeDirect, "", "10.0.1.2:9443")
	seedNode(t, st, "non-relay", "sec-nr", protocol.ConnectModeDirect, "", "")

	h, ts := startTestHubServer(t, st, hub.Config{})
	ctx := context.Background()

	// 1. Pointing to a non-existent node must be rejected/cleared.
	cNR, ack := dialAndAuthWS(t, ctx, wsURL(ts), "non-relay", "sec-nr", protocol.AgentMeta{
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: "does-not-exist",
	})
	defer cNR.CloseNow()
	if !ack.OK {
		t.Fatalf("non-relay auth failed: %+v", ack)
	}
	if ns, _ := h.GetNodeState("non-relay"); ns.ViaRelayNodeID != "" {
		t.Fatalf("expected non-existent ViaRelayNodeID to be cleared, got %q", ns.ViaRelayNodeID)
	}

	// 2. Pointing to a node without relay capability must be rejected/cleared.
	cA1, ack := dialAndAuthWS(t, ctx, wsURL(ts), "relay-a", "sec-a", protocol.AgentMeta{
		ConnectMode:     protocol.ConnectModeRelay,
		ViaRelayNodeID:  "non-relay",
		RelayListenAddr: "10.0.1.1:9443",
	})
	defer cA1.CloseNow()
	if !ack.OK {
		t.Fatalf("relay-a auth failed: %+v", ack)
	}
	if ns, _ := h.GetNodeState("relay-a"); ns.ViaRelayNodeID != "" {
		t.Fatalf("expected non-relay ViaRelayNodeID to be cleared, got %q", ns.ViaRelayNodeID)
	}

	// 3. Valid edge: relay-b -> relay-a.
	cB, ack := dialAndAuthWS(t, ctx, wsURL(ts), "relay-b", "sec-b", protocol.AgentMeta{
		ConnectMode:     protocol.ConnectModeRelay,
		ViaRelayNodeID:  "relay-a",
		RelayListenAddr: "10.0.1.2:9443",
	})
	defer cB.CloseNow()
	if !ack.OK {
		t.Fatalf("relay-b auth failed: %+v", ack)
	}
	if ns, _ := h.GetNodeState("relay-b"); ns.ViaRelayNodeID != "relay-a" {
		t.Fatalf("expected valid relay-b -> relay-a edge, got %q", ns.ViaRelayNodeID)
	}

	// 4. Cycle edge: relay-a -> relay-b (would form A -> B -> A) MUST be rejected/cleared.
	cA2, ack := dialAndAuthWS(t, ctx, wsURL(ts), "relay-a", "sec-a", protocol.AgentMeta{
		ConnectMode:     protocol.ConnectModeRelay,
		ViaRelayNodeID:  "relay-b",
		RelayListenAddr: "10.0.1.1:9443",
	})
	defer cA2.CloseNow()
	if !ack.OK {
		t.Fatalf("relay-a re-auth failed: %+v", ack)
	}
	if ns, _ := h.GetNodeState("relay-a"); ns.ViaRelayNodeID != "" {
		t.Fatalf("SECURITY FAILURE: 2-node relay cycle relay-a -> relay-b accepted: %q", ns.ViaRelayNodeID)
	}
}

func TestBatch1_SEC04_HydrateCorruptedCycleInDBNoCrash(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	// Seed pre-existing corrupted self-loop and 2-node cycle directly in SQLite.
	seedNode(t, st, "corrupt-self", "sec-self", protocol.ConnectModeDirect, "", "10.0.2.1:9443")
	seedNode(t, st, "corrupt-a", "sec-ca", protocol.ConnectModeDirect, "", "10.0.2.2:9443")
	seedNode(t, st, "corrupt-b", "sec-cb", protocol.ConnectModeDirect, "", "10.0.2.3:9443")

	setCorruptVia := func(id, via string) {
		t.Helper()
		n, err := st.Nodes().GetByID(ctx, id)
		if err != nil {
			t.Fatalf("get node %s: %v", id, err)
		}
		v := via
		n.ConnectMode = protocol.ConnectModeRelay
		n.ViaRelayNodeID = &v
		if err := st.Nodes().Update(ctx, n); err != nil {
			t.Fatalf("update node %s via=%s: %v", id, via, err)
		}
	}
	setCorruptVia("corrupt-self", "corrupt-self")
	setCorruptVia("corrupt-a", "corrupt-b")
	setCorruptVia("corrupt-b", "corrupt-a")

	h, err := hub.New(st, hub.Config{})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer func() { _ = h.Close() }()

	if ns, ok := h.GetNodeState("corrupt-self"); !ok || ns.ViaRelayNodeID != "" {
		t.Fatalf("hydrated self-loop must be sanitized, got ok=%v via=%q", ok, ns.ViaRelayNodeID)
	}

	// Revoking any of these nodes triggers markDownstreamRelayLostLocked and MUST NOT crash.
	if err := h.RevokeNode(ctx, "corrupt-self"); err != nil {
		t.Fatalf("RevokeNode(corrupt-self): %v", err)
	}
	if err := h.RevokeNode(ctx, "corrupt-a"); err != nil {
		t.Fatalf("RevokeNode(corrupt-a): %v", err)
	}
	if err := h.RevokeNode(ctx, "corrupt-b"); err != nil {
		t.Fatalf("RevokeNode(corrupt-b): %v", err)
	}
}
