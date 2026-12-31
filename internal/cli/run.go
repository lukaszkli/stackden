package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/den"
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
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, argv, append(os.Environ(), env...))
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
	var opts []string
	if stdin != nil {
		opts = append(opts, "--interactive")
	}
	fromTerminal := stdin != nil && isTerminal(stdin)
	tty := fromTerminal && isTerminal(os.Stdout)
	if tty {
		opts = append(opts, "--tty")
		for _, v := range []string{"TERM", "COLORTERM"} {
			if os.Getenv(v) != "" {
				opts = append(opts, "--env", v)
			}
		}
	}
	id := strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.Itoa(os.Getpid())
	cmd := a.docker(execArgs(d, wd, opts, env, append([]string{"stackden", "_run", id}, argv...))...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if !fromTerminal {
		// Keeps Ctrl-C away from the docker client, which would leave at once. It must
		// stay in our group to read from a terminal, or the kernel stops it.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Docker leaves a command running when its client goes away, so it is ended
	// separately. With a full terminal, Docker passes Ctrl-C along itself.
	var ending sync.WaitGroup
	var once sync.Once
	end := func(s os.Signal) {
		if tty && s == syscall.SIGINT {
			return
		}
		once.Do(func() {
			ending.Go(func() {
				kill := a.docker("exec", d.ID, "stackden", "_kill", id)
				kill.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				_ = kill.Run()
			})
		})
	}
	for {
		select {
		case s := <-sig:
			end(s)
		case err := <-done:
			select { // the client may have been faster than we are
			case s := <-sig:
				end(s)
			default:
			}
			ending.Wait()
			return exitCode(err)
		}
	}
}

func exitCode(err error) error {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return exitStatus(128 + int(ws.Signal()))
	}
	return exitStatus(ee.ExitCode())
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
	return cmd.Wait()
}

const jobHelp = `Run long commands in the background of a den. They keep running when your
terminal closes, and their output and exit code are kept.

  stackden job start build docker compose build
  stackden job start test 'npm ci && npm test'
  stackden job ls [--json]
  stackden job logs NAME [-f] [-n N]    -f ends when the job ends
  stackden job wait NAME [-t SECONDS]   exit code of the job, or 124 on timeout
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
		asJSON := f.Bool("json", false, "print JSON")
		if _, err := parse(f, args, 0); err != nil {
			return err
		}
		send = []string{strconv.FormatBool(*asJSON)}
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
		return jobInside(send)
	}
	d, err := a.running(*name)
	if err != nil {
		return err
	}
	return a.attach(d, nil, nil, append([]string{"stackden", "_job"}, send...))
}

// jobInside carries out a job command prepared by job.
func jobInside(args []string) error {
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
	case "ls":
		jobs := inside.Jobs()
		if name == "true" {
			return json.NewEncoder(os.Stdout).Encode(jobs)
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
	case "logs":
		tail, _ := strconv.Atoi(args[2])
		return inside.PrintJobLog(os.Stdout, name, tail, args[3] == "true")
	case "wait":
		limit, _ := strconv.Atoi(args[4])
		code, err := inside.WaitJob(name, time.Duration(limit)*time.Second)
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
