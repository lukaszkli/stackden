package inside

import (
	"fmt"
	"os"
	"slices"
	"syscall"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
)

const composePlugin = "/usr/libexec/docker/cli-plugins/docker-compose"

// Compose stands in for Docker's Compose plugin in a den and runs the real one.
//
// Compose names volumes, and so databases, after the directory of the project. A
// copy or a project that was moved has another directory, but needs the name its
// data was made with. COMPOSE_PROJECT_NAME for the whole den would also rename other
// stacks of the project, such as one in a subfolder, so it is only set for commands
// about the stack of the project directory itself.
func Compose(args []string) int {
	env := os.Environ()
	name, dir := os.Getenv(api.EnvProject), os.Getenv(api.EnvDir)
	if i := slices.Index(args, "compose"); i >= 0 && name != "" && os.Getenv("COMPOSE_PROJECT_NAME") == "" {
		if cwd, err := os.Getwd(); err == nil && config.IsStackOf(dir, args[i+1:], cwd) {
			env = append(env, "COMPOSE_PROJECT_NAME="+name)
		}
	}
	err := syscall.Exec(composePlugin, append([]string{composePlugin}, args...), env)
	fmt.Fprintf(os.Stderr, "stackden: cannot run %s: %v\n", composePlugin, err)
	return 1
}
