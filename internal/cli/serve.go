package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/service"
)

// ServeOptions carries resolved HTTP/Web/MCP server options for foreground serve/web modes.
type ServeOptions struct {
	Host        string
	Port        int
	WebEnabled  bool
	NoScan      bool
	LogToFile   bool
	Token       string
	OpenBrowser bool
}

// ServeFunc is the decoupled HTTP server entrypoint wired by cmd/sessiondex (or mocked in tests).
type ServeFunc func(ctx context.Context, cfg *config.Config, opts ServeOptions) error

// DefaultServeFunc is invoked by `sessiondex serve` and `sessiondex web` in foreground mode.
// Wire it to `api.ListenAndServe` in cmd/sessiondex/main.go (or override in CLI tests).
var DefaultServeFunc ServeFunc

// OpenBrowserFunc opens a URL in the user's default browser (overridable in tests).
var OpenBrowserFunc = defaultOpenBrowser

func defaultOpenBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

func (a *App) runForegroundServe(ctx context.Context, cfg *config.Config, opts ServeOptions) error {
	if DefaultServeFunc == nil {
		a.errf("%s\n", a.styleErr("HTTP server backend is not configured (cli.DefaultServeFunc is nil)"))
		return exitErr(1)
	}

	effCfg := cfg.Clone()
	effCfg.Host = opts.Host
	effCfg.Port = opts.Port
	effCfg.WebEnabled = opts.WebEnabled
	if opts.NoScan {
		effCfg.ScanInterval = 0
	}
	if opts.Token != "" {
		effCfg.Token = opts.Token
	}

	var logFile *os.File
	if opts.LogToFile {
		lp := daemon.LogPath(effCfg)
		if err := os.MkdirAll(filepath.Dir(lp), 0o755); err == nil {
			if fh, err := os.OpenFile(lp, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				logFile = fh
				defer func() { _ = logFile.Close() }()
			}
		}
	}

	url := daemon.ServerURL(effCfg.Host, effCfg.Port)
	if logFile != nil {
		fmt.Fprintf(logFile, "sessiondex serving at %s (web_enabled=%t)\n", url, effCfg.WebEnabled)
	} else if effCfg.WebEnabled {
		a.errf("%s -> %s  (REST: /api, MCP: /mcp)\n", a.styleOK("sessiondex Web UI"), url)
	} else {
		a.errf("%s -> %sapi/health  (Web UI disabled; enable via config.toml [web] enabled = true or --web)\n",
			a.styleWarn("sessiondex API/MCP"), url)
	}

	if _, err := daemon.WriteServerState(effCfg, effCfg.Host, effCfg.Port, effCfg.WebEnabled, os.Getpid()); err != nil {
		a.errf("%s\n", a.styleWarn(fmt.Sprintf("warning: could not write server state: %v", err)))
	}
	defer daemon.ClearServerState(effCfg, os.Getpid())

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if opts.OpenBrowser {
		go func() {
			for i := 0; i < 30; i++ {
				select {
				case <-sigCtx.Done():
					return
				default:
				}
				if daemon.ProbeHealth(effCfg.Host, effCfg.Port, 300*time.Millisecond) != nil {
					if OpenBrowserFunc != nil {
						_ = OpenBrowserFunc(url)
					}
					return
				}
				time.Sleep(150 * time.Millisecond)
			}
		}()
	}

	if err := DefaultServeFunc(sigCtx, effCfg, opts); err != nil {
		a.errf("%s\n", a.styleErr(err.Error()))
		return exitErr(1)
	}
	return nil
}

func (a *App) newServeCmd() *cobra.Command {
	var (
		host        string
		port        int
		webFlag     bool
		noWebFlag   bool
		noScan      bool
		detach      bool
		noAutostart bool
		logToFile   bool
		token       string
	)

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the local HTTP (+Web UI +MCP) search service.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			webTri, err := triStateBool(cmd, "web", "no-web")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			effHost := cfg.Host
			hostChanged := cmd.Flags().Changed("host") && strings.TrimSpace(host) != ""
			if hostChanged {
				effHost = strings.TrimSpace(host)
			}
			effPort := cfg.Port
			portChanged := cmd.Flags().Changed("port")
			if portChanged {
				effPort = port
			}
			effWeb := cfg.WebEnabled
			if webTri != nil {
				effWeb = *webTri
			}
			effToken := cfg.Token
			if cmd.Flags().Changed("token") {
				effToken = token
			}

			effCfg := cfg.Clone()
			effCfg.Host = effHost
			effCfg.Port = effPort
			effCfg.WebEnabled = effWeb
			effCfg.Token = effToken
			if noScan {
				effCfg.ScanInterval = 0
			}

			if detach {
				autoNote := ""
				if !noAutostart && !hostChanged && !portChanged && webTri == nil && service.ShouldAutoInstall(effCfg) {
					curAuto := service.AutostartStatus(effCfg, service.Options{})
					if !curAuto.Installed {
						if inst, ierr := service.Install(effCfg, service.Options{Start: false}); ierr == nil {
							autoNote = fmt.Sprintf("  autostart=%s (disable: `sessiondex config service.autostart false`)", inst.Backend)
						}
					}
				}
				w := effWeb
				var extraEnv []string
				if cmd.Flags().Changed("token") && effToken != "" {
					extraEnv = append(extraEnv, "SESSIONDEX_TOKEN="+effToken)
				}
				info, derr := daemon.StartDetached(effCfg, daemon.StartOptions{
					Host:       effHost,
					Port:       effPort,
					WebEnabled: &w,
					NoScan:     noScan,
					Env:        extraEnv,
				})
				if derr != nil {
					a.errf("%s\n", a.styleErr(derr.Error()))
					return exitErr(1)
				}
				webNote := "REST + MCP (Web UI disabled)"
				if info.WebEnabled {
					webNote = "Web UI + REST + MCP"
				}
				pidVal := 0
				if info.PID != nil {
					pidVal = *info.PID
				}
				a.outf("%s (%s) at %s  pid=%d  log=%s%s\n",
					a.styleOK("sessiondex server running"), webNote, info.URL, pidVal, info.LogPath, autoNote)
				return nil
			}

			return a.runForegroundServe(cmd.Context(), effCfg, ServeOptions{
				Host:       effHost,
				Port:       effPort,
				WebEnabled: effWeb,
				NoScan:     noScan,
				LogToFile:  logToFile,
				Token:      effToken,
			})
		},
	}

	f := cmd.Flags()
	f.StringVar(&host, "host", "", "bind address (overrides config.toml)")
	f.IntVar(&port, "port", 0, "listen port (overrides config.toml)")
	f.BoolVar(&webFlag, "web", false, "enable the embedded Web UI at /")
	f.BoolVar(&noWebFlag, "no-web", false, "disable the embedded Web UI at /")
	f.BoolVar(&noScan, "no-scan", false, "disable background scanning")
	f.BoolVarP(&detach, "detach", "d", false, "run in the background as a local daemon")
	f.BoolVar(&noAutostart, "no-autostart", false, "with --detach: skip automatic login autostart registration")
	f.BoolVar(&logToFile, "log-to-file", false, "redirect stdout/stderr to server.log")
	_ = f.MarkHidden("log-to-file")
	f.StringVar(&token, "token", "", "bearer token for HTTP API authentication")
	return cmd
}

func (a *App) newWebCmd() *cobra.Command {
	var (
		host        string
		port        int
		detach      bool
		openBrowser bool
		noScan      bool
		noAutostart bool
		force       bool
	)

	cmd := &cobra.Command{
		Use:   "web",
		Short: "Start (or connect to) the local Web UI for human session search and browsing.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if !cfg.WebEnabled && !force {
				cfgLoc := cfg.ConfigPath
				if cfgLoc == "" {
					cfgLoc = config.DefaultConfigPath()
				}
				a.errf("%s (%s or SESSIONDEX_WEB=0).\nSet `[web] enabled = true` (or run `sessiondex config web.enabled true`), unset SESSIONDEX_WEB, or pass `--force`.\n",
					a.styleWarn("Web UI hosting is disabled in configuration"), cfgLoc)
				return exitErr(1)
			}

			effHost := cfg.Host
			hostChanged := cmd.Flags().Changed("host") && strings.TrimSpace(host) != ""
			if hostChanged {
				effHost = strings.TrimSpace(host)
			}
			effPort := cfg.Port
			portChanged := cmd.Flags().Changed("port")
			if portChanged {
				effPort = port
			}

			effCfg := cfg.Clone()
			effCfg.Host = effHost
			effCfg.Port = effPort
			effCfg.WebEnabled = true

			srv := daemon.Status(effCfg, true)
			if srv.Running && srv.Port == effPort && srv.WebEnabled {
				a.outf("%s -> %s\n", a.styleOK("sessiondex Web UI already running"), srv.URL)
				if openBrowser && OpenBrowserFunc != nil {
					_ = OpenBrowserFunc(srv.URL)
				}
				return nil
			}

			if detach {
				if !noAutostart && !hostChanged && !portChanged && service.ShouldAutoInstall(effCfg) {
					if !service.AutostartStatus(effCfg, service.Options{}).Installed {
						_, _ = service.Install(effCfg, service.Options{Start: false})
					}
				}
				w := true
				info, derr := daemon.StartDetached(effCfg, daemon.StartOptions{
					Host:       effHost,
					Port:       effPort,
					WebEnabled: &w,
					NoScan:     noScan,
				})
				if derr != nil {
					a.errf("%s\n", a.styleErr(derr.Error()))
					return exitErr(1)
				}
				pidVal := 0
				if info.PID != nil {
					pidVal = *info.PID
				}
				a.outf("%s -> %s  pid=%d\n", a.styleOK("sessiondex Web UI running"), info.URL, pidVal)
				if openBrowser && OpenBrowserFunc != nil {
					_ = OpenBrowserFunc(info.URL)
				}
				return nil
			}

			return a.runForegroundServe(cmd.Context(), effCfg, ServeOptions{
				Host:        effHost,
				Port:        effPort,
				WebEnabled:  true,
				NoScan:      noScan,
				Token:       effCfg.Token,
				OpenBrowser: openBrowser,
			})
		},
	}

	f := cmd.Flags()
	f.StringVar(&host, "host", "", "bind address (overrides config.toml)")
	f.IntVar(&port, "port", 0, "listen port (overrides config.toml)")
	f.BoolVarP(&detach, "detach", "d", false, "start in the background and return immediately")
	f.BoolVarP(&openBrowser, "open", "o", false, "open the Web UI in your default browser")
	f.BoolVar(&noScan, "no-scan", false, "disable background scanning")
	f.BoolVar(&noAutostart, "no-autostart", false, "skip automatic login autostart registration")
	f.BoolVar(&force, "force", false, "host Web UI even if web.enabled = false in config.toml")
	return cmd
}

func (a *App) newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop a running background service (`sessiondex service start/ensure`, `serve -d`, or `web -d`).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			ok, msg := service.Stop(cfg, service.Options{})
			if ok {
				a.outf("%s\n", a.styleOK(msg))
				return nil
			}
			a.errf("%s\n", a.styleWarn(msg))
			return exitErr(1)
		},
	}
}
