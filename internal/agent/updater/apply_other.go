//go:build !linux

package updater

import (
	"os/exec"
)

// CheckDiskSpace is unsupported on non-Linux platforms.
func CheckDiskSpace(string, int64) error {
	return ErrUnsupportedOS
}

// AtomicReplace is unsupported on non-Linux platforms.
func AtomicReplace(ReplaceParams) error {
	return ErrUnsupportedOS
}

func syncDir(string) error {
	return nil
}

func configurePreflightCmd(*exec.Cmd) {}

func killPreflightCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
