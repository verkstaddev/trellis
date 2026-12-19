//go:build !windows

package backend

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcessGroup puts the command in its own process group and makes
// context cancellation kill the whole group, so a timed-out shell cannot leave
// children running.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}
