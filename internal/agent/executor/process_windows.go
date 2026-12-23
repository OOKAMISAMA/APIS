//go:build windows

package executor

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

const (
	createNewProcessGroup               = 0x00000200
	processSetQuota                     = 0x0100
	processTerminate                    = 0x0001
	jobObjectBasicAccountingInformation = 1
	jobObjectExtendedLimitInformation   = 9
	jobObjectLimitKillOnJobClose        = 0x00002000
)

var (
	kernel32DLL                 = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW        = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObject = kernel32DLL.NewProc("SetInformationJobObject")
	procQueryInfoJobObject      = kernel32DLL.NewProc("QueryInformationJobObject")
	procAssignProcessToJob      = kernel32DLL.NewProc("AssignProcessToJobObject")
	procTerminateJobObject      = kernel32DLL.NewProc("TerminateJobObject")
)

type jobObjectBasicLimitInfo struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInfo struct {
	BasicLimitInformation jobObjectBasicLimitInfo
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type jobObjectBasicAccountingInfo struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

type platformProcessState struct {
	mu       sync.Mutex
	job      syscall.Handle
	reapOnce sync.Once
	reapErr  error
}

func (s *platformProcessState) setReaperRegistration(int, uint64) {}

func (s *platformProcessState) cleanupDescendants() {}

func preparePlatformCmd(*exec.Cmd) string { return "" }

func defaultShell() (string, []string) {
	return "cmd.exe", []string{"/C"}
}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNewProcessGroup,
	}
}

// attachProcessGroup assigns the child process to a dedicated Windows Job
// Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so child and
// grandchild processes are terminated atomically as a process tree on Windows.
func attachProcessGroup(cmd *exec.Cmd, _ string) *platformProcessState {
	state := &platformProcessState{}
	if cmd.Process == nil {
		return state
	}

	jobHandle, _, _ := procCreateJobObjectW.Call(0, 0)
	if jobHandle == 0 {
		return state
	}
	job := syscall.Handle(jobHandle)

	info := jobObjectExtendedLimitInfo{
		BasicLimitInformation: jobObjectBasicLimitInfo{
			LimitFlags: jobObjectLimitKillOnJobClose,
		},
	}
	ok, _, _ := procSetInformationJobObject.Call(
		uintptr(job),
		uintptr(jobObjectExtendedLimitInformation),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(job)
		return state
	}

	procHandle, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = syscall.CloseHandle(job)
		return state
	}
	defer func() { _ = syscall.CloseHandle(procHandle) }()

	assigned, _, _ := procAssignProcessToJob.Call(uintptr(job), uintptr(procHandle))
	if assigned == 0 {
		_ = syscall.CloseHandle(job)
		return state
	}

	state.job = job
	return state
}

func (s *platformProcessState) terminateJob(cmd *exec.Cmd) error {
	s.mu.Lock()
	job := s.job
	s.mu.Unlock()

	if job != 0 {
		ok, _, err := procTerminateJobObject.Call(uintptr(job), 1)
		if ok != 0 {
			return nil
		}
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return err
	}
	if cmd != nil && cmd.Process != nil {
		return cmd.Process.Kill()
	}
	return nil
}

func (s *platformProcessState) signalGraceful(cmd *exec.Cmd) error {
	// Windows lacks POSIX SIGTERM for arbitrary non-console subprocess trees;
	// terminate the Job Object immediately so timeout/EXEC_CANCEL tear down the
	// full process tree without leaving orphans.
	return s.terminateJob(cmd)
}

func (s *platformProcessState) signalForce(cmd *exec.Cmd) error {
	return s.terminateJob(cmd)
}

func (s *platformProcessState) groupAlive() bool {
	s.mu.Lock()
	job := s.job
	s.mu.Unlock()

	if job == 0 {
		return false
	}
	var acct jobObjectBasicAccountingInfo
	ok, _, _ := procQueryInfoJobObject.Call(
		uintptr(job),
		uintptr(jobObjectBasicAccountingInformation),
		uintptr(unsafe.Pointer(&acct)),
		unsafe.Sizeof(acct),
		0,
	)
	if ok == 0 {
		return false
	}
	return acct.ActiveProcesses > 0
}

func (s *platformProcessState) waitExit(cmd *exec.Cmd) error {
	return s.reap(cmd)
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
	})
	return s.reapErr
}

func (s *platformProcessState) cleanup() {
	s.mu.Lock()
	job := s.job
	s.job = 0
	s.mu.Unlock()

	if job != 0 {
		_ = syscall.CloseHandle(job)
	}
}

func extractPlatformExitCode(waitErr error) (int, bool) {
	if waitErr == nil {
		return 0, true
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		return -1, false
	}
	return exitErr.ExitCode(), true
}
