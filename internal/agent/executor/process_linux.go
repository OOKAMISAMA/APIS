//go:build linux

package executor

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// Linux waitid(2) ABI constants (identical on linux/amd64 and linux/arm64,
// pure stdlib syscall without CGO).
const (
	linuxWaitidPPID    = 1               // P_PID
	linuxWaitidWEXITED = syscall.WEXITED // 0x00000004
	linuxWaitidWNOWAIT = syscall.WNOWAIT // 0x01000000
)

var (
	waitIDNoReapFn = waitIDNoReap
	linuxProcRoot  = "/proc"
)

// preparePlatformCmd attaches a unique non-secret per-task scope environment
// token on Linux so descendants that escape PGID via setsid/double-fork and
// reparent to apis-agent (under PR_SET_CHILD_SUBREAPER) can be unambiguously
// attributed to this task during timeout/cancel cleanup (BUG-06).
func preparePlatformCmd(cmd *exec.Cmd) string {
	token := generateTaskScopeToken()
	if token == "" || cmd == nil {
		return ""
	}
	envCopy := make([]string, 0, len(cmd.Env)+1)
	envCopy = append(envCopy, cmd.Env...)
	envCopy = append(envCopy, taskScopeEnvKey+"="+token)
	cmd.Env = envCopy
	return token
}

func attachProcessGroup(cmd *exec.Cmd) *platformProcessState {
	pgid := 0
	if cmd.Process != nil {
		pgid = cmd.Process.Pid
	}
	s := &platformProcessState{
		pgid:    pgid,
		tracked: make(map[int]uint64),
	}
	if pgid > 0 {
		s.cgroupDir = tryAttachTaskCgroupV2(pgid)
	}
	return s
}

// tryAttachTaskCgroupV2 optionally creates a per-task cgroup v2 leaf under the
// agent's own cgroup when writable (e.g. systemd Delegate=yes or rootless
// delegated cgroup v2) and moves pid into it. Silently returns "" when not
// delegated or not writable (--user non-root / standard containers), in which
// case PR_SET_CHILD_SUBREAPER + /proc descendant tracking handles cleanup.
func tryAttachTaskCgroupV2(pid int) string {
	if pid <= 0 {
		return ""
	}
	raw, err := os.ReadFile(linuxProcRoot + "/self/cgroup")
	if err != nil {
		return ""
	}
	var relPath string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "0::") {
			relPath = strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			break
		}
	}
	if relPath == "" || strings.Contains(relPath, "..") {
		return ""
	}
	baseDir := filepath.Join("/sys/fs/cgroup", filepath.FromSlash(strings.TrimPrefix(relPath, "/")))
	if _, err := os.Stat(filepath.Join(baseDir, "cgroup.procs")); err != nil {
		return ""
	}
	leafDir := filepath.Join(baseDir, "apis-task-"+strconv.Itoa(pid)+"-"+generateTaskScopeToken())
	if err := os.Mkdir(leafDir, 0o750); err != nil {
		return ""
	}
	if err := os.WriteFile(filepath.Join(leafDir, "cgroup.procs"), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		_ = os.Remove(leafDir)
		return ""
	}
	return leafDir
}

func (s *platformProcessState) readCgroupProcs() []int {
	if s == nil || s.cgroupDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(s.cgroupDir, "cgroup.procs"))
	if err != nil {
		return nil
	}
	myPID := os.Getpid()
	otherManaged := defaultOrphanReaper.SnapshotManagedPIDs(s.pgid)
	var pids []int
	for _, field := range strings.Fields(string(raw)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 1 || pid == myPID || pid == s.pgid {
			continue
		}
		if _, other := otherManaged[pid]; other {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

func (s *platformProcessState) snapshotTracked() map[int]uint64 {
	s.trackedMu.Lock()
	defer s.trackedMu.Unlock()
	if len(s.tracked) == 0 {
		return nil
	}
	cp := make(map[int]uint64, len(s.tracked))
	for k, v := range s.tracked {
		cp[k] = v
	}
	return cp
}

func (s *platformProcessState) recordTracked(descs []linuxProcStat) {
	if len(descs) == 0 {
		return
	}
	s.trackedMu.Lock()
	if s.tracked == nil {
		s.tracked = make(map[int]uint64, len(descs))
	}
	for _, st := range descs {
		if _, exists := s.tracked[st.PID]; !exists {
			s.tracked[st.PID] = st.StartTime
		}
	}
	s.trackedMu.Unlock()
}

func (s *platformProcessState) discoverEscapedDescendants() ([]linuxProcStat, bool) {
	if s == nil || s.pgid <= 0 {
		return nil, true
	}
	otherManaged := defaultOrphanReaper.SnapshotManagedPIDs(s.pgid)
	tracked := s.snapshotTracked()
	descs, ok := discoverTaskDescendants(linuxProcRoot, os.Getpid(), s.pgid, s.taskToken, otherManaged, tracked)
	if ok && len(descs) > 0 {
		s.recordTracked(descs)
	}
	return descs, ok
}

func (s *platformProcessState) signalGraceful(_ *exec.Cmd) error {
	if s == nil || s.pgid <= 0 {
		return nil
	}
	// Discover descendants before signaling so any fast setsid grandchild is
	// captured in tracked (pid, startTime) even if its parent exits immediately.
	descs, _ := s.discoverEscapedDescendants()

	err := syscall.Kill(-s.pgid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		err = nil
	}

	signaled := make(map[int]struct{}, len(descs))
	for _, st := range descs {
		if st.PGRP == s.pgid {
			continue // already signaled via -s.pgid
		}
		if _, done := signaled[st.PID]; done {
			continue
		}
		signaled[st.PID] = struct{}{}
		_ = syscall.Kill(st.PID, syscall.SIGTERM)
	}
	for _, pid := range s.readCgroupProcs() {
		if _, done := signaled[pid]; done {
			continue
		}
		signaled[pid] = struct{}{}
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	return err
}

func (s *platformProcessState) signalForce(_ *exec.Cmd) error {
	if s == nil || s.pgid <= 0 {
		return nil
	}

	// Optional cgroup v2 atomic kill when delegated.
	if s.cgroupDir != "" {
		_ = os.WriteFile(filepath.Join(s.cgroupDir, "cgroup.kill"), []byte("1\n"), 0o600)
	}

	err := syscall.Kill(-s.pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		err = nil
	}

	// Multi-pass fixed-point SIGKILL sweep so any escaped setsid descendant
	// (or newly forked child of one) is terminated cleanly without PID-reuse risk.
	const maxKillPasses = 4
	for pass := 0; pass < maxKillPasses; pass++ {
		descs, ok := s.discoverEscapedDescendants()
		cgPIDs := s.readCgroupProcs()
		if (!ok || len(descs) == 0) && len(cgPIDs) == 0 {
			break
		}
		killedAny := false
		seen := make(map[int]struct{}, len(descs)+len(cgPIDs))
		for _, st := range descs {
			if _, dup := seen[st.PID]; dup {
				continue
			}
			seen[st.PID] = struct{}{}
			if kerr := syscall.Kill(st.PID, syscall.SIGKILL); kerr == nil {
				killedAny = true
			}
		}
		for _, pid := range cgPIDs {
			if _, dup := seen[pid]; dup {
				continue
			}
			seen[pid] = struct{}{}
			if kerr := syscall.Kill(pid, syscall.SIGKILL); kerr == nil {
				killedAny = true
			}
		}
		if !killedAny {
			break
		}
	}
	return err
}

func (s *platformProcessState) cleanup() {
	if s == nil || s.cgroupDir == "" {
		return
	}
	_ = os.Remove(s.cgroupDir)
	s.cgroupDir = ""
}

// waitIDNoReap blocks until pid exits without reaping it (WEXITED|WNOWAIT),
// keeping the process group leader PID/PGID pinned in the kernel process table
// so PID/PGID reuse cannot occur while -pgid termination signals are sent.
func waitIDNoReap(pid int) error {
	if pid <= 0 {
		return nil
	}
	// siginfo_t is 128 bytes on both linux/amd64 and linux/arm64; [16]uint64
	// guarantees 128-byte size and 8-byte alignment.
	var siginfo [16]uint64
	for {
		_, _, errno := syscall.Syscall6(
			syscall.SYS_WAITID,
			uintptr(linuxWaitidPPID),
			uintptr(pid),
			uintptr(unsafe.Pointer(&siginfo[0])),
			uintptr(linuxWaitidWEXITED|linuxWaitidWNOWAIT),
			0, // struct rusage *ru = NULL
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func (s *platformProcessState) waitExit(cmd *exec.Cmd) error {
	if s == nil {
		if cmd != nil {
			return cmd.Wait()
		}
		return nil
	}
	if s.pgid <= 0 {
		err := s.reap(cmd)
		s.leaderExited.Store(true)
		return err
	}
	err := waitIDNoReapFn(s.pgid)
	if err == nil {
		s.leaderExited.Store(true)
		return nil
	}
	// Fall back to blocking cmd.Wait() on any waitid(2) failure (e.g.
	// ENOSYS/EPERM/EACCES under restricted seccomp or EINVAL under emulation)
	// so waitExit never returns prematurely while the leader is still alive.
	reapErr := s.reap(cmd)
	s.leaderExited.Store(true)
	return reapErr
}

func (s *platformProcessState) groupAlive() bool {
	if s == nil || s.pgid <= 0 {
		return false
	}
	if len(s.readCgroupProcs()) > 0 {
		return true
	}
	err := syscall.Kill(-s.pgid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		// If the leader has already been reaped, kill(-pgid, 0) succeeded solely
		// because at least one non-leader descendant is still in the group.
		if s.reaped.Load() {
			return true
		}
		// Leader has not exited yet, so the process group is definitely alive.
		if !s.leaderExited.Load() {
			return true
		}
		// Leader has exited and is pinned as un-reaped zombie (WNOWAIT); check /proc.
		if s.linuxProcGroupHasOtherLiveMember(linuxProcRoot) {
			return true
		}
	}
	// Even when the original PGID is empty, check whether any escaped setsid
	// descendant tracked for this task is still alive (BUG-06).
	if descs, ok := s.discoverEscapedDescendants(); ok && len(descs) > 0 {
		return true
	}
	return false
}

func (s *platformProcessState) linuxProcGroupHasOtherLiveMember(procRoot string) bool {
	pgid := s.pgid
	leaderPID := s.pgid

	// Fast-path: if a live non-leader member was already observed in pgid,
	// re-check its /proc/<pid>/stat in a single read before scanning all of /proc.
	if cached := int(s.lastLivePID.Load()); cached > 0 && cached != leaderPID {
		if data, err := os.ReadFile(procRoot + "/" + strconv.Itoa(cached) + "/stat"); err == nil {
			if statMatchesLivePGID(data, pgid) {
				return true
			}
		}
		s.lastLivePID.Store(0)
	}

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		// /proc unavailable: conservatively report alive so the caller waits
		// out the grace window and sends SIGKILL to -pgid before reaping.
		return true
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == leaderPID {
			continue
		}
		data, err := os.ReadFile(procRoot + "/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		if statMatchesLivePGID(data, pgid) {
			s.lastLivePID.Store(int32(pid))
			return true
		}
	}
	return false
}

// statMatchesLivePGID parses a Linux /proc/<pid>/stat line and reports whether
// the process belongs to pgid and is not already a zombie ('Z') or dead ('X'/'x').
func statMatchesLivePGID(stat []byte, pgid int) bool {
	idx := bytes.LastIndexByte(stat, ')')
	if idx < 0 || idx+1 >= len(stat) {
		return false
	}
	fields := bytes.Fields(stat[idx+1:])
	// fields[0] = state, fields[1] = ppid, fields[2] = pgrp
	if len(fields) < 3 {
		return false
	}
	if len(fields[0]) > 0 {
		switch fields[0][0] {
		case 'Z', 'X', 'x':
			return false
		}
	}
	pgrp, err := strconv.Atoi(string(fields[2]))
	return err == nil && pgrp == pgid
}
