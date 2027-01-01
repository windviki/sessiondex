package daemon_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
)

func TestDaemonParityEdgeCases(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		CacheDir:   filepath.Join(dir, "cache"),
		IndexPath:  filepath.Join(dir, "cache", "index.sqlite"),
		ConfigPath: filepath.Join(dir, "config.toml"),
		Host:       "127.0.0.1",
		Port:       18991,
		WebEnabled: true,
	}

	// 1. DisplayHost & ServerURL edge cases
	cases := map[string]string{
		"":         "127.0.0.1",
		"0.0.0.0":  "127.0.0.1",
		"::":       "[::1]",
		"[::]":     "[::1]",
		"::1":      "[::1]",
		"[::1]":    "[::1]",
		"2001:db8": "[2001:db8]",
		"myhost":   "myhost",
	}
	for in, want := range cases {
		if got := daemon.DisplayHost(in); got != want {
			t.Fatalf("DisplayHost(%q) = %q, want %q", in, got, want)
		}
	}

	// 2. ProbeHealth rejects non-200, invalid JSON, and JSON missing "sessions"
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("mode") {
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer badSrv.Close()
	hHost, hPortStr, _ := net.SplitHostPort(badSrv.Listener.Addr().String())
	hPort, _ := strconv.Atoi(hPortStr)
	if h := daemon.ProbeHealth(hHost, hPort, 500*time.Millisecond); h != nil {
		t.Fatalf("expected nil health for 503, got %v", h)
	}

	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`)) // missing "sessions"
	}))
	defer badJSONSrv.Close()
	jHost, jPortStr, _ := net.SplitHostPort(badJSONSrv.Listener.Addr().String())
	jPort, _ := strconv.Atoi(jPortStr)
	if h := daemon.ProbeHealth(jHost, jPort, 500*time.Millisecond); h != nil {
		t.Fatalf("expected nil health when sessions key missing, got %v", h)
	}

	// 3. Unmanaged healthy server detection via Status(cfg, probe=true)
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessions":    3,
				"web_enabled": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer okSrv.Close()
	okHost, okPortStr, _ := net.SplitHostPort(okSrv.Listener.Addr().String())
	okPort, _ := strconv.Atoi(okPortStr)

	unmanagedCfg := &config.Config{
		CacheDir:   filepath.Join(dir, "cache-unmanaged"),
		IndexPath:  filepath.Join(dir, "cache-unmanaged", "index.sqlite"),
		Host:       okHost,
		Port:       okPort,
		WebEnabled: true,
	}
	st := daemon.Status(unmanagedCfg, true)
	if !st.Running || st.Managed || !st.Healthy || st.WebEnabled || st.PID != nil {
		t.Fatalf("unexpected unmanaged Status: %+v", st)
	}

	// StartDetached returns existing running server idempotently when port matches
	reused, err := daemon.StartDetached(unmanagedCfg, daemon.StartOptions{
		Host: okHost,
		Port: okPort,
	})
	if err != nil {
		t.Fatalf("StartDetached reuse failed: %v", err)
	}
	if !reused.Running || reused.Port != okPort {
		t.Fatalf("unexpected reused server status: %+v", reused)
	}

	// WaitUntilReady succeeds on healthy server and times out on closed port
	health, err := daemon.WaitUntilReady(okHost, okPort, time.Second)
	if err != nil || health == nil {
		t.Fatalf("WaitUntilReady healthy failed: %v", err)
	}
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := deadLn.Addr().(*net.TCPAddr).Port
	_ = deadLn.Close()
	if _, err := daemon.WaitUntilReady("127.0.0.1", deadPort, 200*time.Millisecond); err == nil {
		t.Fatal("expected WaitUntilReady timeout on closed port")
	}

	// 4. Corrupt server.json gets cleaned up automatically by ReadServerState
	if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daemon.StatePath(cfg), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := daemon.ReadServerState(cfg); got != nil {
		t.Fatalf("expected nil for corrupt server.json, got %+v", got)
	}
	if _, err := os.Stat(daemon.StatePath(cfg)); !os.IsNotExist(err) {
		t.Fatal("corrupt server.json should be cleaned up")
	}

	// 5. StopServer when no server is running
	ok, msg := daemon.StopServer(cfg, 500*time.Millisecond)
	if ok || !strings.Contains(msg, "no managed") {
		t.Fatalf("expected StopServer false on idle, got ok=%v msg=%q", ok, msg)
	}

	// 6. Managed status with live PID (self) & probe=false vs probe=true on dead port
	cfgDead := &config.Config{
		CacheDir:   filepath.Join(dir, "cache-self"),
		IndexPath:  filepath.Join(dir, "cache-self", "index.sqlite"),
		Host:       "127.0.0.1",
		Port:       deadPort,
		WebEnabled: true,
	}
	if _, err := daemon.WriteServerState(cfgDead, "127.0.0.1", deadPort, true, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	stNoProbe := daemon.Status(cfgDead, false)
	if !stNoProbe.Running || !stNoProbe.Managed || stNoProbe.Healthy {
		t.Fatalf("unexpected managed no-probe Status: %+v", stNoProbe)
	}
	// ClearServerState with wrong PID does NOT delete file
	daemon.ClearServerState(cfgDead, os.Getpid()+12345)
	if _, err := os.Stat(daemon.StatePath(cfgDead)); err != nil {
		t.Fatal("ClearServerState deleted state file despite PID mismatch")
	}
	// ClearServerState with matching PID deletes file
	daemon.ClearServerState(cfgDead, os.Getpid())
	if _, err := os.Stat(daemon.StatePath(cfgDead)); !os.IsNotExist(err) {
		t.Fatal("ClearServerState failed to remove matching PID state file")
	}
}
