//go:build windows

package backend

import (
	"os/exec"
	"time"
)

// configureProcessGroup arranges for a cancelled command to be killed. Windows
// does not have POSIX process groups here, so the default kill is used with a
// short wait delay for pipes held open by children.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}
