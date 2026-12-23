//go:build unix && !linux

package executor

import (
	"errors"
	"os/exec"
	"syscall"
)

func preparePlatformCmd(*exec.Cmd) string { return "" }

func attachProcessGroup(cmd *exec.Cmd, taskToken string) *platformProcessState {
	pgid := 0
	if cmd.Process != nil {
		pgid = cmd.Process.Pid
	}
	return &platformProcessState{pgid: pgid, taskToken: taskToken}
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

func (s *platformProcessState) cleanupDescendants() {}

func (s *platformProcessState) cleanup() {}

func (s *platformProcessState) waitExit(cmd *exec.Cmd) error {
	if s == nil {
		if cmd != nil {
			return cmd.Wait()
		}
		return nil
	}
	err := s.reap(cmd)
	s.leaderExited.Store(true)
	return err
}

func (s *platformProcessState) groupAlive() bool {
	if s == nil || s.pgid <= 0 {
		return false
	}
	err := syscall.Kill(-s.pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
