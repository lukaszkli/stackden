package cli

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/gitinfo"
	"github.com/lukaszkli/stackden/internal/guard"
)

func worktree(t *testing.T) (main, linked string) {
	t.Helper()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	main, linked = filepath.Join(root, "shop"), filepath.Join(root, "trees", "login")
	for _, args := range [][]string{
		{"init", "--quiet", main},
		{"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "--allow-empty", "--message=first"},
		{"-C", main, "worktree", "add", "--quiet", "-b", "login", linked},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	return main, linked
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := writeFile(path, []byte(text)); err != nil {
		t.Fatal(err)
	}
}

func TestParse(t *testing.T) {
	f := flag.NewFlagSet("status", flag.ContinueOnError)
	f.SetOutput(&bytes.Buffer{})
	asJSON := f.Bool("json", false, "")
	pos, err := parse(f, []string{"shop", "--json"}, 1)
	if err != nil || !*asJSON || !slices.Equal(pos, []string{"shop"}) {
		t.Errorf("pos %v, json %v, err %v", pos, *asJSON, err)
	}
	if _, err := parse(f, []string{"a", "b"}, 1); report(err) != exitUsage {
		t.Error("too many arguments must be a usage error")
	}
}

func TestNames(t *testing.T) {
	main, linked := worktree(t)
	repo, _ := gitinfo.Find(linked)
	mainRepo, _ := gitinfo.Find(main)
	if got := usualName(main, mainRepo); got != "shop" {
		t.Errorf("main checkout: %q", got)
	}
	if got := usualName(linked, repo); got != "shop-login" {
		t.Errorf("worktree: %q", got)
	}
}

// TestDecide covers which den `stackden up` picks and when it asks.
func TestDecide(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dens := []den.Den{{Name: "shop"}}
	at := func(place den.Place, kept bool, rival ...string) project {
		p := project{dir: t.TempDir(), found: den.Found{Home: den.Home{Name: "shop", Dir: "/x/shop", Kept: kept}, Place: place, Rival: rival}}
		if !kept {
			p.dens = dens
		}
		return p
	}
	for _, c := range []struct {
		name   string
		p      project
		o      newDen
		exists bool
		as     string // the name for create
		try    string // instead of a decision
	}{
		{"new project", project{dir: t.TempDir(), dens: dens}, newDen{}, false, "", ""},
		{"at home", at(den.AtHome, false), newDen{}, true, "", ""},
		{"kept data", at(den.AtHome, true), newDen{}, false, "shop", ""},
		{"kept data, but a new den is wanted", at(den.AtHome, true), newDen{name: "other"}, false, "other", ""},
		{"kept data of two dens", at(den.AtHome, true, "b"), newDen{}, false, "", "--name NAME"},
		{"kept data of two dens, one named", at(den.AtHome, true, "b"), newDen{name: "b"}, false, "b", ""},
		{"moved", at(den.Moved, false), newDen{}, false, "shop", ""},
		{"moved, but a copy is wanted", at(den.Moved, false), newDen{from: "x"}, false, "", ""},
		{"another directory", at(den.Replaced, false), newDen{}, false, "", "stackden up --adopt"},
		{"another directory, named", at(den.Replaced, false), newDen{name: "shop"}, false, "", "stackden up --adopt"},
		{"another directory, adopted", at(den.Replaced, false), newDen{adopt: true}, true, "shop", ""},
		{"another directory, new den", at(den.Replaced, false), newDen{name: "other"}, false, "other", ""},
		{"another directory with kept data", at(den.Replaced, true), newDen{}, false, "", "stackden up --adopt"},
	} {
		_, exists, err := (&app{}).decide(c.p, &c.o)
		var p problem
		errors.As(err, &p)
		if (c.try == "") != (err == nil) || !strings.Contains(p.try, c.try) {
			t.Errorf("%s: %v (%s)", c.name, err, p.try)
		} else if err == nil && (exists != c.exists || c.o.name != c.as) {
			t.Errorf("%s: exists %v, name %q", c.name, exists, c.o.name)
		}
	}
}

// TestInnerProject has a project with everything it needs inside another one that has
// a den. Its folder deploy only holds the compose file.
func TestInnerProject(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, _ := filepath.EvalSymlinks(t.TempDir())
	outer, inner := filepath.Join(root, "outer"), filepath.Join(root, "outer", "inner")
	put(t, filepath.Join(outer, ".env"), "COMPOSE_FILE=deploy/compose.yaml")
	put(t, filepath.Join(outer, "deploy", "compose.yaml"), "services: {}")
	put(t, filepath.Join(outer, "src", "a.txt"), "")
	put(t, filepath.Join(inner, "compose.yaml"), "services: {}")
	put(t, filepath.Join(inner, "src", "a.txt"), "")
	den1 := []den.Den{{Name: "outer", Spec: den.Spec{Dir: outer}}}
	left1, left2 := []den.Leftover{{Name: "outer", Dir: outer}}, []den.Leftover{{Name: "inner", Dir: inner}}
	for _, c := range []struct {
		name, from string
		dens       []den.Den
		left       []den.Leftover
		o          newDen
		dir, found string
		inner      bool
	}{
		{"nothing yet", inner, nil, nil, newDen{}, inner, "", false},
		{"the den around it", filepath.Join(inner, "src"), den1, nil, newDen{}, outer, "outer", true},
		{"a den of its own is wanted", filepath.Join(inner, "src"), den1, nil, newDen{name: "x"}, inner, "", false},
		{"a copy is wanted", inner, den1, nil, newDen{from: "outer"}, inner, "", false},
		{"the den around it, named", inner, den1, nil, newDen{name: "outer"}, outer, "outer", true},
		{"kept data", filepath.Join(inner, "src"), den1, left2, newDen{}, inner, "inner", false},
		{"kept data of the outer project", inner, nil, left1, newDen{}, inner, "", false},
		{"a plain folder", filepath.Join(outer, "src"), den1, left2, newDen{name: "x"}, outer, "outer", false},
		{"the folder of the compose file", filepath.Join(outer, "deploy"), nil, nil, newDen{}, outer, "", false},
		{"the same with a den", filepath.Join(outer, "deploy"), den1, nil, newDen{name: "x"}, outer, "outer", false},
		{"the same with kept data", filepath.Join(outer, "deploy"), nil, left1, newDen{}, outer, "outer", false},
	} {
		p := project{dens: c.dens, left: c.left}
		p.locate(c.from)
		p = p.split(c.o)
		if p.dir != c.dir || p.found.Name != c.found || (p.inner != "") != c.inner {
			t.Errorf("%s: %s with den %q, inner %q", c.name, p.dir, p.found.Name, p.inner)
		}
	}

	// The same said by a command.
	if err := os.Remove(filepath.Join(outer, ".env")); err != nil {
		t.Fatal(err)
	}
	deploy := filepath.Join(outer, "deploy")
	if got := projectDir(deploy); got != deploy {
		t.Errorf("a folder with a compose file: %s", got)
	}
	put(t, filepath.Join(outer, "stackden.toml"), `up = "docker compose -f deploy/compose.yaml up -d"`)
	if got := projectDir(deploy); got != outer {
		t.Errorf("a folder with the compose file of a command: %s", got)
	}
	put(t, filepath.Join(deploy, "stackden.toml"), "")
	if got := projectDir(deploy); got != deploy {
		t.Errorf("a folder with settings of its own: %s", got)
	}
}

func TestBrokenWorktree(t *testing.T) {
	main, linked := worktree(t)
	if err := os.Rename(main, main+"-now"); err != nil {
		t.Fatal(err)
	}
	var p problem
	if _, _, err := (&app{}).decide(project{dir: linked}, &newDen{}); !errors.As(err, &p) || !strings.Contains(p.try, "git worktree repair "+linked) {
		t.Errorf("up: %v", err)
	}
	if err := noDen(project{dir: linked}, linked); !errors.As(err, &p) || !strings.Contains(p.try, "git worktree repair "+linked) || p.code != exitNoDen {
		t.Errorf("other commands: %v", err)
	}
}

// TestRemember checks that the identity of a den's directory is not lost to a
// directory that takes its place.
func TestRemember(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	old, now := filepath.Join(root, "shop"), filepath.Join(root, "store")
	put(t, filepath.Join(old, "compose.yaml"), "services: {}")
	id := api.LastingID(old)
	if id == "" {
		t.Skip("this file system does not know when a directory was made")
	}
	a, s := &app{}, den.Spec{Dir: old}
	a.remember("shop", s, false)
	if err := os.Rename(old, now); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(old, "compose.yaml"), "services: {}")
	a.remember("shop", s, false)
	if got := home("shop", old); got.DirID != id || !got.Away() {
		t.Errorf("after rm in the new directory: %+v", got)
	}
	d := []den.Den{{Name: "shop", State: "running", Spec: s}}
	for dir, want := range map[string]string{now: "was moved", old: "was made for another directory"} {
		if msg := objection(d, guard.Hit{Dir: dir, Cwd: dir, Name: "docker compose"}); !strings.Contains(msg, want) || !strings.Contains(msg, "stackden up "+dir) {
			t.Errorf("guard in %s: %q", dir, msg)
		}
	}
	a.remember("shop", s, true)
	if got := home("shop", old); got.DirID == id || got.Away() {
		t.Errorf("after the new directory was accepted: %+v", got)
	}
}

func TestInheritName(t *testing.T) {
	root := t.TempDir()
	shop, login, layout := filepath.Join(root, "shop"), filepath.Join(root, "login"), filepath.Join(root, "layout")
	put(t, filepath.Join(shop, "compose.yaml"), "services: {}")
	put(t, filepath.Join(login, "compose.yaml"), "services: {}")
	put(t, filepath.Join(layout, ".env"), "COMPOSE_FILE=docker/compose.yaml")
	put(t, filepath.Join(layout, "docker", "compose.yaml"), "services: {}")
	for _, c := range []struct{ name, dir, was, set, want string }{
		{"a copy", login, shop, "", "shop"},
		{"a copy of a copy", login, shop, "first", "first"},
		{"moved", login, filepath.Join(root, "gone"), "", "gone"},
		{"moved back", login, filepath.Join(root, "gone"), "login", ""},
		{"the compose file is in a folder", layout, filepath.Join(root, "gone"), "", ""},
		{"the source has it in a folder", login, layout, "", "docker"},
	} {
		if got := inheritName(c.dir, den.Home{Dir: c.was}, c.set); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCopyIgnored(t *testing.T) {
	main, linked := worktree(t)
	put(t, filepath.Join(main, ".env"), "SECRET=1")
	put(t, filepath.Join(main, "config", "a", "local.yaml"), "a: 1")
	put(t, filepath.Join(main, "keep.txt"), "main")
	put(t, filepath.Join(linked, "keep.txt"), "mine")
	outside := filepath.Join(t.TempDir(), "id_rsa")
	put(t, outside, "private")
	if err := os.Symlink(outside, filepath.Join(main, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(main, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(main, "config", "current")); err != nil {
		t.Fatal(err)
	}
	// What an interrupted copy left behind.
	put(t, filepath.Join(linked, "config.stackden-copy", "a", "old"), "x")
	if err := copyIgnored(linked, []string{"config", "keep.txt", "not-there"}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(linked, "config")); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("mode of a private directory: %v, %v", st.Mode(), err)
	}
	if to, _ := os.Readlink(filepath.Join(linked, "config", "current")); to != "a" {
		t.Errorf("link to a directory: %q", to)
	}
	if !missing(filepath.Join(linked, "config", "a", "old")) || !missing(filepath.Join(linked, "config.stackden-copy")) {
		t.Error("the rest of an interrupted copy is still there")
	}
	for path, want := range map[string]string{".env": "SECRET=1", "config/a/local.yaml": "a: 1", "keep.txt": "mine"} {
		if got, _ := os.ReadFile(filepath.Join(linked, path)); string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if err := copyIgnored(linked, []string{"link"}); err != nil {
		t.Error(err)
	}
	if to, _ := os.Readlink(filepath.Join(linked, "link")); to != outside {
		t.Error("a link out of the repository must stay a link, not become a copy")
	}
	if err := copyIgnored(main, nil); err != nil {
		t.Errorf("the main checkout needs no copy: %v", err)
	}
}

func TestExecArgs(t *testing.T) {
	d := den.Den{ID: "id", Spec: den.Spec{Dir: "/x/shop"}}
	for dir, want := range map[string]string{"/x/shop": "/x/shop", "/x/shop/api": "/x/shop/api", "/x/shop-2": "/x/shop", "/tmp": "/x/shop"} {
		args := execArgs(d, dir, nil, nil, []string{"ls"})
		if got := args[slices.Index(args, "--workdir")+1]; got != want {
			t.Errorf("from %s: workdir %s, want %s", dir, got, want)
		}
	}
	if got := commandLine([]string{"a && b"}); !slices.Equal(got, []string{"bash", "-c", "a && b"}) {
		t.Errorf("one string: %q", got)
	}
	if got := commandLine([]string{"echo", "a b"}); !slices.Equal(got, []string{"echo", "a b"}) {
		t.Errorf("several words: %q", got)
	}
}

func TestObjection(t *testing.T) {
	main, linked := worktree(t)
	dens := []den.Den{{Name: "shop", State: "running", Spec: den.Spec{Dir: main}}}
	up := []string{"docker", "compose", "up", "-d"}
	if msg := objection(dens, guard.Hit{Dir: main, Cwd: main, Args: up, Name: "docker compose"}); !strings.Contains(msg, `"stackden exec docker compose" in place of "docker compose"`) || strings.Contains(msg, "-e NAME") || strings.Contains(msg, "outside") || strings.Contains(msg, "sudo") {
		t.Errorf("project with a den: %q", msg)
	}
	if msg := objection(dens, guard.Hit{Dir: main, Cwd: main, Args: []string{"docker-compose", "up"}, Name: "docker-compose", Env: true, Sudo: true}); !strings.Contains(msg, `without sudo and with "stackden exec docker compose" in place of "docker-compose"`) || !strings.Contains(msg, "-e NAME=VALUE") {
		t.Errorf("old command with a variable: %q", msg)
	}
	if msg := objection(dens, guard.Hit{Dir: linked, Cwd: linked, Args: up}); !strings.Contains(msg, "no den yet") || strings.Contains(msg, "outside") {
		t.Errorf("worktree without a den: %q", msg)
	}
	for _, cwd := range []string{"", filepath.Dir(main), linked} {
		if msg := objection(dens, guard.Hit{Dir: main, Cwd: cwd, Args: up}); !strings.Contains(msg, ": cd "+main+"\n") {
			t.Errorf("from %q: %q", cwd, msg)
		}
	}
	if msg := objection(dens, guard.Hit{Dir: main, Cwd: main, Args: up, Link: "/x/link"}); !strings.Contains(msg, "Write "+main+" in place of /x/link.") {
		t.Errorf("a path through a link: %q", msg)
	}
	// The compose file, and so the den, is in a folder of the repository.
	put(t, filepath.Join(main, "api", "compose.yaml"), "services: {}")
	put(t, filepath.Join(linked, "api", "compose.yaml"), "services: {}")
	api := []den.Den{{Name: "api", State: "running", Spec: den.Spec{Dir: filepath.Join(main, "api")}}}
	if msg := objection(api, guard.Hit{Dir: filepath.Join(linked, "api"), Cwd: filepath.Join(linked, "api"), Args: up}); !strings.Contains(msg, "no den yet") {
		t.Errorf("subfolder of a worktree: %q", msg)
	}
	if msg := objection(dens, guard.Hit{Dir: t.TempDir(), Args: up}); msg != "" {
		t.Errorf("a project without stackden must be left alone: %q", msg)
	}
}

func TestHints(t *testing.T) {
	t.Setenv(api.EnvName, "")
	web := api.Service{Name: "web", State: "running", Ports: []api.Port{{Port: 3000, URL: "http://localhost:21001"}}}
	down := func(status string) api.Inside {
		return api.Inside{Services: []api.Service{{Name: "web", State: "exited", Status: status}}}
	}
	project := t.TempDir()
	put(t, filepath.Join(project, "compose.yaml"), "services: {}")
	for _, c := range []struct {
		name string
		v    view
		want string
	}{
		{"stopped", view{Den: api.Den{State: "stopped"}}, "stackden up"},
		{"gone", view{Den: api.Den{Name: "a", State: "running", Missing: true}}, "--adopt"},
		{"crashed", view{Dashboard: "x", Den: api.Den{State: "running", Inside: api.Inside{Services: []api.Service{web, {Name: "worker", State: "exited", Status: "Exited (1) 3 minutes ago"}}}}}, "worker is exited (1). Its log: stackden logs worker"},
		{"ports elsewhere", view{Dashboard: "x", owner: "b", Den: api.Den{State: "running", Inside: api.Inside{Services: []api.Service{web}}}}, `Den "b" has the original port numbers`},
		{"everything crashed", view{Den: api.Den{State: "running", Inside: down("Exited (3) 1 minute ago")}}, "web is exited (3). Its log: stackden logs web\nThe stack is down"},
		{"from elsewhere", view{away: true, Den: api.Den{Name: "shop", Dir: "/x/my shop", State: "stopped"}}, "stackden up '/x/my shop'"},
		{"crashed elsewhere", view{away: true, Den: api.Den{Name: "shop", Dir: "/x", State: "running", Inside: down("Exited (3) 1 minute ago")}}, "stackden logs --den shop web"},
		{"no stack yet", view{Den: api.Den{Dir: project, State: "running"}}, "Bring the stack up: stackden up"},
		{"no compose file", view{Den: api.Den{Dir: t.TempDir(), State: "running"}}, "docker compose -f FILE up -d"},
		{"stopped, directory replaced", view{replaced: true, Den: api.Den{Dir: project, State: "stopped"}}, "was made for another one"},
		{"replaced directory", view{Den: api.Den{Dir: project, State: "running", Inside: api.Inside{DirID: "1:1"}}}, "was replaced"},
		{"shutdown", view{Den: api.Den{State: "stopping"}}, "shutting down"},
		{"no dashboard", view{Den: api.Den{State: "running", Inside: api.Inside{Services: []api.Service{web}}}}, "stackden dash"},
	} {
		if got := strings.Join(c.v.hints(), "\n"); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q does not contain %q", c.name, got, c.want)
		}
	}
	if got := (view{Den: api.Den{State: "running", Inside: down("Exited (143) 1 minute ago")}}).hints(); len(got) != 1 || !strings.Contains(got[0], "The stack is down") {
		t.Errorf("a stack that was shut down has nothing to look into: %q", got)
	}
	done := api.Service{Name: "migrate", State: "exited", Status: "Exited (0) 3 minutes ago"}
	if broken(done) {
		t.Error("a finished one-off service is not broken")
	}
}

func TestCheckMoved(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	here := t.TempDir()
	gone := filepath.Join(here, "old", "shop")
	for _, c := range []struct {
		name string
		home den.Home
		stop bool
	}{
		{"den or kept data of a directory that is gone", den.Home{Name: "shop", Dir: gone}, true},
		{"another project that exists", den.Home{Name: "shop", Dir: here}, false},
		{"another name", den.Home{Name: "blog", Dir: gone}, false},
	} {
		err := checkMoved([]den.Home{c.home}, "shop-1234", "shop")
		var p problem
		if c.stop != (errors.As(err, &p) && strings.Contains(p.try, "--name shop --adopt")) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestApprovalKey(t *testing.T) {
	main, linked := worktree(t)
	if approvalKey(linked) != main || approvalKey(filepath.Join(main, "api")) != filepath.Join(main, "api") {
		t.Errorf("worktree: %s, subdirectory: %s", approvalKey(linked), approvalKey(filepath.Join(main, "api")))
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	bare, a, b := filepath.Join(root, ".bare"), filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, args := range [][]string{{"clone", "--quiet", "--bare", main, bare}, {"-C", bare, "worktree", "add", "--quiet", "-b", "a", a}, {"-C", bare, "worktree", "add", "--quiet", "-b", "b", b}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	if approvalKey(a) != approvalKey(b) {
		t.Errorf("worktrees of a bare repository: %s and %s", approvalKey(a), approvalKey(b))
	}
}

func TestEndedBySignal(t *testing.T) {
	for script, want := range map[string]bool{"exit 0": false, "exit 1": false, "exit 137": false, "exit 130": true, "exit 143": true, "kill -PIPE $$": true, "kill -KILL $$": true} {
		if got := endedBySignal(exec.Command("bash", "-c", script).Run()); got != want {
			t.Errorf("%s: %v", script, got)
		}
	}
}

func TestEndOn(t *testing.T) {
	ctx, stop := endOn(t.Context(), syscall.SIGUSR1)
	defer stop()
	a := &app{ctx: ctx}
	if a.signal() != 0 {
		t.Error("no signal yet")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	if a.signal() != syscall.SIGUSR1 {
		t.Errorf("ended by %v", a.signal())
	}
}

func TestIsTerminal(t *testing.T) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	fd, err := syscall.Dup(int(null.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	stdin := os.NewFile(uintptr(fd), "stdin") // the name says nothing about the file
	defer stdin.Close()
	if isTerminal(null) || isTerminal(stdin) {
		t.Error("/dev/null is not a terminal")
	}
}

func TestMissingImages(t *testing.T) {
	const compose = `{"services": {
		"db": {"image": "postgres:17"}, "cache": {"image": "docker.io/library/redis"}, "again": {"image": "redis"},
		"web": {"image": "shop-web", "build": {"context": "."}}, "app": {"build": {"context": "."}},
		"private": {"image": "registry.example:5000/team/app"}, "pinned": {"image": "a@sha256:00"}}}`
	got := missingImages([]byte(compose), "postgres:17\n<none>:<none>\n")
	slices.Sort(got)
	if want := []string{"redis:latest", "registry.example:5000/team/app:latest"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
