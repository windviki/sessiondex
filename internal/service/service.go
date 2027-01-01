// Package service implements cross-platform user-level OS login autostart
// registration and local background service lifecycle management.
//
// Supported platforms (no root/admin required):
//   - Linux: systemd --user unit (~/.config/systemd/user/sessiondex.service)
//     with automatic default.target.wants symlink fallback, and XDG desktop
//     autostart (~/.config/autostart/sessiondex.desktop) on non-systemd hosts.
//   - macOS: launchd User Agent (~/Library/LaunchAgents/com.sessiondex.server.plist).
//   - Windows: HKCU\Software\Microsoft\Windows\CurrentVersion\Run registry value
//     with Startup folder sessiondex.cmd fallback (also used when isolated via
//     SESSIONDEX_FAKE_HOME).
package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
)

const (
	ServiceName      = "sessiondex"
	SystemdUnitName  = "sessiondex.service"
	MacOSLabel       = "com.sessiondex.server"
	WindowsRunKey    = `Software\Microsoft\Windows\CurrentVersion\Run`
	WindowsValueName = "sessiondex"
)

// CmdResult captures the output of an external service manager command.
type CmdResult struct {
	ReturnCode int
	Stdout     string
	Stderr     string
}

// WinRegBackend abstracts HKCU Run registry operations for Windows & tests.
type WinRegBackend interface {
	Supported(platform string) bool
	Get() (string, bool)
	Set(commandLine string) error
	Delete() bool
}

// Options configures platform targeting, runtime actions, and test-injectable hooks.
type Options struct {
	Platform      string        // "", "linux", "darwin", "win32", "windows"
	Home          string        // overrides config.HomeDir() when non-empty
	Executable    string        // overrides os.Executable() when non-empty
	Start         bool          // Install/Sync/Enable: also start server now
	Stop          bool          // Uninstall/Sync/Disable: also stop running server
	NoScan        bool          // Start/Restart/EnsureService: pass --no-scan
	SyncIfEnabled *bool         // EnsureService: sync autostart if enabled (default true)
	WaitTimeout   time.Duration // default 8s
	StopTimeout   time.Duration // default 5s

	// Optional hooks for deterministic testing without touching host service managers.
	HasSystemctl         func() bool
	SystemdUserAvailable func() bool
	HasLaunchctl         func() bool
	RunCmd               func(args []string, timeout time.Duration) CmdResult
	WinReg               WinRegBackend
	DaemonStart          func(cfg *config.Config, opts daemon.StartOptions) (daemon.ServerStatus, error)
}

// AutostartInfo reports OS login autostart registration state and action outcome.
type AutostartInfo struct {
	Platform         string   `json:"platform"`
	Backend          string   `json:"backend"`
	Configured       bool     `json:"configured"`
	Installed        bool     `json:"installed"`
	ServicePath      string   `json:"service_path"`
	Command          []string `json:"command"`
	ManagerAvailable bool     `json:"manager_available"`

	Action  string `json:"action,omitempty"`
	Started *bool  `json:"started,omitempty"`
	Removed *bool  `json:"removed,omitempty"`
	Running *bool  `json:"running,omitempty"`
	URL     string `json:"url,omitempty"`
	PID     *int   `json:"pid,omitempty"`
	Stopped string `json:"stopped,omitempty"`
	Note    string `json:"note,omitempty"`
}

// ServiceStatus combines runtime daemon status with OS autostart state.
type ServiceStatus struct {
	Running    bool   `json:"running"`
	Managed    bool   `json:"managed"`
	PID        *int   `json:"pid"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	URL        string `json:"url"`
	WebEnabled bool   `json:"web_enabled"`
	Healthy    bool   `json:"healthy"`
	LogPath    string `json:"log_path"`

	Platform           string `json:"platform"`
	Backend            string `json:"backend"`
	AutostartEnabled   bool   `json:"autostart_enabled"`
	AutostartInstalled bool   `json:"autostart_installed"`
	ServicePath        string `json:"service_path"`
	ManagerAvailable   bool   `json:"manager_available"`
	IndexExists        bool   `json:"index_exists"`
	IndexPath          string `json:"index_path"`
	ConfigPath         string `json:"config_path"`
	EnsureCommand      string `json:"ensure_command"`
	Hint               string `json:"hint,omitempty"`
	Started            *bool  `json:"started,omitempty"`
}

// EnableDisableResult combines config update metadata with the resulting service state.
type EnableDisableResult struct {
	Key              string        `json:"key"`
	PreviousValue    any           `json:"previous_value"`
	Value            any           `json:"value"`
	FileValue        any           `json:"file_value"`
	Source           string        `json:"source"`
	EnvOverride      bool          `json:"env_override"`
	ConfigPath       string        `json:"config_path"`
	RestartRequired  bool          `json:"restart_required"`
	AutostartTouched bool          `json:"autostart_touched"`
	Service          AutostartInfo `json:"service"`
}

func boolPtr(b bool) *bool { return &b }

func normPlatform(platform string) string {
	p := strings.ToLower(strings.TrimSpace(platform))
	if p == "" {
		p = strings.ToLower(runtime.GOOS)
	}
	if strings.HasPrefix(p, "win") {
		return "win32"
	}
	if p == "darwin" {
		return "darwin"
	}
	return "linux"
}

func isIsolated() bool {
	return os.Getenv("SESSIONDEX_FAKE_HOME") != ""
}

func resolveHome(home string) string {
	if strings.TrimSpace(home) != "" {
		return config.ExpandPath(strings.TrimSpace(home))
	}
	return config.HomeDir()
}

// ShouldAutoInstall reports whether implicit CLI entry points should
// auto-register OS login autostart.
func ShouldAutoInstall(cfg *config.Config) bool {
	if cfg == nil || !cfg.Autostart {
		return false
	}
	if os.Getenv("SESSIONDEX_NO_SERVICE_SYNC") != "" {
		return false
	}
	// Never pollute the developer's real home directory during test runs.
	if (testing.Testing() || os.Getenv("PYTEST_CURRENT_TEST") != "") && !isIsolated() {
		return false
	}
	return true
}

func (o Options) runCmd(args []string, timeout time.Duration) CmdResult {
	if o.RunCmd != nil {
		return o.RunCmd(args, timeout)
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	rc := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			rc = exitErr.ExitCode()
		} else {
			rc = 127
			if errBuf.Len() == 0 {
				errBuf.WriteString(err.Error())
			}
		}
	}
	return CmdResult{
		ReturnCode: rc,
		Stdout:     outBuf.String(),
		Stderr:     errBuf.String(),
	}
}

func (o Options) hasSystemctl() bool {
	if o.HasSystemctl != nil {
		return o.HasSystemctl()
	}
	_, err := exec.LookPath("systemctl")
	return err == nil
}

func (o Options) hasLaunchctl() bool {
	if o.HasLaunchctl != nil {
		return o.HasLaunchctl()
	}
	_, err := exec.LookPath("launchctl")
	return err == nil
}

func (o Options) systemdUserAvailable() bool {
	if o.SystemdUserAvailable != nil {
		return o.SystemdUserAvailable()
	}
	if isIsolated() || !o.hasSystemctl() {
		return false
	}
	res := o.runCmd([]string{"systemctl", "--user", "show-environment"}, 3*time.Second)
	return res.ReturnCode == 0
}

func (o Options) winReg() WinRegBackend {
	if o.WinReg != nil {
		return o.WinReg
	}
	return defaultWinRegBackend{}
}

func (o Options) waitTimeout() time.Duration {
	if o.WaitTimeout > 0 {
		return o.WaitTimeout
	}
	return 8 * time.Second
}

func (o Options) stopTimeout() time.Duration {
	if o.StopTimeout > 0 {
		return o.StopTimeout
	}
	return 5 * time.Second
}

func resolveExecutable(executable string) string {
	if strings.TrimSpace(executable) != "" {
		return executable
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return ServiceName
}

func customConfigPath(cfg *config.Config, home, plat string) string {
	target := os.Getenv("SESSIONDEX_CONFIG")
	if target != "" {
		target = config.ExpandPathWithHome(target, home)
	} else if cfg != nil {
		target = cfg.ConfigPath
	}
	if target == "" {
		return ""
	}
	defaultStd := filepath.Join(config.DefaultConfigDir(home, plat), "config.toml")
	tAbs, err1 := filepath.Abs(target)
	dAbs, err2 := filepath.Abs(defaultStd)
	if err1 == nil && err2 == nil {
		if tAbs == dAbs {
			return ""
		}
		if tEval, err := filepath.EvalSymlinks(tAbs); err == nil {
			if dEval, err := filepath.EvalSymlinks(dAbs); err == nil && tEval == dEval {
				return ""
			}
		}
	} else if filepath.Clean(target) == filepath.Clean(defaultStd) {
		return ""
	}
	return target
}

// ServiceCommand returns the command argv executed by the OS login autostart manager.
// Uses the compiled Go binary directly: [<exe>, "serve", "--log-to-file", ...].
func ServiceCommand(cfg *config.Config, opts Options) []string {
	plat := normPlatform(opts.Platform)
	home := resolveHome(opts.Home)
	exe := resolveExecutable(opts.Executable)
	cmd := []string{exe, "serve", "--log-to-file"}
	if customCfg := customConfigPath(cfg, home, plat); customCfg != "" {
		cmd = append(cmd, "--config", customCfg)
	}
	return cmd
}

// -- Platform paths & artifact renderers --------------------------------------

func linuxConfigBase(home string) string {
	h := resolveHome(home)
	if !isIsolated() {
		if configured := os.Getenv("XDG_CONFIG_HOME"); configured != "" {
			return config.ExpandPathWithHome(configured, h)
		}
	}
	return filepath.Join(h, ".config")
}

// SystemdUnitPath returns ~/.config/systemd/user/sessiondex.service.
func SystemdUnitPath(home string) string {
	return filepath.Join(linuxConfigBase(home), "systemd", "user", SystemdUnitName)
}

// SystemdWantsPath returns ~/.config/systemd/user/default.target.wants/sessiondex.service.
func SystemdWantsPath(home string) string {
	return filepath.Join(linuxConfigBase(home), "systemd", "user", "default.target.wants", SystemdUnitName)
}

// XDGAutostartPath returns ~/.config/autostart/sessiondex.desktop.
func XDGAutostartPath(home string) string {
	return filepath.Join(linuxConfigBase(home), "autostart", ServiceName+".desktop")
}

// LaunchdPlistPath returns ~/Library/LaunchAgents/com.sessiondex.server.plist.
func LaunchdPlistPath(home string) string {
	return filepath.Join(resolveHome(home), "Library", "LaunchAgents", MacOSLabel+".plist")
}

// WindowsStartupPath returns the Windows per-user Startup folder sessiondex.cmd path.
func WindowsStartupPath(home string) string {
	h := resolveHome(home)
	var base string
	if !isIsolated() {
		if configured := os.Getenv("APPDATA"); configured != "" {
			base = config.ExpandPathWithHome(configured, h)
		}
	}
	if base == "" {
		base = filepath.Join(h, "AppData", "Roaming")
	}
	return filepath.Join(base, "Microsoft", "Windows", "Start Menu", "Programs", "Startup", ServiceName+".cmd")
}

func systemdQuote(arg string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(arg)
	needsQuote := arg == ""
	for _, r := range arg {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || strings.ContainsRune(`"'\;$`+"`", r) {
			needsQuote = true
			break
		}
	}
	if needsQuote {
		return `"` + escaped + `"`
	}
	return escaped
}

func desktopQuote(arg string) string {
	escaped := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`$`, `\$`,
		"`", "\\`",
		`%`, `%%`,
	).Replace(arg)
	needsQuote := arg == ""
	for _, r := range arg {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || strings.ContainsRune(`"'\`+"$`<>~|&;*?()[]", r) {
			needsQuote = true
			break
		}
	}
	if needsQuote {
		return `"` + escaped + `"`
	}
	return escaped
}

// windowsList2Cmdline quotes argv using Microsoft C runtime rules (matching Python subprocess.list2cmdline).
func windowsList2Cmdline(args []string) string {
	var out strings.Builder
	for i, arg := range args {
		if i > 0 {
			out.WriteByte(' ')
		}
		needQuote := arg == "" || strings.ContainsAny(arg, " \t")
		if needQuote {
			out.WriteByte('"')
		}
		bsCount := 0
		for j := 0; j < len(arg); j++ {
			ch := arg[j]
			switch ch {
			case '\\':
				bsCount++
			case '"':
				for k := 0; k < bsCount*2; k++ {
					out.WriteByte('\\')
				}
				bsCount = 0
				out.WriteString(`\"`)
			default:
				for k := 0; k < bsCount; k++ {
					out.WriteByte('\\')
				}
				bsCount = 0
				out.WriteByte(ch)
			}
		}
		if bsCount > 0 {
			mult := 1
			if needQuote {
				mult = 2
			}
			for k := 0; k < bsCount*mult; k++ {
				out.WriteByte('\\')
			}
		}
		if needQuote {
			out.WriteByte('"')
		}
	}
	return out.String()
}

// RenderSystemdUnit renders the Linux systemd --user unit file content.
func RenderSystemdUnit(cfg *config.Config, opts Options) string {
	o := opts
	o.Platform = "linux"
	cmd := ServiceCommand(cfg, o)
	quoted := make([]string, len(cmd))
	for i, a := range cmd {
		quoted[i] = systemdQuote(a)
	}
	lines := []string{
		"[Unit]",
		"Description=sessiondex local AI agent session search service",
		"After=network.target",
		"",
		"[Service]",
		"Type=simple",
		"ExecStart=" + strings.Join(quoted, " "),
		"Restart=on-failure",
		"RestartSec=3",
	}
	if customCfg := customConfigPath(cfg, resolveHome(o.Home), "linux"); customCfg != "" {
		lines = append(lines, "Environment="+systemdQuote("SESSIONDEX_CONFIG="+customCfg))
	}
	lines = append(lines,
		"",
		"[Install]",
		"WantedBy=default.target",
		"",
	)
	return strings.Join(lines, "\n")
}

// RenderXDGDesktop renders the Linux XDG autostart .desktop entry.
func RenderXDGDesktop(cfg *config.Config, opts Options) string {
	o := opts
	o.Platform = "linux"
	cmd := ServiceCommand(cfg, o)
	quoted := make([]string, len(cmd))
	for i, a := range cmd {
		quoted[i] = desktopQuote(a)
	}
	return "[Desktop Entry]\n" +
		"Type=Application\n" +
		"Version=1.0\n" +
		"Name=sessiondex\n" +
		"Comment=Local full-text index & search service for AI coding-agent sessions\n" +
		"Exec=" + strings.Join(quoted, " ") + "\n" +
		"Terminal=false\n" +
		"X-GNOME-Autostart-enabled=true\n"
}

func xmlEscapeString(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// RenderLaunchdPlist renders the macOS LaunchAgent XML property list.
func RenderLaunchdPlist(cfg *config.Config, opts Options) []byte {
	o := opts
	o.Platform = "darwin"
	home := resolveHome(o.Home)
	cmd := ServiceCommand(cfg, o)
	lp := daemon.LogPath(cfg)
	customCfg := customConfigPath(cfg, home, "darwin")

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	buf.WriteString(`<plist version="1.0">` + "\n")
	buf.WriteString("<dict>\n")
	if customCfg != "" {
		buf.WriteString("\t<key>EnvironmentVariables</key>\n")
		buf.WriteString("\t<dict>\n")
		buf.WriteString("\t\t<key>SESSIONDEX_CONFIG</key>\n")
		buf.WriteString("\t\t<string>" + xmlEscapeString(customCfg) + "</string>\n")
		buf.WriteString("\t</dict>\n")
	}
	buf.WriteString("\t<key>KeepAlive</key>\n")
	buf.WriteString("\t<dict>\n")
	buf.WriteString("\t\t<key>SuccessfulExit</key>\n")
	buf.WriteString("\t\t<false/>\n")
	buf.WriteString("\t</dict>\n")
	buf.WriteString("\t<key>Label</key>\n")
	buf.WriteString("\t<string>" + xmlEscapeString(MacOSLabel) + "</string>\n")
	buf.WriteString("\t<key>ProgramArguments</key>\n")
	buf.WriteString("\t<array>\n")
	for _, arg := range cmd {
		buf.WriteString("\t\t<string>" + xmlEscapeString(arg) + "</string>\n")
	}
	buf.WriteString("\t</array>\n")
	buf.WriteString("\t<key>RunAtLoad</key>\n")
	buf.WriteString("\t<true/>\n")
	buf.WriteString("\t<key>StandardErrorPath</key>\n")
	buf.WriteString("\t<string>" + xmlEscapeString(lp) + "</string>\n")
	buf.WriteString("\t<key>StandardOutPath</key>\n")
	buf.WriteString("\t<string>" + xmlEscapeString(lp) + "</string>\n")
	buf.WriteString("\t<key>WorkingDirectory</key>\n")
	buf.WriteString("\t<string>" + xmlEscapeString(home) + "</string>\n")
	buf.WriteString("</dict>\n")
	buf.WriteString("</plist>\n")
	return buf.Bytes()
}

// RenderWindowsCommand renders the Windows Run registry command line.
func RenderWindowsCommand(cfg *config.Config, opts Options) string {
	o := opts
	o.Platform = "win32"
	return windowsList2Cmdline(ServiceCommand(cfg, o))
}

// RenderWindowsStartupCmd renders the Windows Startup folder sessiondex.cmd script.
func RenderWindowsStartupCmd(cfg *config.Config, opts Options) string {
	cmdLine := RenderWindowsCommand(cfg, opts)
	return fmt.Sprintf("@echo off\r\nstart \"\" /B %s\r\n", cmdLine)
}

// -- Backend detection & status -----------------------------------------------

func launchdDomain() string {
	uid := os.Getuid()
	if uid < 0 {
		uid = 0
	}
	return fmt.Sprintf("gui/%d", uid)
}

func isFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func pathOrSymlinkExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func (o Options) linuxBackend(home string) string {
	if o.hasSystemctl() || isFile(SystemdUnitPath(home)) {
		return "systemd"
	}
	return "xdg-autostart"
}

// AutostartStatus inspects OS login autostart registration state on the target platform.
func AutostartStatus(cfg *config.Config, opts Options) AutostartInfo {
	plat := normPlatform(opts.Platform)
	home := resolveHome(opts.Home)
	cmd := ServiceCommand(cfg, opts)

	if plat == "darwin" {
		plist := LaunchdPlistPath(home)
		mgr := !isIsolated() && opts.hasLaunchctl()
		return AutostartInfo{
			Platform:         "darwin",
			Backend:          "launchd",
			Configured:       cfg.Autostart,
			Installed:        isFile(plist),
			ServicePath:      plist,
			Command:          cmd,
			ManagerAvailable: mgr,
		}
	}

	if plat == "win32" {
		startupFile := WindowsStartupPath(home)
		reg := opts.winReg()
		if reg.Supported(plat) {
			if val, ok := reg.Get(); ok && val != "" {
				return AutostartInfo{
					Platform:         "win32",
					Backend:          "windows-registry",
					Configured:       cfg.Autostart,
					Installed:        true,
					ServicePath:      `HKCU\` + WindowsRunKey + `\` + WindowsValueName,
					Command:          cmd,
					ManagerAvailable: true,
				}
			}
			if isFile(startupFile) {
				return AutostartInfo{
					Platform:         "win32",
					Backend:          "windows-startup",
					Configured:       cfg.Autostart,
					Installed:        true,
					ServicePath:      startupFile,
					Command:          cmd,
					ManagerAvailable: true,
				}
			}
			return AutostartInfo{
				Platform:         "win32",
				Backend:          "windows-registry",
				Configured:       cfg.Autostart,
				Installed:        false,
				ServicePath:      `HKCU\` + WindowsRunKey + `\` + WindowsValueName,
				Command:          cmd,
				ManagerAvailable: true,
			}
		}
		return AutostartInfo{
			Platform:         "win32",
			Backend:          "windows-startup",
			Configured:       cfg.Autostart,
			Installed:        isFile(startupFile),
			ServicePath:      startupFile,
			Command:          cmd,
			ManagerAvailable: false,
		}
	}

	// Linux
	if opts.linuxBackend(home) == "systemd" {
		unit := SystemdUnitPath(home)
		wants := SystemdWantsPath(home)
		mgr := opts.systemdUserAvailable()
		installed := isFile(unit) && pathOrSymlinkExists(wants)
		if mgr && isFile(unit) {
			chk := opts.runCmd([]string{"systemctl", "--user", "is-enabled", SystemdUnitName}, 3*time.Second)
			if chk.ReturnCode == 0 {
				installed = true
			}
		}
		return AutostartInfo{
			Platform:         "linux",
			Backend:          "systemd",
			Configured:       cfg.Autostart,
			Installed:        installed,
			ServicePath:      unit,
			Command:          cmd,
			ManagerAvailable: mgr,
		}
	}

	desk := XDGAutostartPath(home)
	return AutostartInfo{
		Platform:         "linux",
		Backend:          "xdg-autostart",
		Configured:       cfg.Autostart,
		Installed:        isFile(desk),
		ServicePath:      desk,
		Command:          cmd,
		ManagerAvailable: false,
	}
}

// -- Install / Uninstall / Sync / Enable / Disable ----------------------------

func waitForHealth(cfg *config.Config, timeout time.Duration) map[string]any {
	h, err := daemon.WaitUntilReady(cfg.Host, cfg.Port, timeout)
	if err != nil {
		return nil
	}
	return h
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// Install installs/updates the OS login autostart service and optionally starts it.
func Install(cfg *config.Config, opts Options) (AutostartInfo, error) {
	plat := normPlatform(opts.Platform)
	home := resolveHome(opts.Home)
	waitTimeout := opts.waitTimeout()
	var notes []string
	startedByManager := false

	switch plat {
	case "darwin":
		plist := LaunchdPlistPath(home)
		if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
			return AutostartInfo{}, err
		}
		if err := os.MkdirAll(filepath.Dir(daemon.LogPath(cfg)), 0o755); err != nil {
			return AutostartInfo{}, err
		}
		if err := os.WriteFile(plist, RenderLaunchdPlist(cfg, opts), 0o644); err != nil {
			return AutostartInfo{}, err
		}

		if !isIsolated() && opts.hasLaunchctl() {
			if opts.Start {
				domain := launchdDomain()
				opts.runCmd([]string{"launchctl", "bootout", domain + "/" + MacOSLabel}, 10*time.Second)
				res := opts.runCmd([]string{"launchctl", "bootstrap", domain, plist}, 10*time.Second)
				if res.ReturnCode != 0 {
					res = opts.runCmd([]string{"launchctl", "load", "-w", plist}, 10*time.Second)
				}
				if res.ReturnCode == 0 {
					startedByManager = waitForHealth(cfg, waitTimeout) != nil
				} else {
					notes = append(notes, fmt.Sprintf("launchctl bootstrap failed (%s); wrote plist", strings.TrimSpace(res.Stderr)))
				}
			} else {
				notes = append(notes, "wrote LaunchAgent plist (loads automatically at next login)")
			}
		} else {
			notes = append(notes, "wrote LaunchAgent plist (launchctl skipped in isolated/non-macOS environment)")
		}

	case "win32":
		startupFile := WindowsStartupPath(home)
		reg := opts.winReg()
		if reg.Supported(plat) {
			if err := reg.Set(RenderWindowsCommand(cfg, opts)); err != nil {
				if mkErr := os.MkdirAll(filepath.Dir(startupFile), 0o755); mkErr != nil {
					return AutostartInfo{}, mkErr
				}
				if wErr := os.WriteFile(startupFile, []byte(RenderWindowsStartupCmd(cfg, opts)), 0o644); wErr != nil {
					return AutostartInfo{}, wErr
				}
				notes = append(notes, fmt.Sprintf("registry write failed (%v); fell back to Startup folder script", err))
			} else if isFile(startupFile) {
				_ = os.Remove(startupFile)
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(startupFile), 0o755); err != nil {
				return AutostartInfo{}, err
			}
			if err := os.WriteFile(startupFile, []byte(RenderWindowsStartupCmd(cfg, opts)), 0o644); err != nil {
				return AutostartInfo{}, err
			}
			notes = append(notes, "wrote Windows Startup folder launcher")
		}

	default:
		// Linux
		if opts.linuxBackend(home) == "systemd" {
			unit := SystemdUnitPath(home)
			wants := SystemdWantsPath(home)
			if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
				return AutostartInfo{}, err
			}
			if err := os.WriteFile(unit, []byte(RenderSystemdUnit(cfg, opts)), 0o644); err != nil {
				return AutostartInfo{}, err
			}

			if opts.systemdUserAvailable() {
				opts.runCmd([]string{"systemctl", "--user", "daemon-reload"}, 10*time.Second)
				enableCmd := []string{"systemctl", "--user", "enable"}
				if opts.Start {
					enableCmd = append(enableCmd, "--now")
				}
				enableCmd = append(enableCmd, SystemdUnitName)
				res := opts.runCmd(enableCmd, 10*time.Second)
				if res.ReturnCode == 0 {
					if opts.Start {
						startedByManager = waitForHealth(cfg, waitTimeout) != nil
					}
				} else {
					notes = append(notes, fmt.Sprintf("systemctl enable returned %d: %s", res.ReturnCode, strings.TrimSpace(res.Stderr)))
				}
			} else {
				if err := os.MkdirAll(filepath.Dir(wants), 0o755); err != nil {
					return AutostartInfo{}, err
				}
				if pathOrSymlinkExists(wants) {
					_ = os.Remove(wants)
				}
				if err := os.Symlink("../"+SystemdUnitName, wants); err != nil {
					if cpErr := copyFile(unit, wants); cpErr != nil {
						return AutostartInfo{}, cpErr
					}
				}
				notes = append(notes, "systemd user bus unavailable; wrote unit and default.target.wants symlink")
			}
		} else {
			desk := XDGAutostartPath(home)
			if err := os.MkdirAll(filepath.Dir(desk), 0o755); err != nil {
				return AutostartInfo{}, err
			}
			if err := os.WriteFile(desk, []byte(RenderXDGDesktop(cfg, opts)), 0o644); err != nil {
				return AutostartInfo{}, err
			}
			notes = append(notes, "wrote XDG desktop autostart entry")
		}
	}

	result := AutostartStatus(cfg, opts)
	result.Action = "installed"
	result.Started = boolPtr(startedByManager)
	if opts.Start && !startedByManager {
		srv, err := Start(cfg, opts)
		if err != nil {
			return result, err
		}
		started := srv.Started != nil && *srv.Started
		result.Started = boolPtr(started)
		result.Running = boolPtr(srv.Running)
		result.URL = srv.URL
		result.PID = srv.PID
	}
	if len(notes) > 0 {
		result.Note = strings.Join(notes, "; ")
	}
	return result, nil
}

// Uninstall removes OS login autostart registration (and stops the running server if opts.Stop is true).
func Uninstall(cfg *config.Config, opts Options) AutostartInfo {
	plat := normPlatform(opts.Platform)
	home := resolveHome(opts.Home)
	var notes []string
	removed := false

	switch plat {
	case "darwin":
		plist := LaunchdPlistPath(home)
		if !isIsolated() && opts.hasLaunchctl() && opts.Stop {
			domain := launchdDomain()
			opts.runCmd([]string{"launchctl", "bootout", domain + "/" + MacOSLabel}, 10*time.Second)
		}
		if isFile(plist) {
			if err := os.Remove(plist); err != nil {
				notes = append(notes, fmt.Sprintf("failed to remove %s: %v", plist, err))
			} else {
				removed = true
			}
		}

	case "win32":
		reg := opts.winReg()
		if reg.Supported(plat) {
			if reg.Delete() {
				removed = true
			}
		}
		startupFile := WindowsStartupPath(home)
		if isFile(startupFile) {
			if err := os.Remove(startupFile); err != nil {
				notes = append(notes, fmt.Sprintf("failed to remove %s: %v", startupFile, err))
			} else {
				removed = true
			}
		}

	default:
		unit := SystemdUnitPath(home)
		wants := SystemdWantsPath(home)
		desk := XDGAutostartPath(home)
		if opts.systemdUserAvailable() && (isFile(unit) || pathOrSymlinkExists(wants)) {
			disableCmd := []string{"systemctl", "--user", "disable"}
			if opts.Stop {
				disableCmd = append(disableCmd, "--now")
			}
			disableCmd = append(disableCmd, SystemdUnitName)
			opts.runCmd(disableCmd, 10*time.Second)
		}
		for _, p := range []string{wants, unit, desk} {
			if pathOrSymlinkExists(p) {
				if err := os.Remove(p); err != nil {
					notes = append(notes, fmt.Sprintf("failed to remove %s: %v", p, err))
				} else {
					removed = true
				}
			}
		}
		if opts.systemdUserAvailable() && removed {
			opts.runCmd([]string{"systemctl", "--user", "daemon-reload"}, 10*time.Second)
		}
	}

	stoppedMsg := ""
	if opts.Stop {
		if ok, msg := daemon.StopServer(cfg, opts.stopTimeout()); ok {
			stoppedMsg = msg
		}
	}

	result := AutostartStatus(cfg, opts)
	result.Action = "uninstalled"
	result.Removed = boolPtr(removed)
	result.Stopped = stoppedMsg
	if len(notes) > 0 {
		result.Note = strings.Join(notes, "; ")
	}
	return result
}

// Sync reconciles OS login autostart registration with cfg.Autostart.
func Sync(cfg *config.Config, opts Options) (AutostartInfo, error) {
	if cfg.Autostart {
		return Install(cfg, opts)
	}
	return Uninstall(cfg, opts), nil
}

// Enable sets service.autostart = true in config.toml and installs the OS autostart service.
func Enable(configPath string, opts Options) (*EnableDisableResult, error) {
	target := config.ResolveConfigPathFor(configPath, resolveHome(opts.Home), opts.Platform)
	cfgRes, err := config.SetConfigValue("service.autostart", true, target)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadWithOptions(config.LoadOptions{
		ConfigPath: target,
		Platform:   opts.Platform,
		Home:       opts.Home,
	})
	if err != nil {
		return nil, err
	}
	syncRes, err := Install(cfg, opts)
	if err != nil {
		return nil, err
	}
	return &EnableDisableResult{
		Key:              cfgRes.Key,
		PreviousValue:    cfgRes.PreviousValue,
		Value:            cfgRes.Value,
		FileValue:        cfgRes.FileValue,
		Source:           cfgRes.Source,
		EnvOverride:      cfgRes.EnvOverride,
		ConfigPath:       cfgRes.ConfigPath,
		RestartRequired:  cfgRes.RestartRequired,
		AutostartTouched: cfgRes.AutostartTouched,
		Service:          syncRes,
	}, nil
}

// Disable sets service.autostart = false in config.toml and removes the OS autostart service.
func Disable(configPath string, opts Options) (*EnableDisableResult, error) {
	target := config.ResolveConfigPathFor(configPath, resolveHome(opts.Home), opts.Platform)
	cfgRes, err := config.SetConfigValue("service.autostart", false, target)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadWithOptions(config.LoadOptions{
		ConfigPath: target,
		Platform:   opts.Platform,
		Home:       opts.Home,
	})
	if err != nil {
		return nil, err
	}
	syncRes := Uninstall(cfg, opts)
	return &EnableDisableResult{
		Key:              cfgRes.Key,
		PreviousValue:    cfgRes.PreviousValue,
		Value:            cfgRes.Value,
		FileValue:        cfgRes.FileValue,
		Source:           cfgRes.Source,
		EnvOverride:      cfgRes.EnvOverride,
		ConfigPath:       cfgRes.ConfigPath,
		RestartRequired:  cfgRes.RestartRequired,
		AutostartTouched: cfgRes.AutostartTouched,
		Service:          syncRes,
	}, nil
}

// -- Runtime start / stop / restart / status / ensure -------------------------

// Start starts the local sessiondex service if not already running.
func Start(cfg *config.Config, opts Options) (ServiceStatus, error) {
	plat := normPlatform(opts.Platform)
	home := resolveHome(opts.Home)
	waitTimeout := opts.waitTimeout()

	existing := daemon.Status(cfg, true)
	if existing.Running && existing.Port == cfg.Port {
		out := Status(cfg, false, opts)
		applyServerStatus(&out, existing)
		out.Started = boolPtr(false)
		return out, nil
	}

	auto := AutostartStatus(cfg, opts)
	if !opts.NoScan && auto.Installed && auto.ManagerAvailable {
		if plat == "linux" && auto.Backend == "systemd" {
			res := opts.runCmd([]string{"systemctl", "--user", "start", SystemdUnitName}, 10*time.Second)
			if res.ReturnCode == 0 && waitForHealth(cfg, waitTimeout) != nil {
				out := Status(cfg, true, opts)
				out.Started = boolPtr(true)
				return out, nil
			}
		} else if plat == "darwin" && auto.Backend == "launchd" {
			domain := launchdDomain()
			plist := LaunchdPlistPath(home)
			res := opts.runCmd([]string{"launchctl", "kickstart", "-k", domain + "/" + MacOSLabel}, 10*time.Second)
			if res.ReturnCode != 0 && isFile(plist) {
				res = opts.runCmd([]string{"launchctl", "bootstrap", domain, plist}, 10*time.Second)
			}
			if res.ReturnCode == 0 && waitForHealth(cfg, waitTimeout) != nil {
				out := Status(cfg, true, opts)
				out.Started = boolPtr(true)
				return out, nil
			}
		}
	}

	startFn := opts.DaemonStart
	if startFn == nil {
		startFn = daemon.StartDetached
	}
	web := cfg.WebEnabled
	info, err := startFn(cfg, daemon.StartOptions{
		Host:        cfg.Host,
		Port:        cfg.Port,
		WebEnabled:  &web,
		NoScan:      opts.NoScan,
		WaitTimeout: waitTimeout,
		Executable:  opts.Executable,
	})
	if err != nil {
		return ServiceStatus{}, err
	}
	out := Status(cfg, false, opts)
	applyServerStatus(&out, info)
	out.Started = boolPtr(true)
	return out, nil
}

// Stop stops the running sessiondex service (OS-managed or detached).
func Stop(cfg *config.Config, opts Options) (bool, string) {
	plat := normPlatform(opts.Platform)
	timeout := opts.stopTimeout()
	auto := AutostartStatus(cfg, opts)

	if plat == "linux" && auto.Backend == "systemd" && auto.ManagerAvailable && auto.Installed {
		res := opts.runCmd([]string{"systemctl", "--user", "stop", SystemdUnitName}, 10*time.Second)
		if res.ReturnCode == 0 {
			if daemon.ReadServerState(cfg) != nil {
				daemon.StopServer(cfg, timeout)
			}
			return true, "stopped " + SystemdUnitName
		}
	}

	if plat == "darwin" && auto.Backend == "launchd" && auto.ManagerAvailable && auto.Installed {
		domain := launchdDomain()
		if daemon.ReadServerState(cfg) != nil {
			if ok, msg := daemon.StopServer(cfg, timeout); ok {
				return true, msg
			}
		}
		res := opts.runCmd([]string{"launchctl", "bootout", domain + "/" + MacOSLabel}, 10*time.Second)
		if res.ReturnCode == 0 {
			daemon.ClearServerState(cfg, 0)
			return true, "stopped " + MacOSLabel
		}
	}

	return daemon.StopServer(cfg, timeout)
}

// Restart restarts the local sessiondex service to pick up config.toml changes.
func Restart(cfg *config.Config, opts Options) (ServiceStatus, error) {
	Stop(cfg, opts)
	return Start(cfg, opts)
}

// Status returns combined runtime + OS autostart status for CLI, REST API, and MCP.
func Status(cfg *config.Config, probe bool, opts Options) ServiceStatus {
	srv := daemon.Status(cfg, probe)
	auto := AutostartStatus(cfg, opts)
	cfgPath := cfg.ConfigPath
	if cfgPath == "" {
		cfgPath = config.DefaultConfigPathFor(resolveHome(opts.Home), opts.Platform)
	}

	out := ServiceStatus{
		Running:            srv.Running,
		Managed:            srv.Managed,
		PID:                srv.PID,
		Host:               srv.Host,
		Port:               srv.Port,
		URL:                srv.URL,
		WebEnabled:         srv.WebEnabled,
		Healthy:            srv.Healthy,
		LogPath:            srv.LogPath,
		Platform:           auto.Platform,
		Backend:            auto.Backend,
		AutostartEnabled:   auto.Configured,
		AutostartInstalled: auto.Installed,
		ServicePath:        auto.ServicePath,
		ManagerAvailable:   auto.ManagerAvailable,
		IndexExists:        isFile(cfg.IndexPath),
		IndexPath:          cfg.IndexPath,
		ConfigPath:         cfgPath,
		EnsureCommand:      "sessiondex service ensure",
	}
	if !srv.Running {
		if !auto.Configured {
			out.Hint = "Local sessiondex service is stopped (service.autostart is disabled in config). " +
				"Start it before use with `sessiondex service ensure` (or MCP `ensure_service`)."
		} else {
			out.Hint = "Local sessiondex service is stopped. " +
				"Start it with `sessiondex service ensure` (or MCP `ensure_service`)."
		}
	}
	return out
}

// EnsureService idempotently ensures the local background service is running.
//
//   - If already running -> returns immediately (Started = false).
//   - If cfg.Autostart is true and syncIfEnabled is true and not yet installed ->
//     installs OS login autostart first.
//   - If cfg.Autostart is false -> NEVER installs OS login autostart; starts the
//     local server on demand for the current session only.
//   - If start is false (set via Options.Start? Wait: EnsureService defaults to
//     starting unless EnsureServiceWithStart(..., false) is used).
func EnsureService(cfg *config.Config, opts Options) (ServiceStatus, error) {
	return EnsureServiceMode(cfg, true, opts)
}

// EnsureServiceMode is like EnsureService with an explicit start flag (start=false is a read-only probe).
func EnsureServiceMode(cfg *config.Config, start bool, opts Options) (ServiceStatus, error) {
	syncIfEnabled := true
	if opts.SyncIfEnabled != nil {
		syncIfEnabled = *opts.SyncIfEnabled
	}

	st := Status(cfg, true, opts)
	if syncIfEnabled && cfg.Autostart && !st.AutostartInstalled {
		installOpts := opts
		installOpts.Start = false
		if _, err := Install(cfg, installOpts); err != nil {
			return st, err
		}
		st = Status(cfg, true, opts)
	}

	if st.Running || !start {
		st.Started = boolPtr(false)
		return st, nil
	}

	started, err := Start(cfg, opts)
	if err != nil {
		return ServiceStatus{}, err
	}
	started.Hint = ""
	return started, nil
}

func applyServerStatus(dst *ServiceStatus, src daemon.ServerStatus) {
	dst.Running = src.Running
	dst.Managed = src.Managed
	dst.PID = src.PID
	dst.Host = src.Host
	dst.Port = src.Port
	dst.URL = src.URL
	dst.WebEnabled = src.WebEnabled
	dst.Healthy = src.Healthy
	dst.LogPath = src.LogPath
	if src.Running {
		dst.Hint = ""
	}
}
