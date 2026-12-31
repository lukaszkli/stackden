package inside

import (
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

func (j jobFile) public() api.Job {
	out := api.Job{Name: j.Name, Command: shellJoin(j.Args), ExitCode: j.Exit, Started: j.Started.UTC().Format(time.RFC3339)}
	switch {
	case j.Exit != nil && *j.Exit == 0:
		out.State = "done"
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
func WaitJob(name string, limit time.Duration) (int, error) {
	start := time.Now()
	for {
		j, err := readJob(name)
		if err != nil {
			return 1, err
		}
		if j.Exit != nil {
			return *j.Exit, nil
		}
		if !j.running() {
			return 1, fmt.Errorf("job %q was cut off when the den stopped; its log is kept", name)
		}
		if limit > 0 && time.Since(start) > limit {
			return 124, fmt.Errorf("job %q is still running after %s", name, limit)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// StopJob asks the job's whole process group to end, then forces it.
func StopJob(name string) error {
	j, err := readJob(name)
	if err != nil {
		return err
	}
	if !j.running() || j.PID == 0 {
		return fmt.Errorf("job %q is not running", name)
	}
	_ = syscall.Kill(-j.PID, syscall.SIGTERM)
	for range 100 {
		time.Sleep(100 * time.Millisecond)
		if j, err = readJob(name); err != nil || !j.running() {
			return err
		}
	}
	return syscall.Kill(-j.PID, syscall.SIGKILL)
}

// PrintJobLog writes the last lines of the log and optionally follows it until
// the job ends.
func PrintJobLog(w io.Writer, name string, tail int, follow bool) error {
	if _, err := readJob(name); err != nil {
		return err
	}
	f, err := os.Open(jobPath(name, "log"))
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	lines := strings.SplitAfter(string(raw), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	if _, err := io.WriteString(w, strings.Join(lines, "")); err != nil || !follow {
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
		time.Sleep(300 * time.Millisecond)
	}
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

// Kill ends a command started by Run.
func Kill(id string) error {
	raw, err := os.ReadFile(filepath.Join(runDir, "exec", filepath.Base(id)))
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil || pid <= 1 {
		return errors.New("bad pid")
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	for range 50 {
		time.Sleep(100 * time.Millisecond)
		if syscall.Kill(-pid, 0) == syscall.ESRCH {
			return nil
		}
	}
	return syscall.Kill(-pid, syscall.SIGKILL)
}
