package upgrade_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/upgrade"
)

type fakeHub struct {
	mu            sync.Mutex
	states        map[string]hub.NodeState
	downstream    map[string][]string
	activeTasks   map[string]int
	dispatched    []protocol.UpgradeReqPayload
	canceled      []string
	dispatchErr   error
	cancelErr     error
}

func newFakeHub() *fakeHub {
	return &fakeHub{
		states:      make(map[string]hub.NodeState),
		downstream:  make(map[string][]string),
		activeTasks: make(map[string]int),
	}
}

func (f *fakeHub) GetNodeState(nodeID string) (hub.NodeState, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.states[nodeID]
	return st, ok
}

func (f *fakeHub) DownstreamNodes(relayID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.downstream[relayID]...)
}

func (f *fakeHub) ActiveTaskCount(nodeID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeTasks[nodeID]
}

func (f *fakeHub) DispatchUpgrade(_ context.Context, _ string, req protocol.UpgradeReqPayload) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dispatchErr != nil {
		return f.dispatchErr
	}
	f.dispatched = append(f.dispatched, req)
	return nil
}

func (f *fakeHub) CancelUpgrade(_ context.Context, _, upgradeID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelErr != nil {
		return f.cancelErr
	}
	f.canceled = append(f.canceled, upgradeID)
	return nil
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func writeTestReleaseDir(t *testing.T, dir, version string, signed bool) string {
	t.Helper()
	payload := []byte("agent-binary-" + version)
	sum := sha256.Sum256(payload)
	binSHA := hex.EncodeToString(sum[:])
	_ = os.WriteFile(filepath.Join(dir, "apis-agent-linux-amd64"), payload, 0o644)

	manifest := releases.AgentManifest{
		SchemaVersion: 1,
		Version:       version,
		Assets: []releases.ManifestAsset{
			{OS: "linux", Arch: "amd64", Filename: "apis-agent-linux-amd64", SizeBytes: int64(len(payload)), SHA256: binSHA},
		},
	}
	mRaw, _ := json.Marshal(manifest)
	_ = os.WriteFile(filepath.Join(dir, releases.ManifestFilename), mRaw, 0o644)
	mSum := sha256.Sum256(mRaw)
	sums := fmt.Sprintf("%s  apis-agent-linux-amd64\n%s  %s\n", binSHA, hex.EncodeToString(mSum[:]), releases.ManifestFilename)
	_ = os.WriteFile(filepath.Join(dir, releases.SumsFilename), []byte(sums), 0o644)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if signed {
		sig := ed25519.Sign(priv, []byte(sums))
		_ = os.WriteFile(filepath.Join(dir, releases.SumsSigFilename), []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644)
	}
	return base64.StdEncoding.EncodeToString(pub)
}

func seedOnlineNode(t *testing.T, st store.Store, fh *fakeHub, id, version, commit, verifySig string, allowDowngrade bool) {
	t.Helper()
	su := fmt.Sprintf(`{"supported":true,"runtime_mode":"systemd","verify_release_sig":%q,"allow_downgrade":%t}`, verifySig, allowDowngrade)
	n := &store.Node{
		ID:               id,
		Name:             "host-" + id,
		SecretHash:       store.HashNodeSecret("sec-" + id),
		Status:           store.NodeStatusOnline,
		ConnectMode:      protocol.ConnectModeDirect,
		AgentVersion:     version,
		AgentCommit:      commit,
		OSName:           "linux",
		Arch:             "amd64",
		CapabilitiesJSON: `["self_update_v1"]`,
		SelfUpdateJSON:   su,
	}
	if err := st.Nodes().Create(context.Background(), n); err != nil {
		t.Fatalf("seed node %s: %v", id, err)
	}
	fh.mu.Lock()
	fh.states[id] = hub.NodeState{
		NodeID:    id,
		Status:    store.NodeStatusOnline,
		Connected: true,
		Transport: hub.TransportWSS,
	}
	fh.mu.Unlock()
}

func TestUpgradeManager_FullLifecycleProgressNoHistoryBloatAndRollback(t *testing.T) {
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
	seedOnlineNode(t, st, fh, "node_1", "1.1.0", "old1111", "strict", false)

	var events []upgrade.UpgradeEvent
	mgr, err := upgrade.NewManager(upgrade.Config{
		Store:            st,
		Hub:              fh,
		Catalog:          cat,
		DisableSweeper:   true,
		Now:              clk.Now,
		OnUpgradeUpdated: func(ev upgrade.UpgradeEvent) { events = append(events, ev) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	upg, err := mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "node_1"})
	if err != nil || upg.Status != store.UpgradeStatusDispatched {
		t.Fatalf("StartNodeUpgrade: %+v %v", upg, err)
	}

	// Downloading stage + multiple progress ticks MUST NOT append extra stage_history entries.
	mgr.OnUpgradeStatus("node_1", protocol.UpgradeStatusPayload{UpgradeID: upg.ID, Stage: protocol.UpgradeStageDownloading, ProgressPct: 10})
	mgr.OnUpgradeStatus("node_1", protocol.UpgradeStatusPayload{UpgradeID: upg.ID, Stage: protocol.UpgradeStageDownloading, ProgressPct: 40})
	mgr.OnUpgradeStatus("node_1", protocol.UpgradeStatusPayload{UpgradeID: upg.ID, Stage: protocol.UpgradeStageDownloading, ProgressPct: 80})

	mid, _ := st.AgentUpgrades().GetByID(ctx, upg.ID)
	if mid.ProgressPct != 80 {
		t.Fatalf("ProgressPct = %d, want 80", mid.ProgressPct)
	}
	hist := store.ParseUpgradeStageHistory(mid.StageHistoryJSON)
	// pending, dispatched, downloading -> exactly 3 entries!
	if len(hist) != 3 {
		t.Fatalf("stage_history bloated by progress ticks: len=%d (%s)", len(hist), mid.StageHistoryJSON)
	}

	mgr.OnUpgradeStatus("node_1", protocol.UpgradeStatusPayload{UpgradeID: upg.ID, Stage: protocol.UpgradeStageVerifying})
	mgr.OnUpgradeStatus("node_1", protocol.UpgradeStatusPayload{UpgradeID: upg.ID, Stage: protocol.UpgradeStageApplying})
	mgr.OnUpgradeStatus("node_1", protocol.UpgradeStatusPayload{UpgradeID: upg.ID, Stage: protocol.UpgradeStageRestarting})

	// New version reconnects -> converges to succeeded!
	mgr.OnNodeAuthenticated("node_1", protocol.AgentMeta{AgentVersion: "1.2.0", GitCommit: "new2222"})
	fin, _ := st.AgentUpgrades().GetByID(ctx, upg.ID)
	if fin.Status != store.UpgradeStatusSucceeded || fin.ProgressPct != 100 || fin.FinishedAt == nil {
		t.Fatalf("expected succeeded, got %+v", fin)
	}
	if len(events) == 0 || events[len(events)-1].Status != store.UpgradeStatusSucceeded {
		t.Fatalf("expected SSE event succeeded, got %+v", events)
	}

	// Now test explicit RolledBackUpgradeID convergence on node_2.
	seedOnlineNode(t, st, fh, "node_2", "1.1.0", "old1111", "strict", false)
	upg2, err := mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "node_2"})
	if err != nil {
		t.Fatal(err)
	}
	mgr.OnUpgradeStatus("node_2", protocol.UpgradeStatusPayload{UpgradeID: upg2.ID, Stage: protocol.UpgradeStageRestarting})
	mgr.OnNodeAuthenticated("node_2", protocol.AgentMeta{
		AgentVersion:        "1.1.0",
		RolledBackUpgradeID: upg2.ID,
		RolledBackReason:    "health_check_timeout",
	})
	fin2, _ := st.AgentUpgrades().GetByID(ctx, upg2.ID)
	if fin2.Status != store.UpgradeStatusRolledBack || fin2.ErrorMessage != "health_check_timeout" {
		t.Fatalf("expected rolled_back, got %+v", fin2)
	}
}

func TestUpgradeManager_CancelingDisconnectRaceDevGuardAndTimeouts(t *testing.T) {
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

	// 1. CancelUpgrade when node disconnected mid-downloading stays in canceling (no error),
	//    then reconnect with target_version truthfully converges canceling -> succeeded!
	seedOnlineNode(t, st, fh, "node_race", "1.1.0", "aaa", "strict", false)
	upg, err := mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "node_race"})
	if err != nil {
		t.Fatal(err)
	}
	mgr.OnUpgradeStatus("node_race", protocol.UpgradeStatusPayload{UpgradeID: upg.ID, Stage: protocol.UpgradeStageDownloading, ProgressPct: 90})

	fh.mu.Lock()
	fh.cancelErr = hub.ErrNodeOffline
	fh.states["node_race"] = hub.NodeState{NodeID: "node_race", Status: store.NodeStatusOffline, Connected: false}
	fh.mu.Unlock()

	cancelingUpg, err := mgr.CancelUpgrade(ctx, upg.ID)
	if err != nil || cancelingUpg.Status != store.UpgradeStatusCanceling {
		t.Fatalf("CancelUpgrade during disconnect race = %+v, err=%v; want status=canceling nil err", cancelingUpg, err)
	}

	// Offline canceling MUST NOT time out at 60s (waits up to 210s)!
	clk.Advance(90 * time.Second)
	mgr.SweepTimeoutsOnce(ctx)
	stillCanceling, _ := st.AgentUpgrades().GetByID(ctx, upg.ID)
	if stillCanceling.Status != store.UpgradeStatusCanceling {
		t.Fatalf("offline canceling timed out prematurely at 90s: status=%s", stillCanceling.Status)
	}

	// Node reconnects with target_version=1.2.0 -> canceling converges truthfully to succeeded!
	mgr.OnNodeAuthenticated("node_race", protocol.AgentMeta{AgentVersion: "1.2.0", GitCommit: "bbb"})
	converged, _ := st.AgentUpgrades().GetByID(ctx, upg.ID)
	if converged.Status != store.UpgradeStatusSucceeded {
		t.Fatalf("canceling failed to converge truthfully to succeeded: got %+v", converged)
	}
	hist := store.ParseUpgradeStageHistory(converged.StageHistoryJSON)
	if hist[len(hist)-1].Detail != "cancel_missed_already_applied" {
		t.Fatalf("expected cancel_missed_already_applied audit detail, got %+v", hist[len(hist)-1])
	}

	// 2. Online canceling times out at 60s; offline canceling times out at 210s.
	fh.mu.Lock()
	fh.cancelErr = nil
	fh.mu.Unlock()
	seedOnlineNode(t, st, fh, "node_online_cancel", "1.1.0", "aaa", "strict", false)
	upgOnline, _ := mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "node_online_cancel"})
	_, err = mgr.CancelUpgrade(ctx, upgOnline.ID)
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(61 * time.Second)
	mgr.SweepTimeoutsOnce(ctx)
	gotOnline, _ := st.AgentUpgrades().GetByID(ctx, upgOnline.ID)
	if gotOnline.Status != store.UpgradeStatusTimeout {
		t.Fatalf("online canceling should timeout after 61s, got %s", gotOnline.Status)
	}

	// 3. Restarting 210s timeout.
	seedOnlineNode(t, st, fh, "node_timeout", "1.1.0", "aaa", "strict", false)
	upgTO, _ := mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "node_timeout"})
	mgr.OnUpgradeStatus("node_timeout", protocol.UpgradeStatusPayload{UpgradeID: upgTO.ID, Stage: protocol.UpgradeStageRestarting})
	clk.Advance(200 * time.Second)
	mgr.SweepTimeoutsOnce(ctx)
	if cur, _ := st.AgentUpgrades().GetByID(ctx, upgTO.ID); cur.Status != store.UpgradeStatusRestarting {
		t.Fatalf("restarting should still wait at 200s, got %s", cur.Status)
	}
	clk.Advance(15 * time.Second)
	mgr.SweepTimeoutsOnce(ctx)
	if cur, _ := st.AgentUpgrades().GetByID(ctx, upgTO.ID); cur.Status != store.UpgradeStatusTimeout {
		t.Fatalf("restarting should timeout after 215s, got %s", cur.Status)
	}

	// 4. dev -> dev guard in OnNodeAuthenticated during applying/canceling.
	devDir := t.TempDir()
	writeTestReleaseDir(t, devDir, "dev", false)
	devCat := releases.NewCatalog(releases.Config{PrimaryDir: devDir})
	devMgr, err := upgrade.NewManager(upgrade.Config{Store: st, Hub: fh, Catalog: devCat, DisableSweeper: true, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer devMgr.Close()
	seedOnlineNode(t, st, fh, "node_dev", "dev", "commit_old", "server_only", false)

	// Without allow_dev_overwrite -> rejected.
	if _, err := devMgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "node_dev"}); err == nil {
		t.Fatal("expected dev_overwrite_required without allow_dev_overwrite")
	}
	upgDev, err := devMgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "node_dev", AllowDevOverwrite: true})
	if err != nil {
		t.Fatalf("StartNodeUpgrade(dev->dev): %v", err)
	}
	devMgr.OnUpgradeStatus("node_dev", protocol.UpgradeStatusPayload{UpgradeID: upgDev.ID, Stage: protocol.UpgradeStageApplying})

	// Transient reconnect with SAME commit during applying MUST NOT false-converge to succeeded!
	devMgr.OnNodeAuthenticated("node_dev", protocol.AgentMeta{AgentVersion: "dev", GitCommit: "commit_old"})
	if cur, _ := st.AgentUpgrades().GetByID(ctx, upgDev.ID); cur.Status != store.UpgradeStatusApplying {
		t.Fatalf("dev->dev applying must not false-converge on same commit reconnect, got %s", cur.Status)
	}
	// Reconnect with NEW commit during applying DOES converge to succeeded!
	devMgr.OnNodeAuthenticated("node_dev", protocol.AgentMeta{AgentVersion: "dev", GitCommit: "commit_new"})
	if cur, _ := st.AgentUpgrades().GetByID(ctx, upgDev.ID); cur.Status != store.UpgradeStatusSucceeded {
		t.Fatalf("dev->dev applying should converge when commit changed, got %s", cur.Status)
	}
}

func TestUpgradeManager_RelayGuardAndOrphanRecovery(t *testing.T) {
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

	seedOnlineNode(t, st, fh, "relay_1", "1.1.0", "r1", "strict", false)
	seedOnlineNode(t, st, fh, "leaf_1", "1.1.0", "l1", "strict", false)
	fh.mu.Lock()
	fh.downstream["relay_1"] = []string{"leaf_1"}
	fh.activeTasks["leaf_1"] = 1
	fh.mu.Unlock()

	mgr, err := upgrade.NewManager(upgrade.Config{Store: st, Hub: fh, Catalog: cat, DisableSweeper: true, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Downstream has active command -> 409 relay_downstream_busy.
	_, err = mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "relay_1", ConfirmRelayImpact: true})
	ae, ok := upgrade.AsAPIError(err)
	if !ok || ae.Code != upgrade.CodeRelayDownstreamBusy || len(ae.BlockingNodes) != 1 {
		t.Fatalf("expected relay_downstream_busy, got %v", err)
	}

	// Clear downstream busy task; without ConfirmRelayImpact -> 400 relay_impact_confirmation_required.
	fh.mu.Lock()
	fh.activeTasks["leaf_1"] = 0
	fh.mu.Unlock()
	_, err = mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "relay_1", ConfirmRelayImpact: false})
	ae, ok = upgrade.AsAPIError(err)
	if !ok || ae.Code != upgrade.CodeRelayImpactConfirmRequired {
		t.Fatalf("expected relay_impact_confirmation_required, got %v", err)
	}

	// Startup orphan recovery: pending -> failed(server_restarted); unexpired restarting -> kept.
	nodeID := "leaf_1"
	_ = st.AgentUpgrades().Create(ctx, &store.AgentUpgrade{
		ID:            "upg_orphan_pending",
		NodeID:        &nodeID,
		FromVersion:   "1.1.0",
		TargetVersion: "1.2.0",
		TargetOS:      "linux",
		TargetArch:    "amd64",
		TargetSHA256:  "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		FileSize:      128,
		Status:        store.UpgradeStatusPending,
		ExpiresAt:     clk.Now().Add(10 * time.Minute),
		CreatedAt:     clk.Now(),
	})
	if err := mgr.RecoverOrphanedUpgrades(ctx); err != nil {
		t.Fatalf("RecoverOrphanedUpgrades: %v", err)
	}
	rec, err := st.AgentUpgrades().GetByID(ctx, "upg_orphan_pending")
	if err != nil || rec.Status != store.UpgradeStatusFailed || rec.ErrorCode != "server_restarted" {
		t.Fatalf("expected orphan pending -> failed(server_restarted), got %+v err=%v", rec, err)
	}

	// Also verify AuthorizeDownload returns ErrUpgradeNotFound for cross-node IDOR.
	upgLeaf, err := mgr.StartNodeUpgrade(ctx, upgrade.StartNodeUpgradeRequest{NodeID: "leaf_1"})
	if err != nil {
		t.Fatalf("StartNodeUpgrade(leaf_1): %v", err)
	}
	if _, err := mgr.AuthorizeDownload(ctx, "relay_1", upgLeaf.ID); !errors.Is(err, hub.ErrUpgradeNotFound) {
		t.Fatalf("cross-node AuthorizeDownload = %v, want hub.ErrUpgradeNotFound", err)
	}
	if authz, err := mgr.AuthorizeDownload(ctx, "leaf_1", upgLeaf.ID); err != nil || authz.NodeID != "leaf_1" {
		t.Fatalf("valid AuthorizeDownload = %+v, %v", authz, err)
	}
}
