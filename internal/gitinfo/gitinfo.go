// Package gitinfo answers the few questions stackden asks about a checkout by
// reading git's files directly, so it works without git and is fast in hooks.
package gitinfo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Repo describes the checkout rooted at Dir.
type Repo struct {
	Dir       string // root of this checkout
	GitDir    string // this checkout's own git directory
	CommonDir string // git directory shared by all worktrees
	Worktree  bool   // true for a linked worktree
	Broken    bool   // a linked worktree whose repository is not where it says
}

// At returns the checkout whose root is exactly dir.
func At(dir string) (Repo, bool) {
	dotgit := filepath.Join(dir, ".git")
	st, err := os.Stat(dotgit)
	if err != nil {
		return Repo{}, false
	}
	r := Repo{Dir: dir, GitDir: dotgit, CommonDir: dotgit}
	if st.IsDir() {
		return r, true
	}
	raw, err := os.ReadFile(dotgit)
	if err != nil {
		return Repo{}, false
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir: ")
	if !ok {
		return Repo{}, false
	}
	r.GitDir = absFrom(dir, target)
	r.CommonDir = r.GitDir
	if common, err := os.ReadFile(filepath.Join(r.GitDir, "commondir")); err == nil {
		r.CommonDir = absFrom(r.GitDir, strings.TrimSpace(string(common)))
		r.Worktree = true
	} else if parent := filepath.Dir(r.GitDir); errors.Is(err, os.ErrNotExist) && filepath.Base(parent) == "worktrees" {
		// The repository was moved and `git worktree repair` has not been run.
		r.CommonDir = filepath.Dir(parent)
		r.Worktree, r.Broken = true, true
	}
	return r, true
}

// Find walks up from dir to the nearest checkout root.
func Find(dir string) (Repo, bool) {
	for {
		if r, ok := At(dir); ok {
			return r, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Repo{}, false
		}
		dir = parent
	}
}

// MainDir is the directory of the main checkout this one belongs to.
func (r Repo) MainDir() string {
	if r.Worktree && filepath.Base(r.CommonDir) == ".git" {
		return filepath.Dir(r.CommonDir)
	}
	return r.Dir
}

// Branch returns the checked-out branch, or a short commit when detached.
func (r Repo) Branch() string {
	raw, err := os.ReadFile(filepath.Join(r.GitDir, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(raw))
	if b, ok := strings.CutPrefix(head, "ref: refs/heads/"); ok {
		return b
	}
	if len(head) > 9 {
		return head[:9]
	}
	return head
}

func absFrom(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}
