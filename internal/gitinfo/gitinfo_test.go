package gitinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
}

func TestWorktree(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	main, linked := filepath.Join(root, "shop"), filepath.Join(root, "shop-login")
	if err := os.MkdirAll(filepath.Join(main, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, main, "init", "--quiet", "--initial-branch=trunk")
	git(t, main, "commit", "--quiet", "--allow-empty", "--message=first")
	git(t, main, "worktree", "add", "--quiet", "-b", "feature/login", linked)

	r, ok := Find(filepath.Join(main, "api"))
	if !ok || r.Dir != main || r.Worktree || r.Branch() != "trunk" || r.MainDir() != main {
		t.Errorf("main checkout: %+v, branch %q", r, r.Branch())
	}
	r, ok = Find(linked)
	if !ok || !r.Worktree || r.Dir != linked || r.Branch() != "feature/login" || r.MainDir() != main {
		t.Errorf("worktree: %+v, branch %q", r, r.Branch())
	}
	if want := filepath.Join(main, ".git"); r.CommonDir != want {
		t.Errorf("common dir = %s, want %s", r.CommonDir, want)
	}
	git(t, linked, "checkout", "--quiet", "--detach")
	if b := r.Branch(); len(b) != 9 {
		t.Errorf("detached branch = %q, want a short commit", b)
	}
	if _, ok := Find(root); ok {
		t.Error("found a repository where there is none")
	}
}
