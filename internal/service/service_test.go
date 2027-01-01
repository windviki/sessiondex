package service

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
)

func setupIsolatedServiceEnv(t *testing.T) (home string, cfgFile string, cfg *config.Config) {
	t.Helper()
	for _, k := range []string{
		"SESSIONDEX_FAKE_HOME",
		"SESSIONDEX_CONFIG",
		"SESSIONDEX_HOST",
		"SESSIONDEX_PORT",
		"SESSIONDEX_WEB",
		"SESSIONDEX_AUTOSTART",
		"SESSIONDEX_CACHE_DIR",
		"SESSIONDEX_INDEX",
		"SESSIONDEX_NO_SERVICE_SYNC",
		"XDG_CONFIG_HOME",
		"APPDATA",
		"LOCALAPPDATA",
	} {
		t.Setenv(k, "")
	}
	tmp := t.TempDir()
	home = filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	cfgFile = filepath.Join(tmp, "config.toml")
	t.Setenv("SESSIONDEX_FAKE_HOME", home)
	t.Setenv("SESSIONDEX_CONFIG", cfgFile)
	var err error
	cfg, err = config.Load(cfgFile)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return home, cfgFile, cfg
}

func TestShouldAutoInstall(t *testing.T) {
	_, _, cfg := setupIsolatedServiceEnv(t)

	// Isolated test home + autostart=true -> true
	if !ShouldAutoInstall(cfg) {
		t.Fatalf("expected ShouldAutoInstall=true under SESSIONDEX_FAKE_HOME")
	}

	// autostart=false -> false
	off := cfg.Clone()
	off.Autostart = false
	if ShouldAutoInstall(off) {
		t.Fatalf("expected ShouldAutoInstall=false when Autostart=false")
	}

	// SESSIONDEX_NO_SERVICE_SYNC -> false
	t.Setenv("SESSIONDEX_NO_SERVICE_SYNC", "1")
	if ShouldAutoInstall(cfg) {
		t.Fatalf("expected ShouldAutoInstall=false when SESSIONDEX_NO_SERVICE_SYNC=1")
	}
	t.Setenv("SESSIONDEX_NO_SERVICE_SYNC", "")

	// Running under `go test` WITHOUT SESSIONDEX_FAKE_HOME must NOT pollute real home
	t.Setenv("SESSIONDEX_FAKE_HOME", "")
	if ShouldAutoInstall(cfg) {
		t.Fatalf("expected ShouldAutoInstall=false during unisolated go test")
	}
}

func TestServiceCommandDirectBinaryAndCustomConfig(t *testing.T) {
	home, cfgFile, cfg := setupIsolatedServiceEnv(t)

	// Explicit non-default SESSIONDEX_CONFIG appends --config
	cmd := ServiceCommand(cfg, Options{
		Platform:   "linux",
		Home:       home,
		Executable: "/usr/local/bin/sessiondex",
	})
	want := []string{"/usr/local/bin/sessiondex", "serve", "--log-to-file", "--config", cfgFile}
	if !reflect.DeepEqual(cmd, want) {
		t.Fatalf("ServiceCommand=%v, want %v", cmd, want)
	}

	// Default config path omits --config
	defaultPath := filepath.Join(config.DefaultConfigDir(home, "linux"), "config.toml")
	t.Setenv("SESSIONDEX_CONFIG", "")
	cfgDef := cfg.Clone()
	cfgDef.ConfigPath = defaultPath
	cmdDef := ServiceCommand(cfgDef, Options{
		Platform:   "linux",
		Home:       home,
		Executable: "/usr/local/bin/sessiondex",
	})
	wantDef := []string{"/usr/local/bin/sessiondex", "serve", "--log-to-file"}
	if !reflect.DeepEqual(cmdDef, wantDef) {
		t.Fatalf("ServiceCommand(default)=%v, want %v", cmdDef, wantDef)
	}
}

func TestLinuxSystemdAndXDGAutostart(t *testing.T) {
	home, _, cfg := setupIsolatedServiceEnv(t)

	// 1. Linux systemd (isolated -> symlink fallback without calling host systemctl)
	systemdOpts := Options{
		Platform:             "linux",
		Home:                 home,
		Executable:           "/opt/my venv/bin/sessiondex",
		HasSystemctl:         func() bool { return true },
		SystemdUserAvailable: func() bool { return false },
	}
	unitText := RenderSystemdUnit(cfg, systemdOpts)
	if !strings.Contains(unitText, `"/opt/my venv/bin/sessiondex" serve --log-to-file`) {
		t.Fatalf("unexpected ExecStart in unit:\n%s", unitText)
	}
	if !strings.Contains(unitText, "WantedBy=default.target") || !strings.Contains(unitText, "Restart=on-failure") {
		t.Fatalf("missing expected systemd directives:\n%s", unitText)
	}

	inst, err := Install(cfg, systemdOpts)
	if err != nil {
		t.Fatalf("Install(systemd): %v", err)
	}
	if inst.Backend != "systemd" || !inst.Installed || inst.Action != "installed" {
		t.Fatalf("unexpected install result: %+v", inst)
	}
	if !isFile(SystemdUnitPath(home)) {
		t.Fatalf("unit file missing at %s", SystemdUnitPath(home))
	}
	if !pathOrSymlinkExists(SystemdWantsPath(home)) {
		t.Fatalf("wants symlink missing at %s", SystemdWantsPath(home))
	}

	st := AutostartStatus(cfg, systemdOpts)
	if !st.Installed {
		t.Fatalf("expected Installed=true, got %+v", st)
	}

	un := Uninstall(cfg, systemdOpts)
	if un.Installed || un.Removed == nil || !*un.Removed {
		t.Fatalf("unexpected uninstall result: %+v", un)
	}
	if pathOrSymlinkExists(SystemdUnitPath(home)) || pathOrSymlinkExists(SystemdWantsPath(home)) {
		t.Fatalf("systemd files not removed")
	}

	// 2. Linux non-systemd fallback -> XDG desktop autostart
	xdgOpts := Options{
		Platform:     "linux",
		Home:         home,
		Executable:   "/usr/local/bin/sessiondex",
		HasSystemctl: func() bool { return false },
	}
	instXDG, err := Install(cfg, xdgOpts)
	if err != nil {
		t.Fatalf("Install(xdg): %v", err)
	}
	if instXDG.Backend != "xdg-autostart" || !instXDG.Installed {
		t.Fatalf("unexpected XDG install: %+v", instXDG)
	}
	deskPath := XDGAutostartPath(home)
	raw, err := os.ReadFile(deskPath)
	if err != nil {
		t.Fatalf("read desktop entry: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, "[Desktop Entry]") || !strings.Contains(content, "X-GNOME-Autostart-enabled=true") {
		t.Fatalf("unexpected .desktop content:\n%s", content)
	}

	unXDG := Uninstall(cfg, xdgOpts)
	if unXDG.Installed || pathOrSymlinkExists(deskPath) {
		t.Fatalf("XDG entry not removed: %+v", unXDG)
	}
}

func TestLinuxSystemdLiveManagerCommandsMocked(t *testing.T) {
	home, _, cfg := setupIsolatedServiceEnv(t)
	var calls [][]string

	opts := Options{
		Platform:             "linux",
		Home:                 home,
		Executable:           "/usr/local/bin/sessiondex",
		HasSystemctl:         func() bool { return true },
		SystemdUserAvailable: func() bool { return true },
		RunCmd: func(args []string, timeout time.Duration) CmdResult {
			cp := append([]string(nil), args...)
			calls = append(calls, cp)
			return CmdResult{ReturnCode: 0, Stdout: "enabled\n"}
		},
	}

	hasCall := func(want []string) bool {
		for _, c := range calls {
			if reflect.DeepEqual(c, want) {
				return true
			}
		}
		return false
	}

	res, err := Install(cfg, opts)
	if err != nil || !res.Installed {
		t.Fatalf("Install(live mocked): %+v err=%v", res, err)
	}
	if !hasCall([]string{"systemctl", "--user", "daemon-reload"}) {
		t.Fatalf("missing daemon-reload in %v", calls)
	}
	if !hasCall([]string{"systemctl", "--user", "enable", SystemdUnitName}) {
		t.Fatalf("missing enable in %v", calls)
	}

	calls = nil
	un := Uninstall(cfg, opts)
	if un.Installed {
		t.Fatalf("expected Installed=false after uninstall: %+v", un)
	}
	if !hasCall([]string{"systemctl", "--user", "disable", SystemdUnitName}) {
		t.Fatalf("missing disable in %v", calls)
	}
	for _, c := range calls {
		for _, arg := range c {
			if arg == "--now" {
				t.Fatalf("--now must NOT be passed when Stop=false: %v", c)
			}
		}
	}
}

func TestMacOSLaunchdPlistAndLifecycle(t *testing.T) {
	home, _, cfg := setupIsolatedServiceEnv(t)

	darwinOpts := Options{
		Platform:   "darwin",
		Home:       home,
		Executable: "/Users/me/bin/sessiondex & friends",
	}
	rawPlist := RenderLaunchdPlist(cfg, darwinOpts)

	// Verify well-formed XML parsing
	dec := xml.NewDecoder(strings.NewReader(string(rawPlist)))
	for {
		_, err := dec.Token()
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			t.Fatalf("invalid plist XML: %v\n%s", err, string(rawPlist))
		}
	}
	plistStr := string(rawPlist)
	for _, needle := range []string{
		"<key>Label</key>",
		"<string>com.sessiondex.server</string>",
		"<key>RunAtLoad</key>",
		"<true/>",
		"<key>SuccessfulExit</key>",
		"<false/>",
		"<string>/Users/me/bin/sessiondex &amp; friends</string>",
		"<string>serve</string>",
		"<string>--log-to-file</string>",
		"server.log</string>",
	} {
		if !strings.Contains(plistStr, needle) {
			t.Fatalf("plist missing %q:\n%s", needle, plistStr)
		}
	}

	inst, err := Install(cfg, darwinOpts)
	if err != nil {
		t.Fatalf("Install(darwin): %v", err)
	}
	if inst.Backend != "launchd" || !inst.Installed {
		t.Fatalf("unexpected darwin install: %+v", inst)
	}
	plistFile := LaunchdPlistPath(home)
	if !isFile(plistFile) {
		t.Fatalf("plist missing at %s", plistFile)
	}

	un := Uninstall(cfg, darwinOpts)
	if un.Installed || un.Removed == nil || !*un.Removed || isFile(plistFile) {
		t.Fatalf("darwin uninstall failed: %+v", un)
	}
}

type mockWinReg struct {
	store     map[string]string
	failWrite bool
}

func (m *mockWinReg) Supported(platform string) bool { return platform == "win32" }
func (m *mockWinReg) Get() (string, bool) {
	v, ok := m.store[WindowsValueName]
	return v, ok
}
func (m *mockWinReg) Set(commandLine string) error {
	if m.failWrite {
		return errors.New("access denied")
	}
	m.store[WindowsValueName] = commandLine
	return nil
}
func (m *mockWinReg) Delete() bool {
	if _, ok := m.store[WindowsValueName]; ok {
		delete(m.store, WindowsValueName)
		return true
	}
	return false
}

func TestWindowsAutostartStartupAndMockedRegistry(t *testing.T) {
	home, _, cfg := setupIsolatedServiceEnv(t)

	// 1. Isolated home / non-Windows uses Startup folder .cmd launcher
	winOpts := Options{
		Platform:   "win32",
		Home:       home,
		Executable: `C:\Program Files\sessiondex\sessiondex.exe`,
	}
	inst, err := Install(cfg, winOpts)
	if err != nil {
		t.Fatalf("Install(win32 startup): %v", err)
	}
	if inst.Backend != "windows-startup" || !inst.Installed {
		t.Fatalf("unexpected win32 startup install: %+v", inst)
	}
	cmdFile := WindowsStartupPath(home)
	raw, err := os.ReadFile(cmdFile)
	if err != nil {
		t.Fatalf("read startup cmd: %v", err)
	}
	cmdText := string(raw)
	if !strings.Contains(cmdText, "@echo off\r\n") ||
		!strings.Contains(cmdText, `"C:\Program Files\sessiondex\sessiondex.exe" serve --log-to-file`) {
		t.Fatalf("unexpected startup cmd:\n%s", cmdText)
	}

	// 2. Mocked Windows Registry HKCU\...\Run flow cleans up legacy Startup .cmd
	reg := &mockWinReg{store: make(map[string]string)}
	regOpts := winOpts
	regOpts.WinReg = reg

	instReg, err := Install(cfg, regOpts)
	if err != nil {
		t.Fatalf("Install(win32 registry): %v", err)
	}
	if instReg.Backend != "windows-registry" || !instReg.Installed {
		t.Fatalf("unexpected win32 registry install: %+v", instReg)
	}
	if !strings.Contains(reg.store[WindowsValueName], `sessiondex.exe" serve --log-to-file`) {
		t.Fatalf("unexpected registry value: %q", reg.store[WindowsValueName])
	}
	if isFile(cmdFile) {
		t.Fatalf("legacy startup .cmd should have been removed after registry write")
	}

	stReg := AutostartStatus(cfg, regOpts)
	if !stReg.Installed || stReg.Backend != "windows-registry" {
		t.Fatalf("unexpected registry status: %+v", stReg)
	}

	unReg := Uninstall(cfg, regOpts)
	if unReg.Installed || len(reg.store) != 0 {
		t.Fatalf("registry uninstall failed: %+v store=%v", unReg, reg.store)
	}

	// 3. Registry write error falls back cleanly to Startup folder script
	reg.failWrite = true
	fb, err := Install(cfg, regOpts)
	if err != nil {
		t.Fatalf("Install(win32 fallback): %v", err)
	}
	if !fb.Installed || fb.Backend != "windows-startup" || !isFile(cmdFile) {
		t.Fatalf("registry write fallback failed: %+v", fb)
	}
}

// TestHelperServiceDaemon runs a minimal local HTTP server speaking /api/health
// when spawned by TestEnableDisableSyncAndEnsureService.
func TestHelperServiceDaemon(t *testing.T) {
	port := os.Getenv("SESSIONDEX_TEST_SVC_PORT")
	if port == "" {
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(2)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sessions":    1,
			"web_enabled": true,
		})
	})
	srv := &http.Server{Handler: mux}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		_ = srv.Close()
	}()
	_ = srv.Serve(ln)
	os.Exit(0)
}

func TestEnableDisableSyncAndEnsureService(t *testing.T) {
	home, cfgFile, _ := setupIsolatedServiceEnv(t)

	opts := Options{
		Platform:             "linux",
		Home:                 home,
		Executable:           "/usr/local/bin/sessiondex",
		HasSystemctl:         func() bool { return true },
		SystemdUserAvailable: func() bool { return false },
	}

	// 1. Enable writes service.autostart=true and installs OS autostart
	enRes, err := Enable(cfgFile, opts)
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if enRes.Value != true || !enRes.Service.Installed {
		t.Fatalf("unexpected Enable result: %+v", enRes)
	}

	// 2. Disable writes service.autostart=false and removes OS autostart
	disRes, err := Disable(cfgFile, opts)
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if disRes.Value != false || disRes.Service.Installed {
		t.Fatalf("unexpected Disable result: %+v", disRes)
	}

	// 3. Pick a free port and check Status hint when stopped & autostart=false
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	freePort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	if _, err := config.SetConfigValue("server.port", freePort, cfgFile); err != nil {
		t.Fatalf("set server.port: %v", err)
	}
	cfg, err := config.Load(cfgFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	st := Status(cfg, true, opts)
	if st.Running || st.AutostartEnabled || st.AutostartInstalled {
		t.Fatalf("unexpected stopped status: %+v", st)
	}
	if st.EnsureCommand != "sessiondex service ensure" || !strings.Contains(st.Hint, "sessiondex service ensure") {
		t.Fatalf("missing ensure hint in status: %+v", st)
	}

	// 4. EnsureService starts daemon on demand WITHOUT re-enabling OS autostart
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ensOpts := opts
	ensOpts.NoScan = true
	ensOpts.DaemonStart = func(c *config.Config, do daemon.StartOptions) (daemon.ServerStatus, error) {
		do.Executable = exe
		do.Args = []string{"-test.run=^TestHelperServiceDaemon$"}
		do.Env = []string{"SESSIONDEX_TEST_SVC_PORT=" + strconv.Itoa(c.Port)}
		return daemon.StartDetached(c, do)
	}

	t.Cleanup(func() {
		Stop(cfg, opts)
	})

	ens, err := EnsureService(cfg, ensOpts)
	if err != nil {
		t.Fatalf("EnsureService: %v", err)
	}
	if !ens.Running || ens.Started == nil || !*ens.Started {
		t.Fatalf("expected started=true & running=true, got %+v", ens)
	}
	if ens.AutostartEnabled || ens.AutostartInstalled {
		t.Fatalf("EnsureService must NOT re-enable autostart when disabled: %+v", ens)
	}
	if daemon.ProbeHealth("127.0.0.1", freePort, time.Second) == nil {
		t.Fatalf("expected live /api/health after EnsureService")
	}

	// Second EnsureService call is idempotent (Started=false)
	ens2, err := EnsureService(cfg, ensOpts)
	if err != nil {
		t.Fatalf("second EnsureService: %v", err)
	}
	if !ens2.Running || ens2.Started == nil || *ens2.Started {
		t.Fatalf("expected idempotent Started=false, got %+v", ens2)
	}

	// Stop shuts down running daemon cleanly
	ok, msg := Stop(cfg, opts)
	if !ok {
		t.Fatalf("Stop failed: %s", msg)
	}

	// 5. Sync reconciles OS autostart with cfg.Autostart
	cfgOn := cfg.Clone()
	cfgOn.Autostart = true
	syncOn, err := Sync(cfgOn, opts)
	if err != nil || !syncOn.Installed || syncOn.Action != "installed" {
		t.Fatalf("Sync(true) failed: %+v err=%v", syncOn, err)
	}
	cfgOff := cfg.Clone()
	cfgOff.Autostart = false
	syncOff, err := Sync(cfgOff, opts)
	if err != nil || syncOff.Installed || syncOff.Action != "uninstalled" {
		t.Fatalf("Sync(false) failed: %+v err=%v", syncOff, err)
	}
}
