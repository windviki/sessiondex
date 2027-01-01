package cli

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/service"
)

func (a *App) newServiceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Manage the local background service and cross-platform login autostart.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(
		a.newServiceStatusCmd(),
		a.newServiceEnsureCmd(),
		a.newServiceStartCmd(),
		a.newServiceStopCmd(),
		a.newServiceRestartCmd(),
		a.newServiceInstallCmd(),
		a.newServiceUninstallCmd(),
		a.newServiceEnableCmd(),
		a.newServiceDisableCmd(),
		a.newServiceSyncCmd(),
	)
	return cmd
}

func (a *App) newServiceStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show local service runtime state and OS login autostart registration.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			st := service.Status(cfg, true, service.Options{})
			if asJSON {
				return a.writeJSON(st)
			}
			if st.Running {
				webNote := "Web UI on"
				if !st.WebEnabled {
					webNote = "Web UI off"
				}
				pidNote := ""
				if st.PID != nil {
					pidNote = fmt.Sprintf("  pid=%d", *st.PID)
				}
				a.outf("service:   %s at %s (%s)%s\n", a.styleOK("running"), st.URL, webNote, pidNote)
			} else {
				a.outf("service:   %s\n", a.styleWarnOut("stopped"))
			}
			autoCfg := a.styleOK("enabled")
			if !st.AutostartEnabled {
				autoCfg = a.styleWarnOut("disabled")
			}
			autoInst := a.styleDim("not installed")
			if st.AutostartInstalled {
				autoInst = a.styleOK("installed")
			}
			a.outf("autostart: %s in config (%s: %s)\n", autoCfg, st.Backend, autoInst)
			a.outf("unit/key:  %s\n", st.ServicePath)
			a.outf("config:    %s\n", st.ConfigPath)
			idxState := "missing"
			if st.IndexExists {
				idxState = "present"
			}
			a.outf("index:     %s (%s)\n", st.IndexPath, idxState)
			if st.Hint != "" {
				a.outf("%s\n", a.styleDim(st.Hint))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceEnsureCmd() *cobra.Command {
	var (
		noScan bool
		noSync bool
		waitS  float64
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "ensure",
		Short: "Idempotently ensure the local background service is running (agent-friendly).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			syncFlag := !noSync && canSyncServiceImplicitly()
			res, err := service.EnsureServiceMode(cfg, true, service.Options{
				NoScan:        noScan,
				SyncIfEnabled: &syncFlag,
				WaitTimeout:   time.Duration(waitS * float64(time.Second)),
			})
			if err != nil {
				if asJSON {
					_ = a.writeJSON(map[string]any{
						"running": false,
						"started": false,
						"error":   err.Error(),
					})
				} else {
					a.errf("%s\n", a.styleErr(err.Error()))
				}
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			verb := "already running"
			if res.Started != nil && *res.Started {
				verb = "started"
			}
			pidNote := ""
			if res.PID != nil {
				pidNote = fmt.Sprintf("  pid=%d", *res.PID)
			}
			autoTag := "off"
			if res.AutostartEnabled {
				autoTag = "on"
			}
			a.outf("%s -> %s%s  (autostart=%s)\n",
				a.styleOK("sessiondex service "+verb), res.URL, pidNote, autoTag)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&noScan, "no-scan", false, "disable background scan if starting a new server")
	f.BoolVar(&noSync, "no-sync", false, "do not register OS autostart even if service.autostart=true")
	f.Float64Var(&waitS, "wait", 8.0, "seconds to wait for /api/health readiness")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceStartCmd() *cobra.Command {
	var (
		noScan bool
		waitS  float64
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the local background service.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			res, err := service.Start(cfg, service.Options{
				NoScan:      noScan,
				WaitTimeout: time.Duration(waitS * float64(time.Second)),
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			verb := "already running"
			if res.Started != nil && *res.Started {
				verb = "started"
			}
			pidNote := ""
			if res.PID != nil {
				pidNote = fmt.Sprintf("  pid=%d", *res.PID)
			}
			a.outf("%s -> %s%s\n", a.styleOK("sessiondex service "+verb), res.URL, pidNote)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&noScan, "no-scan", false, "disable background scanning")
	f.Float64Var(&waitS, "wait", 8.0, "seconds to wait for /api/health readiness")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceStopCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the running local background service.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			ok, msg := service.Stop(cfg, service.Options{})
			if asJSON {
				if err := a.writeJSON(map[string]any{"stopped": ok, "message": msg}); err != nil {
					return err
				}
				if !ok {
					return exitErr(1)
				}
				return nil
			}
			if ok {
				a.outf("%s\n", a.styleOK(msg))
				return nil
			}
			a.errf("%s\n", a.styleWarn(msg))
			return exitErr(1)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceRestartCmd() *cobra.Command {
	var (
		noScan bool
		waitS  float64
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart the local background service to pick up config.toml changes.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			res, err := service.Restart(cfg, service.Options{
				NoScan:      noScan,
				WaitTimeout: time.Duration(waitS * float64(time.Second)),
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			pidNote := ""
			if res.PID != nil {
				pidNote = fmt.Sprintf("  pid=%d", *res.PID)
			}
			a.outf("%s -> %s%s\n", a.styleOK("sessiondex service restarted"), res.URL, pidNote)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&noScan, "no-scan", false, "disable background scanning")
	f.Float64Var(&waitS, "wait", 8.0, "seconds to wait for /api/health readiness")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceInstallCmd() *cobra.Command {
	var (
		noStart bool
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install/register the platform login autostart service (systemd / launchd / Windows).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			res, err := service.Install(cfg, service.Options{Start: !noStart})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			a.outf("%s (%s) -> %s\n", a.styleOK("autostart installed"), res.Backend, res.ServicePath)
			if res.Note != "" {
				a.outf("%s\n", a.styleDim(res.Note))
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&noStart, "no-start", false, "register login autostart without starting now")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceUninstallCmd() *cobra.Command {
	var (
		stopRunning bool
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the platform login autostart service registration.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			res := service.Uninstall(cfg, service.Options{Stop: stopRunning})
			if asJSON {
				return a.writeJSON(res)
			}
			removed := false
			if res.Removed != nil {
				removed = *res.Removed
			}
			a.outf("%s (%s)  removed=%t\n", a.styleOK("autostart uninstalled"), res.Backend, removed)
			if res.Stopped != "" {
				a.outf("%s\n", a.styleDim(res.Stopped))
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&stopRunning, "stop", false, "also stop the currently running server")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceEnableCmd() *cobra.Command {
	var (
		noStart bool
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "enable",
		Short: "Set `service.autostart = true` in config.toml and install the OS autostart service.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			target := a.resolveConfigPath("")
			res, err := service.Enable(target, service.Options{Start: !noStart})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			a.outf("%s (%s) -> %s\n", a.styleOK("autostart enabled"), res.Service.Backend, res.Service.ServicePath)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&noStart, "no-start", false, "enable login autostart without starting now")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceDisableCmd() *cobra.Command {
	var (
		stopRunning bool
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "disable",
		Short: "Set `service.autostart = false` in config.toml and remove the OS autostart service.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			target := a.resolveConfigPath("")
			res, err := service.Disable(target, service.Options{Stop: stopRunning})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			a.outf("%s (%s); agents can still start on demand via `sessiondex service ensure`\n",
				a.styleWarnOut("autostart disabled"), res.Service.Backend)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&stopRunning, "stop", false, "also stop the currently running server")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newServiceSyncCmd() *cobra.Command {
	var (
		startNow bool
		stopNow  bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Reconcile OS login autostart registration with config.toml (`service.autostart`).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			res, err := service.Sync(cfg, service.Options{Start: startNow, Stop: stopNow})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			a.outf("%s (%s, %s) -> %s\n", a.styleOK("autostart synced"), res.Action, res.Backend, res.ServicePath)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&startNow, "start", false, "start now if service.autostart=true")
	f.BoolVar(&stopNow, "stop", false, "stop now if service.autostart=false")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}
