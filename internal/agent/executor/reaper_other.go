//go:build !linux

package executor

import "os/exec"

func ensurePID1ReaperStarted() {}

func startManagedCmd(cmd *exec.Cmd) (pid int, token uint64, err error) {
	return 0, 0, cmd.Start()
}

func finishManagedPID(int, uint64) {}

// StartProtectedSubprocess starts cmd directly on non-Linux platforms where
// PR_SET_CHILD_SUBREAPER is not used.
func StartProtectedSubprocess(cmd *exec.Cmd) (release func(), err error) {
	if err := cmd.Start(); err != nil {
		return func() {}, err
	}
	return func() {}, nil
}
