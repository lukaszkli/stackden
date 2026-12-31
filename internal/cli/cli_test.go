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

func TestPickName(t *testing.T) {
	main, linked := worktree(t)
	repo, _ := gitinfo.Find(linked)
	mainRepo, _ := gitinfo.Find(main)
	if got := pickName(nil, nil, main, mainRepo); got != "shop" {
		t.Errorf("main checkout: %q", got)
	}
	if got := pickName(nil, nil, linked, repo); got != "shop-login" {
		t.Errorf("worktree: %q", got)
	}
	dens := []den.Den{{Name: "shop"}}
	if got := pickName(dens, nil, "/elsewhere/shop", gitinfo.Repo{}); got == "shop" || !strings.HasPrefix(got, "shop-") {
		t.Errorf("taken name: %q", got)
	}
	left := []den.Leftover{{Name: "custom", Dir: "/x/shop"}}
	if got := pickName(nil, left, "/x/shop", gitinfo.Repo{}); got != "custom" {
		t.Errorf("kept data must be found again, got %q", got)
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
	if msg := objection(dens, guard.Hit{Dir: main, Args: up}); !strings.Contains(msg, `"stackden exec docker compose" in place of "docker compose"`) || strings.Contains(msg, "-e NAME") {
		t.Errorf("project with a den: %q", msg)
	}
	if msg := objection(dens, guard.Hit{Dir: main, Args: []string{"docker-compose", "up"}, Env: true}); !strings.Contains(msg, `of "docker-compose"`) || !strings.Contains(msg, "-e NAME=VALUE") {
		t.Errorf("old command with a variable: %q", msg)
	}
	if msg := objection(dens, guard.Hit{Dir: linked, Args: up}); !strings.Contains(msg, "no den yet") {
		t.Errorf("worktree without a den: %q", msg)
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
	here := t.TempDir()
	gone := filepath.Join(here, "old", "shop")
	for _, c := range []struct {
		name string
		dens []den.Den
		left []den.Leftover
		pick string
		stop bool
	}{
		{"den of a directory that is gone", []den.Den{{Name: "shop", Spec: den.Spec{Dir: gone}}}, nil, "shop-1234", true},
		{"its kept data", nil, []den.Leftover{{Name: "shop", Dir: gone}}, "shop-1234", true},
		{"another project that exists", []den.Den{{Name: "shop", Spec: den.Spec{Dir: here}}}, nil, "shop-1234", false},
		{"another name", []den.Den{{Name: "blog", Spec: den.Spec{Dir: gone}}}, nil, "shop", false},
	} {
		err := checkMoved(c.dens, c.left, c.pick, "shop")
		var p problem
		if c.stop != (errors.As(err, &p) && strings.Contains(p.try, "--name shop --adopt")) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestProjectFor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shop")
	put(t, filepath.Join(dir, "compose.yaml"), "services: {}")
	for want, set := range map[string]string{"": "", "shop": "", "old-shop": "old-shop"} {
		if got := projectFor(dir, want); got != set {
			t.Errorf("projectFor(%q) = %q, want %q", want, got, set)
		}
	}
	put(t, filepath.Join(dir, "compose.yaml"), "name: fixed\nservices: {}")
	if got := projectFor(dir, "old-shop"); got != "" {
		t.Errorf("the compose file names the project, but %q would override it", got)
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
