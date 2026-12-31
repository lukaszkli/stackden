package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/gitinfo"
	"github.com/lukaszkli/stackden/internal/guard"
)

func (a *app) trust(args []string) error {
	f := flags("trust [--yes]", "Approve the commands in this project's stackden.toml.")
	yes := f.Bool("yes", false, "do not ask")
	if _, err := parse(f, args, 0); err != nil {
		return err
	}
	wd, err := workingDir()
	if err != nil {
		return err
	}
	dir := projectDir(wd)
	cfg, err := config.Load(dir)
	if err != nil {
		return err
	}
	key := approvalKey(dir)
	if cfg.Trusted(key) {
		fmt.Println("Nothing to approve.")
		return nil
	}
	fmt.Printf("%s wants to run:\n%s", cfg.Path, cfg.Describe())
	if !*yes && (!interactive() || !confirm("Allow this for the project?")) {
		return problem{msg: "not approved", try: "stackden trust --yes"}
	}
	return cfg.Trust(key)
}

const skillPath = "agent/skills/stackden-docker-stacks/SKILL.md"

func dataHome() string {
	if v := os.Getenv("XDG_DATA_HOME"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share")
}

func pluginDir() string { return filepath.Join(dataHome(), "stackden", "plugin") }

func sharedSkill() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents", "skills", "stackden-docker-stacks", "SKILL.md")
}

func (a *app) agent(args []string) error {
	f := flags("agent install|uninstall|status", `Teach coding agents on this machine to use stackden. Nothing is added to your
projects.

Claude Code gets a plugin: each session is told which den the project uses, and
Compose commands aimed at the host are stopped with the right command to run.
Codex, Gemini CLI and other agents that read ~/.agents/skills get the skill.`)
	pos, err := parse(f, args, 1)
	if err != nil {
		return err
	}
	switch first(pos) {
	case "install":
		return a.installAgent()
	case "uninstall":
		return uninstallAgent()
	case "status":
		fmt.Println("Claude Code plugin:", installed(claudeInstalled()))
		fmt.Println("Skill for other agents:", installed(!missing(sharedSkill())))
		return nil
	case "":
		f.Usage()
		return nil
	}
	return problem{msg: fmt.Sprintf("unknown agent command %q", pos[0]), try: "stackden agent --help", code: exitUsage}
}

func installed(yes bool) string {
	if yes {
		return "installed"
	}
	return "not installed"
}

func (a *app) installAgent() error {
	if err := fs.WalkDir(a.plugin, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(a.plugin, p)
		if err != nil {
			return err
		}
		return writeFile(filepath.Join(pluginDir(), p), raw)
	}); err != nil {
		return err
	}
	raw, err := fs.ReadFile(a.plugin, skillPath)
	if err != nil {
		return err
	}
	if err := writeFile(sharedSkill(), raw); err != nil {
		return err
	}
	fmt.Println("Skill for Codex, Gemini CLI and others:", sharedSkill())

	if _, err := exec.LookPath("claude"); err != nil {
		fmt.Println("Claude Code is not installed, so its plugin was skipped.")
		return nil
	}
	if claudeInstalled() {
		if err := claude("marketplace", "update", "stackden"); err != nil {
			return err
		}
		if err := claude("update", "stackden@stackden"); err != nil {
			return err
		}
	} else {
		if err := claude("marketplace", "add", pluginDir()); err != nil {
			return err
		}
		if err := claude("install", "stackden@stackden"); err != nil {
			return err
		}
	}
	fmt.Println("Claude Code plugin: installed. It is active in new sessions.")
	return nil
}

func uninstallAgent() error {
	if claudeInstalled() {
		if err := claude("uninstall", "stackden@stackden"); err != nil {
			return err
		}
		if err := claude("marketplace", "remove", "stackden"); err != nil {
			return err
		}
	}
	for _, p := range []string{filepath.Dir(sharedSkill()), pluginDir()} {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	fmt.Println("Removed.")
	return nil
}

func claude(args ...string) error {
	out, err := exec.Command("claude", append([]string{"plugin"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("`claude plugin %s` failed: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

func claudeHome() string {
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func claudeInstalled() bool {
	raw, err := os.ReadFile(filepath.Join(claudeHome(), "plugins", "installed_plugins.json"))
	return err == nil && strings.Contains(string(raw), `"stackden@stackden"`)
}

func writeFile(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

// suggestAgent mentions the plugin to people who use Claude Code without it.
func (a *app) suggestAgent() {
	if isTerminal(os.Stdout) && !claudeInstalled() && !missing(claudeHome()) {
		fmt.Println("\nYou use Claude Code. To teach it about dens, run: stackden agent install")
	}
}

// hook answers coding agents. It must never get in their way: whatever goes wrong
// here, the agent continues as if stackden were not installed.
func (a *app) hook(args []string) error {
	var in struct {
		Cwd   string `json:"cwd"`
		Event string `json:"hook_event_name"`
		Tool  struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil || json.Unmarshal(raw, &in) != nil || a.engine == nil || len(args) != 1 {
		return nil
	}
	in.Cwd = realPath(in.Cwd)
	switch args[0] {
	case "context":
		text := a.contextFor(in.Cwd)
		if text == "" {
			return nil
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"hookSpecificOutput": map[string]string{"hookEventName": in.Event, "additionalContext": text}})
	case "guard":
		if inDen() {
			return nil
		}
		hits := guard.Find(in.Tool.Command, in.Cwd)
		if len(hits) == 0 {
			return nil
		}
		dens, err := den.List(a.ctx, a.engine)
		if err != nil {
			return nil
		}
		for _, h := range hits {
			given := h.Dir
			h.Dir, h.Cwd = realPath(h.Dir), realPath(h.Cwd)
			if given != h.Dir && slices.ContainsFunc(h.Args, func(a string) bool { return strings.Contains(a, given) }) {
				h.Link = given
			}
			if msg := objection(dens, h); msg != "" {
				fmt.Fprintln(os.Stderr, msg)
				return exitStatus(2) // tells the agent's harness to block the command
			}
		}
	}
	return nil
}

// realPath follows symbolic links as far as the path exists.
func realPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// objection explains why a Compose command should not run on the host, or
// returns "" when it may.
func objection(dens []den.Den, h guard.Hit) string {
	f := den.Locate(homes(dens, nil), h.Dir)
	name, first, project := f.Name, "", f.At
	if f.Place == den.Nowhere {
		project = projectDir(h.Dir)
		d, ok := mainDen(dens, h.Dir)
		if !ok {
			return ""
		}
		name, first = d.Name, "This worktree has no den yet. Create one first"
	} else if d, _ := den.ByName(dens, name); f.Place == den.Moved {
		first = "The project was moved, and its den has to move along first"
	} else if f.Place == den.Replaced {
		first = "The den was made for another directory that was here before. This tells what to do about it"
	} else if d.State != "running" {
		first = "The den is stopped. Start it first"
	}
	if first != "" {
		first = "\n" + first + ": stackden up " + quote(project)
	}
	if h.Cwd == "" || projectOf(dens, h.Cwd) != project {
		first += "\nYou are outside of the project. Go there first, and adapt relative paths such as the one after -f: cd " + quote(project)
	}
	how, rest := "", "Leave the rest as it is."
	if h.Sudo {
		how = "without sudo and "
	}
	if h.Link != "" {
		rest += fmt.Sprintf("\nThe den does not have the symbolic link in that path. Write %s in place of %s.", quote(h.Dir), quote(h.Link))
	}
	if h.Env {
		rest += "\nVariables that the command line sets or loads do not reach the den. Pass them like this: stackden exec -e NAME=VALUE docker compose"
	}
	// The command is not repeated here: without its quotes it could do something else.
	return fmt.Sprintf(`Blocked by stackden: this project's stack runs in a den (%s), not on the host's Docker.
On the host this command would work on a second, empty copy of the stack.%s
Run the same command line again %swith "stackden exec docker compose" in place of "%s". %s
If the user really wants it on the host, put STACKDEN_GUARD=off in front of the command.`, name, first, how, h.Name, rest)
}

// projectOf is the project directory that commands typed in dir are about.
func projectOf(dens []den.Den, dir string) string {
	return cmp.Or(den.Locate(homes(dens, nil), dir).At, projectDir(dir))
}

// mainDen finds the den that the main checkout has for the same directory of a
// worktree.
func mainDen(dens []den.Den, dir string) (den.Den, bool) {
	if r, ok := gitinfo.Find(dir); !ok || !r.Worktree {
		return den.Den{}, false
	}
	return den.ByName(dens, den.Locate(homes(dens, nil), mainCheckout(dir)).Name)
}

// contextFor describes the den of a directory to an agent that starts working
// there. It is empty when the project does not use stackden.
func (a *app) contextFor(dir string) string {
	if inDen() {
		return fmt.Sprintf("You are inside the stackden den %q, a container with its own Docker daemon for %s. Use docker and docker compose directly. `stackden status` shows the services and the URLs that work on the user's machine.",
			os.Getenv(api.EnvName), os.Getenv(api.EnvDir))
	}
	dens, err := den.List(a.ctx, a.engine)
	if err != nil {
		return ""
	}
	f := den.Locate(homes(dens, nil), dir)
	const about = "This project uses stackden: its Docker stack runs in a private Docker daemon called a den. "
	const not = " Do not run docker compose on the host."
	switch f.Place {
	case den.Nowhere:
		if m, ok := mainDen(dens, dir); ok {
			return about + fmt.Sprintf("This git worktree has no den yet. Create one with `stackden up` (empty volumes) or `stackden up --from %s` (a copy of the main checkout's volumes, databases included).", m.Name) + not
		}
		return ""
	case den.Moved:
		return about + fmt.Sprintf("The project was moved here from %s, and its den %q has not moved along yet. Run `stackden up` to take it along with its volumes.", f.Dir, f.Name) + not
	case den.Replaced:
		return about + fmt.Sprintf("The den %q was made for another directory that was at %s before. `stackden up` tells how to go on; ask the user if you do not know whether this is the same project.", f.Name, f.At) + not
	}
	d, _ := den.ByName(dens, f.Name)
	v, err := a.view(d.Name)
	if err != nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "This project's Docker stack runs in the stackden den %q, a private Docker daemon for %s. Run docker, docker compose and everything that talks to the stack through `stackden exec CMD`; it keeps the current directory and the exit code. Edit files and use git on the host.\n", d.Name, d.Spec.Dir)
	if v.State != "running" {
		fmt.Fprintf(&b, "The den is %s. Start it and the stack with `stackden up`.\n", v.State)
		return b.String()
	}
	for _, s := range v.Services {
		var ports []string
		for _, p := range s.Ports {
			if p.URL != "" {
				ports = append(ports, p.URL+" (port "+strconv.Itoa(p.Port)+" in the den)")
			}
		}
		fmt.Fprintf(&b, "- %s: %s %s\n", s.Name, serviceState(s), strings.Join(ports, ", "))
	}
	b.WriteString("Give the user these URLs. `stackden status` shows the current ones.\n")
	const limit = 6000
	if b.Len() > limit {
		return b.String()[:limit]
	}
	return b.String()
}
