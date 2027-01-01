package main

import (
	"os"

	"github.com/windviki/sessiondex/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
