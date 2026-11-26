//go:build unix && !linux

package executor

import (
	"errors"
	"os/exec"
	"syscall"
)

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
