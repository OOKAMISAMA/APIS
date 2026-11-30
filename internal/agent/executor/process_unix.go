//go:build unix

package executor

import (
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
)

type platformProcessState struct {
	pgid         int
	managedPID   int
	reaperToken  uint64
	leaderExited atomic.Bool
	lastLivePID  atomic.Int32
	reapOnce     sync.Once
	reapErr      error
	reaped       atomic.Bool
}

func (s *platformProcessState) setReaperRegistration(pid int, token uint64) {
	if s == nil {
		return
	}
	s.managedPID = pid
	s.reaperToken = token
}

func defaultShell() (string, []string) {
	return "/bin/sh", []string{"-c"}
}

// configureProcessGroup isolates the subprocess and all its descendants into a
// dedicated POSIX process group (PGID == child PID) so timeout/cancel signals
// target the entire tree via negative PGID (-pgid).
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func attachProcessGroup(cmd *exec.Cmd) *platformProcessState {
	pgid := 0
	if cmd.Process != nil {
		pgid = cmd.Process.Pid
	}
	return &platformProcessState{pgid: pgid}
}

func (s *platformProcessState) signalGraceful(_ *exec.Cmd) error {
	if s == nil || s.pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-s.pgid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (s *platformProcessState) signalForce(_ *exec.Cmd) error {
	if s == nil || s.pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-s.pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (s *platformProcessState) reap(cmd *exec.Cmd) error {
	if s == nil {
		if cmd != nil {
			return cmd.Wait()
		}
		return nil
	}
	s.reapOnce.Do(func() {
		if cmd != nil {
			s.reapErr = cmd.Wait()
		}
		s.reaped.Store(true)
		pid := s.managedPID
		if pid <= 0 && cmd != nil && cmd.Process != nil {
			pid = cmd.Process.Pid
		}
		if pid > 0 && s.reaperToken != 0 {
			finishManagedPID(pid, s.reaperToken)
		}
	})
	return s.reapErr
}

func (s *platformProcessState) cleanup() {}

func extractPlatformExitCode(waitErr error) (int, bool) {
	if waitErr == nil {
		return 0, true
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		return -1, false
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
		if status.Signaled() {
			return 128 + int(status.Signal()), true
		}
		return status.ExitStatus(), true
	}
	return exitErr.ExitCode(), true
}
