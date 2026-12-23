package store

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestBatch7_R09_ListIDsByNode_CompleteSortedAndImmuneToUpdatedAtDrift verifies
// that SessionRepository.ListIDsByNode enumerates >200 bound sessions in a single
// atomic SQL read snapshot, returns strictly ascending unique IDs, excludes
// unbound/other-node sessions, and is completely immune to concurrent updates on
// mutable sessions.updated_at.
func TestBatch7_R09_ListIDsByNode_CompleteSortedAndImmuneToUpdatedAtDrift(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "r09_list_ids_by_node.db")
	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	baseTime := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	for _, nid := range []string{"node_target", "node_other"} {
		if err := st.Nodes().Create(ctx, &Node{
			ID:         nid,
			Name:       nid,
			SecretHash: HashNodeSecret("secret-" + nid),
			Status:     NodeStatusOnline,
			CreatedAt:  baseTime,
		}); err != nil {
			t.Fatalf("create node %s: %v", nid, err)
		}
	}

	const totalBound = 205
	for i := 0; i < totalBound; i++ {
		sid := fmt.Sprintf("sess_pg_%03d", i)
		ts := baseTime.Add(time.Duration(i) * time.Second)
		if err := st.Sessions().Create(ctx, &Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: ts,
			UpdatedAt: ts,
		}); err != nil {
			t.Fatalf("create session %s: %v", sid, err)
		}
		if err := st.Sessions().AddNode(ctx, &SessionNode{
			SessionID:  sid,
			NodeID:     "node_target",
			ColorToken: "blue",
			AddedAt:    ts,
		}); err != nil {
			t.Fatalf("bind %s -> node_target: %v", sid, err)
		}
	}

	// Also bind sess_pg_000 to node_other to ensure multi-node sessions are not duplicated.
	if err := st.Sessions().AddNode(ctx, &SessionNode{
		SessionID:  "sess_pg_000",
		NodeID:     "node_other",
		ColorToken: "green",
		AddedAt:    baseTime,
	}); err != nil {
		t.Fatalf("bind sess_pg_000 -> node_other: %v", err)
	}

	// Seed sessions bound only to node_other and completely unbound sessions.
	for i := 0; i < 3; i++ {
		sid := fmt.Sprintf("sess_other_%03d", i)
		if err := st.Sessions().Create(ctx, &Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: baseTime,
			UpdatedAt: baseTime,
		}); err != nil {
			t.Fatalf("create other session %s: %v", sid, err)
		}
		if err := st.Sessions().AddNode(ctx, &SessionNode{
			SessionID:  sid,
			NodeID:     "node_other",
			ColorToken: "purple",
			AddedAt:    baseTime,
		}); err != nil {
			t.Fatalf("bind %s -> node_other: %v", sid, err)
		}
	}
	for i := 0; i < 2; i++ {
		sid := fmt.Sprintf("sess_unbound_%03d", i)
		if err := st.Sessions().Create(ctx, &Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: baseTime,
			UpdatedAt: baseTime,
		}); err != nil {
			t.Fatalf("create unbound session %s: %v", sid, err)
		}
	}

	// Concurrently mutate sessions.updated_at while repeatedly reading ListIDsByNode.
	stopWriter := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		targets := []string{"sess_pg_000", "sess_pg_005", "sess_pg_199", "sess_pg_204"}
		for iter := 0; ; iter++ {
			select {
			case <-stopWriter:
				return
			default:
			}
			sid := targets[iter%len(targets)]
			ts := baseTime.Add(time.Hour + time.Duration(iter)*time.Millisecond)
			_ = st.Sessions().TouchUpdatedAt(ctx, sid, ts)
		}
	}()

	for round := 0; round < 20; round++ {
		ids, err := st.Sessions().ListIDsByNode(ctx, "node_target")
		if err != nil {
			close(stopWriter)
			writerWG.Wait()
			t.Fatalf("round %d ListIDsByNode(node_target): %v", round, err)
		}
		if len(ids) != totalBound {
			close(stopWriter)
			writerWG.Wait()
			t.Fatalf("round %d ListIDsByNode returned %d IDs, want %d", round, len(ids), totalBound)
		}
		seen := make(map[string]struct{}, len(ids))
		for i, got := range ids {
			want := fmt.Sprintf("sess_pg_%03d", i)
			if got != want {
				close(stopWriter)
				writerWG.Wait()
				t.Fatalf("round %d ids[%d] = %q, want %q (not sorted or missing/extra)", round, i, got, want)
			}
			if _, dup := seen[got]; dup {
				close(stopWriter)
				writerWG.Wait()
				t.Fatalf("round %d duplicate session ID %q", round, got)
			}
			seen[got] = struct{}{}
		}
	}

	close(stopWriter)
	writerWG.Wait()

	// Empty and non-existent node IDs return an empty slice without error.
	if emptyIDs, err := st.Sessions().ListIDsByNode(ctx, "   "); err != nil {
		t.Fatalf("ListIDsByNode(blank): %v", err)
	} else if len(emptyIDs) != 0 {
		t.Fatalf("ListIDsByNode(blank) = %v, want empty", emptyIDs)
	}
	if missingIDs, err := st.Sessions().ListIDsByNode(ctx, "node_does_not_exist"); err != nil {
		t.Fatalf("ListIDsByNode(nonexistent): %v", err)
	} else if len(missingIDs) != 0 {
		t.Fatalf("ListIDsByNode(nonexistent) = %v, want empty", missingIDs)
	}

	// Deleting one bound session must immediately reflect in ListIDsByNode.
	if err := st.Sessions().Delete(ctx, "sess_pg_100"); err != nil {
		t.Fatalf("delete sess_pg_100: %v", err)
	}
	afterDel, err := st.Sessions().ListIDsByNode(ctx, "node_target")
	if err != nil {
		t.Fatalf("ListIDsByNode after delete: %v", err)
	}
	if len(afterDel) != totalBound-1 {
		t.Fatalf("ListIDsByNode after delete returned %d IDs, want %d", len(afterDel), totalBound-1)
	}
	for _, id := range afterDel {
		if id == "sess_pg_100" {
			t.Fatal("deleted session sess_pg_100 still returned by ListIDsByNode")
		}
	}
}
