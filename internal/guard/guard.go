// Package guard decides whether a shell command would run a project's compose
// stack on the host although the project has a den. It only speaks up when it is
// sure; anything it cannot read statically passes.
package guard

import (
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Hit is a compose command that targets the host's daemon.
type Hit struct {
	Dir  string   // directory the command would run in
	Args []string // the command itself, for example docker compose up -d
	Env  bool     // has variables in front of it, as in FOO=1 docker compose up
}

// harmless compose subcommands never reach a daemon or only print information
// that is the same everywhere.
var harmless = map[string]bool{"": true, "version": true, "help": true, "config": true, "convert": true, "ls": true}

// Find returns all compose commands in a shell command line that would talk to
// the host's Docker daemon, with the directory each would run in.
func Find(command, cwd string) []Hit {
	return find(command, cwd, 0)
}

func find(command, cwd string, depth int) []Hit {
	if depth > 3 || !strings.Contains(command, "compose") {
		return nil
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return nil
	}
	w := walker{dir: cwd, depth: depth}
	w.stmts(file.Stmts)
	return w.hits
}

// walker follows the commands in order and keeps track of `cd`. An empty dir
// means the directory is no longer known.
type walker struct {
	dir   string
	depth int
	hits  []Hit
}

func (w *walker) stmts(list []*syntax.Stmt) {
	for _, s := range list {
		w.stmt(s)
	}
}

func (w *walker) stmt(s *syntax.Stmt) {
	if s == nil || s.Cmd == nil {
		return
	}
	switch c := s.Cmd.(type) {
	case *syntax.CallExpr:
		w.call(c)
	case *syntax.BinaryCmd:
		if c.Op == syntax.Pipe || c.Op == syntax.PipeAll {
			w.nested(func() { w.stmt(c.X) })
			w.nested(func() { w.stmt(c.Y) })
			return
		}
		w.stmt(c.X)
		w.stmt(c.Y)
	case *syntax.Subshell:
		w.nested(func() { w.stmts(c.Stmts) })
	case *syntax.Block:
		w.stmts(c.Stmts)
	case *syntax.IfClause:
		for cl := c; cl != nil; cl = cl.Else {
			w.stmts(cl.Cond)
			w.stmts(cl.Then)
		}
	case *syntax.WhileClause:
		w.stmts(c.Cond)
		w.stmts(c.Do)
	case *syntax.ForClause:
		w.stmts(c.Do)
	case *syntax.TimeClause:
		w.stmt(c.Stmt)
	}
}

// nested runs f without letting its `cd` leak out.
func (w *walker) nested(f func()) {
	dir := w.dir
	f()
	w.dir = dir
}

func (w *walker) call(c *syntax.CallExpr) {
	for _, a := range c.Assigns {
		if a.Name == nil {
			continue
		}
		switch a.Name.Value {
		case "STACKDEN_GUARD", "DOCKER_HOST", "DOCKER_CONTEXT":
			return // the user says where this goes
		}
	}
	args, known := literals(c.Args)
	before := len(w.hits)
	w.argv(args, known)
	for i := range w.hits[before:] {
		w.hits[before+i].Env = w.hits[before+i].Env || len(c.Assigns) > 0 && len(c.Args) > 0
	}
}

// argv handles one command. known is how many leading words are plain text.
func (w *walker) argv(args []string, known int) {
	args, known, ok := unwrap(args, known)
	if !ok || known == 0 {
		return
	}
	switch filepath.Base(args[0]) {
	case "cd":
		w.chdir(args, known)
	case "bash", "sh", "zsh":
		if script, ok := inlineScript(args, known); ok {
			w.hits = append(w.hits, find(script, w.dir, w.depth+1)...)
		}
	case "docker":
		rest, ok := skipDockerFlags(args[1:known])
		if ok && len(rest) > 0 && rest[0] == "compose" {
			w.compose(args, rest[1:])
		}
	case "docker-compose":
		w.compose(args, args[1:known])
	}
}

func (w *walker) chdir(args []string, known int) {
	switch {
	case len(args) == 1 || known < len(args) || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[1], "~"):
		w.dir = ""
	case filepath.IsAbs(args[1]):
		w.dir = filepath.Clean(args[1])
	case w.dir != "":
		w.dir = filepath.Join(w.dir, args[1])
	}
}

// valueFlags of `docker compose` that come before the subcommand.
var valueFlags = map[string]bool{
	"-f": true, "--file": true, "-p": true, "--project-name": true, "--profile": true, "--env-file": true,
	"--project-directory": true, "--progress": true, "--ansi": true, "--parallel": true,
}

func (w *walker) compose(full, rest []string) {
	dir := w.dir
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		flag, value, inline := strings.Cut(rest[0], "=")
		skip := 1
		if valueFlags[flag] && !inline {
			if len(rest) < 2 {
				return
			}
			value, skip = rest[1], 2
		}
		switch flag {
		case "-h", "--help", "-v", "--version", "--dry-run":
			return
		case "-f", "--file":
			dir = resolve(w.dir, filepath.Dir(value))
		case "--project-directory":
			dir = resolve(w.dir, value)
		}
		rest = rest[skip:]
	}
	if len(rest) == 0 || harmless[rest[0]] || dir == "" {
		return
	}
	for _, a := range rest[1:] {
		if a == "--help" {
			return
		}
	}
	w.hits = append(w.hits, Hit{Dir: dir, Args: full})
}

func resolve(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if base == "" {
		return ""
	}
	return filepath.Join(base, p)
}

// skipDockerFlags drops global docker flags. It gives up when one of them picks
// another daemon.
func skipDockerFlags(args []string) ([]string, bool) {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		flag, _, inline := strings.Cut(args[0], "=")
		switch flag {
		case "-H", "--host", "-c", "--context":
			return nil, false
		case "--config", "-l", "--log-level":
			if !inline {
				if len(args) < 2 {
					return nil, false
				}
				args = args[1:]
			}
		}
		args = args[1:]
	}
	return args, true
}

// unwrap removes commands that only run another command.
func unwrap(args []string, known int) ([]string, int, bool) {
	drop := func(n int) bool {
		if n > known || n >= len(args) {
			return false
		}
		args, known = args[n:], known-n
		return true
	}
	for known > 0 {
		name := filepath.Base(args[0])
		switch name {
		case "sudo", "env", "nohup", "time", "nice", "command", "exec", "stdbuf", "timeout":
		default:
			return args, known, true
		}
		if !drop(1) {
			return nil, 0, false
		}
		for known > 0 && (strings.HasPrefix(args[0], "-") || name == "env" && strings.Contains(args[0], "=")) {
			if strings.HasPrefix(args[0], "STACKDEN_GUARD=") || strings.HasPrefix(args[0], "DOCKER_HOST=") {
				return nil, 0, false
			}
			takesValue := name == "sudo" && (args[0] == "-u" || args[0] == "-g") ||
				name == "nice" && args[0] == "-n" ||
				name == "timeout" && (args[0] == "-k" || args[0] == "-s") ||
				name == "env" && args[0] == "-u"
			n := 1
			if takesValue {
				n = 2
			}
			if !drop(n) {
				return nil, 0, false
			}
		}
		if name == "timeout" && !drop(1) { // the duration
			return nil, 0, false
		}
	}
	return nil, 0, false
}

func inlineScript(args []string, known int) (string, bool) {
	for i := 1; i < known; i++ {
		if !strings.HasPrefix(args[i], "-") {
			return "", false
		}
		if !strings.HasPrefix(args[i], "--") && strings.HasSuffix(args[i], "c") && i+1 < known {
			return args[i+1], true
		}
	}
	return "", false
}

// literals returns the words of a command. Words with expansions are kept as
// they were written, but known only counts the plain ones before the first.
func literals(words []*syntax.Word) (args []string, known int) {
	plain := true
	for _, word := range words {
		text, ok := literal(word)
		if !ok {
			plain = false
			var b strings.Builder
			_ = syntax.NewPrinter().Print(&b, word)
			text = b.String()
		}
		if plain {
			known++
		}
		args = append(args, text)
	}
	return args, known
}

func literal(w *syntax.Word) (string, bool) {
	var b strings.Builder
	for _, p := range w.Parts {
		switch p := p.(type) {
		case *syntax.Lit:
			b.WriteString(unescape(p.Value))
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, q := range p.Parts {
				lit, ok := q.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(unescapeQuoted(lit.Value))
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unescapeQuoted(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\$`, `$`, "\\`", "`", "\\\n", "").Replace(s)
}
