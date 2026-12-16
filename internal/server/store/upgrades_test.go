package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAgentUpgradeRepository_MigrationV8AndActiveMutex(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	// Re-running Migrate must be strictly idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	// Seed a node.
	node := &Node{
		ID:         "node_v8_1",
		Name:       "prod-web-01",
		SecretHash: HashNodeSecret("secret-v8"),
		Status:     NodeStatusOnline,
	}
	if err := st.Nodes().Create(ctx, node); err != nil {
		t.Fatalf("Nodes.Create: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	nodeID := node.ID
	upg1 := &AgentUpgrade{
		ID:               "upg_001",
		NodeID:           &nodeID,
		NodeNameSnapshot: node.Name,
		Wave:             1,
		FromVersion:      "1.1.0",
		TargetVersion:    "1.2.0",
		TargetOS:         "linux",
		TargetArch:       "amd64",
		TargetSHA256:     strings.Repeat("a", 64),
		FileSize:         102400,
		BusyPolicy:       "reject",
		Status:           UpgradeStatusPending,
		StageHistoryJSON: MarshalUpgradeStageHistory([]UpgradeStageHistoryEntry{{Stage: "pending", TsMs: now.UnixMilli()}}),
		InitiatedBy:      "admin",
		ClientIP:         "127.0.0.1",
		ExpiresAt:        now.Add(15 * time.Minute),
		CreatedAt:        now,
	}
	if err := st.AgentUpgrades().Create(ctx, upg1); err != nil {
		t.Fatalf("AgentUpgrades.Create(upg1): %v", err)
	}

	// Partial unique index MUST block a second active upgrade for the same node.
	upgDup := *upg1
	upgDup.ID = "upg_002"
	if err := st.AgentUpgrades().Create(ctx, &upgDup); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second active upgrade = %v, want ErrAlreadyExists", err)
	}

	// Transition pending -> downloading, then lightweight UpdateProgress must not touch stage_history_json.
	updated, err := st.AgentUpgrades().Transition(ctx, upg1.ID, func(u *AgentUpgrade) (bool, error) {
		u.Status = UpgradeStatusDownloading
		hist := ParseUpgradeStageHistory(u.StageHistoryJSON)
		hist = append(hist, UpgradeStageHistoryEntry{Stage: "downloading", TsMs: now.Add(time.Second).UnixMilli()})
		u.StageHistoryJSON = MarshalUpgradeStageHistory(hist)
		return true, nil
	})
	if err != nil || updated.Status != UpgradeStatusDownloading {
		t.Fatalf("Transition downloading failed: %+v %v", updated, err)
	}

	if err := st.AgentUpgrades().UpdateProgress(ctx, upg1.ID, UpgradeStatusDownloading, 55); err != nil {
		t.Fatalf("UpdateProgress(55): %v", err)
	}
	// Monotonic check: lower percentage must not regress progress_pct.
	if err := st.AgentUpgrades().UpdateProgress(ctx, upg1.ID, UpgradeStatusDownloading, 20); err != nil {
		t.Fatalf("UpdateProgress(20): %v", err)
	}
	got, err := st.AgentUpgrades().GetByID(ctx, upg1.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.ProgressPct != 55 {
		t.Fatalf("ProgressPct = %d, want 55", got.ProgressPct)
	}
	if len(ParseUpgradeStageHistory(got.StageHistoryJSON)) != 2 {
		t.Fatalf("UpdateProgress must not append stage_history_json: got %s", got.StageHistoryJSON)
	}

	// Transition to canceling still holds partial unique mutex!
	_, err = st.AgentUpgrades().Transition(ctx, upg1.ID, func(u *AgentUpgrade) (bool, error) {
		u.Status = UpgradeStatusCanceling
		return true, nil
	})
	if err != nil {
		t.Fatalf("Transition canceling: %v", err)
	}
	if err := st.AgentUpgrades().Create(ctx, &upgDup); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second active upgrade while canceling = %v, want ErrAlreadyExists", err)
	}

	// Transition to terminal succeeded releases mutex; second upgrade can now be created.
	fin := now.Add(10 * time.Second)
	_, err = st.AgentUpgrades().Transition(ctx, upg1.ID, func(u *AgentUpgrade) (bool, error) {
		u.Status = UpgradeStatusSucceeded
		u.ProgressPct = 100
		u.FinishedAt = &fin
		return true, nil
	})
	if err != nil {
		t.Fatalf("Transition succeeded: %v", err)
	}
	if err := st.AgentUpgrades().Create(ctx, &upgDup); err != nil {
		t.Fatalf("new upgrade after terminal succeeded failed: %v", err)
	}

	// Deleting node sets node_id=NULL while preserving upgrade audit snapshot.
	if err := st.Nodes().Delete(ctx, node.ID); err != nil {
		t.Fatalf("Nodes.Delete: %v", err)
	}
	preserved, err := st.AgentUpgrades().GetByID(ctx, upg1.ID)
	if err != nil {
		t.Fatalf("GetByID after node delete: %v", err)
	}
	if preserved.NodeID != nil || preserved.NodeNameSnapshot != "prod-web-01" {
		t.Fatalf("expected ON DELETE SET NULL + snapshot preserved, got node_id=%v snapshot=%q", preserved.NodeID, preserved.NodeNameSnapshot)
	}

	list, total, err := st.AgentUpgrades().List(ctx, AgentUpgradeFilter{Status: UpgradeStatusSucceeded, Limit: 10})
	if err != nil || total != 1 || len(list) != 1 || list[0].ID != upg1.ID {
		t.Fatalf("List(succeeded) = len=%d total=%d err=%v", len(list), total, err)
	}
}
