//go:build linux

package executor

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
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
	err := syscall.Kill(-s.pgid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		// ESRCH: no process remains in this process group.
		return false
	}
	// If the leader has already been reaped, kill(-pgid, 0) succeeded solely
	// because at least one non-leader descendant is still in the group.
	if s.reaped.Load() {
		return true
	}
	// Leader has not exited yet, so the process group is definitely alive.
	if !s.leaderExited.Load() {
		return true
	}
	// Leader has exited and is intentionally pinned as an un-reaped zombie
	// (WNOWAIT) until all -pgid signals finish. Because Linux kill(-pgid, 0)
	// still succeeds while the un-reaped zombie leader remains in the group,
	// inspect /proc to check whether any other live member remains in pgid.
	return s.linuxProcGroupHasOtherLiveMember(linuxProcRoot)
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
