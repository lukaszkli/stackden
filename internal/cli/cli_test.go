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
	"time"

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
	if got := freeName(nil, nil, main, mainRepo); got != "shop" {
		t.Errorf("main checkout: %q", got)
	}
	if got := freeName(nil, nil, linked, repo); got != "shop-login" {
		t.Errorf("worktree: %q", got)
	}
	dens := []den.Den{{Name: "shop"}}
	if got := freeName(dens, nil, "/elsewhere/shop", gitinfo.Repo{}); got == "shop" || !strings.HasPrefix(got, "shop-") {
		t.Errorf("taken name: %q", got)
	}
}

func TestOwnData(t *testing.T) {
	now := time.Now()
	left := []den.Leftover{{Name: "a-mistake", Dir: "/x/shop", Used: now.Add(-time.Hour)}, {Name: "custom", Dir: "/x/shop", Used: now}, {Name: "blog", Dir: "/x/blog"}}
	if own, found, err := ownData(left, "/x/shop"); err != nil || !found || own.Name != "custom" {
		t.Errorf("not the data used last: %+v, %v", own, err)
	}
	if _, found, err := ownData(left, "/x/other"); err != nil || found {
		t.Error("found data of another directory")
	}
	left[0].Used = now
	if _, _, err := ownData(left, "/x/shop"); err == nil || !strings.Contains(err.Error(), "a-mistake, custom") {
		t.Errorf("it is not known which one was used last: %v", err)
	}
}

func TestMovedHere(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	old, now := filepath.Join(root, "shop"), filepath.Join(root, "store")
	put(t, filepath.Join(old, "compose.yaml"), "services: {}")
	d := den.Den{Name: "shop", State: "running", Spec: den.Spec{Dir: old}}
	(&app{}).remember(d.Name, d.Spec)
	if got := strays([]den.Den{d}, nil); len(got) != 0 {
		t.Errorf("nothing has moved yet: %v", got)
	}
	if err := os.Rename(old, now); err != nil {
		t.Fatal(err)
	}
	gone := strays([]den.Den{d}, nil)
	if l, ok := movedHere(gone, now); !ok || l.Name != "shop" {
		t.Errorf("a renamed directory was not recognised: %v", gone)
	}
	if msg := objection([]den.Den{d}, gone, guard.Hit{Dir: now, Cwd: now, Args: []string{"docker", "compose", "up"}, Name: "docker compose"}); !strings.Contains(msg, "was moved") {
		t.Errorf("guard in a moved project: %q", msg)
	}
	// File systems use the inode of a deleted directory again.
	if err := os.RemoveAll(now); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		other := t.TempDir()
		if _, ok := movedHere(gone, other); ok {
			t.Fatal("a new directory was taken for the old one")
		}
		os.RemoveAll(other)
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
	if msg := objection(dens, nil, guard.Hit{Dir: main, Cwd: main, Args: up, Name: "docker compose"}); !strings.Contains(msg, `"stackden exec docker compose" in place of "docker compose"`) || strings.Contains(msg, "-e NAME") || strings.Contains(msg, "outside") || strings.Contains(msg, "sudo") {
		t.Errorf("project with a den: %q", msg)
	}
	if msg := objection(dens, nil, guard.Hit{Dir: main, Cwd: main, Args: []string{"docker-compose", "up"}, Name: "docker-compose", Env: true, Sudo: true}); !strings.Contains(msg, `without sudo and with "stackden exec docker compose" in place of "docker-compose"`) || !strings.Contains(msg, "-e NAME=VALUE") {
		t.Errorf("old command with a variable: %q", msg)
	}
	if msg := objection(dens, nil, guard.Hit{Dir: linked, Cwd: linked, Args: up}); !strings.Contains(msg, "no den yet") || strings.Contains(msg, "outside") {
		t.Errorf("worktree without a den: %q", msg)
	}
	for _, cwd := range []string{"", filepath.Dir(main), linked} {
		if msg := objection(dens, nil, guard.Hit{Dir: main, Cwd: cwd, Args: up}); !strings.Contains(msg, ": cd "+main+"\n") {
			t.Errorf("from %q: %q", cwd, msg)
		}
	}
	// The compose file, and so the den, is in a folder of the repository.
	put(t, filepath.Join(main, "api", "compose.yaml"), "services: {}")
	put(t, filepath.Join(linked, "api", "compose.yaml"), "services: {}")
	api := []den.Den{{Name: "api", State: "running", Spec: den.Spec{Dir: filepath.Join(main, "api")}}}
	if msg := objection(api, nil, guard.Hit{Dir: filepath.Join(linked, "api"), Cwd: filepath.Join(linked, "api"), Args: up}); !strings.Contains(msg, "no den yet") {
		t.Errorf("subfolder of a worktree: %q", msg)
	}
	if msg := objection(dens, nil, guard.Hit{Dir: t.TempDir(), Args: up}); msg != "" {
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
		dens []den.Den
		left []den.Leftover
		stop bool
	}{
		{"den of a directory that is gone", []den.Den{{Name: "shop", Spec: den.Spec{Dir: gone}}}, nil, true},
		{"its kept data", nil, []den.Leftover{{Name: "shop", Dir: gone}}, true},
		{"another project that exists", []den.Den{{Name: "shop", Spec: den.Spec{Dir: here}}}, nil, false},
		{"another name", []den.Den{{Name: "blog", Spec: den.Spec{Dir: gone}}}, nil, false},
	} {
		err := checkMoved(strays(c.dens, c.left), "shop-1234", "shop")
		var p problem
		if c.stop != (errors.As(err, &p) && strings.Contains(p.try, "--name shop --adopt")) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestChooseProject(t *testing.T) {
	for _, c := range []struct {
		name       string
		have       api.Stacks
		usual, now string
		several    bool
		want       string
		unclear    bool
	}{
		{"copy for a worktree", api.Stacks{Projects: []string{"shop"}}, "shop", "login", false, "shop", false},
		{"same name in both places", api.Stacks{Projects: []string{"shop"}}, "shop", "shop", false, "", false},
		{"compose file in a folder", api.Stacks{Projects: []string{"docker"}}, "shop", "docker", false, "", false},
		{"compose file that only the up command knows", api.Stacks{Projects: []string{"docker"}}, "shop", "login", true, "docker", false},
		{".env of the new place has another name", api.Stacks{Projects: []string{"shop"}}, "shop", "mine", false, "shop", false},
		{"stack is down", api.Stacks{Volumes: []string{"shop_db"}}, "shop", "login", false, "shop", false},
		{"stack is down, something else is not", api.Stacks{Projects: []string{"tools"}, Volumes: []string{"shop_db"}}, "shop", "login", false, "shop", false},
		{"nothing there", api.Stacks{}, "shop", "login", false, "", false},
		{"a second stack started by hand", api.Stacks{Projects: []string{"tools", "shop"}}, "shop", "login", false, "shop", false},
		{"two stacks named after folders", api.Stacks{Projects: []string{"front", "back"}}, "shop", "login", true, "", false},
		{"two stacks, one named after the project", api.Stacks{Projects: []string{"shop", "back"}}, "shop", "login", true, "", true},
	} {
		if got, unclear := chooseProject(c.have, c.usual, c.now, c.several); got != c.want || unclear != c.unclear {
			t.Errorf("%s: %q, %v", c.name, got, unclear)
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
