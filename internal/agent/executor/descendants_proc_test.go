package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func makeProcStatLine(pid int, comm string, state byte, ppid, pgrp, sid int, startTime uint64) string {
	// Fields 1..22 matching Linux /proc/<pid>/stat format.
	return fmt.Sprintf("%d (%s) %c %d %d %d 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 %d",
		pid, comm, state, ppid, pgrp, sid, startTime)
}

func TestBatch3_BUG06_DiscoverTaskDescendantsCatchesSetsidAndDoubleFork(t *testing.T) {
	procDir := t.TempDir()
	writeProc := func(pid int, statLine string, envLine string) {
		t.Helper()
		dir := filepath.Join(procDir, fmt.Sprintf("%d", pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(statLine), 0o600); err != nil {
			t.Fatalf("write stat: %v", err)
		}
		if envLine != "" {
			if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(envLine), 0o600); err != nil {
				t.Fatalf("write environ: %v", err)
			}
		}
	}

	const (
		agentPID    = 100
		leaderPID   = 200
		otherTaskID = 300
		taskToken   = "deadbeef0123456789abcdef"
		otherToken  = "111111112222222233333333"
	)

	// Agent itself.
	writeProc(agentPID, makeProcStatLine(agentPID, "apis-agent", 'S', 1, 100, 100, 10), "")
	// Pinned zombie leader for this task.
	writeProc(leaderPID, makeProcStatLine(leaderPID, "sh", 'Z', agentPID, leaderPID, leaderPID, 1000), "")
	// Normal grandchild still in original PGID.
	writeProc(201, makeProcStatLine(201, "sleep", 'S', leaderPID, leaderPID, leaderPID, 1005), "")
	// setsid grandchild (new PGID=202, new SID=202), reparented to agentPID via PR_SET_CHILD_SUBREAPER,
	// carrying task scope env marker.
	writeProc(202, makeProcStatLine(202, "setsid (daemon)", 'S', agentPID, 202, 202, 1010),
		"PATH=/usr/bin\x00"+taskScopeEnvKey+"="+taskToken+"\x00HOME=/root\x00")
	// Great-grandchild forked by the setsid daemon (its env was wiped via env -i, but PPID == 202).
	writeProc(203, makeProcStatLine(203, "sleep", 'S', 202, 202, 202, 1020), "")
	// Another setsid orphan whose env was wiped via env -i BEFORE reparenting, but already tracked by (pid, startTime).
	writeProc(204, makeProcStatLine(204, "sleep", 'S', agentPID, 204, 204, 1030), "")
	// Reused PID 205 (was tracked with startTime=1040, now replaced by unrelated process with startTime=9999).
	writeProc(205, makeProcStatLine(205, "unrelated", 'S', 1, 205, 205, 9999), "")

	// Sibling concurrent task & its own setsid child: MUST NOT be touched!
	writeProc(otherTaskID, makeProcStatLine(otherTaskID, "sh", 'S', agentPID, otherTaskID, otherTaskID, 1100),
		taskScopeEnvKey+"="+otherToken+"\x00")
	writeProc(301, makeProcStatLine(301, "sleep", 'S', agentPID, 301, 301, 1105),
		taskScopeEnvKey+"="+otherToken+"\x00")

	otherManaged := map[int]struct{}{otherTaskID: {}}
	tracked := map[int]uint64{
		204: 1030,
		205: 1040, // stale startTime -> must NOT match PID 205!
	}

	found, ok := discoverTaskDescendants(procDir, agentPID, leaderPID, taskToken, otherManaged, tracked)
	if !ok {
		t.Fatal("discoverTaskDescendants returned ok=false")
	}

	gotPIDs := make([]int, 0, len(found))
	for _, st := range found {
		gotPIDs = append(gotPIDs, st.PID)
	}
	sort.Ints(gotPIDs)

	want := []int{201, 202, 203, 204}
	if len(gotPIDs) != len(want) {
		t.Fatalf("discovered PIDs = %v, want %v", gotPIDs, want)
	}
	for i := range want {
		if gotPIDs[i] != want[i] {
			t.Fatalf("discovered PIDs = %v, want %v", gotPIDs, want)
		}
	}
}

func TestBatch5_B4_DiscoverAdoptedOrphanExcludesProtectedAndSiblingTasks(t *testing.T) {
	procDir := t.TempDir()
	writeProc := func(pid int, statLine string, envLine string) {
		t.Helper()
		dir := filepath.Join(procDir, fmt.Sprintf("%d", pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(statLine), 0o600); err != nil {
			t.Fatalf("write stat: %v", err)
		}
		if envLine != "" {
			if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(envLine), 0o600); err != nil {
				t.Fatalf("write environ: %v", err)
			}
		}
	}

	const (
		agentPID     = 100
		leaderPID    = 200
		protectedPID = 400
		taskToken    = "aaaa1111bbbb2222cccc3333"
		otherToken   = "999988887777666655554444"
	)

	writeProc(agentPID, makeProcStatLine(agentPID, "apis-agent", 'S', 1, 100, 100, 10), "")
	writeProc(leaderPID, makeProcStatLine(leaderPID, "sh", 'Z', agentPID, leaderPID, leaderPID, 1000), "")
	// Env-wiped setsid orphan reparented to agentPID after leader started -> MUST be discovered!
	writeProc(210, makeProcStatLine(210, "sleep", 'S', agentPID, 210, 210, 1015), "")
	// Pre-existing unrelated direct child started BEFORE leaderStartTime -> MUST NOT be discovered!
	writeProc(211, makeProcStatLine(211, "preexist", 'S', agentPID, 211, 211, 900), "")
	// Protected external subprocess (e.g. updater) and its child -> MUST NOT be discovered!
	writeProc(protectedPID, makeProcStatLine(protectedPID, "updater", 'S', agentPID, protectedPID, protectedPID, 1020), "")
	writeProc(401, makeProcStatLine(401, "updater-child", 'S', protectedPID, protectedPID, protectedPID, 1025), "")
	// Orphan tagged with ANOTHER task's scope token -> MUST NOT be discovered!
	writeProc(310, makeProcStatLine(310, "sleep", 'S', agentPID, 310, 310, 1030), taskScopeEnvKey+"="+otherToken+"\x00")

	otherManaged := map[int]struct{}{protectedPID: {}}
	filter := adoptedOrphanFilter{
		enabled:      true,
		minStartTime: 1000,
	}

	found, ok := discoverTaskDescendantsEx(procDir, agentPID, leaderPID, taskToken, otherManaged, nil, filter)
	if !ok {
		t.Fatal("discoverTaskDescendantsEx returned ok=false")
	}
	if len(found) != 1 || found[0].PID != 210 {
		t.Fatalf("B-4 FAILURE: discovered = %+v, want only PID 210", found)
	}
}
