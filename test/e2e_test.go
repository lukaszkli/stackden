//go:build e2e

// Package test drives the stackden binary against a real Docker daemon:
//
//	go build -o stackden . && ./stackden build
//	go test -tags e2e ./test -bin "$PWD/stackden"
//
// It creates dens named e2e-* and deletes them again. Other containers and
// volumes are listed before and after, and must be the same.
package test

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

var bin = flag.String("bin", "stackden", "stackden binary to test")

type result struct {
	out, err string
	code     int
}

func run(t *testing.T, dir string, args ...string) result {
	t.Helper()
	cmd := exec.Command(*bin, args...)
	cmd.Dir = dir
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return result{out.String(), errb.String(), cmd.ProcessState.ExitCode()}
}

// ok runs stackden and fails the test unless it succeeds.
func ok(t *testing.T, dir string, args ...string) string {
	t.Helper()
	r := run(t, dir, args...)
	if r.code != 0 {
		t.Fatalf("stackden %s: exit %d\n%s%s", strings.Join(args, " "), r.code, r.out, r.err)
	}
	return r.out
}

func fails(t *testing.T, code int, want, dir string, args ...string) {
	t.Helper()
	r := run(t, dir, args...)
	if r.code != code || !strings.Contains(r.err+r.out, want) {
		t.Errorf("stackden %s: exit %d, want %d with %q in:\n%s%s", strings.Join(args, " "), r.code, code, want, r.out, r.err)
	}
}

func sh(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("bash", "-ec", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// shop copies the example project to a new repository named name. Its den is
// deleted when the test ends.
func shop(t *testing.T, name string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	example, _ := filepath.Abs("../examples/shop")
	dir := filepath.Join(root, name)
	sh(t, root, fmt.Sprintf(`cp -r %q %q && cd %q && git init -q -b main && git add -A &&
		git -c user.name=t -c user.email=t@example.com commit -qm first`, example, dir, dir))
	purge(t, root, name)
	return dir
}

func purge(t *testing.T, dir, name string) {
	t.Cleanup(func() { run(t, dir, "rm", "--purge", "--yes", name) })
}

type status struct {
	Name, State string
	Active      bool
	Memory      int64
	Services    []struct {
		Name, State, Health string
		Ports               []struct {
			Port     int
			Original bool
			URL      string
		}
	}
}

func look(t *testing.T, dir string) status {
	t.Helper()
	var s status
	if err := json.Unmarshal([]byte(ok(t, dir, "status", "--json")), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s status) url(service string) string {
	for _, v := range s.Services {
		if v.Name == service && len(v.Ports) > 0 {
			return v.Ports[0].URL
		}
	}
	return ""
}

func fetch(t *testing.T, method, url string) string {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	c := http.Client{Timeout: 5 * time.Second}
	var err error
	for range 20 { // the web service starts a moment after its container
		var res *http.Response
		if res, err = c.Do(req); err == nil {
			defer res.Body.Close()
			raw, _ := io.ReadAll(res.Body)
			return strings.TrimSpace(string(raw))
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s %s: %v", method, url, err)
	return ""
}

func orders(t *testing.T, dir string, want int) {
	t.Helper()
	got := ""
	for range 40 { // after a crash, the database needs a moment before it answers
		if got = fetch(t, "GET", look(t, dir).url("web")+"/"); got != "orders:" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if got != fmt.Sprintf("orders: %d", want) {
		t.Errorf("%s: %q, want %d orders", filepath.Base(dir), got, want)
	}
}

func order(t *testing.T, dir string) {
	t.Helper()
	fetch(t, "POST", look(t, dir).url("web")+"/order")
}

func TestMain(m *testing.M) {
	flag.Parse()
	if p, err := filepath.Abs(*bin); err == nil && strings.Contains(*bin, "/") {
		*bin = p
	}
	state, _ := os.MkdirTemp("", "stackden-e2e-")
	os.Setenv("XDG_STATE_HOME", state)
	before := foreign()
	code := m.Run()
	if after := foreign(); !slices.Equal(before, after) {
		fmt.Printf("resources that are not stackden's changed:\nbefore %v\nafter  %v\n", before, after)
		code = 1
	}
	os.RemoveAll(state)
	os.Exit(code)
}

// foreign lists containers and volumes that are not stackden's.
func foreign() []string {
	out, _ := exec.Command("bash", "-c", `
		docker ps -a --format '{{.ID}} {{.Names}} {{.State}}' | grep -v ' stackden'
		docker volume ls --format '{{.Name}}' | grep -v ^stackden`).Output()
	lines := strings.Split(string(out), "\n")
	slices.Sort(lines)
	return lines
}

func TestTwoCopies(t *testing.T) {
	a, b := shop(t, "e2e-a"), shop(t, "e2e-b")
	done := make(chan result, 1)
	go func() { done <- run(t, b, "up") }()
	ok(t, a, "up")
	if r := <-done; r.code != 0 {
		t.Fatalf("up: %s%s", r.out, r.err)
	}
	order(t, a)
	order(t, a)
	orders(t, a, 2)
	orders(t, b, 0)

	for _, dir := range []string{a, b, a} {
		ok(t, dir, "use")
		s := look(t, dir)
		if !s.Active || s.url("web") != "http://localhost:3000" || s.url("db") != "localhost:5432" {
			t.Errorf("after use: %+v", s)
		}
	}
	if got := fetch(t, "GET", "http://localhost:3000/"); got != "orders: 2" {
		t.Errorf("port 3000 leads to the wrong den: %q", got)
	}
	if s := look(t, b); s.Active || s.url("web") == "http://localhost:3000" {
		t.Errorf("b still has the original ports: %+v", s)
	}

	// Dens cannot reach each other.
	ip := sh(t, a, "docker inspect stackden-e2e-b --format '{{.NetworkSettings.Networks.stackden.IPAddress}}'")
	if r := run(t, a, "exec", "timeout 3 bash -c '</dev/tcp/"+ip+"/3000'"); r.code == 0 {
		t.Error("den a can connect to den b")
	}
}

func TestDataSurvives(t *testing.T) {
	dir := shop(t, "e2e-data")
	ok(t, dir, "up")
	order(t, dir)

	for range 3 {
		sh(t, dir, "docker kill stackden-e2e-data && docker wait stackden-e2e-data")
		fails(t, 4, "stackden up", dir, "exec", "true")
		ok(t, dir, "start")
	}
	ok(t, dir, "up")
	orders(t, dir, 1)

	ok(t, dir, "exec", "echo kept > ~/note")
	ok(t, dir, "rm")
	fails(t, 3, "stackden up", dir, "status")
	ok(t, dir, "up")
	orders(t, dir, 1)
	if got := ok(t, dir, "exec", "cat ~/note"); got != "kept\n" {
		t.Errorf("home directory: %q", got)
	}

	ok(t, dir, "upgrade", "--memory", "2g")
	if got := sh(t, dir, "docker inspect stackden-e2e-data --format '{{.HostConfig.Memory}}'"); got != "2147483648" {
		t.Errorf("memory limit = %s", got)
	}
	orders(t, dir, 1)

	fails(t, 2, "deletes all databases", dir, "rm", "--purge")
	orders(t, dir, 1)
	ok(t, dir, "rm", "--purge", "--yes")
	if vols := sh(t, dir, "docker volume ls -q --filter label=stackden.den=e2e-data"); vols != "" {
		t.Errorf("volumes left after a purge: %s", vols)
	}
}

func TestStackReturns(t *testing.T) {
	dir := shop(t, "e2e-return")
	sh(t, dir, `sed -i 's/^    image: postgres:17-alpine/&\n    restart: unless-stopped/; s/^    build: .*/&\n    restart: unless-stopped/' compose.yaml`)
	ok(t, dir, "up")
	order(t, dir)
	for _, how := range []string{"docker restart -t 75 stackden-e2e-return", "docker kill stackden-e2e-return && docker start stackden-e2e-return"} {
		sh(t, dir, how)
		deadline := time.Now().Add(30 * time.Second)
		for {
			if s := look(t, dir); s.State == "running" && len(s.Services) == 2 && s.Services[0].State == "running" && s.Services[1].State == "running" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("after `%s` the stack did not return: %+v", how, look(t, dir))
			}
			time.Sleep(time.Second)
		}
		orders(t, dir, 1)
	}
}

func TestWorktree(t *testing.T) {
	dir := shop(t, "e2e-tree")
	sh(t, dir, "echo .env > .gitignore; echo COLOR=red > .env")
	ok(t, dir, "up")
	order(t, dir)
	linked := filepath.Join(filepath.Dir(dir), "login")
	sh(t, dir, "git worktree add -q -b login "+linked)
	purge(t, dir, "e2e-tree-login")

	fails(t, 3, "--from e2e-tree", linked, "status")
	fails(t, 2, "--pause-source", linked, "up", "--from", "e2e-tree")
	ok(t, linked, "up", "--from", "e2e-tree", "--pause-source")
	orders(t, linked, 1)
	order(t, linked)
	orders(t, linked, 2)
	orders(t, dir, 1)
	if got := ok(t, linked, "exec", "cat .env && git branch --show-current"); got != "COLOR=red\nlogin\n" {
		t.Errorf("worktree in the den: %q", got)
	}
}

func TestExec(t *testing.T) {
	dir := shop(t, "e2e-exec")
	sh(t, dir, "mkdir -p 'a dir'; rm -r compose.yaml")
	ok(t, dir, "up")

	sub := filepath.Join(dir, "a dir")
	if got := ok(t, sub, "exec", "pwd"); got != sub+"\n" {
		t.Errorf("directory: %q", got)
	}
	if r := run(t, dir, "exec", "sh", "-c", "echo out; echo err >&2; exit 7"); r.code != 7 || r.out != "out\n" || r.err != "err\n" {
		t.Errorf("streams and exit code: %+v", r)
	}
	if got := ok(t, dir, "exec", "-e", "A=b c", "printenv", "A"); got != "b c\n" {
		t.Errorf("environment: %q", got)
	}
	cmd := exec.Command(*bin, "exec", "wc", "-c")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(strings.Repeat("x", 1<<20))
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "1048576" {
		t.Errorf("stdin: %q, %v", out, err)
	}
	ok(t, dir, "exec", "touch from-den")
	if got, want := sh(t, dir, "stat -c %u from-den"), fmt.Sprint(os.Getuid()); got != want {
		t.Errorf("owner of new files: %s, want %s", got, want)
	}

	cmd = exec.Command(*bin, "exec", "sleep", "4242")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	_ = cmd.Process.Signal(syscall.SIGINT)
	_ = cmd.Wait()
	if r := run(t, dir, "exec", "pgrep", "-x", "sleep"); r.code == 0 {
		t.Errorf("an interrupted command keeps running: %s", r.out)
	}

	ok(t, dir, "job", "start", "j", "echo one; sleep 2; echo two; exit 5")
	fails(t, 124, "still running", dir, "job", "wait", "j", "-t", "1")
	if r := run(t, dir, "job", "wait", "j"); r.code != 5 {
		t.Errorf("job exit code: %+v", r)
	}
	if got := ok(t, dir, "job", "logs", "j", "-f"); got != "one\ntwo\n" {
		t.Errorf("job log: %q", got)
	}

	// Names that only the outer resolver knows also work in the den's containers.
	ok(t, dir, "exec", "docker", "run", "--rm", "alpine", "nslookup", "example.com")
	ok(t, dir, "exec", "docker", "run", "--rm", "--memory", "64m", "alpine", "true")
}

func TestTrust(t *testing.T) {
	dir := shop(t, "e2e-trust")
	sh(t, dir, `printf 'up = "touch up-ran"\nsetup = ["touch setup-ran"]\n' > stackden.toml`)
	fails(t, 1, "touch setup-ran", dir, "up")
	if out := sh(t, dir, "ls; docker ps -aq --filter label=stackden.den=e2e-trust"); strings.Contains(out, "-ran") || strings.Contains(out, "\n\n") {
		t.Errorf("something ran without approval: %s", out)
	}
	ok(t, dir, "trust", "--yes")
	ok(t, dir, "up")
	sh(t, dir, "rm up-ran setup-ran")
	ok(t, dir, "up")
	sh(t, dir, "test -e up-ran && test ! -e setup-ran")
}

func TestHooks(t *testing.T) {
	dir := shop(t, "e2e-hooks")
	hook := func(kind, command string) result {
		in, _ := json.Marshal(map[string]any{"cwd": dir, "hook_event_name": "SessionStart", "tool_input": map[string]string{"command": command}})
		cmd := exec.Command(*bin, "hook", kind)
		cmd.Stdin = strings.NewReader(string(in))
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		_ = cmd.Run()
		return result{out.String(), errb.String(), cmd.ProcessState.ExitCode()}
	}
	if r := hook("guard", "docker compose up"); r != (result{}) {
		t.Errorf("a project without a den must be left alone: %+v", r)
	}
	if r := hook("context", ""); r != (result{}) {
		t.Errorf("a project without a den has no context: %+v", r)
	}
	ok(t, dir, "up", "--no-stack")
	if r := hook("guard", "docker compose up"); r.code != 2 || !strings.Contains(r.err, "stackden exec docker compose up") {
		t.Errorf("guard: %+v", r)
	}
	if r := hook("guard", "stackden exec docker compose up"); r != (result{}) {
		t.Errorf("guard stops its own advice: %+v", r)
	}
	if r := hook("context", ""); r.code != 0 || !strings.Contains(r.out, "e2e-hooks") {
		t.Errorf("context: %+v", r)
	}
}
