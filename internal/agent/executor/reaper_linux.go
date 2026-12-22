//go:build linux

package executor

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
)

const linuxPrSetChildSubreaper = 36 // PR_SET_CHILD_SUBREAPER (Linux 3.4+, arch-independent)

type wait4Func func(pid int, wstatus *syscall.WaitStatus, options int, rusage *syscall.Rusage) (int, error)

// orphanReaper reaps orphaned zombie descendants (state == 'Z', ppid == 1)
// when apis-agent runs as PID 1 inside a Linux container, without ever
// stealing exit statuses from executor-managed direct children or interfering
// with process_linux.go's waitid(P_PID, ..., WNOWAIT) leader pinning.
type orphanReaper struct {
	procRoot string
	getpid   func() int
	wait4    wait4Func

	mu          sync.Mutex
	managedPIDs map[int]uint64 // pid -> monotonic registration token
	nextToken   uint64
	subreaper   atomic.Bool

	startMu   sync.Mutex
	started   bool
	triggerCh chan struct{}
	stopCh    chan struct{}
	doneCh    chan struct{}
}

var defaultOrphanReaper = newOrphanReaper("/proc", os.Getpid, syscall.Wait4)

func newOrphanReaper(procRoot string, getpid func() int, wait4 wait4Func) *orphanReaper {
	if procRoot == "" {
		procRoot = "/proc"
	}
	if getpid == nil {
		getpid = os.Getpid
	}
	if wait4 == nil {
		wait4 = syscall.Wait4
	}
	return &orphanReaper{
		procRoot:    procRoot,
		getpid:      getpid,
		wait4:       wait4,
		managedPIDs: make(map[int]uint64),
		triggerCh:   make(chan struct{}, 1),
	}
}

func ensurePID1ReaperStarted() {
	// BUG-06: Enable PR_SET_CHILD_SUBREAPER (works for non-root --user and
	// standard containers on Linux 3.4+) so setsid/double-fork grandchildren
	// reparent to apis-agent instead of PID 1 and are tracked & reaped cleanly.
	_ = defaultOrphanReaper.EnableSubreaper()
	defaultOrphanReaper.EnsureStarted()
}

// EnableSubreaper enables Linux PR_SET_CHILD_SUBREAPER on the current process
// so orphaned grandchildren reparent to this agent rather than PID 1.
func (r *orphanReaper) EnableSubreaper() bool {
	if r == nil {
		return false
	}
	if r.subreaper.Load() {
		return true
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, uintptr(linuxPrSetChildSubreaper), 1, 0, 0, 0, 0)
	if errno != 0 {
		return false
	}
	r.subreaper.Store(true)
	return true
}

func (r *orphanReaper) isActive() bool {
	return r != nil && (r.getpid() == 1 || r.subreaper.Load())
}

// SnapshotManagedPIDs returns a copy of currently active managed direct-child
// PIDs excluding excludePID so descendant cleanup never touches sibling tasks.
func (r *orphanReaper) SnapshotManagedPIDs(excludePID int) map[int]struct{} {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.managedPIDs) == 0 {
		return nil
	}
	out := make(map[int]struct{}, len(r.managedPIDs))
	for pid := range r.managedPIDs {
		if pid != excludePID {
			out[pid] = struct{}{}
		}
	}
	return out
}

func startManagedCmd(cmd *exec.Cmd) (pid int, token uint64, err error) {
	return defaultOrphanReaper.StartAndRegister(cmd)
}

func finishManagedPID(pid int, token uint64) {
	defaultOrphanReaper.Unregister(pid, token)
}

// EnsureStarted activates the SIGCHLD-driven orphan reaper loop when running
// as PID 1 or after PR_SET_CHILD_SUBREAPER is enabled.
func (r *orphanReaper) EnsureStarted() {
	if !r.isActive() {
		return
	}

	r.startMu.Lock()
	if r.started {
		r.startMu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGCHLD)

	r.stopCh = stopCh
	r.doneCh = doneCh
	r.started = true
	r.startMu.Unlock()

	go r.loop(sigCh, stopCh, doneCh)
}

// Stop gracefully unsubscribes SIGCHLD and waits for the reaper goroutine to exit.
func (r *orphanReaper) Stop() {
	if r == nil {
		return
	}
	r.startMu.Lock()
	if !r.started {
		r.startMu.Unlock()
		return
	}
	stopCh := r.stopCh
	doneCh := r.doneCh
	r.started = false
	r.stopCh = nil
	r.doneCh = nil
	close(stopCh)
	r.startMu.Unlock()

	<-doneCh
}

func (r *orphanReaper) loop(sigCh chan os.Signal, stopCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	defer signal.Stop(sigCh)

	// Reap any orphaned zombies already present at startup.
	r.ReapOnce()

	for {
		select {
		case <-stopCh:
			return
		case <-sigCh:
			r.ReapOnce()
		case <-r.triggerCh:
			r.ReapOnce()
		}
	}
}

// Trigger wakes the background reaper loop without blocking.
func (r *orphanReaper) Trigger() {
	if r == nil {
		return
	}
	select {
	case r.triggerCh <- struct{}{}:
	default:
	}
}

// StartAndRegister starts cmd and atomically records cmd.Process.Pid in
// managedPIDs under r.mu so a short-lived direct child can never be reaped by
// the SIGCHLD orphan reaper before registration completes.
//
// When not running as PID 1, it takes a lock-free fast path directly to cmd.Start().
func (r *orphanReaper) StartAndRegister(cmd *exec.Cmd) (pid int, token uint64, err error) {
	if !r.isActive() {
		return 0, 0, cmd.Start()
	}

	r.mu.Lock()
	err = cmd.Start()
	if err == nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		pid = cmd.Process.Pid
		r.nextToken++
		token = r.nextToken
		r.managedPIDs[pid] = token
	}
	r.mu.Unlock()
	return pid, token, err
}

// Unregister removes pid from managedPIDs (verified by its registration token
// to guard against kernel PID reuse after cmd.Wait) and immediately performs a
// targeted non-blocking orphan reap pass plus an asynchronous trigger.
func (r *orphanReaper) Unregister(pid int, token uint64) {
	if !r.isActive() || pid <= 0 || token == 0 {
		return
	}

	r.mu.Lock()
	if cur, ok := r.managedPIDs[pid]; ok && cur == token {
		delete(r.managedPIDs, pid)
	}
	r.mu.Unlock()

	r.ReapOnce()
	r.Trigger()
}

// ReapOnce scans procRoot under r.mu for zombie processes whose PPid is 1 and
// whose PID is not in managedPIDs, and reaps each one via non-blocking Wait4.
// Holding r.mu across the scan and WNOHANG Wait4 calls prevents any race with
// concurrent StartAndRegister on reused PIDs.
func (r *orphanReaper) ReapOnce() int {
	if !r.isActive() {
		return 0
	}
	myPID := r.getpid()

	r.mu.Lock()
	defer r.mu.Unlock()

	entries, err := os.ReadDir(r.procRoot)
	if err != nil {
		return 0
	}

	reaped := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == myPID {
			continue
		}
		if _, managed := r.managedPIDs[pid]; managed {
			continue
		}
		data, err := os.ReadFile(r.procRoot + "/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		if !statIsOrphanZombie(data, myPID) {
			continue
		}
		if r.reapPIDNonBlockingLocked(pid) {
			reaped++
		}
	}
	return reaped
}

func (r *orphanReaper) reapPIDNonBlockingLocked(pid int) bool {
	const maxEINTRRetries = 8
	for i := 0; i < maxEINTRRetries; i++ {
		wpid, err := r.wait4(pid, nil, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err == nil && wpid == pid
	}
	return false
}

// statIsOrphanZombie parses a Linux /proc/<pid>/stat line using the last ')'
// to safely skip process names containing spaces or parentheses, returning true
// strictly when state == 'Z' and ppid == targetPPID.
func statIsOrphanZombie(stat []byte, targetPPID int) bool {
	idx := bytes.LastIndexByte(stat, ')')
	if idx < 0 || idx+1 >= len(stat) {
		return false
	}
	fields := bytes.Fields(stat[idx+1:])
	// fields[0] = state, fields[1] = ppid
	if len(fields) < 2 {
		return false
	}
	if len(fields[0]) != 1 || fields[0][0] != 'Z' {
		return false
	}
	ppid, err := strconv.Atoi(string(fields[1]))
	return err == nil && ppid == targetPPID
}
