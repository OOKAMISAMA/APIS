//go:build !linux

package executor

import "os/exec"

func ensurePID1ReaperStarted() {}

func startManagedCmd(cmd *exec.Cmd) (pid int, token uint64, err error) {
	return 0, 0, cmd.Start()
}

func finishManagedPID(int, uint64) {}
