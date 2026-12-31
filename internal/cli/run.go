package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/engine"
	"github.com/lukaszkli/stackden/internal/inside"
)

const execHelp = `Run a command in the den, in the same directory you are in. Several words run as
they are; a single quoted string runs in bash, so pipes and && work. The exit
code is the command's own.

  stackden exec docker compose ps
  stackden exec 'npm run migrate && npm test'
  stackden exec docker compose exec -T db psql -U app < seed.sql

Flags go before the command.`

type envFlag []string

func (e *envFlag) String() string     { return strings.Join(*e, ",") }
func (e *envFlag) Set(v string) error { *e = append(*e, v); return nil }

func (a *app) exec(args []string) error {
	f := flags("exec [--den DEN] [-e K=V] CMD...", execHelp)
	name := f.String("den", "", "den to use instead of the current directory's")
	var env envFlag
	f.Var(&env, "e", "set an environment variable, K=V; repeatable")
	if err := parseFlags(f, args); err != nil {
		return err
	}
	argv := commandLine(f.Args())
	if len(argv) == 0 {
		return problem{msg: "no command given", try: "stackden exec docker compose ps", code: exitUsage}
	}
	if inDen() {
		return replaceProcess(argv, env)
	}
	d, err := a.running(*name)
	if err != nil {
		return err
	}
	return a.attach(d, os.Stdin, env, argv)
}

// commandLine lets one quoted string use shell syntax.
func commandLine(args []string) []string {
	if len(args) == 1 {
		return []string{"bash", "-c", args[0]}
	}
	return args
}

func replaceProcess(argv, env []string) error {
	for _, e := range env {
		// Appending would leave an earlier value in place, and some programs read that.
		if k, v, ok := strings.Cut(e, "="); ok {
			if err := os.Setenv(k, v); err != nil {
				return err
			}
		}
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		note("stackden: %v", err)
		return exitStatus(127)
	}
	return syscall.Exec(path, argv, os.Environ())
}

// execArgs builds a docker exec for the den's user. The caller's directory has
// the same path inside, unless it lies outside the project.
func execArgs(d den.Den, dir string, opts, env, argv []string) []string {
	if dir != d.Spec.Dir && !strings.HasPrefix(dir, d.Spec.Dir+"/") {
		dir = d.Spec.Dir
	}
	// For uid 0, Docker would take the home directory of root.
	args := append([]string{"exec", "--user", "dev", "--env", "HOME=/home/dev", "--workdir", dir}, opts...)
	for _, e := range env {
		args = append(args, "--env", e)
	}
	return append(append(args, d.ID), argv...)
}

// attach runs a command as if it ran here: with the caller's terminal, signals and
// exit code. Commands that read no input get nil for stdin, so that they do not
// swallow what is meant for others.
func (a *app) attach(d den.Den, stdin *os.File, env, argv []string) error {
	wd, err := workingDir()
	if err != nil {
		return err
	}
	fromTerminal := stdin != nil && isTerminal(stdin)
	if fromTerminal && !foreground(stdin) {
		stdin, fromTerminal = nil, false
	}
	var opts []string
	if stdin != nil {
		opts = append(opts, "--interactive")
	}
	tty := fromTerminal && isTerminal(os.Stdout)
	if tty {
		opts = append(opts, "--tty")
		for _, v := range []string{"TERM", "COLORTERM"} {
			if os.Getenv(v) != "" {
				opts = append(opts, "--env", v)
			}
		}
	}
	id := runID()
	cmd := a.docker(execArgs(d, wd, opts, env, append([]string{"stackden", "_run", id}, argv...))...)
	if tty {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, os.Stdout, os.Stderr
	} else {
		// In a group of its own, the docker client does not get Ctrl-C. It would leave at
		// once, with exit code 0 and without the last output of the command.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Stdout, cmd.Stderr = outputs()
		if fromTerminal {
			in, err := cmd.StdinPipe()
			if err != nil {
				return err
			}
			go func() { _, _ = io.Copy(in, stdin); in.Close() }()
		} else if stdin != nil {
			cmd.Stdin = stdin
		}
	}
	sig, err := a.supervise(d, id, cmd, tty)
	if sig != 0 && (err == nil || signalOf(err) != 0) {
		return exitStatus(128 + int(sig)) // scripts go on after a 0, even after Ctrl-C
	}
	return exitCode(err)
}

// outputs returns stdout and stderr for a docker client in a group of its own. On a
// terminal, its output goes through this process: what the client writes itself would
// go on after Ctrl-Z.
func outputs() (stdout, stderr io.Writer) {
	type relay struct{ io.Writer }
	stdout, stderr = os.Stdout, os.Stderr
	if isTerminal(os.Stdout) {
		stdout = relay{os.Stdout}
	}
	if isTerminal(os.Stderr) {
		stderr = relay{os.Stderr}
		if isTerminal(os.Stdout) {
			stderr = stdout // one pipe for both keeps the lines in order
		}
	}
	return stdout, stderr
}

// runID names a command for `stackden _run` in a den.
func runID() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.Itoa(os.Getpid())
}

// supervise runs cmd, a docker client that has started a command in the den through
// `stackden _run ID`. Docker leaves such a command running when its client goes away,
// so a signal is passed on separately. The first one asks the command to end, the
// second one forces it. supervise returns the first, or 0. tty says that Docker passes
// on Ctrl-C itself.
func (a *app) supervise(d den.Den, id string, cmd *exec.Cmd, tty bool) (first syscall.Signal, err error) {
	sig := make(chan os.Signal, 4)
	heed(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()

	names := map[os.Signal]string{syscall.SIGINT: "INT", syscall.SIGTERM: "TERM", syscall.SIGHUP: "HUP"}
	sent, sending := make(chan struct{}), 0
	send := func(name string) {
		sending++
		go func() {
			kill := a.docker("exec", d.ID, "stackden", "_kill", id, name)
			kill.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			_ = kill.Run()
			sent <- struct{}{}
		}()
	}
	var slow, late <-chan time.Time
	forced, givenUp := false, false
	heard := func(s os.Signal) {
		switch {
		case tty && s == syscall.SIGINT:
		case first == 0:
			first = s.(syscall.Signal)
			send(names[s])
			if isTerminal(os.Stderr) {
				slow = time.After(3 * time.Second)
			}
		case !forced:
			forced = true
			send("KILL")
		default: // the den does not answer
			givenUp = true
			_ = cmd.Process.Kill()
		}
	}
	for running := true; running || sending > 0 && !givenUp; {
		select {
		case s := <-sig:
			heard(s)
		case <-slow:
			note("waiting for the command to end; Ctrl-C again forces it")
		case <-sent:
			if sending--; sending == 0 && running {
				late = time.After(2 * time.Second)
			}
		case <-late:
			_ = cmd.Process.Kill()
		case err = <-ended:
			running = false
			select { // the client may have been faster than we are
			case s := <-sig:
				heard(s)
			default:
			}
			// Ended by a signal, the client says nothing about the command. That is how
			// `stackden exec CMD | head` ends.
			if first == 0 && endedBySignal(err) {
				send("PIPE")
			}
		}
	}
	return first, err
}

func exitCode(err error) error {
	if s := signalOf(err); s != 0 {
		return exitStatus(128 + int(s))
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	return exitStatus(ee.ExitCode())
}

// endedBySignal reports whether a signal ended the docker client. It handles most of
// them itself and leaves with an exit code. A command can have the same one, but then
// there is nothing left to end.
func endedBySignal(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	switch syscall.Signal(ee.ExitCode() - 128) {
	case syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM:
		return true
	}
	return signalOf(err) != 0
}

// signalOf returns the signal that ended a command, or 0.
func signalOf(err error) syscall.Signal {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return ws.Signal()
		}
	}
	return 0
}

func (a *app) shell(args []string) error {
	pos, err := parse(flags("sh [DEN]", "Open a shell in the den, in the current directory."), args, 1)
	if err != nil {
		return err
	}
	d, err := a.running(first(pos))
	if err != nil {
		return err
	}
	inScriptBackground = false // nobody does that with a shell; it is a wrapper that ignores Ctrl-C
	return a.attach(d, os.Stdin, nil, []string{"bash", "--login"})
}

func (a *app) logs(args []string) error {
	f := flags("logs [SERVICE] [--den DEN] [-n N] [-f]", "Show the log of one service. Without SERVICE, show the log of the den itself,\nwhich helps when the den does not start.")
	name := f.String("den", "", "den to use instead of the current directory's")
	tail := f.Int("n", 100, "number of lines")
	follow := f.Bool("f", false, "keep printing new lines")
	pos, err := parse(f, args, 1)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		if inDen() {
			return problem{msg: "name a service", try: "stackden status", code: exitUsage}
		}
		d, err := a.find(*name)
		if err != nil {
			return err
		}
		return a.show(a.docker(logArgs(*tail, *follow, d.ID)...))
	}
	var in api.Inside
	var d den.Den
	if inDen() {
		v, err := insideView()
		if err != nil {
			return err
		}
		in = v.Inside
	} else {
		if d, err = a.running(*name); err != nil {
			return err
		}
		if err := a.inspect(d, &in); err != nil {
			return err
		}
	}
	var names []string
	for _, s := range in.Services {
		if s.Name == pos[0] || s.Container == pos[0] {
			if inDen() {
				return a.show(exec.Command("docker", logArgs(*tail, *follow, s.Container)...))
			}
			return a.attach(d, nil, nil, append([]string{"docker"}, logArgs(*tail, *follow, s.Container)...))
		}
		names = append(names, s.Name)
	}
	return problem{msg: fmt.Sprintf("there is no service %q; the services are: %s", pos[0], strings.Join(names, ", "))}
}

func logArgs(tail int, follow bool, container string) []string {
	args := []string{"logs", "--tail", strconv.Itoa(tail)}
	if follow {
		args = append(args, "--follow")
	}
	return append(args, container)
}

func (a *app) show(cmd *exec.Cmd) error {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return exitCode(a.wait(cmd))
}

// wait runs a command and passes on a request to end.
func (a *app) wait(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	defer context.AfterFunc(a.ctx, func() { _ = cmd.Process.Signal(syscall.SIGTERM) })()
	err := cmd.Wait()
	if s := a.signal(); s != 0 {
		return exitStatus(128 + int(s)) // however the command took it
	}
	return err
}

const jobHelp = `Run long commands in the background of a den. They keep running when your
terminal closes, and their output and exit code are kept.

  stackden job start build docker compose build
  stackden job start test 'npm ci && npm test'
  stackden job ls [--json]
  stackden job logs NAME [-f] [-n N]    -f ends when the job ends
  stackden job wait NAME [-t SECONDS]   exit code of the job, 124 on timeout, 125 if there
                                        is no such job or it was cut off
  stackden job stop NAME

Flags go before the command: stackden job start --den shop build make`

func (a *app) job(args []string) error {
	f := flags("job start|ls|logs|wait|stop", jobHelp)
	if len(args) == 0 {
		f.Usage()
		return nil
	}
	verb, args := args[0], args[1:]
	name := f.String("den", "", "den to use instead of the current directory's")
	var send []string
	asJSON := false
	switch verb {
	case "start":
		// Everything after the job's name belongs to the command.
		if err := parseFlags(f, args); err != nil {
			return err
		}
		if f.NArg() < 2 {
			return problem{msg: "job start needs a name and a command", try: "stackden job start test npm test", code: exitUsage}
		}
		send = append([]string{f.Arg(0)}, commandLine(f.Args()[1:])...)
	case "ls":
		f.BoolVar(&asJSON, "json", false, "print JSON")
		if _, err := parse(f, args, 0); err != nil {
			return err
		}
	case "logs", "wait", "stop":
		tail := f.Int("n", 100, "with logs: number of lines")
		follow := f.Bool("f", false, "with logs: keep printing until the job ends")
		limit := f.Int("t", 0, "with wait: give up after this many seconds")
		pos, err := parse(f, args, 1)
		if err != nil {
			return err
		}
		if len(pos) == 0 {
			return problem{msg: "which job?", try: "stackden job ls", code: exitUsage}
		}
		send = []string{pos[0], strconv.Itoa(*tail), strconv.FormatBool(*follow), strconv.Itoa(*limit)}
	case "help", "-h", "--help":
		f.Usage()
		return nil
	default:
		return problem{msg: fmt.Sprintf("unknown job command %q", verb), try: "stackden job --help", code: exitUsage}
	}
	send = append([]string{verb}, send...)
	if inDen() {
		if verb == "ls" {
			return printJobs(inside.Jobs(), asJSON)
		}
		return jobInside(a.ctx, send)
	}
	d, err := a.running(*name)
	if err != nil {
		return err
	}
	if verb == "ls" {
		jobs, err := a.jobs(d)
		if err != nil {
			return err
		}
		return printJobs(jobs, asJSON)
	}
	before, _, err := a.engine.State(a.ctx, d.ID)
	if err != nil {
		return err
	}
	err = a.attach(d, nil, nil, append([]string{"stackden", "_job"}, send...))
	if err == exitStatus(137) && (verb == "wait" || verb == "logs") && a.wentDown(d, before) {
		note("stackden: job %q was cut off when the den stopped; its log is kept", send[1])
		return exitStatus(inside.JobUnknown)
	}
	return err
}

// wentDown reports whether a den has stopped or restarted since before. Docker ends
// a command with 137 then, which can also be the command's own exit code. The state of
// the den follows a moment later.
func (a *app) wentDown(d den.Den, before engine.State) bool {
	for range 10 {
		now, _, err := a.engine.State(a.ctx, d.ID)
		if err != nil || now.StartedAt != before.StartedAt || !now.Running || now.Status != "running" {
			return a.ctx.Err() == nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// jobs lists the jobs of a running den.
func (a *app) jobs(d den.Den) ([]api.Job, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	out, err := a.dockerFor(ctx, "exec", d.ID, "stackden", "_job", "ls").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot list the jobs of den %q: %w", d.Name, err)
	}
	var jobs []api.Job
	return jobs, json.Unmarshal(out, &jobs)
}

// runningJobs names the jobs that end when the den is stopped.
func (a *app) runningJobs(d den.Den) []string {
	if d.State != "running" {
		return nil
	}
	jobs, _ := a.jobs(d)
	var names []string
	for _, j := range jobs {
		if j.State == "running" {
			names = append(names, j.Name)
		}
	}
	return names
}

func printJobs(jobs []api.Job, asJSON bool) error {
	if asJSON {
		return printJSON(jobs)
	}
	if len(jobs) == 0 {
		fmt.Println("No jobs yet.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "JOB\tSTATE\tSTARTED\tTOOK\tCOMMAND")
	for _, j := range jobs {
		start, _ := time.Parse(time.RFC3339, j.Started)
		end := time.Now()
		if j.Ended != "" {
			end, _ = time.Parse(time.RFC3339, j.Ended)
		}
		state, took := j.State, end.Sub(start).Round(time.Second).String()
		if j.State == "failed" {
			state = fmt.Sprintf("failed (%d)", *j.ExitCode)
		}
		if j.State == "lost" {
			took = ""
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", j.Name, state, start.Local().Format("2006-01-02 15:04"), took, j.Command)
	}
	return tw.Flush()
}

// jobInside carries out a job command in the den, as prepared by job.
func jobInside(ctx context.Context, args []string) error {
	if len(args) == 1 && args[0] == "ls" {
		return json.NewEncoder(os.Stdout).Encode(inside.Jobs())
	}
	if len(args) < 2 {
		return flag.ErrHelp
	}
	verb, name := args[0], args[1]
	switch verb {
	case "start":
		if err := inside.StartJob(name, args[2:]); err != nil {
			return err
		}
		fmt.Printf("job %s started; follow it with `stackden job logs %s -f`, wait with `stackden job wait %s`\n", name, name, name)
	case "logs":
		tail, _ := strconv.Atoi(args[2])
		return inside.PrintJobLog(ctx, os.Stdout, name, tail, args[3] == "true")
	case "wait":
		limit, _ := strconv.Atoi(args[4])
		code, err := inside.WaitJob(ctx, name, time.Duration(limit)*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "stackden: %v\n", err)
		}
		if code != 0 {
			return exitStatus(code)
		}
	case "stop":
		return inside.StopJob(name)
	}
	return nil
}
