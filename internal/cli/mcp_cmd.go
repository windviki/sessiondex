package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/mcpserver"
	"github.com/windviki/sessiondex/internal/model"
)

func (a *App) newMCPCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Run the MCP server over stdio (for agent tool registration).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Zero banner pollution on stdout: MCP JSON-RPC owns stdout exclusively.
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", err.Error())
				return exitErr(2)
			}
			sigCtx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			srv := mcpserver.NewServer(cfg)
			if err := srv.RunStdio(sigCtx); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
					return nil
				}
				a.errf("mcp server error: %v\n", err)
				return exitErr(1)
			}
			return nil
		},
	}
}

func (a *App) newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print sessiondex version and exit.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintf(a.Stdout, "sessiondex %s\n", model.Version)
			return nil
		},
	}
}
