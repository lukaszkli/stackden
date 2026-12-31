package den

import (
	"encoding/csv"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"shop": "shop", "My Shop": "my-shop", "żółw": "w", "---": "den", "dash": "den",
		strings.Repeat("a", 50): strings.Repeat("a", 32),
	} {
		got := Slug(in)
		if got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
		if err := CheckName(got); err != nil {
			t.Errorf("Slug(%q): %v", in, err)
		}
	}
	for _, bad := range []string{"", "Dash", "dash", "-a", "a b", "a/b", strings.Repeat("a", 60)} {
		if CheckName(bad) == nil {
			t.Errorf("CheckName(%q) should fail", bad)
		}
	}
}

func checkout(t *testing.T) (main, linked string) {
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
	if err := os.MkdirAll(filepath.Join(main, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	return main, linked
}

func TestForDir(t *testing.T) {
	main, linked := checkout(t)
	dens := []Den{{Name: "shop", Spec: Spec{Dir: main}}}
	if d, ok := ForDir(dens, filepath.Join(main, "deploy")); !ok || d.Name != "shop" {
		t.Error("a subdirectory belongs to the den of the project")
	}
	if _, ok := ForDir(dens, main+"-2"); ok {
		t.Error("a directory with the same prefix is another project")
	}
	// Agents often keep worktrees inside the main checkout.
	nested := filepath.Join(main, ".claude", "worktrees", "x")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "--quiet", "-b", "x", nested).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	for _, dir := range []string{linked, nested} {
		if d, ok := ForDir(dens, dir); ok {
			t.Errorf("worktree %s must not use den %s of the main checkout", dir, d.Name)
		}
	}
}

func TestMounts(t *testing.T) {
	main, linked := checkout(t)
	for _, c := range []struct {
		dir  string
		want []string
	}{
		{main, []string{main}},
		{filepath.Join(main, "deploy"), []string{main}},
		{linked, []string{linked, filepath.Join(main, ".git")}},
		{filepath.Dir(main), []string{filepath.Dir(main)}},
	} {
		if got := mounts(c.dir); !slices.Equal(got, c.want) {
			t.Errorf("mounts(%s) = %v, want %v", c.dir, got, c.want)
		}
	}
}

func TestHomeStaysOutside(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	home, link := filepath.Join(root, "home", "me"), filepath.Join(root, "link")
	project := filepath.Join(home, "work", "app")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--quiet", home).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{home, link} {
		t.Setenv("HOME", h)
		for dir, want := range map[string]bool{home: true, filepath.Dir(home): true, "/": true, project: false, home + "-2": false} {
			if ExposesHome(dir) != want {
				t.Errorf("HOME=%s: ExposesHome(%s) = %v", h, dir, !want)
			}
		}
		// Dotfiles in git must not drag the whole home directory into a den.
		if got := mounts(project); !slices.Equal(got, []string{project}) {
			t.Errorf("HOME=%s: mounts = %v", h, got)
		}
	}
}

func TestBindQuotesPaths(t *testing.T) {
	const path = `/home/me/a,readonly "b"`
	fields, err := csv.NewReader(strings.NewReader(bind(path, path, false))).Read()
	if err != nil || len(fields) != 3 || fields[1] != "source="+path || fields[2] != "target="+path {
		t.Errorf("fields = %q, err = %v", fields, err)
	}
}

func TestCreateArgs(t *testing.T) {
	dir := t.TempDir()
	args, labels, err := CreateArgs("shop", Spec{Dir: dir, Memory: "8g", Project: "p", UID: 1001, GID: 1001, Token: "s3cret"}, "img", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "s3cret") {
		t.Error("the token is visible in the process list")
	}
	if !strings.HasPrefix(labels, "stackden.spec={") || !strings.Contains(labels, "s3cret") || strings.Count(labels, "\n") != 1 {
		t.Errorf("label file: %q", labels)
	}
	for _, want := range []string{"--name stackden-shop", "--memory 8g --memory-swap 8g", "STACKDEN_UID=1001", "COMPOSE_PROJECT_NAME=p",
		"--restart unless-stopped", "--cgroupns private", "--stop-timeout 75", "--ulimit core=1:1", "stackden-shop-data:/var/lib/docker"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if !slices.Equal(args[len(args)-2:], []string{"img", "_init"}) {
		t.Errorf("ends with %v", args[len(args)-2:])
	}
}
