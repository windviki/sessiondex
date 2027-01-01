//go:build windows

package daemon

import (
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

const stillActive uint32 = 259

// PIDAlive reports whether a Windows process with the given PID is still running.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil || handle == 0 {
		return false
	}
	defer windows.CloseHandle(handle)

	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == stillActive
}

func configureDetachedCmd(cmd *exec.Cmd) {
	const (
		createNewProcessGroup = 0x00000200
		detachedProcess       = 0x00000008
		createNoWindow        = 0x08000000
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNewProcessGroup | detachedProcess | createNoWindow,
	}
}

func terminateProcess(pid int) (alreadyGone bool, err error) {
	if !PIDAlive(pid) {
		return true, nil
	}
	if err := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run(); err == nil {
		return false, nil
	}
	handle, openErr := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if openErr != nil {
		if !PIDAlive(pid) {
			return true, nil
		}
		return false, openErr
	}
	defer windows.CloseHandle(handle)
	if termErr := windows.TerminateProcess(handle, 1); termErr != nil {
		if !PIDAlive(pid) {
			return true, nil
		}
		return false, termErr
	}
	return false, nil
}

func killProcess(pid int) {
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil || handle == 0 {
		return
	}
	defer windows.CloseHandle(handle)
	_ = windows.TerminateProcess(handle, 1)
}
