// Package cli implements the stackden command.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/dash"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/engine"
	"github.com/lukaszkli/stackden/internal/gitinfo"
	"github.com/lukaszkli/stackden/internal/guard"
	"github.com/lukaszkli/stackden/internal/inside"
)

const usage = `stackden runs each project's Docker stack in its own den: a container with a
private Docker daemon. Ports, volumes and container names never collide.

Usage: stackden COMMAND [flags]

Everyday
  up [DIR]             create or start the den, bring the stack up, print its URLs
  status [DEN]         what runs, on which URLs, and what to do next
  exec CMD...          run a command in the den, in the current directory
  sh [DEN]             open a shell in the den
  logs [SERVICE]       log of a service, or of the den itself
  use [DEN]            give this den the original port numbers (3000, 5432, ...)
  ls                   list all dens

Long tasks
  job start NAME CMD...    run in the background, survives your terminal
  job ls | logs NAME | wait NAME | stop NAME

Lifecycle
  start | stop [DEN]   start the den without touching the stack, or stop it
  rm [DEN]             remove the den, keep its databases (--purge deletes them)
  upgrade [DEN]        recreate the den with current image and settings, keep data
  gc [DEN]             free disk space: dangling images and build cache

Setup
  agent install        teach Claude Code and other agents to use stackden
  doctor               check this machine
  dash                 start the dashboard and show its address
  trust                approve this project's stackden.toml
  build                build the den image on this machine
  version

Without DEN, commands use the den of the current directory.
up, status, ls and job ls accept --json. More help: stackden COMMAND --help
`

// Exit codes that scripts and agents can rely on.
const (
	exitError      = 1
	exitUsage      = 2
	exitNoDen      = 3
	exitNotRunning = 4
)

// problem is an error that tells the user what to do about it.
type problem struct {
	msg  string
	try  string
	code int
}

func (p problem) Error() string { return p.msg }

// exitStatus ends the program with a code and no message.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

type app struct {
	version string
	plugin  fs.FS
	ctx     context.Context
	engine  *engine.Client
	m       *den.Manager
}

type command struct {
	run      func(*app, []string) error
	noDocker bool // works without a reachable daemon
	inside   bool // also works inside a den
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"up":      {run: (*app).up, inside: true},
		"status":  {run: (*app).status, inside: true},
		"exec":    {run: (*app).exec, inside: true},
		"logs":    {run: (*app).logs, inside: true},
		"job":     {run: (*app).job, inside: true},
		"sh":      {run: (*app).shell},
		"use":     {run: (*app).use},
		"ls":      {run: (*app).list},
		"start":   {run: (*app).start},
		"stop":    {run: (*app).stop},
		"rm":      {run: (*app).remove},
		"upgrade": {run: (*app).upgrade},
		"gc":      {run: (*app).gc},
		"dash":    {run: (*app).dash},
		"build":   {run: (*app).build},
		"trust":   {run: (*app).trust, noDocker: true},
		"agent":   {run: (*app).agent, noDocker: true},
		"doctor":  {run: (*app).doctor, noDocker: true},
		"hook":    {run: (*app).hook, noDocker: true, inside: true},
		"version": {run: (*app).printVersion, noDocker: true, inside: true},
	}
}

func (a *app) printVersion([]string) error {
	fmt.Println("stackden", a.version)
	return nil
}

// Main runs the program and returns its exit code. plugin holds the files of the
// agent plugin.
func Main(version string, plugin fs.FS, args []string) int {
	if len(args) == 0 {
		fmt.Print(usage)
		return 0
	}
	name, rest := args[0], args[1:]
	if strings.HasPrefix(name, "_") {
		return internal(version, name, rest)
	}
	switch name {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	case "--version", "-v":
		name = "version"
	}
	cmd, ok := commands[name]
	if !ok {
		return report(problem{msg: fmt.Sprintf("unknown command %q", name), try: "stackden help", code: exitUsage})
	}
	if inDen() && !cmd.inside {
		return report(problem{msg: fmt.Sprintf("`stackden %s` works on the host only, and this is the inside of den %q", name, os.Getenv(api.EnvName)),
			try: "stackden status"})
	}
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGHUP}
	if inScriptBackground {
		signals = append(signals, syscall.SIGINT) // it does not end the program by itself then
	}
	ctx, cancel := endOn(context.Background(), signals...)
	defer cancel()
	a := &app{version: version, plugin: plugin, ctx: ctx}
	err := a.connect()
	if err == nil || cmd.noDocker {
		err = cmd.run(a, rest)
	}
	code := report(err)
	var own exitStatus
	if s := a.signal(); s != 0 && !errors.As(err, &own) {
		return 128 + int(s) // whatever came of it, a script must not go on as if nothing had happened
	}
	return code
}

// heed is signal.Notify, except for SIGHUP if whoever started stackden has switched
// it off, as nohup does. Shells switch off SIGINT for what a script puts into the
// background, but Ctrl-C is meant for that as well. Node and Compose also listen again.
func heed(c chan<- os.Signal, signals ...os.Signal) {
	for _, s := range signals {
		if s != syscall.SIGHUP || !signal.Ignored(s) {
			signal.Notify(c, s)
		}
	}
}

// interrupted is why a context has ended: because of a signal.
type interrupted syscall.Signal

func (i interrupted) Error() string { return "interrupted" }

// endOn returns a context that ends with one of the signals.
func endOn(ctx context.Context, signals ...os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	c := make(chan os.Signal, 1)
	heed(c, signals...)
	go func() {
		select {
		case s := <-c:
			cancel(interrupted(s.(syscall.Signal)))
		case <-ctx.Done():
		}
	}()
	return ctx, func() { signal.Stop(c); cancel(nil) }
}

// signal returns the signal that ended a.ctx, or 0.
func (a *app) signal() syscall.Signal {
	var i interrupted
	errors.As(context.Cause(a.ctx), &i)
	return syscall.Signal(i)
}

// internal runs the parts of stackden that live in containers.
func internal(version, name string, args []string) int {
	var err error
	switch {
	case name == "_init":
		return inside.Init()
	case name == "_dash":
		err = dash.Run(version)
	case name == "_copy":
		err = inside.Copy("/src", "/dst")
	case name == "_setup" && len(args) > 2:
		err = inside.Setup(args[0], args[1], args[2:])
	case name == "_state":
		var in api.Inside
		if in, err = inside.Look(context.Background(), engine.New("/var/run/docker.sock")); err == nil {
			inside.AddURLs(&in)
			err = json.NewEncoder(os.Stdout).Encode(in)
		}
	case name == "_run" && len(args) > 1:
		if err = inside.Run(args[0], args[1:]); err != nil {
			fmt.Fprintf(os.Stderr, "stackden: %v\n", err)
			return 127
		}
	case name == "_kill" && len(args) == 2:
		err = inside.Kill(args[0], args[1])
	case name == "_job":
		err = jobInside(context.Background(), args)
	case name == "_job-supervise" && len(args) == 1:
		err = inside.SuperviseJob(args[0])
	default:
		err = fmt.Errorf("unknown command %q", name)
	}
	return report(err)
}

func report(err error) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var st exitStatus
	if errors.As(err, &st) {
		return int(st)
	}
	fmt.Fprintf(os.Stderr, "stackden: %v\n", err)
	var p problem
	if !errors.As(err, &p) {
		return exitError
	}
	if p.try != "" {
		fmt.Fprintf(os.Stderr, "  try: %s\n", p.try)
	}
	if p.code == 0 {
		return exitError
	}
	return p.code
}

func (a *app) connect() error {
	if inDen() {
		a.engine = engine.New("/var/run/docker.sock")
		return nil
	}
	e, err := engine.FromEnv()
	if err != nil {
		return problem{msg: err.Error(), try: "unset DOCKER_HOST, or `docker context use default`"}
	}
	if err := e.Ping(a.ctx); err != nil {
		return dockerProblem(e.Socket, err)
	}
	a.engine = e
	a.m = &den.Manager{Engine: e, Version: a.version, Out: os.Stderr, Log: note}
	return nil
}

func dockerProblem(socket string, err error) error {
	switch {
	case errors.Is(err, os.ErrPermission):
		return problem{msg: "no permission to use Docker", try: "sudo usermod -aG docker $USER, then log in again"}
	case errors.Is(err, os.ErrNotExist):
		return problem{msg: "Docker is not installed (no " + socket + ")", try: "https://docs.docker.com/engine/install/"}
	}
	return problem{msg: "the Docker daemon does not answer", try: "sudo systemctl start docker"}
}

// inDen reports whether this process runs inside a den.
func inDen() bool { return os.Getenv(api.EnvName) != "" }

func note(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

// flags creates a flag set whose help shows the given synopsis.
func flags(synopsis, help string) *flag.FlagSet {
	f := flag.NewFlagSet(strings.Fields(synopsis)[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Usage = func() {
		f.SetOutput(os.Stdout)
		fmt.Printf("Usage: stackden %s\n\n%s\n", synopsis, help)
		has := false
		f.VisitAll(func(*flag.Flag) { has = true })
		if has {
			fmt.Println("\nFlags:")
			f.PrintDefaults()
		}
		f.SetOutput(io.Discard)
	}
	return f
}

// parse accepts flags before and after positional arguments.
func parse(f *flag.FlagSet, args []string, maxArgs int) ([]string, error) {
	var pos []string
	for {
		if err := parseFlags(f, args); err != nil {
			return nil, err
		}
		if f.NArg() == 0 {
			break
		}
		pos = append(pos, f.Arg(0))
		args = f.Args()[1:]
	}
	if len(pos) > maxArgs {
		return nil, problem{msg: fmt.Sprintf("unexpected argument %q", pos[maxArgs]), try: "stackden " + f.Name() + " --help", code: exitUsage}
	}
	return pos, nil
}

func parseFlags(f *flag.FlagSet, args []string) error {
	help := f.Usage
	f.Usage = func() {} // Parse prints the help for a wrong flag as well
	err := f.Parse(args)
	f.Usage = help
	if errors.Is(err, flag.ErrHelp) {
		f.Usage()
		return err
	}
	if err != nil {
		return problem{msg: err.Error(), try: "stackden " + f.Name() + " --help", code: exitUsage}
	}
	return nil
}

func workingDir() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(wd); err == nil {
		wd = real
	}
	return wd, nil
}

// find returns the den with the given name, or the den of the current directory
// when the name is empty.
func (a *app) find(name string) (den.Den, error) {
	d, _, err := a.search(name)
	return d, err
}

// findOwn is find for commands that work with the project's files or delete the den.
// A den that was made for another directory at the same path is not meant then,
// unless it is named.
func (a *app) findOwn(name string) (den.Den, error) {
	d, place, err := a.search(name)
	if err == nil && place == den.Replaced {
		p := replaced(home(d.Name, d.Spec.Dir))
		if a.deleted(d) {
			p = problem{msg: fmt.Sprintf("den %q still has the directory that was deleted here", d.Name), try: "stackden up"}
		}
		return d, p
	}
	return d, err
}

func (a *app) search(name string) (den.Den, den.Place, error) {
	if name != "" {
		dens, err := den.List(a.ctx, a.engine)
		if err != nil {
			return den.Den{}, den.Nowhere, err
		}
		if d, ok := den.ByName(dens, name); ok {
			return d, den.AtHome, nil
		}
		return den.Den{}, den.Nowhere, problem{msg: fmt.Sprintf("there is no den named %q", name), try: "stackden ls", code: exitNoDen}
	}
	wd, err := workingDir()
	if err != nil {
		return den.Den{}, den.Nowhere, err
	}
	p, err := a.survey(wd)
	if err != nil {
		return den.Den{}, den.Nowhere, err
	}
	if d, ok := den.ByName(p.dens, p.found.Name); ok && p.found.Place != den.Moved {
		return d, p.found.Place, nil
	}
	return den.Den{}, den.Nowhere, noDen(p, wd)
}

func noDen(p project, dir string) error {
	e := problem{msg: "no den for " + dir, try: "stackden up", code: exitNoDen}
	r, _ := gitinfo.Find(dir)
	switch d, ok := mainDen(p.dens, dir); {
	case p.found.Place == den.Moved:
		e.msg = fmt.Sprintf("this project was moved here from %s, and its den %q has not moved along yet", p.found.Dir, p.found.Name)
	case r.Broken:
		b := brokenLink(r)
		b.code = exitNoDen
		return b
	case r.Worktree:
		e.msg = "this git worktree has no den of its own yet"
		if ok {
			e.try = fmt.Sprintf("stackden up, or `stackden up --from %s` to start with a copy of its databases", d.Name)
		}
	}
	return e
}

// running is findOwn for commands that need the den to be up.
func (a *app) running(name string) (den.Den, error) {
	d, err := a.findOwn(name)
	if err != nil {
		return d, err
	}
	switch d.State {
	case "running":
		return d, nil
	case "restarting":
		return d, problem{msg: fmt.Sprintf("den %q keeps restarting", d.Name), try: "stackden logs --den " + d.Name, code: exitNotRunning}
	}
	try := "stackden up"
	if !a.isHere(d.Name) {
		try += " " + quote(d.Spec.Dir)
	}
	return d, problem{msg: fmt.Sprintf("den %q is stopped", d.Name), try: try, code: exitNotRunning}
}

// isHere reports whether commands typed here without a den's name mean this one.
func (a *app) isHere(name string) bool {
	d, err := a.find("")
	return err == nil && d.Name == name
}

var plainWord = regexp.MustCompile(`^[a-zA-Z0-9_./:=@%+,-]+$`)

// quote writes a word the way a shell needs it.
func quote(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// projectDir picks the directory a new den is for: the closest one, up to the
// root of the checkout, that has a compose file or a stackden.toml. A folder that
// only holds the compose file of a project belongs to that.
func projectDir(dir string) string {
	root := ""
	if r, ok := gitinfo.Find(dir); ok && !den.ExposesHome(r.Dir) {
		root = r.Dir
	}
	for d := dir; ; d = filepath.Dir(d) {
		if hasProjectFile(d) {
			return stackOwner(d)
		}
		if d == root || root == "" || d == filepath.Dir(d) {
			break
		}
	}
	if root != "" {
		return root
	}
	return dir
}

// stackOwner returns the directory further up whose stack has its compose file in dir,
// as COMPOSE_FILE in .env or the `up` command there say. If there is none, it is dir.
func stackOwner(dir string) string {
	if !missing(filepath.Join(dir, config.FileName)) {
		return dir
	}
	for d := filepath.Dir(dir); d != filepath.Dir(d) && !den.ExposesHome(d); d = filepath.Dir(d) {
		if f := config.ComposeFile(d); f != "" && filepath.Dir(f) == dir {
			return d
		}
		cfg, _ := config.Load(d)
		for _, h := range guard.Find(cfg.Up, d) {
			if h.Dir == dir {
				return d
			}
		}
	}
	return dir
}

func hasProjectFile(dir string) bool {
	return config.ComposeFile(dir) != "" || !missing(filepath.Join(dir, config.FileName))
}

// isProject reports whether dir itself looks like a project and not like one of its
// folders.
func isProject(dir string) bool {
	_, repo := gitinfo.At(dir)
	return repo || hasProjectFile(dir)
}

func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	return e.Encode(v)
}
