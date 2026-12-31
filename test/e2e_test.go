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
	"bufio"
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

// restarting gives both services a restart policy.
const restarting = `sed -i 's/^    image: postgres:17-alpine/&\n    restart: unless-stopped/; s/^    build: .*/&\n    restart: unless-stopped/' compose.yaml`

// allUp waits until both services run, without `stackden up`.
func allUp(t *testing.T, dir, when string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		s := look(t, dir)
		if s.State == "running" && len(s.Services) == 2 && s.Services[0].State == "running" && s.Services[1].State == "running" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s, the stack did not return: %+v", when, s)
		}
	}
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
	if got := fetch(t, "POST", look(t, dir).url("web")+"/order"); got == "orders:" || got == "orders: 0" {
		t.Fatalf("%s: the order was not saved: %q", filepath.Base(dir), got)
	}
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

	limit := func(when string) {
		t.Helper()
		if got := sh(t, dir, "docker inspect stackden-e2e-data --format '{{.HostConfig.Memory}}'"); got != "2147483648" {
			t.Errorf("memory limit %s = %s", when, got)
		}
	}
	ok(t, dir, "upgrade", "--memory", "2g")
	limit("after an upgrade")
	orders(t, dir, 1)

	// Docker refuses this limit. The den must be what it was.
	fails(t, 1, "back as it was", dir, "upgrade", "--memory", "5m")
	limit("after a failed upgrade")
	allUp(t, dir, "after a failed upgrade")
	orders(t, dir, 1)
	if left := sh(t, dir, "docker ps -aq --filter name=stackden-e2e-data- | wc -l"); left != "0" {
		t.Error("a failed upgrade left a container")
	}

	ok(t, dir, "rm")
	ok(t, dir, "up")
	limit("of a den made again")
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
	sh(t, dir, restarting)
	ok(t, dir, "up")
	order(t, dir)
	for _, how := range []string{"docker restart -t 75 stackden-e2e-return", "docker kill stackden-e2e-return && docker start stackden-e2e-return"} {
		sh(t, dir, how)
		allUp(t, dir, "after `"+how+"`")
		orders(t, dir, 1)
	}

	// The directory is deleted and made again while the den runs.
	sh(t, filepath.Dir(dir), "cp -r e2e-return new && rm -r e2e-return && mv new e2e-return && touch e2e-return/marker")
	if out := ok(t, dir, "status"); !strings.Contains(out, "was replaced") {
		t.Errorf("status of a replaced directory:\n%s", out)
	}
	ok(t, dir, "up")
	ok(t, dir, "exec", "test -e marker")
	orders(t, dir, 1)
}

// TestInterruptedCopy ends a copy at two moments. The source has to run again and
// nothing may be left of the target.
func TestInterruptedCopy(t *testing.T) {
	src := shop(t, "e2e-cut")
	ok(t, src, "up")
	order(t, src)
	orders(t, src, 1)
	root := filepath.Dir(src)
	one := filepath.Join(root, "e2e-cut-one")
	sh(t, root, "cp -r e2e-cut e2e-cut-one")
	purge(t, root, "e2e-cut-one")
	for _, c := range []struct {
		sig    syscall.Signal
		moment string
	}{{syscall.SIGINT, "stopping den"}, {syscall.SIGTERM, "copying the data"}, {syscall.SIGINT, "starting den"}} {
		sig, moment := c.sig, c.moment
		cmd := exec.Command(*bin, "up", "--from", "e2e-cut", "--pause-source")
		cmd.Dir = one
		errs, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(errs)
		said := ""
		for lines.Scan() {
			said += lines.Text() + "\n"
			if strings.Contains(lines.Text(), moment) {
				_ = cmd.Process.Signal(sig)
			}
		}
		if err := cmd.Wait(); err == nil {
			t.Errorf("%v at %q: the copy was not interrupted:\n%s", sig, moment, said)
		}
		allUp(t, src, fmt.Sprintf("after %v at %q", sig, moment))
		if left := sh(t, root, "docker volume ls -q --filter label=stackden.den=e2e-cut-one; docker ps -aq --filter label=stackden.copying=e2e-cut"); left != "" {
			t.Errorf("%v at %q: an interrupted copy left %s", sig, moment, left)
		}
		orders(t, src, 1)
	}
}

// TestCopies covers the ways in which data can seem to be lost: copies made at the
// same time, dens made again on kept data, and projects that moved.
func TestCopies(t *testing.T) {
	src := shop(t, "e2e-src")
	sh(t, src, restarting)
	ok(t, src, "up")
	order(t, src)
	orders(t, src, 1)
	root := filepath.Dir(src)
	one, two := filepath.Join(root, "e2e-one"), filepath.Join(root, "e2e-two")
	sh(t, root, "cp -r e2e-src e2e-one; cp -r e2e-src e2e-two")
	purge(t, root, "e2e-one")
	purge(t, root, "e2e-two")

	done := make(chan result, 1)
	go func() { done <- run(t, two, "up", "--from", "e2e-src", "--pause-source") }()
	ok(t, one, "up", "--from", "e2e-src", "--pause-source")
	if r := <-done; r.code != 0 {
		t.Fatalf("the second copy: %s%s", r.out, r.err)
	}
	allUp(t, src, "after two copies")
	orders(t, one, 1)
	orders(t, two, 1)

	ok(t, one, "stop")
	ok(t, one, "start")
	allUp(t, one, "after a restart of a copied den")

	ok(t, one, "rm")
	ok(t, one, "up")
	orders(t, one, 1)

	renamed, moved := filepath.Join(root, "e2e-renamed"), filepath.Join(root, "elsewhere", "e2e-two")
	sh(t, root, "mkdir elsewhere; mv e2e-one e2e-renamed; cp -r e2e-two elsewhere/ && rm -r e2e-two")
	// A renamed directory is recognised, one on another disk is not.
	fails(t, 3, "moved here", renamed, "exec", "true")
	ok(t, renamed, "up")
	orders(t, renamed, 1)
	if s := look(t, renamed); s.Name != "e2e-one" {
		t.Errorf("the project got the den %s", s.Name)
	}
	fails(t, 1, "--name e2e-two --adopt", moved, "up")
	// Somebody starts with a new den first. Its empty data must not win later.
	purge(t, root, "e2e-a-new")
	ok(t, moved, "up", "--name", "e2e-a-new")
	fails(t, 2, "stackden rm e2e-a-new", moved, "up", "--name", "e2e-two", "--adopt")
	ok(t, moved, "rm")
	ok(t, moved, "up", "--name", "e2e-two", "--adopt")
	orders(t, moved, 1)
	ok(t, moved, "rm")
	ok(t, moved, "up")
	orders(t, moved, 1)
	fails(t, 3, "no kept data", src+"/..", "up", "--name", "e2e-nothing", "--adopt")
}

// TestLayouts copies and moves a project whose compose file is in a folder. Compose
// names its volumes after that folder and not after the project.
func TestLayouts(t *testing.T) {
	src := shop(t, "e2e-layout")
	sh(t, src, `mkdir docker; mv compose.yaml docker/; sed -i 's|build: ./web|build: ../web|' docker/compose.yaml; echo COMPOSE_FILE=docker/compose.yaml > .env`)
	root := filepath.Dir(src)
	copied, renamed := filepath.Join(root, "e2e-layout-two"), filepath.Join(root, "e2e-layout-three")
	sh(t, root, "cp -r e2e-layout e2e-layout-two")
	purge(t, root, "e2e-layout-two")
	ok(t, src, "up")
	order(t, src)
	ok(t, src, "stop")
	// This copy has its own idea of the project name.
	sh(t, copied, "echo COMPOSE_PROJECT_NAME=mine >> .env")
	ok(t, copied, "up", "--from", "e2e-layout")
	orders(t, copied, 1)
	ok(t, copied, "rm")
	sh(t, root, "mv e2e-layout-two e2e-layout-three")
	ok(t, renamed, "up")
	orders(t, renamed, 1)
	if s := look(t, renamed); s.Name != "e2e-layout-two" || len(s.Services) != 2 {
		t.Errorf("after a move: %+v", s)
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
	ok(t, dir, "job", "start", "tests", "sleep 4245")
	fails(t, 1, "stackden job wait tests --den e2e-tree", linked, "up", "--from", "e2e-tree", "--pause-source")
	ok(t, dir, "job", "stop", "tests")
	if out := ok(t, dir, "job", "ls"); !strings.Contains(out, "stopped") || !strings.Contains(out, time.Now().Format("2006-01-02 15:")) {
		t.Errorf("a stopped job:\n%s", out)
	}

	// The branch has other code, and the images of the copy are from the first one.
	sh(t, linked, "sed -i 's/orders: /branch: /' web/page.sh")
	ok(t, linked, "up", "--from", "e2e-tree", "--pause-source")
	if got := fetch(t, "GET", look(t, linked).url("web")+"/"); got != "branch: 1" {
		t.Errorf("the copy does not run the code of its branch: %q", got)
	}
	if got := fetch(t, "POST", look(t, linked).url("web")+"/order"); got != "branch: 2" {
		t.Errorf("an order in the copy: %q", got)
	}
	orders(t, dir, 1)
	if out := run(t, linked, "up").err; strings.Contains(out, "--build") {
		t.Errorf("the images are built again and again:\n%s", out)
	}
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

	// The same when the reader of the output goes away, or Ctrl-C comes at once.
	if got := sh(t, dir, *bin+" exec yes | head -1"); got != "y" {
		t.Errorf("exec into head: %q", got)
	}
	if r := run(t, dir, "exec", "pgrep", "-x", "yes"); r.code == 0 {
		t.Errorf("a command without a reader keeps running: %s", r.out)
	}
	for _, wait := range []time.Duration{0, 30, 60, 90} {
		cmd = exec.Command(*bin, "exec", "sleep", "4246")
		cmd.Dir = dir
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20*time.Millisecond + wait*time.Millisecond)
		start := time.Now()
		_ = cmd.Process.Signal(syscall.SIGINT)
		if _ = cmd.Wait(); time.Since(start) > 8*time.Second {
			t.Errorf("SIGINT after %d ms was lost", wait+20)
		}
	}
	if r := run(t, dir, "exec", "pgrep", "-x", "sleep"); r.code == 0 {
		t.Errorf("a command interrupted at its start keeps running: %s", r.out)
	}
	// nohup says that the end of the terminal does not matter.
	sh(t, dir, "nohup "+*bin+" exec 'sleep 3; touch ran-nohup' >/dev/null 2>&1 & sleep 1; kill -HUP $!; wait $!; test -e ran-nohup")

	// From a terminal into a pipe or a file, and without any terminal.
	pty := func(command string) string {
		return sh(t, dir, "timeout 20 script -qec "+fmt.Sprintf("%q", command)+" /dev/null </dev/null | tr -d '\\r'")
	}
	if got := pty(*bin + " exec echo hello | cat"); got != "hello" {
		t.Errorf("exec into a pipe: %q", got)
	}
	pty(*bin + " exec 'echo hello; touch ran-pty' > /dev/null")
	sh(t, dir, "test -e ran-pty")
	sh(t, dir, *bin+" exec touch ran-null >/dev/null </dev/null && test -e ran-null")

	// logs and jobs must not read what is meant for the next command.
	if got := sh(t, dir, "printf 'a\nb\n' | while read -r x; do "+*bin+" job ls >/dev/null; echo $x; done"); got != "a\nb" {
		t.Errorf("stackden job took the input of the loop: %q", got)
	}
	cmd = exec.Command(*bin, "job", "logs", "-f", "long")
	ok(t, dir, "job", "start", "long", "sleep 4243")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("job logs -f ignores SIGTERM")
		_ = cmd.Process.Kill()
	}
	if r := run(t, dir, "exec", "timeout 2 stackden job wait long; echo $?; timeout 2 stackden job logs -f long; echo $?"); r.out != "124\n124\n" {
		t.Errorf("inside a den, jobs cannot be waited for with a limit: %+v", r)
	}
	ok(t, dir, "job", "stop", "long")
	ok(t, dir, "exec", `for i in $(seq 20); do stackden job start short sleep 4247 >/dev/null && stackden job stop short || exit 1; done`)
	fails(t, 125, "no job named", dir, "job", "wait", "nope")
	if got := ok(t, dir, "exec", "-e", "A=outer", `stackden exec -e A=inner env | grep -c ^A=; stackden exec -e A=inner printenv A`); got != "1\ninner\n" {
		t.Errorf("a variable set twice: %q", got)
	}

	// A quick job is over before anybody waits for it. That is not a failure.
	ok(t, dir, "exec", `for i in $(seq 60); do stackden job start q true >/dev/null && stackden job wait q || exit 1; done`)
	ok(t, dir, "job", "start", "bg", "sleep 4244 & exit 0")
	ok(t, dir, "job", "wait", "bg")
	ok(t, dir, "job", "stop", "bg")
	if r := run(t, dir, "exec", "pgrep", "-x", "sleep"); r.code == 0 {
		t.Errorf("a stopped job left a process: %s", r.out)
	}
	if got := ok(t, dir, "exec", "stackden up --no-stack --json | head -c 1"); got != "{" {
		t.Errorf("up --json inside a den: %q", got)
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

func TestSameMoment(t *testing.T) {
	dir := shop(t, "e2e-same")
	done := make(chan result, 3)
	for range cap(done) {
		go func() { done <- run(t, dir, "up") }()
	}
	for range cap(done) {
		if r := <-done; r.code != 0 {
			t.Errorf("up: exit %d\n%s%s", r.code, r.out, r.err)
		}
	}
	orders(t, dir, 0)

	// A service that crashes as soon as it runs is not reported as running.
	sh(t, dir, `sed -i 's/^  db:/  crash:\n    image: postgres:17-alpine\n    entrypoint: sh -c "sleep 0.5; exit 3"\n&/' compose.yaml`)
	if out := ok(t, dir, "up"); !strings.Contains(out, "crash is exited (3)") {
		t.Errorf("up does not notice a crash:\n%s", out)
	}

	// Another user of the machine gets nothing from the dashboard.
	url := strings.TrimSpace(ok(t, dir, "dash"))
	stranger := `docker run --rm --network host --user 65534 --entrypoint curl "$(docker inspect stackden-dash --format '{{.Image}}')" -s -o /dev/null -w '%{http_code}' `
	for _, path := range []string{"/", "/api/state", "/api/events", "/api/logs?den=e2e-same&container=e2e-same-web-1"} {
		if got := sh(t, dir, stranger+"'"+url+path+"'"); got != "403" {
			t.Errorf("a stranger asks for %s: %s", path, got)
		}
	}
	if got := sh(t, dir, "curl -s -o /dev/null -w '%{http_code}' "+url+"/api/state"); got != "200" {
		t.Errorf("the user's own request: %s", got)
	}
	// The name of a container cannot be used to reach other parts of the API.
	if got := sh(t, dir, "curl -s '"+url+"/api/logs?den=e2e-same&container=e2e-same-db-1/json%3Fx='"); strings.Contains(got, "POSTGRES") {
		t.Error("the log API gives away the environment of a container")
	}
}

func TestTrust(t *testing.T) {
	dir := shop(t, "e2e-trust")
	sh(t, dir, `printf 'up = "touch up-ran"\nsetup = ["touch setup-ran"]\n' > stackden.toml`)
	fails(t, 1, "touch setup-ran", dir, "up")
	fails(t, 1, "cd "+dir+" && stackden trust --yes", filepath.Dir(dir), "up", dir)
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
	if r := hook("guard", "docker compose up"); r.code != 2 || !strings.Contains(r.err, "stackden exec docker compose") {
		t.Errorf("guard: %+v", r)
	}
	if r := hook("guard", "stackden exec docker compose up"); r != (result{}) {
		t.Errorf("guard stops its own advice: %+v", r)
	}
	if r := hook("context", ""); r.code != 0 || !strings.Contains(r.out, "e2e-hooks") {
		t.Errorf("context: %+v", r)
	}
}
