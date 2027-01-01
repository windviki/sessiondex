//go:build windows

package collectors

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

const windowsProcessStillActive = 259

// PIDIsAlive reports whether pid refers to a live OS process on Windows.
func PIDIsAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var exitCode uint32
	if err := windows.GetExitCodeProcess(h, &exitCode); err != nil {
		return false
	}
	return exitCode == windowsProcessStillActive
}

// TryNonBlockingFileLock attempts to acquire a non-blocking exclusive Windows
// file lock (LockFileEx) on lockPath.
func TryNonBlockingFileLock(lockPath string, create bool) (*FileLock, error) {
	if !create {
		if _, err := os.Stat(lockPath); err != nil {
			return nil, err
		}
	}
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(lockPath, flags, 0o644)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrFileLocked
		}
		return nil, err
	}
	var ol windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, ErrFileLocked
		}
		return nil, err
	}
	return &FileLock{file: f}, nil
}

func unlockFileHandle(f *os.File) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(
		windows.Handle(f.Fd()),
		0,
		1,
		0,
		&ol,
	)
}

// IsFileLockHeld reports whether lockPath exists and another process currently
// holds an exclusive lock on it.
func IsFileLockHeld(lockPath string) bool {
	if _, err := os.Stat(lockPath); err != nil {
		return false
	}
	lk, err := TryNonBlockingFileLock(lockPath, false)
	if err == nil && lk != nil {
		_ = lk.Unlock()
		return false
	}
	if errors.Is(err, ErrFileLocked) {
		return true
	}
	_, statErr := os.Stat(lockPath)
	return statErr == nil
}

// CheckOpenFDsForPaths is a no-op on Windows (Windows enforces handle sharing
// locks at the OS level and does not expose `/proc/*/fd`).
func CheckOpenFDsForPaths(_ []string) []OpenFDHolder {
	return nil
}
