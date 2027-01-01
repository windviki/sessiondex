package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/service"
)

func (a *App) newConfigCmd() *cobra.Command {
	var (
		listAll     bool
		getMode     bool
		unsetMode   bool
		showOrigin  bool
		showSecrets bool
		configFile  string
		initMode    bool
		noWeb       bool
		noAutostart bool
		noSync      bool
		force       bool
		showPath    bool
		rawMode     bool
		asJSON      bool
	)

	cmd := &cobra.Command{
		Use:   "config [key] [value]",
		Short: "Print, initialize, or read/write individual sessiondex settings (git-config style).",
		Long: `Print, initialize, or read/write individual sessiondex settings (git-config style).

Examples:
  sessiondex config                          # print full resolved config summary
  sessiondex config --list [--show-origin]   # print all key=value pairs
  sessiondex config web.enabled              # read one setting
  sessiondex config server.port 9000         # write one setting to config.toml
  sessiondex config service.autostart false  # disable OS login autostart
  sessiondex config --unset server.port      # revert a setting to default`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var key, value string
			hasKey := len(args) >= 1
			hasValue := len(args) >= 2
			if hasKey {
				key = args[0]
			}
			if hasValue {
				value = args[1]
			}

			target := a.resolveConfigPath(configFile)

			if showPath {
				a.outf("%s\n", target)
				return nil
			}

			if rawMode {
				fi, err := os.Stat(target)
				if err != nil || fi.IsDir() {
					a.errf("%s (run `sessiondex config --init`)\n",
						a.styleWarn(fmt.Sprintf("config file does not exist yet: %s", target)))
					return exitErr(1)
				}
				rawBytes, err := os.ReadFile(target)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(1)
				}
				rawBytes = bytes.TrimPrefix(rawBytes, []byte{0xEF, 0xBB, 0xBF})
				_, err = a.Stdout.Write(rawBytes)
				return err
			}

			if initMode {
				if hasKey || hasValue || listAll || unsetMode || getMode {
					a.errf("%s\n", a.styleErr("--init cannot be combined with key/value, --list, --get, or --unset"))
					return exitErr(2)
				}
				webEn := !noWeb
				autoEn := !noAutostart
				written, err := config.WriteDefaultConfig(target, config.DefaultConfigOptions{
					WebEnabled: &webEn,
					Autostart:  &autoEn,
					Overwrite:  force,
				})
				if err != nil {
					if errors.Is(err, os.ErrExist) {
						a.errf("%s (pass --force to overwrite)\n", a.styleWarn(err.Error()))
						return exitErr(1)
					}
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(1)
				}
				syncNote := ""
				if !noSync && canSyncServiceImplicitly() {
					if loaded, lerr := config.Load(written); lerr == nil {
						if syncRes, serr := service.Sync(loaded, service.Options{Start: false, Stop: false}); serr == nil {
							syncNote = fmt.Sprintf(", autostart_service=%s:%s", syncRes.Action, syncRes.Backend)
						}
					}
				}
				a.outf("%s %s (web.enabled=%t, service.autostart=%t%s)\n",
					a.styleOK("wrote"), written, webEn, autoEn, syncNote)
				return nil
			}

			if unsetMode {
				if !hasKey || hasValue {
					a.errf("%s\n", a.styleErr("--unset requires exactly one <key> argument"))
					return exitErr(2)
				}
				res, err := config.UnsetConfigValue(key, target)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				var syncRes *service.AutostartInfo
				if res.AutostartTouched && !noSync && canSyncServiceImplicitly() {
					if loaded, lerr := config.Load(target); lerr == nil {
						if sr, serr := service.Sync(loaded, service.Options{Start: false, Stop: false}); serr == nil {
							syncRes = &sr
						}
					}
				}
				if asJSON {
					out, err := structToMapWithExtra(res, "service_sync", syncRes)
					if err != nil {
						return err
					}
					return a.writeJSON(out)
				}
				eff := config.FormatScalar(res.Value, "")
				if eff == "" {
					eff = "(unset)"
				}
				a.outf("%s %s (effective: %s, source: %s)\n",
					a.styleOK("unset"), res.Key, eff, res.Source)
				return nil
			}

			if listAll {
				if hasKey || hasValue || getMode {
					a.errf("%s\n", a.styleErr("--list cannot be combined with <key>/<value> or --get"))
					return exitErr(2)
				}
				info, err := config.InspectConfig(target, showSecrets)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				if asJSON {
					return a.writeJSON(info.Entries)
				}
				for _, entry := range info.Entries {
					valStr := config.FormatScalar(entry.Value, entry.Type)
					if showOrigin {
						a.outf("%s\t%s=%s\n", entry.Source, entry.Key, valStr)
					} else {
						a.outf("%s=%s\n", entry.Key, valStr)
					}
				}
				return nil
			}

			if getMode {
				if !hasKey || hasValue {
					a.errf("%s\n", a.styleErr("--get requires exactly one <key> argument"))
					return exitErr(2)
				}
			}

			// Single-key read: `sessiondex config <key>` or `sessiondex config --get <key>`
			if hasKey && !hasValue {
				incSec := !asJSON || showSecrets
				entry, err := config.GetConfigEntry(key, target, incSec)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				if asJSON {
					return a.writeJSON(entry)
				}
				if entry.Value == nil {
					return exitErr(1)
				}
				valStr := config.FormatScalar(entry.Value, entry.Type)
				if showOrigin {
					a.outf("%s\t%s\n", entry.Source, valStr)
				} else {
					a.outf("%s\n", valStr)
				}
				return nil
			}

			// Single-key write: `sessiondex config <key> <value>`
			if hasKey && hasValue {
				res, err := config.SetConfigValue(key, value, target)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				var syncRes *service.AutostartInfo
				if res.AutostartTouched && !noSync && canSyncServiceImplicitly() {
					if loaded, lerr := config.Load(target); lerr == nil {
						if sr, serr := service.Sync(loaded, service.Options{Start: false, Stop: false}); serr == nil {
							syncRes = &sr
						}
					}
				}
				if asJSON {
					out, err := structToMapWithExtra(res, "service_sync", syncRes)
					if err != nil {
						return err
					}
					return a.writeJSON(out)
				}
				shownVal := "(unset)"
				if res.FileValue != nil {
					shownVal = config.FormatScalar(res.FileValue, "")
				}
				a.outf("%s %s = %s -> %s\n", a.styleOK("set"), res.Key, shownVal, res.ConfigPath)
				if res.EnvOverride {
					a.errf("%s %s currently overrides config.toml (effective value: %s)\n",
						a.styleWarn("note:"), res.Source, config.FormatScalar(res.Value, ""))
				}
				if syncRes != nil {
					a.outf("%s\n", a.styleDim(fmt.Sprintf("autostart %s (%s) -> %s",
						syncRes.Action, syncRes.Backend, syncRes.ServicePath)))
				}
				return nil
			}

			// Default: print full resolved configuration summary.
			info, err := config.InspectConfig(target, showSecrets)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			cfg, err := config.Load(target)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			auto := service.AutostartStatus(cfg, service.Options{})
			if asJSON {
				out, err := structToMapWithExtra(info, "autostart_status", auto)
				if err != nil {
					return err
				}
				return a.writeJSON(out)
			}

			existsTag := a.styleDim("not created (run `sessiondex config --init` or `sessiondex config <key> <val>`)")
			if info.ConfigExists {
				existsTag = a.styleOK("loaded")
			}
			a.outf("config file: %s (%s)\n", target, existsTag)

			tbl := newTable("sessiondex configuration",
				colSpec{header: "key"},
				colSpec{header: "value"},
				colSpec{header: "source"},
			)
			for _, entry := range info.Entries {
				var valDisp string
				if entry.Sensitive {
					if showSecrets {
						valDisp = config.FormatScalar(entry.Value, entry.Type)
						if valDisp == "" {
							valDisp = "(unset)"
						}
					} else if cfg.Token != "" {
						valDisp = a.styleOK("set")
					} else {
						valDisp = a.styleDim("none")
					}
				} else {
					valDisp = config.FormatScalar(entry.Value, entry.Type)
				}
				srcDisp := entry.Source
				if strings.HasPrefix(srcDisp, "file:") {
					srcDisp = "file"
				}
				tbl.addRow(a.styleCyan(entry.Key), valDisp, a.styleDim(srcDisp))
			}
			tbl.render(a, a.Stdout)

			autoInst := "not installed"
			if auto.Installed {
				autoInst = "installed"
			}
			a.outf("autostart service: %s (%s) -> %s\n", auto.Backend, autoInst, auto.ServicePath)
			a.outf("%s\n", a.styleDim("tip: `sessiondex config --list` · `sessiondex config <key>` · `sessiondex config <key> <value>` · `sessiondex config --unset <key>`"))
			return nil
		},
	}

	f := cmd.Flags()
	f.BoolVarP(&listAll, "list", "l", false, "list all config keys as key=value (git-config style)")
	f.BoolVar(&getMode, "get", false, "read a single config key (git-config style alias)")
	f.BoolVar(&unsetMode, "unset", false, "remove a key from config.toml (falls back to default/env)")
	f.BoolVar(&showOrigin, "show-origin", false, "prefix values with their source (default / file:... / env:...)")
	f.BoolVar(&showSecrets, "show-secrets", false, "reveal sensitive values such as server.token")
	f.StringVarP(&configFile, "file", "f", "", "target a specific config.toml file")
	f.BoolVar(&initMode, "init", false, "write a starter config.toml")
	f.BoolVar(&noWeb, "no-web", false, "with --init: write web.enabled = false (disable local Web UI hosting)")
	f.BoolVar(&noAutostart, "no-autostart", false, "with --init: write service.autostart = false (disable OS autostart)")
	f.BoolVar(&noSync, "no-sync", false, "skip syncing OS autostart when changing service.autostart or running --init")
	f.BoolVar(&force, "force", false, "with --init: overwrite an existing config.toml")
	f.BoolVar(&showPath, "path", false, "print only the config file path")
	f.BoolVar(&rawMode, "raw", false, "print the raw config.toml file contents")
	f.BoolVar(&asJSON, "json", false, "print machine-readable JSON")
	return cmd
}
