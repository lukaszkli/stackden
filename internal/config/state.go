package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// What stackden remembers on this machine outside of Docker lives in small JSON
// files in the user's state directory.
const (
	trustFile = "trusted.json" // project -> approved versions of its stackden.toml
	densFile  = "dens.json"    // den -> Kept
)

func statePath(name string) string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "stackden", name)
}

func read[T any](file string) map[string]T {
	m := map[string]T{}
	if raw, err := os.ReadFile(statePath(file)); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	if m == nil {
		m = map[string]T{}
	}
	return m
}

// update changes a state file. Two stackden processes may do so at once.
func update[T any](file string, change func(map[string]T)) error {
	unlock, err := Lock(context.Background(), file, func() {})
	if err != nil {
		return err
	}
	defer unlock()
	m := read[T](file)
	change(m)
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := statePath(file)
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// Lock makes stackden processes take turns. It calls waiting once if another one
// holds the lock. The kernel releases the lock when the process ends, however it
// ends.
func Lock(ctx context.Context, name string, waiting func()) (unlock func(), err error) {
	path := statePath(filepath.Join("locks", name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for told := false; ; {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		if !told {
			waiting()
			told = true
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Kept is what the next den on the same data needs to know. Volume labels cannot
// be changed, so they only tell how a den started out.
type Kept struct {
	Dir     string    `json:"dir"`
	DirID   string    `json:"dir_id,omitempty"`  // see api.LastingID
	Tree    string    `json:"tree,omitempty"`    // see den.TreeID
	Project string    `json:"project,omitempty"` // see den.Spec
	Memory  string    `json:"memory,omitempty"`
	GPU     bool      `json:"gpu,omitempty"`
	Copied  bool      `json:"copied,omitempty"` // a copy of another den whose stack was not up yet
	Used    time.Time `json:"used,omitzero"`
}

// Remember changes what is known about a den.
func Remember(den string, change func(*Kept)) error {
	return update(densFile, func(m map[string]Kept) {
		k := m[den]
		change(&k)
		m[den] = k
	})
}

// Forget drops a den whose data is deleted.
func Forget(den string) error {
	return update(densFile, func(m map[string]Kept) { delete(m, den) })
}

// Remembered returns the settings of all dens this user created.
func Remembered() map[string]Kept { return read[Kept](densFile) }

// Trusted reports whether this exact file content was approved for the project.
// Different branches can have different versions approved at the same time.
func (c Config) Trusted(project string) bool {
	return !c.NeedsTrust() || slices.Contains(read[[]string](trustFile)[project], c.Hash)
}

// Trust records approval of the current file content.
func (c Config) Trust(project string) error {
	return update(trustFile, func(m map[string][]string) {
		if !slices.Contains(m[project], c.Hash) {
			m[project] = append(m[project], c.Hash)
		}
	})
}
