package inside

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
)

// Jobs live on the home volume, so their logs and exit codes survive restarts.
const jobsDir = home + "/.local/state/stackden/jobs"

type jobFile struct {
	Name    string    `json:"name"`
	Args    []string  `json:"args"`
	Dir     string    `json:"dir"`
	Boot    string    `json:"boot"` // the den boot the job belongs to
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	Exit    *int      `json:"exit,omitempty"`
}

// JobUnknown is the exit code of `job wait` for a job without an exit code: there
// is no such job, or it was cut off.
const JobUnknown = 125

var jobNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,60}$`)

func jobPath(name, file string) string { return filepath.Join(jobsDir, name, file) }

func readJob(name string) (jobFile, error) {
	var j jobFile
	if !jobNameRe.MatchString(name) {
		return j, fmt.Errorf("invalid job name %q", name)
	}
	raw, err := os.ReadFile(jobPath(name, "job.json"))
	if errors.Is(err, os.ErrNotExist) {
		return j, fmt.Errorf("no job named %q; `stackden job ls` lists them", name)
	}
	if err != nil {
		return j, err
	}
	return j, json.Unmarshal(raw, &j)
}

func (j jobFile) write() error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp := jobPath(j.Name, "job.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, jobPath(j.Name, "job.json"))
}

func bootID() string {
	raw, _ := os.ReadFile(runDir + "/boot")
	return string(raw)
}

func (j jobFile) running() bool {
	return j.Exit == nil && j.Boot == bootID() && (j.PID == 0 || syscall.Kill(j.PID, 0) != syscall.ESRCH)
}

// stopped reports whether StopJob ended the job. That is noted in a file of its own,
// because job.json is written by the job's supervisor.
func (j jobFile) stopped() bool {
	_, err := os.Stat(jobPath(j.Name, "stopped"))
	return err == nil
}

func (j jobFile) public() api.Job {
	out := api.Job{Name: j.Name, Command: shellJoin(j.Args), ExitCode: j.Exit, Started: j.Started.UTC().Format(time.RFC3339)}
	switch {
	case j.Exit != nil && *j.Exit == 0:
		out.State = "done"
	case j.Exit != nil && j.stopped():
		out.State = "stopped"
	case j.Exit != nil:
		out.State = "failed"
	case j.running():
		out.State = "running"
	default:
		out.State = "lost" // the den stopped before the job finished
	}
	if !j.Ended.IsZero() {
		out.Ended = j.Ended.UTC().Format(time.RFC3339)
	}
	return out
}

// Jobs lists all known jobs, newest first.
func Jobs() []api.Job {
	files, _ := filepath.Glob(jobPath("*", "job.json"))
	jobs := []jobFile{}
	for _, f := range files {
		if j, err := readJob(filepath.Base(filepath.Dir(f))); err == nil {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].Started.After(jobs[k].Started) })
	out := []api.Job{}
	for _, j := range jobs {
		out = append(out, j.public())
	}
	return out
}

// StartJob launches a command that keeps running after the caller is gone.
func StartJob(name string, args []string) error {
	if !jobNameRe.MatchString(name) {
		return fmt.Errorf("invalid job name %q", name)
	}
	if old, err := readJob(name); err == nil && old.running() {
		return fmt.Errorf("job %q is still running; stop it or choose another name", name)
	}
	if err := os.MkdirAll(filepath.Join(jobsDir, name), 0o755); err != nil {
		return err
	}
	_ = os.Remove(jobPath(name, "stopped"))
	if err := os.WriteFile(jobPath(name, "log"), nil, 0o644); err != nil {
		return err
	}
	dir, _ := os.Getwd()
	j := jobFile{Name: name, Args: args, Dir: dir, Boot: bootID(), Started: time.Now()}
	if err := j.write(); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "_job-supervise", name)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// SuperviseJob runs in the background, one process per job.
func SuperviseJob(name string) error {
	j, err := readJob(name)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(jobPath(name, "log"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(j.Args[0], j.Args[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = j.Dir, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	code := 0
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(log, "stackden: %v\n", err)
		code = 127
	} else {
		j.PID = cmd.Process.Pid
		if err := j.write(); err != nil {
			return err
		}
		code = exitCode(cmd.Wait())
	}
	j.Exit, j.Ended = &code, time.Now()
	return j.write()
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 1
}

// WaitJob blocks until the job ends and returns its exit code. A limit of zero
// means no limit.
func WaitJob(ctx context.Context, name string, limit time.Duration) (int, error) {
	start := time.Now()
	gone := 0
	for {
		j, err := readJob(name)
		if err != nil {
			return JobUnknown, err
		}
		if j.Exit != nil {
			return *j.Exit, nil
		}
		if j.running() {
			gone = 0
		} else if gone++; gone > 3 {
			// Not at once: the exit code is written a moment after the process ends.
			return JobUnknown, fmt.Errorf("job %q was cut off when the den stopped; its log is kept", name)
		}
		if limit > 0 && time.Since(start) > limit {
			return 124, fmt.Errorf("job %q is still running after %s", name, limit)
		}
		if err := pause(ctx); err != nil {
			return 128 + int(syscall.SIGTERM), err
		}
	}
}

// pause waits a moment before the next look at a job.
func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return errors.New("interrupted")
	case <-time.After(300 * time.Millisecond):
		return nil
	}
}

// StopJob ends everything the job started, also what is left of a job whose first
// process has ended, such as a server it put in the background.
func StopJob(name string) error {
	j, err := readJob(name)
	// The process id is written a moment after the job was started.
	for end := time.Now().Add(3 * time.Second); err == nil && j.PID == 0 && j.running() && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
		j, err = readJob(name)
	}
	if err != nil {
		return err
	}
	if j.Boot != bootID() || j.PID <= 1 || !groupAlive(j.PID) {
		return fmt.Errorf("job %q is not running", name)
	}
	if j.Exit == nil {
		if err := os.WriteFile(jobPath(name, "stopped"), nil, 0o644); err != nil {
			return err
		}
	}
	return endGroup(j.PID, syscall.SIGTERM, patience)
}

func groupAlive(pid int) bool { return syscall.Kill(-pid, 0) != syscall.ESRCH }

// patience is how long a command may take to end when it is asked to. Compose in the
// foreground stops one service after the other and gives each of them ten seconds.
const patience = time.Minute

// endGroup asks a process group to end and forces it after a while.
func endGroup(pid int, ask syscall.Signal, patience time.Duration) error {
	_ = syscall.Kill(-pid, ask)
	for end := time.Now().Add(patience); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if !groupAlive(pid) {
			return nil
		}
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}

// PrintJobLog writes the last lines of the log and optionally follows it until
// the job ends.
func PrintJobLog(ctx context.Context, w io.Writer, name string, tail int, follow bool) error {
	if _, err := readJob(name); err != nil {
		return err
	}
	f, err := os.Open(jobPath(name, "log"))
	if err != nil {
		return err
	}
	defer f.Close()
	if tail > 0 {
		err = seekTail(f, tail)
	} else {
		_, err = f.Seek(0, io.SeekEnd)
	}
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, f); err != nil || !follow {
		return err
	}
	for {
		n, err := io.Copy(w, f)
		if err != nil {
			return err
		}
		if j, err := readJob(name); n == 0 && (err != nil || !j.running()) {
			_, err = io.Copy(w, f)
			return err
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// seekTail moves f to the start of its last n lines. Logs can be large, so it
// reads backwards from the end.
func seekTail(f *os.File, n int) error {
	pos, err := f.Seek(0, io.SeekEnd)
	if err != nil || pos == 0 {
		return err
	}
	end, buf := pos, make([]byte, 64<<10)
	for pos > 0 {
		size := min(pos, int64(len(buf)))
		pos -= size
		if _, err := f.ReadAt(buf[:size], pos); err != nil {
			return err
		}
		for i := size - 1; i >= 0; i-- {
			if buf[i] != '\n' || pos+i == end-1 { // the last line's own end does not count
				continue
			}
			if n--; n == 0 {
				_, err := f.Seek(pos+i+1, io.SeekStart)
				return err
			}
		}
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

// shellJoin prints a command the way it was typed.
func shellJoin(args []string) string {
	if len(args) == 3 && args[0] == "bash" && args[1] == "-c" {
		return args[2]
	}
	safe := regexp.MustCompile(`^[a-zA-Z0-9_./:=@%+,-]+$`)
	out := make([]string, len(args))
	for i, a := range args {
		if !safe.MatchString(a) {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

// Run replaces this process with the command and remembers its pid, so that the
// CLI on the host can end the whole process group when it is interrupted.
// `docker exec` alone would leave the command running.
func Run(id string, args []string) error {
	_ = os.WriteFile(filepath.Join(runDir, "exec", filepath.Base(id)), []byte(strconv.Itoa(os.Getpid())), 0o644)
	path, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, args, os.Environ())
}

// Kill ends a command started by Run with the signal its caller got. That can be so
// early that the command has not started yet. PIPE means that nobody reads its output
// any more.
func Kill(id, sig string) error {
	ask, ok := map[string]syscall.Signal{"INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "HUP": syscall.SIGHUP,
		"KILL": syscall.SIGKILL, "PIPE": syscall.SIGTERM}[sig]
	if !ok {
		return fmt.Errorf("unknown signal %q", sig)
	}
	limit := patience
	if sig == "PIPE" {
		limit = 5 * time.Second
	}
	path := filepath.Join(runDir, "exec", filepath.Base(id))
	raw, err := os.ReadFile(path)
	for end := time.Now().Add(3 * time.Second); (err != nil || len(raw) == 0) && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil || pid <= 1 {
		return errors.New("bad pid")
	}
	return endGroup(pid, ask, limit)
}

// tidy deletes what Run wrote for commands that have ended.
func tidy() {
	files, _ := filepath.Glob(runDir + "/exec/*")
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		if pid, err := strconv.Atoi(string(raw)); err == nil && !groupAlive(pid) {
			_ = os.Remove(f)
		}
	}
}
