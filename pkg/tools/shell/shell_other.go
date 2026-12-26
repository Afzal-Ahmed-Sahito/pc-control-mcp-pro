//go:build !windows

package shell

import (
	"os/exec"
	"sync"
	"syscall"
)

type processTree struct {
	mu   sync.Mutex
	pgid int
	cmd  *exec.Cmd
}

func configureProcessTree(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachProcessTree(cmd *exec.Cmd) *processTree {
	t := &processTree{cmd: cmd}
	if cmd != nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		t.pgid = cmd.Process.Pid
	}
	return t
}

func (t *processTree) Kill() {
	if t == nil {
		return
	}
	t.mu.Lock()
	pgid := t.pgid
	cmd := t.cmd
	t.mu.Unlock()

	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (t *processTree) Close() {}

func resolveSystemShellBinary(name string) string {
	return name
}
