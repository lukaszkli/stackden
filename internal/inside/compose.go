package inside

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"syscall"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
)

const composePlugin = "/usr/libexec/docker/cli-plugins/docker-compose"

// Compose stands in for Docker's Compose plugin in a den and runs the real one. It
// gives a stack the project name its data was made with, see stacks. A name from the
// command line or a compose file stays as it is.
func Compose(args []string) int {
	if i := slices.Index(args, "compose"); i >= 0 {
		if cwd, err := os.Getwd(); err == nil {
			if s, ok := config.FindStack(args[i+1:], cwd, os.Getenv); ok {
				var earlier []stack
				if raw, err := os.ReadFile(earlierFile); err == nil {
					_ = json.Unmarshal(raw, &earlier)
				}
				if name := earlierName(s, os.Getenv(api.EnvDir), os.Getenv(api.EnvProject), earlier); name != "" {
					_ = os.Setenv("COMPOSE_PROJECT_NAME", name)
				}
			}
		}
	}
	err := syscall.Exec(composePlugin, append([]string{composePlugin}, args...), os.Environ())
	fmt.Fprintf(os.Stderr, "stackden: cannot run %s: %v\n", composePlugin, err)
	return 1
}
