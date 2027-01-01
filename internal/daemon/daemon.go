// Package daemon manages the background HTTP/Web/MCP server process lifecycle,
// PID/state file persistence, health probing, and cross-platform detachment.
package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/windviki/sessiondex/internal/config"
)

var tmpSeq atomic.Uint64

// ServerState is the JSON payload persisted in <cache_dir>/server.json.
type ServerState struct {
	PID        int     `json:"pid"`
	Host       string  `json:"host"`
	Port       int     `json:"port"`
	WebEnabled bool    `json:"web_enabled"`
	URL        string  `json:"url"`
	StartedAt  float64 `json:"started_at"`
}

// ServerStatus describes the runtime status of the local sessiondex server.
type ServerStatus struct {
	Running    bool   `json:"running"`
	Managed    bool   `json:"managed"`
	PID        *int   `json:"pid"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	URL        string `json:"url"`
	WebEnabled bool   `json:"web_enabled"`
	Healthy    bool   `json:"healthy"`
	LogPath    string `json:"log_path"`
}

// StartOptions configures StartDetached.
type StartOptions struct {
	Host        string
	Port        int
	WebEnabled  *bool
	NoScan      bool
	WaitTimeout time.Duration // defaults to 8s when <= 0
	Executable  string        // defaults to os.Executable()
	Args        []string      // optional explicit argv override (primarily for tests)
	Env         []string      // optional extra KEY=VALUE entries merged into child env
}

// StatePath returns the path to server.json inside cfg.CacheDir.
func StatePath(cfg *config.Config) string {
	return filepath.Join(cfg.CacheDir, "server.json")
}

// LogPath returns the path to server.log inside cfg.CacheDir.
func LogPath(cfg *config.Config) string {
	return filepath.Join(cfg.CacheDir, "server.log")
}

// DisplayHost normalizes wildcard or IPv6 bind hosts into a connectable URL host.
func DisplayHost(host string) string {
	h := strings.TrimSpace(host)
	if h == "" || h == "0.0.0.0" {
		return "127.0.0.1"
	}
	if h == "::" || h == "[::]" {
		return "[::1]"
	}
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		return "[" + h + "]"
	}
	return h
}

// ServerURL formats the canonical base HTTP URL for host and port.
func ServerURL(host string, port int) string {
	return fmt.Sprintf("http://%s:%d/", DisplayHost(host), port)
}

// ProbeHealth queries GET http://<display_host>:<port>/api/health without using
// any HTTP(S)_PROXY environment variables. Returns the parsed JSON object when
// status is 200 and the payload contains a "sessions" key, or nil otherwise.
func ProbeHealth(host string, port int, timeout time.Duration) map[string]any {
	if timeout <= 0 {
		timeout = time.Second
	}
	url := fmt.Sprintf("http://%s:%d/api/health", DisplayHost(host), port)
	transport := &http.Transport{
		Proxy:             nil, // never consult HTTP_PROXY / HTTPS_PROXY for local daemon probes
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
	resp, err := client.Get(url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil || data == nil {
		return nil
	}
	if _, ok := data["sessions"]; !ok {
		return nil
	}
	return data
}

// WriteServerState atomically writes server.json with pid (defaults to os.Getpid() when <= 0).
func WriteServerState(cfg *config.Config, host string, port int, webEnabled bool, pid int) (string, error) {
	if pid <= 0 {
		pid = os.Getpid()
	}
	path := StatePath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	payload := ServerState{
		PID:        pid,
		Host:       host,
		Port:       port,
		WebEnabled: webEnabled,
		URL:        ServerURL(host, port),
		StartedAt:  float64(time.Now().UnixNano()) / 1e9,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')

	tmpPath := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), tmpSeq.Add(1))
	mode := os.FileMode(0o600)
	if runtime.GOOS == "windows" {
		mode = 0o644
	}
	if err := os.WriteFile(tmpPath, raw, mode); err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(tmpPath, 0o600)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return path, nil
}

// ClearServerState removes server.json. When pid > 0, it only removes the file
// if the recorded PID matches pid (or if the file is unreadable/corrupt).
func ClearServerState(cfg *config.Config, pid int) {
	path := StatePath(cfg)
	if _, err := os.Stat(path); err != nil {
		return
	}
	if pid > 0 {
		if raw, err := os.ReadFile(path); err == nil {
			var cur ServerState
			if json.Unmarshal(raw, &cur) == nil && cur.PID != pid {
				return
			}
		}
	}
	_ = os.Remove(path)
}

// ReadServerState reads server.json and verifies the recorded PID is still alive.
// Stale or corrupt state files are cleaned up automatically and nil is returned.
func ReadServerState(cfg *config.Config) *ServerState {
	path := StatePath(cfg)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st ServerState
	if err := json.Unmarshal(raw, &st); err != nil {
		ClearServerState(cfg, 0)
		return nil
	}
	if st.PID <= 0 || !PIDAlive(st.PID) {
		ClearServerState(cfg, 0)
		return nil
	}
	return &st
}

// Status returns the runtime status of the local HTTP/Web server.
func Status(cfg *config.Config, probe bool) ServerStatus {
	lp := LogPath(cfg)
	st := ReadServerState(cfg)
	if st != nil {
		host := st.Host
		if host == "" {
			host = cfg.Host
		}
		port := st.Port
		if port == 0 {
			port = cfg.Port
		}
		var health map[string]any
		if probe {
			health = ProbeHealth(host, port, 800*time.Millisecond)
		}
		webOn := st.WebEnabled
		if health != nil {
			if wb, ok := health["web_enabled"].(bool); ok {
				webOn = wb
			}
		}
		pid := st.PID
		return ServerStatus{
			Running:    true,
			Managed:    true,
			PID:        &pid,
			Host:       host,
			Port:       port,
			URL:        ServerURL(host, port),
			WebEnabled: webOn,
			Healthy:    health != nil,
			LogPath:    lp,
		}
	}

	if probe {
		health := ProbeHealth(cfg.Host, cfg.Port, 600*time.Millisecond)
		if health != nil {
			webOn := cfg.WebEnabled
			if wb, ok := health["web_enabled"].(bool); ok {
				webOn = wb
			}
			return ServerStatus{
				Running:    true,
				Managed:    false,
				PID:        nil,
				Host:       cfg.Host,
				Port:       cfg.Port,
				URL:        ServerURL(cfg.Host, cfg.Port),
				WebEnabled: webOn,
				Healthy:    true,
				LogPath:    lp,
			}
		}
	}

	return ServerStatus{
		Running:    false,
		Managed:    false,
		PID:        nil,
		Host:       cfg.Host,
		Port:       cfg.Port,
		URL:        ServerURL(cfg.Host, cfg.Port),
		WebEnabled: cfg.WebEnabled,
		Healthy:    false,
		LogPath:    lp,
	}
}

// WaitUntilReady polls /api/health until the server responds or timeout elapses.
func WaitUntilReady(host string, port int, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if health := ProbeHealth(host, port, 500*time.Millisecond); health != nil {
			return health, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for server at %s", ServerURL(host, port))
}

// StartDetached spawns the sessiondex binary detached in the background and
// waits until /api/health responds (or returns early if the child exits).
func StartDetached(cfg *config.Config, opts StartOptions) (ServerStatus, error) {
	host := opts.Host
	if host == "" {
		host = cfg.Host
	}
	port := opts.Port
	if port == 0 {
		port = cfg.Port
	}
	webEnabled := cfg.WebEnabled
	if opts.WebEnabled != nil {
		webEnabled = *opts.WebEnabled
	}
	waitTimeout := opts.WaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = 8 * time.Second
	}

	existing := Status(cfg, true)
	if existing.Running && existing.Port == port {
		return existing, nil
	}

	lp := LogPath(cfg)
	if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
		return ServerStatus{}, err
	}

	exe := opts.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return ServerStatus{}, fmt.Errorf("resolve executable: %w", err)
		}
	}

	var args []string
	if opts.Args != nil {
		args = append([]string(nil), opts.Args...)
	} else {
		webFlag := "--no-web"
		if webEnabled {
			webFlag = "--web"
		}
		args = []string{
			"serve",
			"--host", host,
			"--port", strconv.Itoa(port),
			webFlag,
		}
		if opts.NoScan {
			args = append(args, "--no-scan")
		}
	}

	env := buildChildEnv(cfg, opts.Env)

	logFile, err := os.OpenFile(lp, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return ServerStatus{}, fmt.Errorf("open server log %s: %w", lp, err)
	}

	cmd := exec.Command(exe, args...)
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	configureDetachedCmd(cmd)

	startErr := cmd.Start()
	_ = logFile.Close()
	if startErr != nil {
		return ServerStatus{}, fmt.Errorf("spawn background server: %w", startErr)
	}

	pid := cmd.Process.Pid
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		select {
		case waitErr := <-exitCh:
			code := 0
			if waitErr != nil {
				var exitErr *exec.ExitError
				if errors.As(waitErr, &exitErr) {
					code = exitErr.ExitCode()
				} else {
					code = 1
				}
			}
			tail := tailFile(lp, 1200)
			if tail != "" {
				return ServerStatus{}, fmt.Errorf("background server exited with code %d (see %s):\n%s", code, lp, tail)
			}
			return ServerStatus{}, fmt.Errorf("background server exited with code %d (see %s)", code, lp)
		default:
		}

		if health := ProbeHealth(host, port, 500*time.Millisecond); health != nil {
			if _, err := WriteServerState(cfg, host, port, webEnabled, pid); err != nil {
				return ServerStatus{}, err
			}
			effWeb := webEnabled
			if wb, ok := health["web_enabled"].(bool); ok {
				effWeb = wb
			}
			return ServerStatus{
				Running:    true,
				Managed:    true,
				PID:        &pid,
				Host:       host,
				Port:       port,
				URL:        ServerURL(host, port),
				WebEnabled: effWeb,
				Healthy:    true,
				LogPath:    lp,
			}, nil
		}
		time.Sleep(150 * time.Millisecond)
	}

	tail := tailFile(lp, 1200)
	if tail != "" {
		return ServerStatus{}, fmt.Errorf("timed out waiting for server at %s (pid %d, log: %s):\n%s", ServerURL(host, port), pid, lp, tail)
	}
	return ServerStatus{}, fmt.Errorf("timed out waiting for server at %s (pid %d, log: %s)", ServerURL(host, port), pid, lp)
}

func buildChildEnv(cfg *config.Config, extra []string) []string {
	env := os.Environ()
	hasEnv := func(key string) bool {
		prefix := key + "="
		for _, kv := range env {
			if strings.HasPrefix(kv, prefix) && len(kv) > len(prefix) {
				return true
			}
		}
		return false
	}

	if cfg.ConfigPath != "" && !hasEnv("SESSIONDEX_CONFIG") {
		env = append(env, "SESSIONDEX_CONFIG="+cfg.ConfigPath)
	}
	if !hasEnv("SESSIONDEX_CACHE_DIR") && cfg.CacheDir != config.DefaultCacheDir(config.HomeDir(), "") {
		env = append(env, "SESSIONDEX_CACHE_DIR="+cfg.CacheDir)
	}
	if !hasEnv("SESSIONDEX_INDEX") && cfg.IndexPath != filepath.Join(cfg.CacheDir, "index.sqlite") {
		env = append(env, "SESSIONDEX_INDEX="+cfg.IndexPath)
	}
	env = append(env, extra...)
	return env
}

// StopServer stops a managed background server recorded in server.json.
func StopServer(cfg *config.Config, timeout time.Duration) (bool, string) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	st := ReadServerState(cfg)
	if st == nil {
		return false, "no managed background server is running"
	}
	pid := st.PID
	alreadyGone, err := terminateProcess(pid)
	if alreadyGone {
		ClearServerState(cfg, pid)
		return true, fmt.Sprintf("server (pid %d) already exited", pid)
	}
	if err != nil {
		return false, fmt.Sprintf("failed to stop pid %d: %v", pid, err)
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !PIDAlive(pid) {
			ClearServerState(cfg, pid)
			return true, fmt.Sprintf("stopped server (pid %d)", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}

	killProcess(pid)
	// Give the kernel/reaper a brief window to settle after SIGKILL.
	killDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(killDeadline) && PIDAlive(pid) {
		time.Sleep(25 * time.Millisecond)
	}
	ClearServerState(cfg, pid)
	return true, fmt.Sprintf("killed server (pid %d)", pid)
}

func tailFile(path string, maxBytes int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
	}
	return strings.TrimSpace(string(data))
}
