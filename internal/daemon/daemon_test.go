package daemon

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/config"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	return &config.Config{
		CacheDir:   cacheDir,
		IndexPath:  filepath.Join(cacheDir, "index.sqlite"),
		Host:       "127.0.0.1",
		Port:       8765,
		WebEnabled: true,
	}
}

func TestPathsDisplayHostAndServerURL(t *testing.T) {
	cfg := testConfig(t)
	if got, want := StatePath(cfg), filepath.Join(cfg.CacheDir, "server.json"); got != want {
		t.Fatalf("StatePath=%q, want %q", got, want)
	}
	if got, want := LogPath(cfg), filepath.Join(cfg.CacheDir, "server.log"); got != want {
		t.Fatalf("LogPath=%q, want %q", got, want)
	}

	cases := []struct {
		in   string
		want string
	}{
		{"", "127.0.0.1"},
		{"0.0.0.0", "127.0.0.1"},
		{" 127.0.0.1 ", "127.0.0.1"},
		{"::", "[::1]"},
		{"[::]", "[::1]"},
		{"::1", "[::1]"},
		{"[::1]", "[::1]"},
		{"fe80::1", "[fe80::1]"},
	}
	for _, tc := range cases {
		if got := DisplayHost(tc.in); got != tc.want {
			t.Fatalf("DisplayHost(%q)=%q, want %q", tc.in, got, tc.want)
		}
	}
	if got := ServerURL("0.0.0.0", 9090); got != "http://127.0.0.1:9090/" {
		t.Fatalf("ServerURL=%q", got)
	}
	if got := ServerURL("::", 8765); got != "http://[::1]:8765/" {
		t.Fatalf("ServerURL IPv6=%q", got)
	}
}

func TestPIDAlive(t *testing.T) {
	if !PIDAlive(os.Getpid()) {
		t.Fatalf("expected current PID %d to be alive", os.Getpid())
	}
	if PIDAlive(0) || PIDAlive(-5) {
		t.Fatalf("non-positive PID must not be alive")
	}
}

func TestServerStateWriteReadClear(t *testing.T) {
	cfg := testConfig(t)

	if st := ReadServerState(cfg); st != nil {
		t.Fatalf("expected nil state before write, got %+v", st)
	}

	p, err := WriteServerState(cfg, "127.0.0.1", 9123, true, os.Getpid())
	if err != nil {
		t.Fatalf("WriteServerState: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat server.json: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 perms, got %o", info.Mode().Perm())
		}
	}

	st := ReadServerState(cfg)
	if st == nil || st.PID != os.Getpid() || st.Port != 9123 || !st.WebEnabled {
		t.Fatalf("unexpected read state: %+v", st)
	}

	// Mismatched PID does not remove state file
	ClearServerState(cfg, os.Getpid()+99999)
	if ReadServerState(cfg) == nil {
		t.Fatalf("ClearServerState removed state despite PID mismatch")
	}

	// Matching PID removes state file
	ClearServerState(cfg, os.Getpid())
	if _, err := os.Stat(StatePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("expected server.json to be removed")
	}

	// Corrupt JSON is cleaned up automatically
	if err := os.WriteFile(StatePath(cfg), []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	if st := ReadServerState(cfg); st != nil {
		t.Fatalf("expected nil on corrupt state, got %+v", st)
	}
	if _, err := os.Stat(StatePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("corrupt server.json was not cleaned up")
	}

	// Dead PID state is cleaned up automatically
	deadJSON := `{"pid": 99999999, "host": "127.0.0.1", "port": 8765}`
	if err := os.WriteFile(StatePath(cfg), []byte(deadJSON), 0o600); err != nil {
		t.Fatalf("write dead pid state: %v", err)
	}
	if st := ReadServerState(cfg); st != nil {
		t.Fatalf("expected nil for dead PID, got %+v", st)
	}
	if _, err := os.Stat(StatePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("stale server.json was not cleaned up")
	}
}

func TestProbeHealthBypassesProxyEnv(t *testing.T) {
	// Set broken proxies to verify ProbeHealth ignores proxy env vars (trust_env=False).
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")

	var mode string = "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/health" {
			http.NotFound(w, r)
			return
		}
		switch mode {
		case "ok":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessions":    7,
				"web_enabled": true,
			})
		case "no_sessions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "error":
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	addr := srv.Listener.Addr().(*net.TCPAddr)
	health := ProbeHealth("127.0.0.1", addr.Port, time.Second)
	if health == nil || health["sessions"] != float64(7) {
		t.Fatalf("expected healthy response bypassing proxy, got %+v", health)
	}

	// Status detects unmanaged running server via health probe
	cfg := testConfig(t)
	cfg.Port = addr.Port
	st := Status(cfg, true)
	if !st.Running || st.Managed || !st.Healthy || st.PID != nil {
		t.Fatalf("unexpected unmanaged server status: %+v", st)
	}

	mode = "no_sessions"
	if ProbeHealth("127.0.0.1", addr.Port, time.Second) != nil {
		t.Fatalf("expected nil when sessions key missing")
	}

	mode = "error"
	if ProbeHealth("127.0.0.1", addr.Port, time.Second) != nil {
		t.Fatalf("expected nil on HTTP 500")
	}
}

// TestHelperDaemonProcess is invoked as a subprocess by TestStartDetachedAndStopServer.
func TestHelperDaemonProcess(t *testing.T) {
	mode := os.Getenv("SESSIONDEX_TEST_DAEMON_MODE")
	if mode == "" {
		return
	}
	if mode == "fail" {
		fmt.Fprintln(os.Stderr, "simulated startup crash")
		os.Exit(42)
	}
	port := os.Getenv("SESSIONDEX_TEST_DAEMON_PORT")
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(2)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sessions":    3,
			"web_enabled": false,
		})
	})
	srv := &http.Server{Handler: mux}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		_ = srv.Close()
	}()
	fmt.Fprintln(os.Stdout, "helper daemon listening on 127.0.0.1:"+port)
	_ = srv.Serve(ln)
	os.Exit(0)
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestStartDetachedWaitAndStopServer(t *testing.T) {
	cfg := testConfig(t)
	port := freePort(t)
	cfg.Port = port
	cfg.WebEnabled = false

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Cleanup(func() {
		StopServer(cfg, 3*time.Second)
	})

	webFalse := false
	info, err := StartDetached(cfg, StartOptions{
		Host:        "127.0.0.1",
		Port:        port,
		WebEnabled:  &webFalse,
		WaitTimeout: 5 * time.Second,
		Executable:  exe,
		Args:        []string{"-test.run=^TestHelperDaemonProcess$"},
		Env: []string{
			"SESSIONDEX_TEST_DAEMON_MODE=serve",
			"SESSIONDEX_TEST_DAEMON_PORT=" + strconv.Itoa(port),
		},
	})
	if err != nil {
		t.Fatalf("StartDetached: %v", err)
	}
	if !info.Running || !info.Managed || !info.Healthy || info.PID == nil {
		t.Fatalf("unexpected StartDetached info: %+v", info)
	}
	if info.WebEnabled {
		t.Fatalf("expected WebEnabled=false")
	}

	// Idempotent second call returns the same running server
	info2, err := StartDetached(cfg, StartOptions{
		Host:        "127.0.0.1",
		Port:        port,
		WaitTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("second StartDetached: %v", err)
	}
	if info2.PID == nil || *info2.PID != *info.PID {
		t.Fatalf("expected same PID %d, got %+v", *info.PID, info2)
	}

	// WaitUntilReady succeeds immediately
	if health, err := WaitUntilReady("127.0.0.1", port, time.Second); err != nil || health == nil {
		t.Fatalf("WaitUntilReady failed: %v", err)
	}

	// StopServer terminates process and removes server.json
	ok, msg := StopServer(cfg, 3*time.Second)
	if !ok {
		t.Fatalf("StopServer failed: %s", msg)
	}
	if ReadServerState(cfg) != nil {
		t.Fatalf("expected server state cleared after stop")
	}
	if ProbeHealth("127.0.0.1", port, 300*time.Millisecond) != nil {
		t.Fatalf("expected health probe to fail after stop")
	}

	// Calling StopServer again when stopped returns false
	if ok, _ := StopServer(cfg, time.Second); ok {
		t.Fatalf("expected StopServer=false when already stopped")
	}
}

func TestStartDetachedEarlyExitReportsTail(t *testing.T) {
	cfg := testConfig(t)
	port := freePort(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	_, err = StartDetached(cfg, StartOptions{
		Host:        "127.0.0.1",
		Port:        port,
		WaitTimeout: 5 * time.Second,
		Executable:  exe,
		Args:        []string{"-test.run=^TestHelperDaemonProcess$"},
		Env:         []string{"SESSIONDEX_TEST_DAEMON_MODE=fail"},
	})
	if err == nil {
		t.Fatalf("expected error on early exit")
	}
	if !strings.Contains(err.Error(), "code 42") || !strings.Contains(err.Error(), "simulated startup crash") {
		t.Fatalf("expected exit code 42 and log tail, got: %v", err)
	}
}
