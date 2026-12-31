// Package guard decides whether a shell command would run a project's compose
// stack on the host although the project has a den. It only speaks up when it is
// sure; anything it cannot read statically passes.
package guard

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/lukaszkli/stackden/internal/config"
)

// Hit is a compose command that targets the host's daemon.
type Hit struct {
	Dir  string   // directory of the project the command is about
	Cwd  string   // directory the command would run in, if known
	Args []string // the command itself, for example docker compose up -d
	Name string   // its part that names Compose, for example /usr/bin/docker compose
	Env  bool     // gets variables from the command line, as in FOO=1 docker compose up
	Sudo bool     // runs through sudo
	Link string   // Dir as it was given, if that path leads through a symbolic link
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
	w := walker{scope: scope{dir: cwd}, depth: depth}
	w.stmts(file.Stmts)
	return w.hits
}

// walker follows the commands in order and keeps track of the directory and of
// exported variables.
type walker struct {
	scope
	depth int
	hits  []Hit
}

// scope is what a subshell inherits but cannot change for others.
type scope struct {
	dir   string   // empty when it is no longer known
	stack []string // directories that popd returns to
	env   bool     // the script exports variables
	off   bool     // the user says which daemon to use
}

// chooses lists the variables that say where a command goes.
var chooses = map[string]bool{"STACKDEN_GUARD": true, "DOCKER_HOST": true, "DOCKER_CONTEXT": true}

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
	case *syntax.DeclClause:
		if v := c.Variant.Value; v == "export" || v == "declare" || v == "typeset" {
			w.assign(c.Args)
			w.env = w.env || v == "export"
		}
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

// nested runs f without letting its changes leak out.
func (w *walker) nested(f func()) {
	outer := w.scope
	f()
	w.scope = outer
}

// assign notes variables that say where the commands after them go.
func (w *walker) assign(list []*syntax.Assign) {
	for _, a := range list {
		w.off = w.off || a.Name != nil && chooses[a.Name.Value]
	}
}

func (w *walker) call(c *syntax.CallExpr) {
	if len(c.Args) == 0 {
		w.assign(c.Assigns)
		return
	}
	outer := w.scope
	w.assign(c.Assigns)
	off := w.off
	w.off = outer.off // it was for this command only
	if off {
		return
	}
	args, known := literals(c.Args)
	before := len(w.hits)
	how := w.argv(args, known)
	for i := range w.hits[before:] {
		h := &w.hits[before+i]
		h.Env = h.Env || len(c.Assigns) > 0 || w.env || how.env
		h.Sudo = h.Sudo || how.sudo
	}
}

// argv handles one command. known is how many leading words are plain text.
func (w *walker) argv(args []string, known int) (how wrapping) {
	args, known, how, ok := unwrap(args, known)
	if !ok || known == 0 {
		return how
	}
	switch filepath.Base(args[0]) {
	case "cd":
		w.chdir(args, known)
	case "pushd":
		here := w.dir
		if last := len(w.stack) - 1; len(args) == 1 && last >= 0 { // swaps the two
			w.dir, w.stack = w.stack[last], w.stack[:last]
		} else {
			w.chdir(args, known)
		}
		w.stack = append(slices.Clip(w.stack), here)
	case "popd":
		w.dir = ""
		if last := len(w.stack) - 1; len(args) == 1 && last >= 0 {
			w.dir, w.stack = w.stack[last], w.stack[:last]
		}
	case "source", ".":
		w.env = true
	case "set":
		for i, a := range args {
			exports := strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "a")
			w.env = w.env || exports || a == "allexport" && args[i-1] == "-o"
		}
	case "bash", "sh", "zsh":
		if script, ok := inlineScript(args, known); ok {
			w.hits = append(w.hits, find(script, w.dir, w.depth+1)...)
		}
	case "docker":
		rest, ok := skipDockerFlags(args[1:known])
		if ok && len(rest) > 0 && rest[0] == "compose" {
			w.compose(args, known-len(rest)+1, known)
		}
	case "docker-compose":
		w.compose(args, 1, known)
	}
	return how
}

func (w *walker) chdir(args []string, known int) {
	switch {
	case len(args) == 1:
		w.dir, _ = os.UserHomeDir()
	case known < len(args) || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[1], "+"):
		w.dir = ""
	case filepath.IsAbs(args[1]):
		w.dir = filepath.Clean(args[1])
	case w.dir != "":
		w.dir = filepath.Join(w.dir, args[1])
	}
}

// compose handles a Compose command. Its name takes up the first words of full.
func (w *walker) compose(full []string, name, known int) {
	file, base, rest := "", "", full[name:known]
	for {
		flag, value, after, ok := config.ComposeFlag(rest)
		if !ok {
			return
		}
		if flag == "" {
			break
		}
		rest = after
		switch flag {
		case "-h", "--help", "-v", "--version", "--dry-run":
			return
		case "-f", "--file":
			if file == "" {
				file = value
			}
		case "--project-directory", "--workdir":
			base = value
		}
	}
	// Compose goes by the first file, unless it is told the directory.
	dir := w.dir
	if base != "" {
		dir = resolve(w.dir, base)
	} else if file != "" {
		dir = resolve(w.dir, filepath.Dir(file))
	}
	if len(rest) == 0 || harmless[rest[0]] || dir == "" {
		return
	}
	for _, a := range rest[1:] {
		if a == "--help" {
			return
		}
	}
	w.hits = append(w.hits, Hit{Dir: dir, Cwd: w.dir, Args: full, Name: strings.Join(full[:name], " ")})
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

// wrapping is what unwrap found in front of a command.
type wrapping struct{ env, sudo bool }

// unwrap removes commands that only run another command.
func unwrap(args []string, known int) (_ []string, _ int, how wrapping, ok bool) {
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
			return args, known, how, true
		}
		how.sudo = how.sudo || name == "sudo"
		if !drop(1) {
			return nil, 0, how, false
		}
		for known > 0 && (strings.HasPrefix(args[0], "-") || (name == "env" || name == "sudo") && strings.Contains(args[0], "=")) {
			if v, _, ok := strings.Cut(args[0], "="); ok && !strings.HasPrefix(v, "-") {
				if chooses[v] {
					return nil, 0, how, false
				}
				how.env = true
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
				return nil, 0, how, false
			}
		}
		if name == "timeout" && !drop(1) { // the duration
			return nil, 0, how, false
		}
	}
	return nil, 0, how, false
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
	for i, p := range w.Parts {
		switch p := p.(type) {
		case *syntax.Lit:
			text := p.Value
			if rest, ok := strings.CutPrefix(text, "~"); ok && i == 0 {
				home, err := os.UserHomeDir()
				if err != nil || rest != "" && rest[0] != '/' || rest == "" && len(w.Parts) > 1 {
					return "", false // for example ~somebody
				}
				text = home + rest
			}
			b.WriteString(unescape(text))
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
