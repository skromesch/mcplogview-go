//go:build !windows

package logs

import (
	"os/exec"
	"syscall"
)

// OwnGroup makes the end of cmd's context end its children, too.
func OwnGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
