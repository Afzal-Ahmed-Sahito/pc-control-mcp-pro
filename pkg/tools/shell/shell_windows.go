//go:build windows

package shell

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processTree struct {
	mu   sync.Mutex
	job  windows.Handle
	proc *os.Process
}

func configureProcessTree(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func attachProcessTree(cmd *exec.Cmd) *processTree {
	t := &processTree{}
	if cmd == nil || cmd.Process == nil {
		return t
	}
	t.proc = cmd.Process
	pid := uint32(cmd.Process.Pid)

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return t
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return t
	}

	hProc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		_ = windows.CloseHandle(job)
		return t
	}
	assignErr := windows.AssignProcessToJobObject(job, hProc)
	_ = windows.CloseHandle(hProc)
	if assignErr != nil {
		_ = windows.CloseHandle(job)
		return t
	}
	t.job = job
	return t
}

func (t *processTree) Kill() {
	if t == nil {
		return
	}
	t.mu.Lock()
	job := t.job
	t.job = 0
	proc := t.proc
	t.mu.Unlock()

	if job != 0 {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		return
	}
	if proc != nil {
		_ = proc.Kill()
	}
}

func (t *processTree) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	job := t.job
	t.job = 0
	t.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

func resolveSystemShellBinary(name string) string {
	root := strings.TrimSpace(os.Getenv("SystemRoot"))
	if root == "" {
		return name
	}
	var candidate string
	switch strings.ToLower(name) {
	case "powershell.exe":
		candidate = filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	case "cmd.exe":
		candidate = filepath.Join(root, "System32", "cmd.exe")
	default:
		return name
	}
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return name
}
