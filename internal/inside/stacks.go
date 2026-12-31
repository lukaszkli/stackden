package inside

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/engine"
)

// Compose names volumes, and so databases, after the directory of the project. A copy
// or a project that was moved has another directory, but needs the names its data was
// made with. That is why every den keeps a list of its stacks together with the data.
const (
	stacksFile  = ".stackden-stacks.json"    // in dataRoot
	earlierFile = runDir + "/earlier-stacks" // what Compose needs to know, for everybody
)

// stacks is that list. The one that was used last comes last.
type stacks struct {
	Dir     string  `json:"dir"`               // the project directory
	Used    []stack `json:"used,omitempty"`    // since the project is there
	Earlier []stack `json:"earlier,omitempty"` // when the data was used in another directory
}

// stack is one of them. Its paths are relative to the project directory, so that they
// also fit the next one.
type stack struct {
	Name     string   `json:"name"`
	Usual    bool     `json:"usual,omitempty"` // the name was not chosen, but comes from the directory
	Dir      string   `json:"dir"`
	Files    []string `json:"files,omitempty"`
	EnvFiles []string `json:"env_files,omitempty"`
}

// openStacks reads the list from the data in root, before Docker starts on it, and
// prepares data that comes from another directory than dir.
func openStacks(root, dir string) (*stacks, error) {
	var s stacks
	path := filepath.Join(root, stacksFile)
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logf("warning: %s: %v", path, err)
	}
	moved := s.Dir != "" && s.Dir != dir
	// git deletes a folder when it switches to a branch without it. Docker would make
	// it again for the containers that mount something from there, and as root.
	if _, err := os.Stat(dir); moved || errors.Is(err, fs.ErrNotExist) {
		if err := disableAutostart(root); err != nil {
			return nil, err
		}
	}
	if moved {
		for _, u := range s.Used {
			s.Earlier = add(s.Earlier, u)
		}
		s.Used = nil
	}
	s.Dir = dir
	return &s, s.save(root)
}

func (s *stacks) save(root string) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(root, stacksFile), raw, 0o600)
}

func add(list []stack, s stack) []stack {
	const most = 100 // test suites can give every run another name
	list = slices.DeleteFunc(list, func(o stack) bool { return reflect.DeepEqual(o, s) })
	list = append(list, s)
	return list[max(0, len(list)-most):]
}

// watch writes down each stack that Compose starts.
func (s *stacks) watch(ctx context.Context, e *engine.Client, root string) {
	for ctx.Err() == nil {
		_ = e.Created(ctx, labelProject, func(labels map[string]string) {
			if !s.note(labels, os.Getenv(api.EnvProject)) {
				return
			}
			if err := s.save(root); err != nil {
				logf("warning: cannot save the list of stacks: %v", err)
			}
		})
		time.Sleep(time.Second)
	}
}

const labelProject = "com.docker.compose.project"

// note adds the stack of a new container and reports whether that changed the list.
// given is the name this den uses instead of that of its directory.
func (s *stacks) note(labels map[string]string, given string) bool {
	paths := func(label string) (out []string) {
		if v := labels[labelProject+label]; v != "" {
			for _, p := range strings.Split(v, ",") {
				out = append(out, from(s.Dir, p))
			}
		}
		return out
	}
	dir := labels[labelProject+".working_dir"]
	if dir == "" {
		return false
	}
	n := stack{Name: labels[labelProject], Dir: from(s.Dir, dir), Files: paths(".config_files"), EnvFiles: paths(".environment_file")}
	n.Usual = n.Name == config.ProjectName(dir) || n.Name == given ||
		slices.ContainsFunc(s.Earlier, func(o stack) bool { return o.Usual && o.Name == n.Name && o.Dir == n.Dir })
	if last := len(s.Used) - 1; last >= 0 && reflect.DeepEqual(s.Used[last], n) {
		return false
	}
	s.Used = add(s.Used, n)
	return true
}

// earlierName returns the project name with which a stack finds its data if that is
// another one than Compose would take, or "". given is the name for the den's own
// stack if the data knows nothing better.
func earlierName(want config.Stack, dir, given string, earlier []stack) string {
	if want.From == config.FromCaller || want.From == config.FromFile {
		return ""
	}
	each := func(paths []string) (out []string) {
		for _, p := range paths {
			out = append(out, from(dir, p))
		}
		return out
	}
	home, files, envFiles := from(dir, want.Dir), each(want.Files), each(want.EnvFiles)
	name, best := "", 0
	for _, s := range earlier {
		if s.Dir != home {
			continue
		}
		if s.Name == want.Name {
			return ""
		}
		fit := 0
		if slices.Equal(s.Files, files) && slices.Equal(s.EnvFiles, envFiles) {
			fit = 1
		}
		if s.Usual && (fit > 0 || want.From == config.FromDirectory) {
			fit += 2 // Compose gives all files of a directory the same name
		}
		if fit > 0 && fit >= best {
			name, best = s.Name, fit
		}
	}
	if name == "" && len(want.EnvFiles) == 0 && home == from(dir, config.OwnStack(dir).Dir) && given != want.Name {
		return given
	}
	return name
}

// from returns the path from dir to p, without symbolic links.
func from(dir, p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if rel, err := filepath.Rel(dir, p); err == nil {
		return rel
	}
	return p
}
