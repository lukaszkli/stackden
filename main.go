// Stackden runs each project's Docker stack in its own container with a private
// Docker daemon. The same binary is the CLI on the host, the main process of
// every den and the dashboard.
package main

import (
	"embed"
	"os"

	"github.com/lukaszkli/stackden/internal/cli"
)

// version is set at release time.
var version = "dev"

//go:embed all:agent .claude-plugin/marketplace.json
var plugin embed.FS

func main() {
	os.Exit(cli.Main(version, plugin, os.Args[1:]))
}
