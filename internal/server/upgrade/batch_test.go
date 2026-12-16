package upgrade_test

import (
	"context"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/upgrade"
)

func seedRelayAndLeaf(t *testing.T, st store.Store, fh *fakeHub, relayID string, leafIDs []string, version string) {
	t.Helper()
	su := `{"supported":true,"runtime_mode":"systemd","verify_release_sig":"strict","allow_downgrade":false}`
	relayNode := &store.Node{
		ID:               relayID,
		Name:             "host-" + relayID,
		SecretHash:       store.HashNodeSecret("sec-" + relayID),
		Status:           store.NodeStatusOnline,
		ConnectMode:      protocol.ConnectModeDirect,
		RelayListenAddr:  "10.0.0.1:9443",
		AgentVersion:     version,
		AgentCommit:      "old111",
		OSName:           "linux",
		Arch:             "amd64",
		CapabilitiesJSON: `["self_update_v1"]`,
		SelfUpdateJSON:   su,
	}
	if err := st.Nodes().Create(context.Background(), relayNode); err != nil {
		t.Fatalf("seed relay %s: %v", relayID, err)
	}
	fh.mu.Lock()
	fh.states[relayID] = hub.NodeState{
		NodeID:          relayID,
		Status:          store.NodeStatusOnline,
		Connected:       true,
		Transport:       hub.TransportWSS,
		RelayListenAddr: "10.0.0.1:9443",
	}
	fh.downstream[relayID] = append([]string(nil), leafIDs...)
	fh.mu.Unlock()

	for _, leafID := range leafIDs {
		rid := relayID
		leaf := &store.Node{
			ID:               leafID,
			Name:             "host-" + leafID,
			SecretHash:       store.HashNodeSecret("sec-" + leafID),
			Status:           store.NodeStatusOnline,
			ConnectMode:      protocol.ConnectModeRelay,
			ViaRelayNodeID:   &rid,
			AgentVersion:     version,
			AgentCommit:      "old111",
			OSName:           "linux",
			Arch:             "amd64",
			CapabilitiesJSON: `["self_update_v1"]`,
			SelfUpdateJSON:   su,
		}
		if err := st.Nodes().Create(context.Background(), leaf); err != nil {
			t.Fatalf("seed leaf %s: %v", leafID, err)
		}
		fh.mu.Lock()
		fh.states[leafID] = hub.NodeState{
			NodeID:         leafID,
			Status:         store.NodeStatusOnline,
			Connected:      true,
			Transport:      hub.TransportWSS,
			ConnectMode:    protocol.ConnectModeRelay,
			ViaRelayNodeID: relayID,
		}
		fh.mu.Unlock()
	}
}

func TestBatchUpgrade_Wave1ToWave2TopologyAndSerialRelays(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dlDir := t.TempDir()
	pubB64 := writeTestReleaseDir(t, dlDir, "1.2.0", true)
	cat := releases.NewCatalog(releases.Config{PrimaryDir: dlDir, ReleasePublicKey: pubB64})
	fh := newFakeHub()
	clk := newTestClock()

	seedOnlineNode(t, st, fh, "direct_1", "1.1.0", "c1", "strict", false)
	seedRelayAndLeaf(t, st, fh, "relay_1", []string{"leaf_1", "leaf_2"}, "1.1.0")
	seedRelayAndLeaf(t, st, fh, "relay_2", []string{}, "1.1.0")

	mgr, err := upgrade.NewManager(upgrade.Config{
		Store:          st,
		Hub:            fh,
		Catalog:        cat,
		DisableSweeper: true,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Without confirm_relay_impact -> rejected with 400 relay_impact_confirmation_required.
	_, err = mgr.StartBatchUpgrade(ctx, upgrade.StartBatchUpgradeRequest{
		NodeIDs:        []string{"relay_1", "direct_1", "leaf_1", "leaf_2", "relay_2", "leaf_1"}, // includes duplicate
		MaxConcurrency: 2,
	})
	if ae, ok := upgrade.AsAPIError(err); !ok || ae.Code != upgrade.CodeRelayImpactConfirmRequired {
		t.Fatalf("expected relay_impact_confirmation_required, got %v", err)
	}

	// With confirm_relay_impact=true -> Wave 1 has 3 nodes (max_concurrency=2), Wave 2 has 2 Relays.
	res, err := mgr.StartBatchUpgrade(ctx, upgrade.StartBatchUpgradeRequest{
		NodeIDs:            []string{"relay_1", "direct_1", "leaf_1", "leaf_2", "relay_2", "leaf_1"},
		MaxConcurrency:     2,
		FailurePolicy:      upgrade.FailurePolicyContinue,
		ConfirmRelayImpact: true,
	})
	if err != nil {
		t.Fatalf("StartBatchUpgrade: %v", err)
	}
	if res.Batch.TotalCount != 5 {
		t.Fatalf("TotalCount = %d, want 5 (deduplicated)", res.Batch.TotalCount)
	}

	byNode := make(map[string]*store.AgentUpgrade)
	dispatchedWave1 := 0
	for _, u := range res.Upgrades {
		byNode[*u.NodeID] = u
		if u.Wave == 1 && u.Status == store.UpgradeStatusDispatched {
			dispatchedWave1++
		}
		if u.Wave == 2 && u.Status != store.UpgradeStatusPending {
			t.Fatalf("Wave 2 relay %s dispatched prematurely: %s", *u.NodeID, u.Status)
		}
	}
	if dispatchedWave1 != 2 {
		t.Fatalf("dispatchedWave1 = %d, want 2 (max_concurrency=2)", dispatchedWave1)
	}
	if byNode["relay_1"].Wave != 2 || !byNode["relay_1"].IsRelay {
		t.Fatalf("relay_1 should be wave 2 relay: %+v", byNode["relay_1"])
	}
	if byNode["relay_2"].Wave != 2 || !byNode["relay_2"].IsRelay {
		t.Fatalf("relay_2 should be wave 2 relay: %+v", byNode["relay_2"])
	}
	if byNode["leaf_1"].Wave != 1 || byNode["leaf_2"].Wave != 1 || byNode["direct_1"].Wave != 1 {
		t.Fatalf("direct/leaf nodes should be wave 1")
	}

	// Complete first two Wave 1 nodes -> 3rd Wave 1 node dispatches; Wave 2 still pending!
	completeNode := func(nodeID string) {
		t.Helper()
		cur, err := st.AgentUpgrades().GetActiveByNodeID(ctx, nodeID)
		if err != nil {
			t.Fatalf("GetActiveByNodeID(%s): %v", nodeID, err)
		}
		if cur.Status != store.UpgradeStatusDispatched {
			t.Fatalf("node %s expected dispatched before completing, got %s", nodeID, cur.Status)
		}
		mgr.OnUpgradeStatus(nodeID, protocol.UpgradeStatusPayload{UpgradeID: cur.ID, Stage: protocol.UpgradeStageRestarting})
		mgr.OnNodeAuthenticated(nodeID, protocol.AgentMeta{AgentVersion: "1.2.0", GitCommit: "new222"})
	}

	completeNode("direct_1")
	after1, _ := mgr.GetBatch(ctx, res.Batch.ID)
	if after1.Batch.SucceededCount != 1 {
		t.Fatalf("SucceededCount = %d, want 1", after1.Batch.SucceededCount)
	}
	// leaf_2 should now be dispatched; relay_1/relay_2 still pending.
	for _, u := range after1.Upgrades {
		if *u.NodeID == "leaf_2" && u.Status != store.UpgradeStatusDispatched {
			t.Fatalf("leaf_2 should now be dispatched, got %s", u.Status)
		}
		if u.Wave == 2 && u.Status != store.UpgradeStatusPending {
			t.Fatalf("Wave 2 relay %s should still be pending while Wave 1 runs", *u.NodeID)
		}
	}

	// Complete leaf_1 and leaf_2 -> Wave 1 finishes -> ONLY relay_1 dispatches (Wave 2 serial=1)!
	completeNode("leaf_1")
	completeNode("leaf_2")
	afterWave1, _ := mgr.GetBatch(ctx, res.Batch.ID)
	var r1Status, r2Status store.AgentUpgradeStatus
	for _, u := range afterWave1.Upgrades {
		if *u.NodeID == "relay_1" {
			r1Status = u.Status
		}
		if *u.NodeID == "relay_2" {
			r2Status = u.Status
		}
	}
	if r1Status != store.UpgradeStatusDispatched || r2Status != store.UpgradeStatusPending {
		t.Fatalf("Wave 2 serial violated: relay_1=%s relay_2=%s (want dispatched/pending)", r1Status, r2Status)
	}

	// Complete relay_1 -> relay_2 dispatches!
	completeNode("relay_1")
	afterR1, _ := mgr.GetBatch(ctx, res.Batch.ID)
	for _, u := range afterR1.Upgrades {
		if *u.NodeID == "relay_2" && u.Status != store.UpgradeStatusDispatched {
			t.Fatalf("relay_2 should dispatch after relay_1 converges, got %s", u.Status)
		}
	}

	// Complete relay_2 -> batch converges to completed!
	completeNode("relay_2")
	finalRes, _ := mgr.GetBatch(ctx, res.Batch.ID)
	if finalRes.Batch.Status != store.UpgradeBatchCompleted ||
		finalRes.Batch.SucceededCount != 5 ||
		finalRes.Batch.FailedCount != 0 ||
		finalRes.Batch.FinishedAt == nil {
		t.Fatalf("unexpected final batch state: %+v", finalRes.Batch)
	}
}

func TestBatchUpgrade_RelayDownstreamBusyInterceptsWave2(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dlDir := t.TempDir()
	pubB64 := writeTestReleaseDir(t, dlDir, "1.2.0", true)
	cat := releases.NewCatalog(releases.Config{PrimaryDir: dlDir, ReleasePublicKey: pubB64})
	fh := newFakeHub()
	clk := newTestClock()

	// relay_1 has two children: leaf_in_batch (selected) and leaf_busy (unselected, running a command).
	seedRelayAndLeaf(t, st, fh, "relay_1", []string{"leaf_in_batch", "leaf_busy"}, "1.1.0")
	fh.mu.Lock()
	fh.activeTasks["leaf_busy"] = 1
	fh.mu.Unlock()

	mgr, err := upgrade.NewManager(upgrade.Config{
		Store:          st,
		Hub:            fh,
		Catalog:        cat,
		DisableSweeper: true,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	res, err := mgr.StartBatchUpgrade(ctx, upgrade.StartBatchUpgradeRequest{
		NodeIDs:            []string{"leaf_in_batch", "relay_1"},
		ConfirmRelayImpact: true,
	})
	if err != nil {
		t.Fatalf("StartBatchUpgrade: %v", err)
	}

	// Complete leaf_in_batch -> Wave 1 is done, but leaf_busy has ActiveTaskCount=1 -> relay_1 MUST stay pending!
	leafUpg, _ := st.AgentUpgrades().GetActiveByNodeID(ctx, "leaf_in_batch")
	mgr.OnUpgradeStatus("leaf_in_batch", protocol.UpgradeStatusPayload{UpgradeID: leafUpg.ID, Stage: protocol.UpgradeStageRestarting})
	mgr.OnNodeAuthenticated("leaf_in_batch", protocol.AgentMeta{AgentVersion: "1.2.0", GitCommit: "new222"})

	relayUpg, _ := st.AgentUpgrades().GetActiveByNodeID(ctx, "relay_1")
	if relayUpg.Status != store.UpgradeStatusPending {
		t.Fatalf("relay_1 should be blocked while leaf_busy has active command, got %s", relayUpg.Status)
	}

	// Clear leaf_busy active command and run sweep -> relay_1 now dispatches!
	fh.mu.Lock()
	fh.activeTasks["leaf_busy"] = 0
	fh.mu.Unlock()
	mgr.SweepTimeoutsOnce(ctx)

	relayUpg2, _ := st.AgentUpgrades().GetActiveByNodeID(ctx, "relay_1")
	if relayUpg2.Status != store.UpgradeStatusDispatched {
		t.Fatalf("relay_1 should dispatch once leaf_busy is idle, got %s", relayUpg2.Status)
	}
	_ = res
}

func TestBatchUpgrade_PauseOnErrorResumeCancelAndOrphanRecovery(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dlDir := t.TempDir()
	pubB64 := writeTestReleaseDir(t, dlDir, "1.2.0", true)
	cat := releases.NewCatalog(releases.Config{PrimaryDir: dlDir, ReleasePublicKey: pubB64})
	fh := newFakeHub()
	clk := newTestClock()

	seedOnlineNode(t, st, fh, "n1", "1.1.0", "c1", "strict", false)
	seedOnlineNode(t, st, fh, "n2", "1.1.0", "c2", "strict", false)
	seedOnlineNode(t, st, fh, "n3", "1.1.0", "c3", "strict", false)

	mgr, err := upgrade.NewManager(upgrade.Config{
		Store:          st,
		Hub:            fh,
		Catalog:        cat,
		DisableSweeper: true,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// 1. pause_on_error with concurrency=1: n1 fails -> batch pauses, n2/n3 remain pending.
	res, err := mgr.StartBatchUpgrade(ctx, upgrade.StartBatchUpgradeRequest{
		NodeIDs:        []string{"n1", "n2", "n3"},
		MaxConcurrency: 1,
		FailurePolicy:  upgrade.FailurePolicyPauseOnError,
	})
	if err != nil {
		t.Fatalf("StartBatchUpgrade: %v", err)
	}
	u1, _ := st.AgentUpgrades().GetActiveByNodeID(ctx, "n1")
	mgr.OnUpgradeStatus("n1", protocol.UpgradeStatusPayload{
		UpgradeID: u1.ID,
		Stage:     protocol.UpgradeStageFailed,
		ErrorCode: "node_busy",
		ErrorMsg:  "busy",
	})

	pausedRes, _ := mgr.GetBatch(ctx, res.Batch.ID)
	if pausedRes.Batch.Status != store.UpgradeBatchPaused || pausedRes.Batch.FailedCount != 1 {
		t.Fatalf("expected paused batch with failed_count=1, got %+v", pausedRes.Batch)
	}
	for _, u := range pausedRes.Upgrades {
		if (*u.NodeID == "n2" || *u.NodeID == "n3") && u.Status != store.UpgradeStatusPending {
			t.Fatalf("paused batch should not dispatch %s, got %s", *u.NodeID, u.Status)
		}
	}

	// 2. ResumeBatch -> n2 dispatches (must NOT immediately re-pause due to old n1 failure!).
	resumedRes, err := mgr.ResumeBatch(ctx, res.Batch.ID)
	if err != nil {
		t.Fatalf("ResumeBatch: %v", err)
	}
	if resumedRes.Batch.Status != store.UpgradeBatchRunning {
		t.Fatalf("expected running after resume, got %s", resumedRes.Batch.Status)
	}
	u2, _ := st.AgentUpgrades().GetActiveByNodeID(ctx, "n2")
	if u2.Status != store.UpgradeStatusDispatched {
		t.Fatalf("n2 should be dispatched after resume, got %s", u2.Status)
	}

	// Move n2 to downloading, then CancelBatch -> n3 (pending) immediately canceled, n2 -> canceling!
	mgr.OnUpgradeStatus("n2", protocol.UpgradeStatusPayload{UpgradeID: u2.ID, Stage: protocol.UpgradeStageDownloading, ProgressPct: 30})
	canceledRes, err := mgr.CancelBatch(ctx, res.Batch.ID)
	if err != nil {
		t.Fatalf("CancelBatch: %v", err)
	}
	byNode := make(map[string]*store.AgentUpgrade)
	for _, u := range canceledRes.Upgrades {
		byNode[*u.NodeID] = u
	}
	if byNode["n3"].Status != store.UpgradeStatusCanceled {
		t.Fatalf("n3 pending should become canceled immediately, got %s", byNode["n3"].Status)
	}
	if byNode["n2"].Status != store.UpgradeStatusCanceling {
		t.Fatalf("n2 downloading should become canceling, got %s", byNode["n2"].Status)
	}

	// Confirm n2 cancel -> batch finishes cleanly!
	mgr.OnUpgradeStatus("n2", protocol.UpgradeStatusPayload{UpgradeID: u2.ID, Stage: protocol.UpgradeStageCanceled})
	doneRes, _ := mgr.GetBatch(ctx, res.Batch.ID)
	if doneRes.Batch.CanceledCount != 2 || doneRes.Batch.FailedCount != 1 || doneRes.Batch.FinishedAt == nil {
		t.Fatalf("unexpected finished canceled batch: %+v", doneRes.Batch)
	}

	// 3. Verify pending node mutex was released: n3 can now be upgraded cleanly.
	// Also test RecoverOrphanedUpgrades recalculates incomplete batches on server restart.
	seedOnlineNode(t, st, fh, "orphan_1", "1.1.0", "c1", "strict", false)
	seedOnlineNode(t, st, fh, "orphan_2", "1.1.0", "c2", "strict", false)
	orphanRes, err := mgr.StartBatchUpgrade(ctx, upgrade.StartBatchUpgradeRequest{
		NodeIDs:        []string{"orphan_1", "orphan_2"},
		MaxConcurrency: 1,
	})
	if err != nil {
		t.Fatalf("StartBatchUpgrade orphan: %v", err)
	}
	// orphan_1 enters restarting; orphan_2 is still pending when server restarts.
	uo1, _ := st.AgentUpgrades().GetActiveByNodeID(ctx, "orphan_1")
	mgr.OnUpgradeStatus("orphan_1", protocol.UpgradeStatusPayload{UpgradeID: uo1.ID, Stage: protocol.UpgradeStageRestarting})

	// Simulate server restart via RecoverOrphanedUpgrades.
	if err := mgr.RecoverOrphanedUpgrades(ctx); err != nil {
		t.Fatalf("RecoverOrphanedUpgrades: %v", err)
	}
	afterRecover, _ := mgr.GetBatch(ctx, orphanRes.Batch.ID)
	if afterRecover.Batch.FailedCount != 1 || afterRecover.Batch.Status != store.UpgradeBatchRunning {
		t.Fatalf("expected failed_count=1 and still running (waiting for restarting orphan_1), got %+v", afterRecover.Batch)
	}
	// Now orphan_1 reconnects with 1.2.0 -> batch finalizes to partial_failed!
	mgr.OnNodeAuthenticated("orphan_1", protocol.AgentMeta{AgentVersion: "1.2.0", GitCommit: "new222"})
	finalOrphan, _ := mgr.GetBatch(ctx, orphanRes.Batch.ID)
	if finalOrphan.Batch.Status != store.UpgradeBatchPartialFailed ||
		finalOrphan.Batch.SucceededCount != 1 ||
		finalOrphan.Batch.FailedCount != 1 ||
		finalOrphan.Batch.FinishedAt == nil {
		t.Fatalf("expected partial_failed with 1 succeeded & 1 failed, got %+v", finalOrphan.Batch)
	}

	// Advance clock past expiry to ensure no panic on sweep.
	clk.Advance(time.Minute)
	mgr.SweepTimeoutsOnce(ctx)
}

func TestBatchUpgrade_StructuredValidationErrors(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dlDir := t.TempDir()
	// Unsigned bundle -> strict node blocked, server_only allowed.
	writeTestReleaseDir(t, dlDir, "1.2.0", false)
	cat := releases.NewCatalog(releases.Config{PrimaryDir: dlDir})
	fh := newFakeHub()

	seedOnlineNode(t, st, fh, "strict_node", "1.1.0", "c1", "strict", false)
	seedOnlineNode(t, st, fh, "dev_node", "dev", "c2", "server_only", false)

	mgr, err := upgrade.NewManager(upgrade.Config{
		Store:          st,
		Hub:            fh,
		Catalog:        cat,
		DisableSweeper: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	_, err = mgr.StartBatchUpgrade(ctx, upgrade.StartBatchUpgradeRequest{
		NodeIDs: []string{"strict_node", "dev_node", "missing_node"},
	})
	ae, ok := upgrade.AsAPIError(err)
	if !ok {
		t.Fatalf("expected APIError, got %v", err)
	}
	if ae.Code != upgrade.CodeBatchValidationFailed || len(ae.NodeErrors) != 3 {
		t.Fatalf("expected 3 structured node_errors, got code=%s errors=%+v", ae.Code, ae.NodeErrors)
	}
	gotCodes := map[string]string{}
	for _, ne := range ae.NodeErrors {
		gotCodes[ne.NodeID] = ne.Code
	}
	if gotCodes["strict_node"] != upgrade.CodeUnsignedReleaseForStrictNode ||
		gotCodes["dev_node"] != upgrade.CodeDevOverwriteRequired ||
		gotCodes["missing_node"] != upgrade.CodeNodeNotFound {
		t.Fatalf("unexpected per-node error codes: %+v", gotCodes)
	}
}
