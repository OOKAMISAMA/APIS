package executor

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
)

const taskScopeEnvKey = "_APIS_EXEC_SCOPE"

// linuxProcStat holds key fields parsed from a Linux /proc/<pid>/stat entry.
type linuxProcStat struct {
	PID       int
	State     byte
	PPID      int
	PGRP      int
	SID       int
	StartTime uint64
}

func isLiveProcState(state byte) bool {
	return state != 0 && state != 'Z' && state != 'X' && state != 'x'
}

// parseLinuxProcStat parses a Linux /proc/<pid>/stat line safely even when comm
// contains spaces or nested parentheses (by locating the last ')').
func parseLinuxProcStat(stat []byte) (linuxProcStat, bool) {
	openIdx := bytes.IndexByte(stat, '(')
	closeIdx := bytes.LastIndexByte(stat, ')')
	if openIdx <= 0 || closeIdx < openIdx || closeIdx+1 >= len(stat) {
		return linuxProcStat{}, false
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(stat[:openIdx])))
	if err != nil || pid <= 0 {
		return linuxProcStat{}, false
	}

	fields := bytes.Fields(stat[closeIdx+1:])
	// fields[0]=state, fields[1]=ppid, fields[2]=pgrp, fields[3]=sid, ..., fields[19]=starttime (field 22).
	if len(fields) < 4 || len(fields[0]) == 0 {
		return linuxProcStat{}, false
	}
	ppid, err := strconv.Atoi(string(fields[1]))
	if err != nil {
		return linuxProcStat{}, false
	}
	pgrp, err := strconv.Atoi(string(fields[2]))
	if err != nil {
		return linuxProcStat{}, false
	}
	sid, err := strconv.Atoi(string(fields[3]))
	if err != nil {
		return linuxProcStat{}, false
	}

	var startTime uint64
	if len(fields) >= 20 {
		if st, serr := strconv.ParseUint(string(fields[19]), 10, 64); serr == nil {
			startTime = st
		}
	}

	return linuxProcStat{
		PID:       pid,
		State:     fields[0][0],
		PPID:      ppid,
		PGRP:      pgrp,
		SID:       sid,
		StartTime: startTime,
	}, true
}

// environContainsTaskScope reports whether a NUL-delimited /proc/<pid>/environ
// buffer contains an exact `_APIS_EXEC_SCOPE=<token>` entry.
func environContainsTaskScope(envBytes []byte, token string) bool {
	if token == "" || len(envBytes) == 0 {
		return false
	}
	needle := []byte(taskScopeEnvKey + "=" + token)
	for _, entry := range bytes.Split(envBytes, []byte{0}) {
		if bytes.Equal(entry, needle) {
			return true
		}
	}
	return false
}

// environHasAnyTaskScope reports whether a NUL-delimited /proc/<pid>/environ
// buffer carries any `_APIS_EXEC_SCOPE=` marker (used to distinguish orphans
// belonging to another concurrent task).
func environHasAnyTaskScope(envBytes []byte) bool {
	if len(envBytes) == 0 {
		return false
	}
	prefix := []byte(taskScopeEnvKey + "=")
	for _, entry := range bytes.Split(envBytes, []byte{0}) {
		if bytes.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

// adoptedOrphanFilter controls subreaper-adopted orphan discovery (PPID == myPID)
// during normal-exit cleanup or timeout/cancel teardown on Linux (B-4 / R-11).
type adoptedOrphanFilter struct {
	enabled               bool
	minStartTime          uint64
	otherActiveTracked    map[int]struct{}
	otherActivePGIDs      map[int]struct{}
	hasOtherActiveTask    bool
	otherTaskMinStartTime uint64
}

func generateTaskScopeToken() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

// discoverTaskDescendants scans procRoot to find all live non-leader descendants
// belonging to a managed command whose direct child is leaderPID — including
// descendants that escaped the original PGID via setsid/setpgid/double-fork
// (BUG-06).
//
// Safety invariants:
//   - Never includes myPID (the agent itself), leaderPID, or any PID in otherManagedPIDs.
//   - Tracked PIDs from earlier scans are only re-matched when their StartTime
//     matches (immune to kernel PID reuse).
//   - Reparented orphans (PPID == myPID under PR_SET_CHILD_SUBREAPER, or PPID == 1)
//     are matched via their inherited `_APIS_EXEC_SCOPE=<taskToken>` environ marker.
func discoverTaskDescendants(
	procRoot string,
	myPID int,
	leaderPID int,
	taskToken string,
	otherManagedPIDs map[int]struct{},
	tracked map[int]uint64,
) ([]linuxProcStat, bool) {
	return discoverTaskDescendantsEx(procRoot, myPID, leaderPID, taskToken, otherManagedPIDs, tracked, adoptedOrphanFilter{})
}

func discoverTaskDescendantsEx(
	procRoot string,
	myPID int,
	leaderPID int,
	taskToken string,
	otherManagedPIDs map[int]struct{},
	tracked map[int]uint64,
	adopted adoptedOrphanFilter,
) ([]linuxProcStat, bool) {
	if leaderPID <= 0 {
		return nil, true
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, false
	}

	procs := make(map[int]linuxProcStat, len(entries))
	children := make(map[int][]int)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(procRoot + "/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		st, ok := parseLinuxProcStat(data)
		if !ok {
			continue
		}
		procs[pid] = st
		children[st.PPID] = append(children[st.PPID], pid)
	}

	// Build protected subtree from otherManagedPIDs (other active executor task
	// leaders AND StartProtectedSubprocess calls such as updater preflight) so
	// neither those processes nor any of their children can ever be signaled.
	protectedSubtree := make(map[int]struct{}, len(otherManagedPIDs))
	if len(otherManagedPIDs) > 0 {
		pQueue := make([]int, 0, len(otherManagedPIDs))
		for pid := range otherManagedPIDs {
			if pid > 1 && pid != leaderPID {
				protectedSubtree[pid] = struct{}{}
				pQueue = append(pQueue, pid)
			}
		}
		for len(pQueue) > 0 {
			cur := pQueue[0]
			pQueue = pQueue[1:]
			for _, cpid := range children[cur] {
				if cpid <= 1 || cpid == leaderPID {
					continue
				}
				if _, seen := protectedSubtree[cpid]; !seen {
					protectedSubtree[cpid] = struct{}{}
					pQueue = append(pQueue, cpid)
				}
			}
		}
	}

	isProtected := func(pid int) bool {
		if pid <= 1 || pid == myPID {
			return true
		}
		if _, other := protectedSubtree[pid]; other {
			return true
		}
		return false
	}

	visited := make(map[int]struct{})
	queue := make([]int, 0, 8)
	enqueue := func(pid int) {
		if pid <= 0 {
			return
		}
		if pid != leaderPID && isProtected(pid) {
			return
		}
		if _, seen := visited[pid]; seen {
			return
		}
		visited[pid] = struct{}{}
		queue = append(queue, pid)
	}

	// Seed 1: direct child leader (traverse its PPID subtree even if leader is zombie).
	enqueue(leaderPID)

	// Seed 2: any live process in original PGID or SID, or matching a previously
	// tracked (pid, startTime) pair, or a reparented orphan carrying taskToken,
	// or (when subreaper cleanup is enabled) an env-wiped reparented orphan under
	// myPID with StartTime >= leaderStartTime outside all protected/sibling sets.
	for pid, st := range procs {
		if pid == leaderPID || isProtected(pid) || !isLiveProcState(st.State) {
			continue
		}
		if st.PGRP == leaderPID || st.SID == leaderPID {
			enqueue(pid)
			continue
		}
		if expectedStart, ok := tracked[pid]; ok {
			if expectedStart == 0 || st.StartTime == expectedStart {
				enqueue(pid)
				continue
			}
		}
		var envBytes []byte
		envRead := false
		readEnv := func() []byte {
			if !envRead {
				envRead = true
				envPath := procRoot + "/" + strconv.Itoa(pid) + "/environ"
				if b, rerr := os.ReadFile(envPath); rerr == nil {
					envBytes = b
				}
			}
			return envBytes
		}
		if taskToken != "" && (st.PPID == myPID || st.PPID == 1) {
			if environContainsTaskScope(readEnv(), taskToken) {
				enqueue(pid)
				continue
			}
		}
		if adopted.enabled && st.PPID == myPID && adopted.minStartTime > 0 && st.StartTime >= adopted.minStartTime {
			if _, inOther := adopted.otherActiveTracked[pid]; inOther {
				continue
			}
			if _, inOtherPG := adopted.otherActivePGIDs[st.PGRP]; inOtherPG {
				continue
			}
			if _, inOtherSID := adopted.otherActivePGIDs[st.SID]; inOtherSID {
				continue
			}
			// Never claim an orphan explicitly tagged by a different task.
			if env := readEnv(); environHasAnyTaskScope(env) && !environContainsTaskScope(env, taskToken) {
				continue
			}
			// When another concurrent executor task was already running at or before
			// st.StartTime, skip ambiguous env-wiped orphans to avoid cross-task mis-kills.
			if adopted.hasOtherActiveTask && (adopted.otherTaskMinStartTime == 0 || st.StartTime >= adopted.otherTaskMinStartTime) {
				continue
			}
			enqueue(pid)
		}
	}

	// BFS across PPID children to capture transitive descendants of any setsid/subshell seed.
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, childPID := range children[cur] {
			if isProtected(childPID) {
				continue
			}
			enqueue(childPID)
		}
	}

	result := make([]linuxProcStat, 0, len(visited))
	for pid := range visited {
		if pid == leaderPID || isProtected(pid) {
			continue
		}
		st, ok := procs[pid]
		if !ok || !isLiveProcState(st.State) {
			continue
		}
		result = append(result, st)
	}
	return result, true
}
