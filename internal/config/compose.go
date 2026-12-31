package config

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// valueFlags are the flags of `docker compose` before the subcommand that take a value.
var valueFlags = map[string]bool{
	"-f": true, "--file": true, "-p": true, "--project-name": true, "--profile": true, "--env-file": true,
	"--project-directory": true, "--workdir": true, "--progress": true, "--ansi": true, "--parallel": true,
}

// ComposeFlag takes the first flag from the words after `docker compose`. flag is
// empty when the subcommand comes next. It is not ok if the value of the flag is missing.
func ComposeFlag(args []string) (flag, value string, rest []string, ok bool) {
	if len(args) == 0 || !strings.HasPrefix(args[0], "-") {
		return "", "", args, true
	}
	word, rest := args[0], args[1:]
	if len(word) > 2 && word[1] != '-' && valueFlags[word[:2]] { // -fFILE
		return word[:2], strings.TrimPrefix(word[2:], "="), rest, true
	}
	flag, value, inline := strings.Cut(word, "=")
	if valueFlags[flag] && !inline {
		if len(rest) == 0 {
			return flag, "", nil, false
		}
		value, rest = rest[0], rest[1:]
	}
	return flag, value, rest, true
}

// Source says where the name of a stack comes from.
type Source int

const (
	FromDirectory Source = iota // nobody chose one
	FromFile                    // `name:` in a compose file
	FromEnvFile                 // COMPOSE_PROJECT_NAME in .env, or in a file given with --env-file
	FromCaller                  // -p, or a variable of the command's environment
)

// Stack is what a Compose command is about.
type Stack struct {
	Name     string // the project name, which is part of the names of its volumes
	From     Source
	Dir      string   // the project directory
	Files    []string // the compose files
	EnvFiles []string // the files given with --env-file
}

// FindStack works out which stack Compose would work on. args are the words after
// `docker compose`, cwd is where they are run, and env looks up a variable there. It
// is not ok if there is no compose file.
func FindStack(args []string, cwd string, env func(string) string) (s Stack, ok bool) {
	base, name := "", env("COMPOSE_PROJECT_NAME")
	for {
		flag, value, rest, ok := ComposeFlag(args)
		if !ok {
			return s, false
		}
		if flag == "" {
			break
		}
		args = rest
		switch flag {
		case "-p", "--project-name":
			name = value
		case "-f", "--file":
			s.Files = append(s.Files, under(cwd, value))
		case "--env-file":
			s.EnvFiles = append(s.EnvFiles, under(cwd, value))
		case "--project-directory", "--workdir":
			base = under(cwd, value)
		}
	}
	if v := env("COMPOSE_ENV_FILES"); v != "" && len(s.EnvFiles) == 0 {
		for _, f := range strings.Split(v, ",") {
			s.EnvFiles = append(s.EnvFiles, under(cwd, f))
		}
	}
	projectDir := func() string {
		if base == "" && len(s.Files) > 0 {
			return filepath.Dir(s.Files[0])
		}
		return cmp.Or(base, cwd)
	}
	// Compose reads .env before and after it looks for the compose file. The first
	// place wins.
	envFiles := s.EnvFiles
	if len(envFiles) == 0 {
		envFiles = []string{filepath.Join(projectDir(), ".env")}
	}
	if v := cmp.Or(env("COMPOSE_FILE"), dotenv("COMPOSE_FILE", envFiles...)); v != "" && len(s.Files) == 0 {
		for _, f := range strings.Split(v, cmp.Or(env("COMPOSE_PATH_SEPARATOR"), dotenv("COMPOSE_PATH_SEPARATOR", envFiles...), ":")) {
			s.Files = append(s.Files, under(cwd, f))
		}
	}
	for dir := projectDir(); len(s.Files) == 0; dir = filepath.Dir(dir) {
		if s.Files = usualFiles(dir); len(s.Files) == 0 && dir == filepath.Dir(dir) {
			return s, false
		}
	}
	s.Dir = projectDir()

	if name != "" {
		s.Name, s.From = name, FromCaller
		return s, true
	}
	name = dotenv("COMPOSE_PROJECT_NAME", envFiles...)
	if name == "" && len(s.EnvFiles) == 0 {
		name = dotenv("COMPOSE_PROJECT_NAME", filepath.Join(s.Dir, ".env"))
	}
	if name != "" {
		s.Name, s.From = name, FromEnvFile
		return s, true
	}
	s.Name, s.From = ProjectName(s.Dir), FromDirectory
	for _, f := range s.Files { // the last one that has a name wins
		if name := nameIn(f); name != "" {
			s.Name, s.From = name, FromFile
		}
	}
	return s, true
}

// OwnStack is the stack that `docker compose` typed in dir works on. It is in a
// folder of dir if .env says so.
func OwnStack(dir string) Stack {
	if ComposeFile(dir) != "" {
		if s, ok := FindStack(nil, dir, func(string) string { return "" }); ok {
			return s
		}
	}
	return Stack{Dir: dir, Name: ProjectName(dir)}
}

// StackName is the name of the stack in dir if dir had the path as.
func StackName(dir, as string) string {
	if s := OwnStack(dir); s.From != FromDirectory || s.Dir != dir {
		return s.Name
	}
	return ProjectName(as)
}

var topLevelName = regexp.MustCompile(`(?m)^name:[ \t]*["']?([^"'#\s]+)`)

func nameIn(file string) string {
	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	if m := topLevelName.FindSubmatch(raw); m != nil {
		return string(m[1])
	}
	return ""
}

func under(cwd, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(cwd, p)
}

var (
	composeFiles  = []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"}
	overrideFiles = []string{"compose.override.yml", "compose.override.yaml", "docker-compose.override.yml", "docker-compose.override.yaml"}
)

// usualFiles returns the files Compose picks in dir by itself.
func usualFiles(dir string) []string {
	main := firstFile(dir, composeFiles)
	if main == "" {
		return nil
	}
	if more := firstFile(dir, overrideFiles); more != "" {
		return []string{main, more}
	}
	return []string{main}
}

func firstFile(dir string, names []string) string {
	for _, f := range names {
		f = under(dir, f)
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			return f
		}
	}
	return ""
}

// ComposeFile returns the compose file Docker would pick in dir, or "". When .env
// lists files in COMPOSE_FILE, it is the first of them.
func ComposeFile(dir string) string {
	names, env := composeFiles, filepath.Join(dir, ".env")
	if v := dotenv("COMPOSE_FILE", env); v != "" {
		names = append(strings.Split(v, cmp.Or(dotenv("COMPOSE_PATH_SEPARATOR", env), ":"))[:1], composeFiles...)
	}
	return firstFile(dir, names)
}

// dotenv reads one variable from env files. The last file that has it wins.
func dotenv(name string, files ...string) (value string) {
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(raw)) {
			line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
			k, v, ok := strings.Cut(line, "=")
			if !ok || strings.TrimSpace(k) != name {
				continue
			}
			v = strings.TrimSpace(v)
			if len(v) > 1 && (v[0] == '"' || v[0] == '\'') && strings.IndexByte(v[1:], v[0]) >= 0 {
				value = v[1 : 1+strings.IndexByte(v[1:], v[0])]
				continue
			}
			v, _, _ = strings.Cut(v, " #")
			value = strings.TrimSpace(v)
		}
	}
	return value
}

var notProjectChar = regexp.MustCompile(`[^a-z0-9_-]`)

// ProjectName is the name Compose derives from a directory.
func ProjectName(dir string) string {
	s := notProjectChar.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "")
	return strings.TrimLeft(s, "_-")
}
