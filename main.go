// Stackden runs each project's Docker stack in its own container with a private
// Docker daemon. The same binary is the CLI on the host, the main process of
// every den and the dashboard.
package main

import (
	"embed"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"

	"github.com/lukaszkli/stackden/internal/cli"
	"github.com/lukaszkli/stackden/internal/inside"
)

// version is set at release time.
var version = "dev"

//go:embed all:agent .claude-plugin/marketplace.json
var plugin embed.FS

func main() {
	// In a den, this binary is also installed as Docker's Compose plugin.
	if filepath.Base(os.Args[0]) == "docker-compose" {
		os.Exit(inside.Compose(os.Args[1:]))
	}
	// `go install ...@latest` sets no flags, but records the module version.
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" {
		if m := regexp.MustCompile(`^v(\d+\.\d+\.\d+)$`).FindStringSubmatch(info.Main.Version); m != nil {
			version = m[1]
		}
	}
	os.Exit(cli.Main(version, plugin, os.Args[1:]))
}
