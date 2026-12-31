//go:build e2e

// Package test drives the stackden binary against a real Docker daemon:
//
//	go build -o stackden . && ./stackden build
//	go test -tags e2e -timeout 30m ./test -bin "$PWD/stackden"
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
	// The address answers as soon as a redeploy is done.
	url := look(t, b).url("web")
	for range 4 {
		ok(t, b, "exec", "docker compose up -d --force-recreate -t 1 web && until curl -s localhost:3000; do sleep 0.1; done")
		if out, err := exec.Command("curl", "-sS", url).CombinedOutput(); err != nil {
			t.Errorf("right after a redeploy: %s", out)
		}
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

// TestTwoStacks moves a project that starts a second stack from one of its folders.
// Both have a service called db, and neither may end up with the other's name.
func TestTwoStacks(t *testing.T) {
	src := shop(t, "e2e-pair")
	sh(t, src, `mkdir tools; printf 'services:\n  db:\n    image: postgres:17-alpine\n    environment: { POSTGRES_PASSWORD: x }\n    volumes: ["notes:/var/lib/postgresql/data"]\nvolumes: { notes: }\n' > tools/compose.yaml
		echo 'up = "docker compose up -d --wait && cd tools && docker compose up -d"' > stackden.toml`)
	ok(t, src, "trust", "--yes")
	ok(t, src, "up")
	order(t, src)
	names := func(dir string) string {
		return ok(t, dir, "exec", "docker ps --format '{{.Names}}' | sort | paste -sd ' '")
	}
	before := names(src)
	moved := filepath.Join(filepath.Dir(src), "e2e-pair-moved")
	sh(t, filepath.Dir(src), "mv e2e-pair e2e-pair-moved")
	ok(t, moved, "trust", "--yes")
	ok(t, moved, "up")
	orders(t, moved, 1)
	ok(t, filepath.Join(moved, "tools"), "exec", "docker compose up -d")
	ok(t, moved, "exec", "docker compose -f tools/compose.yaml up -d")
	if after := names(moved); after != before || !strings.Contains(after, "tools-db-1") || !strings.Contains(after, "e2e-pair-db-1") {
		t.Errorf("containers before the move: %safter: %s", before, after)
	}
	orders(t, moved, 1)
}

// sleeper is a service without a program of its own.
const sleeper = `
    image: postgres:17-alpine
    entrypoint: sleep infinity
    init: true
`

// files makes a new git repository in dir with the given files.
func files(t *testing.T, dir string, contents map[string]string) {
	t.Helper()
	for name, text := range contents {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, dir, "git init -q -b main && git add -A && git -c user.name=t -c user.email=t@example.com commit -qm first")
}

// TestMovedNames moves and copies a project with two stacks: one that has its name from
// an env file, and one that is named after the directory, although another compose file
// there has a name. One of them mounts a file, so its container has to be made again.
func TestMovedNames(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	code := filepath.Join(root, "code")
	dir := filepath.Join(code, "e2e-names")
	files(t, dir, map[string]string{
		"compose.yaml": "name: other\nservices:\n  a:" + sleeper + "    restart: unless-stopped\n    volumes: [\"notes:/notes\"]\n    secrets: [pw]\nvolumes: { notes: }\nsecrets: { pw: { file: ./pw.txt } }\n",
		"dev.yaml":     "services:\n  b:" + sleeper + "    volumes: [\"notes:/notes\"]\nvolumes: { notes: }\n",
		"pw.txt":       "secret\n",
		".env.dev":     "COMPOSE_PROJECT_NAME=eshop\n",
		"stackden.toml": `up = "docker compose --env-file .env.dev up -d --wait && docker compose -f dev.yaml up -d --wait"
`,
	})
	purge(t, root, "e2e-names")
	purge(t, root, "e2e-names-copy")
	const a, b = "docker compose --env-file .env.dev exec -T a ", "docker compose -f dev.yaml exec -T b "
	check := func(when, dir string) {
		t.Helper()
		ok(t, dir, "trust", "--yes")
		ok(t, dir, "up")
		if got := ok(t, dir, "exec", a+"cat /notes/x /run/secrets/pw && "+b+"cat /notes/x"); got != "one\nsecret\ntwo\n" {
			t.Errorf("%s: %q", when, got)
		}
		if got := ok(t, dir, "exec", "docker volume ls -q | grep _notes | sort | paste -sd ' '"); got != "e2e-names_notes eshop_notes\n" {
			t.Errorf("%s: volumes %s", when, got)
		}
	}
	ok(t, dir, "trust", "--yes")
	ok(t, dir, "up")
	ok(t, dir, "exec", a+"sh -c 'echo one > /notes/x' && "+b+"sh -c 'echo two > /notes/x'")
	check("at first", dir)

	moved := filepath.Join(code, "e2e-names-now")
	sh(t, code, "mv e2e-names e2e-names-now")
	check("after a move", moved)
	// Now there is no container left that knows the names.
	ok(t, moved, "exec", "docker compose --env-file .env.dev down && docker compose -f dev.yaml down")
	ok(t, moved, "rm")
	sh(t, root, "mv code src && ln -s src code && mv src/e2e-names-now src/e2e-names-last")
	last := filepath.Join(root, "src", "e2e-names-last")
	check("after a second move, without containers", last)

	// The directory above is moved, and a link leads there from the old place.
	sh(t, root, "rm code && mv src code && ln -s code src")
	fails(t, 3, "moved here", filepath.Join(root, "src", "e2e-names-last"), "exec", "true")
	check("behind a link", filepath.Join(root, "src", "e2e-names-last"))
	if s := look(t, filepath.Join(code, "e2e-names-last")); s.Name != "e2e-names" {
		t.Errorf("behind a link, the project got the den %s", s.Name)
	}

	copied := filepath.Join(root, "e2e-names-copy")
	sh(t, root, "cp -r code/e2e-names-last e2e-names-copy")
	ok(t, copied, "trust", "--yes")
	ok(t, copied, "up", "--from", "e2e-names", "--pause-source")
	check("a copy", copied)
}

// TestFolders has projects in folders of one repository.
func TestFolders(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(root, "e2e-mono")
	service := "services:\n  a:" + sleeper + "    restart: unless-stopped\n    volumes: [\"notes:/notes\", \"./seed:/seed\"]\nvolumes: { notes: }\n"
	files(t, repo, map[string]string{
		"deploy/compose.yaml":     service,
		"deploy/seed/a.txt":       "deploy\n",
		"e2e-back/compose.yaml":   service,
		"e2e-back/seed/a.txt":     "back\n",
		"e2e-inner/compose.yaml":  service,
		"e2e-inner/seed/a.txt":    "inner\n",
		"e2e-inner/src/README.md": "",
		".env":                    "COMPOSE_FILE=deploy/compose.yaml\n",
	})
	for _, name := range []string{"e2e-mono", "e2e-back", "e2e-inner"} {
		purge(t, root, name)
	}
	notes := func(when, dir, want string) {
		t.Helper()
		if got := ok(t, dir, "exec", "docker compose exec -T a cat /notes/x /seed/a.txt"); got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	note := func(dir, text string) {
		t.Helper()
		ok(t, dir, "exec", "docker compose exec -T a sh -c 'echo "+text+" > /notes/x'")
	}

	// git deletes the folder and makes it again.
	back := filepath.Join(repo, "e2e-back")
	ok(t, back, "up")
	note(back, "1")
	sh(t, repo, "git switch -qc without && git rm -rq e2e-back && git -c user.name=t -c user.email=t@example.com commit -qm without && test ! -e e2e-back && git switch -q main")
	ok(t, back, "exec", "docker", "compose", "ps")
	if out := ok(t, back, "status"); !strings.Contains(out, "was replaced") {
		t.Errorf("status of a folder that was made again:\n%s", out)
	}
	ok(t, back, "up")
	notes("after a switch of branches", back, "1\nback\n")
	if out := run(t, back, "up").err; strings.Contains(out, "restarting") {
		t.Errorf("the den is restarted again and again:\n%s", out)
	}
	// While the folder is away, nobody may make it again.
	sh(t, repo, "git switch -q without && docker restart -t 75 stackden-e2e-back")
	time.Sleep(5 * time.Second)
	sh(t, repo, "test ! -e e2e-back && git switch -q main")
	ok(t, back, "up")
	notes("after a restart without the folder", back, "1\nback\n")
	renamed := filepath.Join(repo, "e2e-front")
	ok(t, back, "stop")
	sh(t, repo, "mv e2e-back e2e-front")
	ok(t, renamed, "up")
	notes("after a move", renamed, "1\nback\n")
	sh(t, repo, "test ! -e e2e-back")

	// A project of its own inside another one that has a den.
	inner := filepath.Join(repo, "e2e-inner")
	ok(t, repo, "up")
	note(repo, "2")
	if r := run(t, filepath.Join(inner, "src"), "up"); r.code != 0 || !strings.Contains(r.err, "den e2e-mono") || !strings.Contains(r.err, "--name") {
		t.Errorf("up in an inner project: %+v", r)
	}
	ok(t, inner, "up", "--name", "e2e-inner")
	note(inner, "3")
	ok(t, inner, "rm")
	ok(t, filepath.Join(inner, "src"), "up")
	notes("an inner project after rm", inner, "3\ninner\n")
	// The folder that only holds the compose file is no project of its own.
	deploy := filepath.Join(repo, "deploy")
	ok(t, deploy, "rm")
	ok(t, deploy, "up")
	notes("the folder of the compose file", deploy, "2\ndeploy\n")
	if s := look(t, deploy); s.Name != "e2e-mono" {
		t.Errorf("the folder of the compose file has the den %s", s.Name)
	}
}

// TestPlaces moves projects while something else is or comes to their old path. Every
// project has to keep its own database.
func TestPlaces(t *testing.T) {
	a := shop(t, "e2e-here")
	root := filepath.Dir(a)
	b := filepath.Join(root, "e2e-there")
	sh(t, root, "cp -r e2e-here e2e-there")
	purge(t, root, "e2e-there")
	ok(t, a, "up")
	ok(t, b, "up")
	order(t, a)
	order(t, a)
	order(t, b)

	was := filepath.Join(root, "e2e-was")
	sh(t, root, "mv e2e-here e2e-was; mv e2e-there e2e-here; mkdir -p e2e-was/src e2e-there/.idea")
	fails(t, 3, "moved here", filepath.Join(was, "src"), "exec", "true")
	fails(t, 3, "moved here", a, "exec", "true")
	ok(t, a, "up")
	orders(t, a, 1)
	ok(t, filepath.Join(was, "src"), "up")
	orders(t, was, 2)
	if one, two := look(t, a).Name, look(t, was).Name; one != "e2e-there" || two != "e2e-here" {
		t.Errorf("the dens of the swapped projects: %s and %s", one, two)
	}

	// Another project comes to the place of a stopped one, whose data it must not get.
	ok(t, a, "stop")
	sh(t, root, "mv e2e-here e2e-later; cp -r e2e-was e2e-here")
	fails(t, 1, "belongs to another directory", a, "up")
	fails(t, 1, "belongs to another directory", a, "exec", "true")
	fails(t, 1, "belongs to another directory", a, "rm")
	fails(t, 1, "belongs to another directory", a, "start")
	if out := ok(t, a, "status"); !strings.Contains(out, "was replaced") {
		t.Errorf("status in the wrong directory:\n%s", out)
	}
	later := filepath.Join(root, "e2e-later")
	ok(t, later, "up")
	orders(t, later, 1)

	// It is the same project after all, cloned again.
	ok(t, later, "rm")
	sh(t, root, "mv e2e-later e2e-last; cp -r e2e-last e2e-later")
	fails(t, 1, "--adopt", later, "up")
	ok(t, later, "up", "--adopt")
	orders(t, later, 1)
	ok(t, later, "up")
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

// TestMovedRepository renames a repository that has worktrees.
func TestMovedRepository(t *testing.T) {
	dir := shop(t, "e2e-repo")
	root := filepath.Dir(dir)
	linked, now := filepath.Join(root, "e2e-repo-login"), filepath.Join(root, "e2e-repo-now")
	sh(t, dir, "git worktree add -q -b login "+linked+"; git worktree add -q -b nested .trees/nested")
	purge(t, root, "e2e-repo-login")
	ok(t, dir, "up")
	ok(t, linked, "up")
	order(t, linked)
	sh(t, root, "mv e2e-repo e2e-repo-now")
	ok(t, now, "up", "--no-stack")
	nested := filepath.Join(now, ".trees", "nested")
	for _, cmd := range []string{"status", "up"} {
		r := run(t, nested, cmd)
		if r.code == 0 || !strings.Contains(r.err, "git worktree repair") {
			t.Errorf("%s in a worktree without its repository: %+v", cmd, r)
		}
	}
	if r := run(t, linked, "up"); r.code != 0 || !strings.Contains(r.err, "git worktree repair") {
		t.Errorf("up in a worktree with a den, but without its repository: %+v", r)
	}
	sh(t, now, "git worktree repair "+linked+" "+nested)
	fails(t, 3, "--from e2e-repo", nested, "status")
	ok(t, linked, "stop")
	fails(t, 1, "have changed", linked, "start")
	ok(t, linked, "up")
	orders(t, linked, 1)
	if got := ok(t, linked, "exec", "git branch --show-current"); got != "login\n" {
		t.Errorf("git in the den of a worktree whose repository was moved: %q", got)
	}
}

// interrupt starts stackden, sends it a signal once it has said a phrase and wait
// has returned, and says what it said and how long it took to end.
func interrupt(t *testing.T, dir string, sig syscall.Signal, phrase string, wait func(), args ...string) (said string, code int, took time.Duration) {
	t.Helper()
	cmd := exec.Command(*bin, args...)
	cmd.Dir = dir
	errs, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var sent time.Time
	for lines := bufio.NewScanner(errs); lines.Scan(); {
		said += lines.Text() + "\n"
		if sent.IsZero() && strings.Contains(lines.Text(), phrase) {
			wait()
			sent = time.Now()
			_ = cmd.Process.Signal(sig)
		}
	}
	_ = cmd.Wait()
	return said, cmd.ProcessState.ExitCode(), time.Since(sent)
}

// TestInterruptedUp ends `up` in the middle of its steps. They must not go on in the
// den and spoil what the next `up` does.
func TestInterruptedUp(t *testing.T) {
	dir := shop(t, "e2e-stop")
	sh(t, dir, `echo 'setup = ["touch begun; sleep 600"]' > stackden.toml`)
	ok(t, dir, "trust", "--yes")
	begun := func() { sh(t, dir, "for i in $(seq 600); do [ -e begun ] && exit; sleep 0.1; done; exit 1") }
	if said, code, took := interrupt(t, dir, syscall.SIGINT, "creating den", begun, "up"); code != 130 || took > 10*time.Second {
		t.Errorf("Ctrl-C during setup: exit %d after %s\n%s", code, took, said)
	}
	sh(t, dir, "rm stackden.toml begun")
	after := func(d time.Duration) func() { return func() { time.Sleep(d) } }
	if exec.Command("docker", "image", "inspect", "postgres:17-alpine").Run() == nil {
		if said, code, took := interrupt(t, dir, syscall.SIGTERM, "copying image", after(time.Second), "up"); code != 143 || took > 5*time.Second {
			t.Errorf("SIGTERM while an image is copied: exit %d after %s\n%s", code, took, said)
		}
	}

	slow := func(dir, then string) {
		sh(t, dir, "git checkout -q web/Dockerfile; echo 'RUN sleep 12"+then+"' >> web/Dockerfile")
	}
	slow(dir, "")
	if said, code, took := interrupt(t, dir, syscall.SIGINT, "running: docker compose up", after(5*time.Second), "up"); code != 130 || took > 10*time.Second {
		t.Errorf("Ctrl-C during a build: exit %d after %s\n%s", code, took, said)
	}
	if r := run(t, dir, "exec", "pgrep -af 'compose|buildx|bake' | grep -v pgrep"); r.out != "" {
		t.Errorf("still running after Ctrl-C:\n%s", r.out)
	}
	sh(t, dir, "git checkout -q web/Dockerfile; sed -i 's/orders: /repaired: /' web/page.sh")
	ok(t, dir, "up")
	time.Sleep(10 * time.Second) // the first build would be done by now
	if got := fetch(t, "GET", look(t, dir).url("web")+"/"); got != "repaired: 0" {
		t.Errorf("an interrupted build has replaced the stack: %q", got)
	}

	// The first build of a copy is cut off. Its images still are those of the source.
	root := filepath.Dir(dir)
	sh(t, root, "cp -r e2e-stop e2e-stop-copy; sed -i 's/repaired: /copy: /' e2e-stop-copy/web/page.sh")
	purge(t, root, "e2e-stop-copy")
	ok(t, dir, "stop")
	two := filepath.Join(root, "e2e-stop-copy")
	slow(two, " && exit 7")
	if said, code, _ := interrupt(t, two, syscall.SIGTERM, "running: docker compose up", after(5*time.Second), "up", "--from", "e2e-stop"); code != 143 {
		t.Errorf("SIGTERM during the first build of a copy: exit %d\n%s", code, said)
	}
	sh(t, two, "git checkout -q web/Dockerfile")
	ok(t, two, "up")
	if got := fetch(t, "GET", look(t, two).url("web")+"/"); got != "copy: 0" {
		t.Errorf("the copy runs the code of its source: %q", got)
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

	// timeout puts the command into the background of the terminal.
	sh(t, dir, "printf '%s\n' 'timeout 5 "+*bin+" exec echo hello' 'echo code $?' > limited.sh")
	if got := pty("bash limited.sh"); got != "hello\ncode 0" {
		t.Errorf("exec with a limit, in a script on a terminal: %q", got)
	}
	// Compose stops its services one after the other, and needs the time to do so.
	sh(t, dir, `printf 'services:\n  a:\n    image: postgres:17-alpine\n    entrypoint: sleep infinity\n    depends_on: [b]\n  b:\n    image: postgres:17-alpine\n    entrypoint: sleep infinity\n' > slow.yaml`)
	sh(t, dir, "timeout -s INT 6 "+*bin+" exec docker compose -f slow.yaml up >/dev/null 2>&1 || true")
	if got := ok(t, dir, "exec", "docker", "ps", "-q"); got != "" {
		t.Errorf("containers left by an interrupted `docker compose up`: %q", got)
	}
	if got := ok(t, dir, "exec", "stackden exec nosuch arg; echo $?"); got != "127\n" {
		t.Errorf("a missing program inside a den: %q", got)
	}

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
	if got := ok(t, dir, "job", "logs", "j", "-n", "0"); got != "" {
		t.Errorf("the last 0 lines: %q", got)
	}

	// Names that only the outer resolver knows also work in the den's containers.
	ok(t, dir, "exec", "docker", "run", "--rm", "alpine", "nslookup", "example.com")
	ok(t, dir, "exec", "docker", "run", "--rm", "--memory", "64m", "alpine", "true")

	// The den stops while somebody waits for a job.
	ok(t, dir, "job", "start", "cut", "sleep 4248")
	waited := make(chan result, 1)
	go func() { waited <- run(t, dir, "job", "wait", "cut") }()
	time.Sleep(2 * time.Second)
	ok(t, dir, "stop")
	if r := <-waited; r.code != 125 || !strings.Contains(r.err, "was cut off") {
		t.Errorf("a job that is cut off: %+v", r)
	}
}

// ctrlC runs a script on a terminal, presses Ctrl-C a moment after it has printed
// "go", and returns the rest of the output.
func ctrlC(t *testing.T, dir, script string) string {
	t.Helper()
	sh(t, dir, "cat > pressed.sh <<'END'\n"+script+"\nEND")
	cmd := exec.Command("timeout", "60", "script", "-qec", "bash pressed.sh", "/dev/null")
	cmd.Dir = dir
	keys, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	rest, pressed := "", false
	for lines := bufio.NewScanner(out); lines.Scan(); {
		if line := strings.TrimSpace(strings.ReplaceAll(lines.Text(), "^C", "")); pressed && line != "" {
			rest += line + "\n"
		} else if line == "go" {
			pressed = true
			time.Sleep(1500 * time.Millisecond)
			_, _ = keys.Write([]byte{3})
		}
	}
	if _ = cmd.Wait(); cmd.ProcessState.ExitCode() == 124 {
		t.Errorf("%s\n does not end", script)
	}
	return rest
}

// TestCtrlC checks that a script on a terminal notices the end of its commands, and that
// nothing keeps running in the den.
func TestCtrlC(t *testing.T) {
	dir := shop(t, "e2e-keys")
	sh(t, dir, "rm compose.yaml")
	ok(t, dir, "up")
	ok(t, dir, "job", "start", "long", "sleep 4250")
	sh(t, dir, `printf 'trap "sleep 1; echo bye; exit 3" INT\necho go\nwhile :; do sleep 0.1; done\n' > polite.sh`)
	for script, want := range map[string]string{
		"echo go; " + *bin + " job wait long; echo code $?":                               "code 130\n",
		"echo go; " + *bin + " job logs -f long; echo code $?":                            "code 130\n",
		"echo go; " + *bin + " exec sleep 4251 > out; echo code $?":                       "code 130\n",
		"echo go; " + *bin + " exec sleep 4251 </dev/null; echo code $?":                  "code 130\n",
		"echo go; echo x | " + *bin + " exec sleep 4251; echo code $?":                    "code 130\n",
		"echo go; " + *bin + " exec 'trap \"exit 0\" INT; sleep 4251' >out; echo code $?": "code 130\n",
		*bin + " exec bash polite.sh </dev/null; echo code $?":                            "bye\ncode 3\n",
		*bin + " exec bash polite.sh | (trap '' INT; cat); echo code ${PIPESTATUS[0]}":    "bye\ncode 3\n",
		// Shells switch off Ctrl-C for what they put into the background.
		*bin + " exec sleep 4251 & " + *bin + " exec sleep 4251 & echo go; wait": "",
	} {
		if got := ctrlC(t, dir, script); got != want {
			t.Errorf("%s\n got %q, want %q", script, got, want)
		}
		time.Sleep(time.Second)
		if r := run(t, dir, "exec", "pgrep -af 'sleep 4251|polite' | grep -v pgrep"); r.out != "" {
			t.Errorf("%s\n left in the den: %s", script, r.out)
		}
	}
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

	// Two clones with the same folder name, for example for two agents.
	twins := make(chan status, 2)
	for _, parent := range []string{"x", "y"} {
		clone := filepath.Join(filepath.Dir(dir), parent, "e2e-twin")
		sh(t, filepath.Dir(dir), "mkdir "+parent+"; cp -r e2e-same "+clone)
		t.Cleanup(func() {
			if s := run(t, clone, "rm", "--purge", "--yes"); s.code != 0 {
				t.Error(s.err)
			}
		})
		go func() {
			if r := run(t, clone, "up", "--no-stack"); r.code != 0 {
				t.Errorf("up in %s: exit %d\n%s", clone, r.code, r.err)
			}
			twins <- look(t, clone)
		}()
	}
	if one, two := <-twins, <-twins; one.Name == two.Name || one.State != "running" || two.State != "running" {
		t.Errorf("two clones: %+v and %+v", one, two)
	}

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
	link := filepath.Join(filepath.Dir(dir), "link")
	sh(t, dir, "ln -s "+dir+" "+link)
	if r := hook("guard", "cd "+link+" && docker compose up"); r.code != 2 || strings.Contains(r.err, "outside") {
		t.Errorf("guard, through a link: %+v", r)
	}
	if r := hook("guard", "stackden exec docker compose up"); r != (result{}) {
		t.Errorf("guard stops its own advice: %+v", r)
	}
	if r := hook("context", ""); r.code != 0 || !strings.Contains(r.out, "e2e-hooks") {
		t.Errorf("context: %+v", r)
	}
}
