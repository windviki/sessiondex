package main

import (
	"context"
	"os"

	"github.com/windviki/sessiondex/internal/api"
	_ "github.com/windviki/sessiondex/internal/archive/collectors"
	"github.com/windviki/sessiondex/internal/cli"
	"github.com/windviki/sessiondex/internal/config"
)

func wireDefaultServeFunc() {
	cli.DefaultServeFunc = func(ctx context.Context, cfg *config.Config, opts cli.ServeOptions) error {
		return api.ListenAndServe(ctx, cfg, api.ServeOptions{
			Host:        opts.Host,
			Port:        opts.Port,
			WebEnabled:  opts.WebEnabled,
			NoScan:      opts.NoScan,
			LogToFile:   opts.LogToFile,
			Token:       opts.Token,
			OpenBrowser: opts.OpenBrowser,
		})
	}
}

func main() {
	wireDefaultServeFunc()
	os.Exit(cli.Execute())
}
