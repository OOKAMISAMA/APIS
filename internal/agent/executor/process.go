package executor

import (
	"io"
	"os"
	"os/exec"
	"time"
)

const groupPollInterval = 20 * time.Millisecond

// managedProcess abstracts a started subprocess and its OS-level process group
// (Unix Setpgid process group or Windows Job Object) so timeout/cancel
// escalation logic can be shared and deterministically tested across platforms.
type managedProcess interface {
	// WaitExit blocks until the direct child process exits.
	// On Linux this uses waitid(P_PID, pid, &siginfo, WEXITED|WNOWAIT) so the
	// process group leader PID/PGID remains pinned until Reap is invoked after
	// all -pgid termination signals complete.
	WaitExit() error
	// Reap reaps the direct child process (calling cmd.Wait() strictly once)
	// and returns its wait error. Must be called only after all process-group
	// signals have finished.
	Reap() error
	SignalGraceful() error
	SignalForce() error
	GroupAlive() bool
	ExtractExitCode(waitErr error) (code int, exited bool)
	CleanupDescendants()
	Cleanup()
}

type osProcess struct {
	cmd      *exec.Cmd
	platform *platformProcessState
}

func startOSProcess(shell string, shellArgs []string, command string, env []string, stdout, stderr io.Writer) (managedProcess, error) {
	return startOSProcessWithDir(shell, shellArgs, command, "", env, stdout, stderr)
}

func startOSProcessWithDir(shell string, shellArgs []string, command string, workDir string, env []string, stdout, stderr io.Writer) (managedProcess, error) {
	args := make([]string, 0, len(shellArgs)+1)
	args = append(args, shellArgs...)
	args = append(args, command)

	cmd := exec.Command(shell, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	// Explicitly bind stdin to the null device (/dev/null on Unix, NUL on Windows)
	// so interactive commands immediately observe EOF instead of hanging.
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = env

	taskToken := preparePlatformCmd(cmd)
	configureProcessGroup(cmd)

	regPID, regToken, err := startManagedCmd(cmd)
	if err != nil {
		return nil, err
	}

	state := attachProcessGroup(cmd, taskToken)
	state.setReaperRegistration(regPID, regToken)
	return &osProcess{
		cmd:      cmd,
		platform: state,
	}, nil
}

func (p *osProcess) WaitExit() error {
	return p.platform.waitExit(p.cmd)
}

func (p *osProcess) Reap() error {
	return p.platform.reap(p.cmd)
}

func (p *osProcess) SignalGraceful() error {
	return p.platform.signalGraceful(p.cmd)
}

func (p *osProcess) SignalForce() error {
	return p.platform.signalForce(p.cmd)
}

func (p *osProcess) GroupAlive() bool {
	return p.platform.groupAlive()
}

func (p *osProcess) ExtractExitCode(waitErr error) (int, bool) {
	return extractPlatformExitCode(waitErr)
}

func (p *osProcess) CleanupDescendants() {
	p.platform.cleanupDescendants()
}

func (p *osProcess) Cleanup() {
	p.platform.cleanup()
}

// terminateProcessGroup executes the two-phase process-group kill sequence:
//  1. Send graceful termination signal (SIGTERM to -pgid on Unix).
//  2. Wait up to killGracePeriod (default 5s) for both the direct child to exit
//     (exitDone) AND all descendants in the process group to exit.
//  3. If either the direct child or any descendant is still alive when the
//     grace period expires, send forced termination (SIGKILL to -pgid on Unix)
//     and wait until the direct child has exited and the process group drains.
//  4. Strictly after all -pgid signals have completed, call proc.Reap() once
//     (cmd.Wait()) so Linux keeps the leader PID/PGID pinned via waitid(WNOWAIT)
//     throughout the signal sequence and never leaves a zombie process behind.
func terminateProcessGroup(
	proc managedProcess,
	exitDone <-chan struct{},
	alreadyExited bool,
	killGracePeriod time.Duration,
) (waitErr error, forcedKill bool) {
	_ = proc.SignalGraceful()

	graceTimer := time.NewTimer(killGracePeriod)
	defer graceTimer.Stop()

	// Phase 1: Wait for the direct child to exit (without reaping on Linux so
	// its PID/PGID stays pinned against kernel PID reuse).
	if !alreadyExited {
		select {
		case <-exitDone:
			alreadyExited = true
		case <-graceTimer.C:
			forcedKill = true
			_ = proc.SignalForce()
			<-exitDone
			alreadyExited = true
		}
	}

	// Phase 2: The direct child has exited, but grandchildren in the same
	// process group may have ignored SIGTERM and survived. Wait within the
	// remaining grace window for them to exit; escalate to SIGKILL if they do not.
	if proc.GroupAlive() {
		if forcedKill {
			// Re-send force kill once in case a descendant forked right around the
			// first signal, then briefly poll for kernel teardown.
			_ = proc.SignalForce()
			waitForGroupExit(proc, time.Second)
		} else {
			pollTicker := time.NewTicker(groupPollInterval)
			defer pollTicker.Stop()

		waitLoop:
			for proc.GroupAlive() {
				select {
				case <-graceTimer.C:
					forcedKill = true
					_ = proc.SignalForce()
					waitForGroupExit(proc, time.Second)
					break waitLoop
				case <-pollTicker.C:
				}
			}
		}
	}

	// Phase 3: All -pgid signals are complete; reap the direct child strictly once.
	waitErr = proc.Reap()
	return waitErr, forcedKill
}

func waitForGroupExit(proc managedProcess, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	for proc.GroupAlive() && time.Now().Before(deadline) {
		time.Sleep(groupPollInterval)
	}
}

func createPipes() (outR, outW, errR, errW *os.File, err error) {
	outR, outW, err = os.Pipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	errR, errW, err = os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return nil, nil, nil, nil, err
	}
	return outR, outW, errR, errW, nil
}
