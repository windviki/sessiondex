package service_test

import (
	"encoding/xml"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/service"
)

type failingWinReg struct {
	val string
	ok  bool
}

func (f *failingWinReg) Supported(platform string) bool { return platform == "win32" }
func (f *failingWinReg) Get() (string, bool)            { return f.val, f.ok }
func (f *failingWinReg) Set(string) error               { return errors.New("access denied") }
func (f *failingWinReg) Delete() bool                   { had := f.ok; f.ok = false; f.val = ""; return had }

func TestServiceRenderersQuotingAndCustomConfig(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	customCfg := filepath.Join(tmp, "my dir", "custom%cfg.toml")
	t.Setenv("SESSIONDEX_FAKE_HOME", home)
	t.Setenv("SESSIONDEX_CONFIG", customCfg)

	cfg := &config.Config{
		CacheDir:   filepath.Join(tmp, "cache"),
		IndexPath:  filepath.Join(tmp, "cache", "index.sqlite"),
		ConfigPath: customCfg,
		Host:       "127.0.0.1",
		Port:       8765,
		Autostart:  true,
		WebEnabled: true,
	}
	exe := `/opt/my "bin"/sessiondex$1`

	unit := service.RenderSystemdUnit(cfg, service.Options{Home: home, Executable: exe})
	if !strings.Contains(unit, "ExecStart=") || !strings.Contains(unit, "SESSIONDEX_CONFIG=") || !strings.Contains(unit, "%%") {
		t.Fatalf("unexpected systemd unit:\n%s", unit)
	}

	desk := service.RenderXDGDesktop(cfg, service.Options{Home: home, Executable: exe})
	if !strings.Contains(desk, "[Desktop Entry]") || !strings.Contains(desk, `\$1`) || !strings.Contains(desk, "%%") {
		t.Fatalf("unexpected XDG desktop:\n%s", desk)
	}

	plist := service.RenderLaunchdPlist(cfg, service.Options{Home: home, Executable: exe})
	var doc any
	if err := xml.Unmarshal(plist, &doc); err != nil {
		t.Fatalf("invalid launchd XML plist: %v\n%s", err, string(plist))
	}
	if !strings.Contains(string(plist), "SESSIONDEX_CONFIG") || !strings.Contains(string(plist), "com.sessiondex.server") {
		t.Fatalf("launchd plist missing expected keys:\n%s", string(plist))
	}

	winCmd := service.RenderWindowsCommand(cfg, service.Options{
		Home:       home,
		Executable: `C:\Program Files\Sessiondex\sessiondex.exe`,
	})
	if !strings.Contains(winCmd, `"C:\Program Files\Sessiondex\sessiondex.exe"`) || !strings.Contains(winCmd, "--log-to-file") {
		t.Fatalf("unexpected Windows command: %q", winCmd)
	}
	winBat := service.RenderWindowsStartupCmd(cfg, service.Options{
		Home:       home,
		Executable: `C:\Program Files\Sessiondex\sessiondex.exe`,
	})
	if !strings.HasPrefix(winBat, "@echo off\r\n") || !strings.Contains(winBat, `start "" /B `) {
		t.Fatalf("unexpected Windows .cmd:\n%q", winBat)
	}
}

func TestServicePlatformManagersRestartAndFallbacks(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	t.Setenv("SESSIONDEX_FAKE_HOME", home)
	t.Setenv("SESSIONDEX_CONFIG", filepath.Join(tmp, "config.toml"))

	// Spin up an ephemeral health server to simulate an OS manager starting the service
	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			_, _ = w.Write([]byte(`{"sessions":1,"web_enabled":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer healthSrv.Close()
	hHost, hPortStr, _ := net.SplitHostPort(healthSrv.Listener.Addr().String())
	hPort, _ := strconv.Atoi(hPortStr)

	cfg := &config.Config{
		CacheDir:   filepath.Join(tmp, "cache"),
		IndexPath:  filepath.Join(tmp, "cache", "index.sqlite"),
		ConfigPath: filepath.Join(tmp, "config.toml"),
		Host:       hHost,
		Port:       hPort,
		Autostart:  true,
		WebEnabled: true,
	}

	// 1. Windows registry write failure falls back cleanly to Startup .cmd
	regFail := &failingWinReg{}
	instWin, err := service.Install(cfg, service.Options{
		Platform: "win32",
		Home:     home,
		WinReg:   regFail,
	})
	if err != nil {
		t.Fatalf("Windows fallback Install: %v", err)
	}
	if instWin.Backend != "windows-startup" || !instWin.Installed || !strings.Contains(instWin.Note, "fell back") {
		t.Fatalf("expected windows-startup fallback, got %+v", instWin)
	}
	unWin := service.Uninstall(cfg, service.Options{
		Platform: "win32",
		Home:     home,
		WinReg:   regFail,
	})
	if unWin.Installed || unWin.Removed == nil || !*unWin.Removed {
		t.Fatalf("Windows Uninstall failed: %+v", unWin)
	}

	// 2. Linux systemd live manager Start & Stop (mocked systemctl)
	var calls [][]string
	mockRun := func(args []string, _ time.Duration) service.CmdResult {
		cp := append([]string(nil), args...)
		calls = append(calls, cp)
		return service.CmdResult{ReturnCode: 0, Stdout: "enabled\n"}
	}
	linuxOpts := service.Options{
		Platform:             "linux",
		Home:                 home,
		HasSystemctl:         func() bool { return true },
		SystemdUserAvailable: func() bool { return true },
		RunCmd:               mockRun,
		WaitTimeout:          time.Second,
	}
	if _, err := service.Install(cfg, linuxOpts); err != nil {
		t.Fatalf("linux Install: %v", err)
	}
	// Stop via systemd
	ok, msg := service.Stop(cfg, linuxOpts)
	if !ok || !strings.Contains(msg, service.SystemdUnitName) {
		t.Fatalf("expected systemd stop, got ok=%v msg=%q", ok, msg)
	}

	// 3. Stopped service Status hint differentiates autostart=true vs autostart=false
	closedLn, _ := net.Listen("tcp", "127.0.0.1:0")
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	stoppedCfgOn := &config.Config{
		CacheDir:  filepath.Join(tmp, "cache-on"),
		IndexPath: filepath.Join(tmp, "cache-on", "index.sqlite"),
		Host:      "127.0.0.1",
		Port:      closedPort,
		Autostart: true,
	}
	stOn := service.Status(stoppedCfgOn, true, service.Options{Platform: "linux", Home: home})
	if stOn.Running || !strings.Contains(stOn.Hint, "sessiondex service ensure") || strings.Contains(stOn.Hint, "disabled") {
		t.Fatalf("unexpected stopped hint (autostart=true): %+v", stOn)
	}

	stoppedCfgOff := stoppedCfgOn.Clone()
	stoppedCfgOff.Autostart = false
	stOff := service.Status(stoppedCfgOff, true, service.Options{Platform: "linux", Home: home})
	if stOff.Running || !strings.Contains(stOff.Hint, "disabled in config") {
		t.Fatalf("unexpected stopped hint (autostart=false): %+v", stOff)
	}

	// 4. EnsureServiceMode(start=false) is read-only & never starts daemon
	var daemonStarts int
	mockStart := func(c *config.Config, opts daemon.StartOptions) (daemon.ServerStatus, error) {
		daemonStarts++
		pid := 424242
		return daemon.ServerStatus{
			Running:    true,
			Managed:    true,
			PID:        &pid,
			Host:       opts.Host,
			Port:       opts.Port,
			URL:        daemon.ServerURL(opts.Host, opts.Port),
			WebEnabled: true,
			Healthy:    true,
			LogPath:    daemon.LogPath(c),
		}, nil
	}
	probeRes, err := service.EnsureServiceMode(stoppedCfgOff, false, service.Options{
		Platform:    "linux",
		Home:        home,
		DaemonStart: mockStart,
	})
	if err != nil {
		t.Fatalf("EnsureServiceMode(start=false): %v", err)
	}
	if probeRes.Running || (probeRes.Started != nil && *probeRes.Started) || daemonStarts != 0 {
		t.Fatalf("EnsureServiceMode(start=false) must be read-only: %+v starts=%d", probeRes, daemonStarts)
	}

	// 5. EnsureService with autostart=false starts daemon on-demand WITHOUT installing OS autostart
	ensRes, err := service.EnsureService(stoppedCfgOff, service.Options{
		Platform:    "linux",
		Home:        home,
		DaemonStart: mockStart,
	})
	if err != nil {
		t.Fatalf("EnsureService: %v", err)
	}
	if !ensRes.Running || ensRes.Started == nil || !*ensRes.Started || ensRes.AutostartInstalled || daemonStarts != 1 {
		t.Fatalf("unexpected EnsureService result: %+v starts=%d", ensRes, daemonStarts)
	}

	// 6. Restart calls Stop + Start cleanly
	reRes, err := service.Restart(stoppedCfgOff, service.Options{
		Platform:    "linux",
		Home:        home,
		DaemonStart: mockStart,
	})
	if err != nil || !reRes.Running || daemonStarts != 2 {
		t.Fatalf("unexpected Restart result: %+v err=%v starts=%d", reRes, err, daemonStarts)
	}

	// 7. Install with Start=true triggers Start when manager did not start it (use fresh home so no prior systemd unit overrides xdg-autostart)
	homeXDG := filepath.Join(tmp, "home-xdg")
	instStart, err := service.Install(stoppedCfgOn, service.Options{
		Platform:    "linux",
		Home:        homeXDG,
		Start:       true,
		DaemonStart: mockStart,
		HasSystemctl: func() bool {
			return false
		},
	})
	if err != nil || instStart.Started == nil || !*instStart.Started || instStart.Backend != "xdg-autostart" {
		t.Fatalf("unexpected Install(Start=true): %+v err=%v", instStart, err)
	}

	// 8. Sync reconciles both true and false
	syncedOff, err := service.Sync(stoppedCfgOff, service.Options{
		Platform:     "linux",
		Home:         homeXDG,
		HasSystemctl: func() bool { return false },
	})
	if err != nil || syncedOff.Action != "uninstalled" || syncedOff.Installed {
		t.Fatalf("unexpected Sync(false): %+v err=%v", syncedOff, err)
	}
}
