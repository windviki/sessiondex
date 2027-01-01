//go:build !windows

package daemon

import (
	"errors"
	"os/exec"
	"syscall"
)

// PIDAlive reports whether a process with the given PID currently exists.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

func configureDetachedCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}

func terminateProcess(pid int) (alreadyGone bool, err error) {
	err = syscall.Kill(pid, syscall.SIGTERM)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	return false, err
}

func killProcess(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
