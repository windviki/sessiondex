// Package cli implements the complete sessiondex command-line interface using Cobra.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
)

// ExitError carries an explicit process exit code without calling os.Exit
// inside command handlers, keeping CLI execution testable and race-safe.
type ExitError struct {
	Code   int
	Msg    string
	Silent bool
}

func (e *ExitError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func exitErr(code int) error {
	return &ExitError{Code: code, Silent: true}
}

// App encapsulates CLI IO streams, global flags, and injectable hooks for tests.
type App struct {
	Stdout     io.Writer
	Stderr     io.Writer
	Stdin      io.Reader
	IsTTY      func(io.Writer) bool
	IsStdinTTY func(io.Reader) bool

	globalConfig string
	globalIndex  string
	showVersion  bool
}

// Option customizes a new CLI App / root command.
type Option func(*App)

// WithIO overrides stdin, stdout, and stderr (primarily for tests).
func WithIO(stdin io.Reader, stdout, stderr io.Writer) Option {
	return func(a *App) {
		if stdin != nil {
			a.Stdin = stdin
		}
		if stdout != nil {
			a.Stdout = stdout
		}
		if stderr != nil {
			a.Stderr = stderr
		}
	}
}

// WithTTY overrides TTY detection predicates (primarily for tests).
func WithTTY(outTTY func(io.Writer) bool, inTTY func(io.Reader) bool) Option {
	return func(a *App) {
		if outTTY != nil {
			a.IsTTY = outTTY
		}
		if inTTY != nil {
			a.IsStdinTTY = inTTY
		}
	}
}

func defaultIsWriterTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func defaultIsReaderTTY(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// NewApp constructs a CLI App with standard OS streams and optional overrides.
func NewApp(opts ...Option) *App {
	a := &App{
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
		Stdin:      os.Stdin,
		IsTTY:      defaultIsWriterTTY,
		IsStdinTTY: defaultIsReaderTTY,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a
}

// NewRootCmd builds the full Cobra command tree for sessiondex.
func NewRootCmd(opts ...Option) *cobra.Command {
	a := NewApp(opts...)
	return a.RootCommand()
}

// RootCommand constructs the root Cobra command bound to a.
func (a *App) RootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "sessiondex",
		Short: "Local full-text search & export over AI coding-agent session histories.",
		Long:  "Local full-text search & export over AI coding-agent session histories.",
		// Do not dump full usage on runtime errors; we print concise diagnostics ourselves.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if a.showVersion {
				fmt.Fprintf(a.Stdout, "sessiondex %s\n", model.Version)
				return nil
			}
			return cmd.Help()
		},
	}

	root.SetOut(a.Stdout)
	root.SetErr(a.Stderr)
	root.SetIn(a.Stdin)
	root.CompletionOptions.DisableDefaultCmd = true

	pf := root.PersistentFlags()
	pf.StringVar(&a.globalConfig, "config", "", "explicit path to config.toml (shorthand -f before subcommand)")
	pf.StringVar(&a.globalIndex, "index", "", "override path to index.sqlite")
	root.Flags().BoolVar(&a.showVersion, "version", false, "print sessiondex version and exit")

	// Register all top-level subcommands.
	root.AddCommand(
		a.newVersionCmd(),
		a.newScanCmd(),
		a.newSearchCmd(),
		a.newSessionsCmd(),
		a.newShowCmd(),
		a.newExportCmd(),
		a.newStatsCmd(),
		a.newStatusCmd(),
		a.newModelsCmd(),
		a.newAgentsCmd(),
		a.newToolsCmd(),
		a.newDeleteCmd(),
		a.newArchiveCmd(),
		a.newServeCmd(),
		a.newWebCmd(),
		a.newStopCmd(),
		a.newServiceCmd(),
		a.newConfigCmd(),
		a.newMCPCmd(),
	)

	return root
}

// Execute runs the CLI with os.Args[1:] and returns the process exit code.
func Execute() int {
	return ExecuteArgs(context.Background(), os.Args[1:])
}

// normalizeLeadingConfigShort rewrites root-level `-f <path>` / `-f=<path>`
// appearing before the subcommand into `--config` so subcommands like `show`,
// `export` (`-f`/`--format`), and `config`/`archive mounts` (`-f`/`--file`)
// can keep their own `-f` shorthands without pflag conflicts.
func normalizeLeadingConfigShort(args []string) []string {
	out := make([]string, 0, len(args))
	beforeSubcmd := true
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if beforeSubcmd {
			if arg == "--" {
				beforeSubcmd = false
				out = append(out, arg)
				continue
			}
			if arg == "-f" {
				out = append(out, "--config")
				if i+1 < len(args) {
					i++
					out = append(out, args[i])
				}
				continue
			}
			if strings.HasPrefix(arg, "-f=") {
				out = append(out, "--config="+strings.TrimPrefix(arg, "-f="))
				continue
			}
			if arg == "--config" || arg == "--index" {
				out = append(out, arg)
				if i+1 < len(args) {
					i++
					out = append(out, args[i])
				}
				continue
			}
			if strings.HasPrefix(arg, "-") {
				out = append(out, arg)
				continue
			}
			// First non-flag positional token is the subcommand name.
			beforeSubcmd = false
		}
		out = append(out, arg)
	}
	return out
}

// ExecuteArgs runs the CLI with explicit args and options, returning the exit code.
func ExecuteArgs(ctx context.Context, args []string, opts ...Option) int {
	a := NewApp(opts...)
	cmd := a.RootCommand()
	cmd.SetArgs(normalizeLeadingConfigShort(args))
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		if !ee.Silent && ee.Msg != "" {
			a.errf("%s\n", a.styleErr(ee.Msg))
		}
		return ee.Code
	}
	// Cobra argument / flag parsing errors exit with code 2 (matching Typer/Click).
	a.errf("%s\n", a.styleErr(err.Error()))
	return 2
}

// loadConfig loads runtime configuration applying global --config / --index flags.
func (a *App) loadConfig(explicitConfig string) (*config.Config, error) {
	cfgPath := strings.TrimSpace(explicitConfig)
	if cfgPath == "" {
		cfgPath = strings.TrimSpace(a.globalConfig)
	}
	opts := config.LoadOptions{
		ConfigPath: cfgPath,
	}
	if idxOverride := strings.TrimSpace(a.globalIndex); idxOverride != "" {
		v := idxOverride
		opts.Overrides = &config.CLIOverrides{IndexPath: &v}
	}
	return config.LoadWithOptions(opts)
}

// resolveConfigPath returns the effective config.toml path for config/mount editors.
func (a *App) resolveConfigPath(explicitConfig string) string {
	cfgPath := strings.TrimSpace(explicitConfig)
	if cfgPath == "" {
		cfgPath = strings.TrimSpace(a.globalConfig)
	}
	return config.ResolveConfigPath(cfgPath)
}

// openIndex opens an existing SQLite index or prints a helpful missing-index error.
func (a *App) openIndex(cfg *config.Config) (*index.Index, error) {
	if cfg == nil {
		var err error
		cfg, err = a.loadConfig("")
		if err != nil {
			a.errf("%s\n", a.styleErr(err.Error()))
			return nil, exitErr(2)
		}
	}
	fi, err := os.Stat(cfg.IndexPath)
	if err != nil || fi.IsDir() {
		a.errf("%s\n", a.styleWarn(fmt.Sprintf(
			"index not found at %s; start the local service with `sessiondex service ensure` or run `sessiondex scan` first",
			cfg.IndexPath,
		)))
		return nil, exitErr(1)
	}
	idx, err := index.Open(cfg.IndexPath, index.WithCacheMissThreshold(cfg.CacheMissThreshold))
	if err != nil {
		a.errf("%s\n", a.styleErr(fmt.Sprintf("failed to open index %s: %v", cfg.IndexPath, err)))
		return nil, exitErr(1)
	}
	return idx, nil
}

// canSyncServiceImplicitly matches Python's _can_sync_service_implicitly().
func canSyncServiceImplicitly() bool {
	if os.Getenv("SESSIONDEX_NO_SERVICE_SYNC") != "" {
		return false
	}
	if (testing.Testing() || os.Getenv("PYTEST_CURRENT_TEST") != "") && os.Getenv("SESSIONDEX_FAKE_HOME") == "" {
		return false
	}
	return true
}
