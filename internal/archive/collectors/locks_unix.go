//go:build unix

package collectors

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// PIDIsAlive reports whether pid refers to a live, non-zombie OS process.
func PIDIsAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return false
	}
	if err != nil && !errors.Is(err, unix.EPERM) {
		return false
	}
	// Ignore Linux zombies so dead un-reaped children don't wedge archiving.
	if runtime.GOOS == "linux" {
		if raw, rerr := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); rerr == nil {
			text := string(raw)
			if rparen := strings.LastIndexByte(text, ')'); rparen != -1 && rparen+2 < len(text) {
				fields := strings.Fields(text[rparen+2:])
				if len(fields) > 0 && fields[0] == "Z" {
					return false
				}
			}
		}
	}
	return true
}

// TryNonBlockingFileLock attempts to acquire a non-blocking exclusive OS flock
// on lockPath.
//
// When create is false and lockPath does not exist, returns (nil, os.ErrNotExist).
// When another process holds the lock, returns (nil, ErrFileLocked).
// On success, returns an open *FileLock that the caller MUST release via Unlock().
func TryNonBlockingFileLock(lockPath string, create bool) (*FileLock, error) {
	if !create {
		if _, err := os.Stat(lockPath); err != nil {
			return nil, err
		}
	}
	var f *os.File
	var err error
	if create {
		f, err = os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	} else {
		f, err = os.OpenFile(lockPath, os.O_RDWR, 0)
		if errors.Is(err, os.ErrPermission) {
			f, err = os.Open(lockPath)
		}
	}
	if err != nil {
		return nil, err
	}

	fd := int(f.Fd())
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrFileLocked
		}
		return nil, err
	}
	return &FileLock{file: f}, nil
}

func unlockFileHandle(f *os.File) error {
	fd := int(f.Fd())
	for {
		err := unix.Flock(fd, unix.LOCK_UN)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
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
	// If locking failed for another reason, conservatively check if the file still exists.
	_, statErr := os.Stat(lockPath)
	return statErr == nil
}

type devIno struct {
	dev uint64
	ino uint64
}

// CheckOpenFDsForPaths inspects OTHER live OS processes holding any of paths open.
// On Linux it scans `/proc/*/fd`; on other Unix platforms (e.g. macOS) it falls
// back to `lsof -F pc -- <paths>`.
func CheckOpenFDsForPaths(paths []string) []OpenFDHolder {
	if len(paths) == 0 {
		return nil
	}
	if runtime.GOOS == "linux" {
		return checkOpenFDsProcLinux(paths)
	}
	return checkOpenFDsLsof(paths)
}

func checkOpenFDsProcLinux(paths []string) []OpenFDHolder {
	targets := make(map[string]struct{}, len(paths))
	targetInodes := make(map[devIno]struct{}, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		resolved := p
		if abs, err := filepath.Abs(p); err == nil {
			resolved = abs
		}
		if eval, err := filepath.EvalSymlinks(resolved); err == nil {
			resolved = eval
		}
		var st unix.Stat_t
		if err := unix.Stat(resolved, &st); err != nil {
			continue
		}
		targets[resolved] = struct{}{}
		targetInodes[devIno{dev: uint64(st.Dev), ino: uint64(st.Ino)}] = struct{}{}
	}
	if len(targets) == 0 && len(targetInodes) == 0 {
		return nil
	}

	myPID := os.Getpid()
	procEntries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}

	var holders []OpenFDHolder
	seenPIDs := make(map[int]struct{})
	for _, entry := range procEntries {
		name := entry.Name()
		if !isAllASCIIDigits(name) {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 || pid == myPID {
			continue
		}
		if _, dup := seenPIDs[pid]; dup {
			continue
		}
		fdDir := filepath.Join("/proc", name, "fd")
		fdEntries, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		matched := false
		for _, fdEnt := range fdEntries {
			fdPath := filepath.Join(fdDir, fdEnt.Name())
			linkTarget, err := os.Readlink(fdPath)
			if err != nil {
				continue
			}
			cleanTarget := strings.TrimSuffix(linkTarget, " (deleted)")
			if _, ok := targets[cleanTarget]; ok {
				matched = true
				break
			}
			if len(targetInodes) > 0 {
				var fst unix.Stat_t
				if err := unix.Stat(fdPath, &fst); err == nil {
					if _, ok := targetInodes[devIno{dev: uint64(fst.Dev), ino: uint64(fst.Ino)}]; ok {
						matched = true
						break
					}
				}
			}
		}
		if matched {
			seenPIDs[pid] = struct{}{}
			commBytes, _ := os.ReadFile(filepath.Join("/proc", name, "comm"))
			holders = append(holders, OpenFDHolder{
				PID:  pid,
				Comm: strings.TrimSpace(string(commBytes)),
			})
		}
	}
	return holders
}

func checkOpenFDsLsof(paths []string) []OpenFDHolder {
	existing := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			existing = append(existing, p)
		}
	}
	if len(existing) == 0 {
		return nil
	}
	lsofBin, err := exec.LookPath("lsof")
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := append([]string{"-F", "pc", "--"}, existing...)
	out, err := exec.CommandContext(ctx, lsofBin, args...).Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	myPID := os.Getpid()
	seen := make(map[int]bool)
	var holders []OpenFDHolder
	curPID := 0
	curComm := ""
	flush := func() {
		if curPID > 0 && curPID != myPID && !seen[curPID] {
			seen[curPID] = true
			holders = append(holders, OpenFDHolder{PID: curPID, Comm: curComm})
		}
		curPID = 0
		curComm = ""
	}
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			flush()
			if pid, perr := strconv.Atoi(line[1:]); perr == nil {
				curPID = pid
			}
		case 'c':
			curComm = line[1:]
		}
	}
	flush()
	return holders
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
