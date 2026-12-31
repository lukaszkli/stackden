package config

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ComposeValueFlags are the flags of `docker compose` before the subcommand that
// take a value.
var ComposeValueFlags = map[string]bool{
	"-f": true, "--file": true, "-p": true, "--project-name": true, "--profile": true, "--env-file": true,
	"--project-directory": true, "--workdir": true, "--progress": true, "--ansi": true, "--parallel": true,
}

var topLevelName = regexp.MustCompile(`(?m)^name:[ \t]*["']?([^"'#\s]+)`)

// StackName is the project name Compose gives the stack in dir when nothing on the
// command line says otherwise. Often that is the name of a directory. as takes the
// place of dir there: the path the project had earlier.
func StackName(dir, as string) string {
	if name := EnvProject(dir); name != "" {
		return name
	}
	file := ComposeFile(dir)
	if file == "" {
		return ProjectName(as)
	}
	if name := nameIn(file); name != "" {
		return name
	}
	if base := filepath.Dir(file); base != dir {
		return ProjectName(base)
	}
	return ProjectName(as)
}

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

// IsStackOf reports whether a Compose command is about the stack in dir and leaves
// the project name to Compose. args are the words after `docker compose`, cwd is
// where they are run.
func IsStackOf(dir string, args []string, cwd string) bool {
	var files []string
	base := ""
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		flag, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		if ComposeValueFlags[flag] && !inline {
			if len(args) == 0 {
				return false
			}
			value, args = args[0], args[1:]
		}
		switch flag {
		case "-p", "--project-name":
			return false
		case "-f", "--file":
			files = append(files, under(cwd, value))
		case "--project-directory", "--workdir":
			base = under(cwd, value)
		}
	}
	if len(files) == 0 {
		if v := os.Getenv("COMPOSE_FILE"); v != "" {
			for _, f := range strings.Split(v, separator(os.Getenv("COMPOSE_PATH_SEPARATOR"))) {
				files = append(files, under(cwd, f))
			}
		}
	}
	if len(files) == 0 {
		// Compose looks for a file in this directory and then in its parents.
		for d := cmp.Or(base, cwd); ; d = filepath.Dir(d) {
			if f := ComposeFile(d); f != "" {
				files = append(files, f)
				break
			}
			if d == filepath.Dir(d) {
				return false
			}
		}
	}
	if base == "" {
		base = filepath.Dir(files[0])
	}
	own := dir
	if f := ComposeFile(dir); f != "" {
		own = filepath.Dir(f)
	}
	if resolved(base) != resolved(own) {
		return false
	}
	if EnvProject(dir) != "" {
		return true // Compose takes this name before the one in a file
	}
	for _, f := range files {
		if nameIn(f) != "" {
			return false
		}
	}
	return true
}

func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func under(cwd, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(cwd, p)
}

func separator(v string) string { return cmp.Or(v, ":") }

var composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// ComposeFile returns the compose file Docker would pick in dir, or "". When .env
// lists files in COMPOSE_FILE, it is the first of them.
func ComposeFile(dir string) string {
	names := composeFiles
	if v := dotenv(dir, "COMPOSE_FILE"); v != "" {
		names = append(strings.Split(v, separator(dotenv(dir, "COMPOSE_PATH_SEPARATOR")))[:1], composeFiles...)
	}
	for _, f := range names {
		f = under(dir, f)
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			return f
		}
	}
	return ""
}

// EnvProject is the project name the .env file in dir gives, if any.
func EnvProject(dir string) string { return dotenv(dir, "COMPOSE_PROJECT_NAME") }

// dotenv reads one variable from the .env file in dir.
func dotenv(dir, name string) string {
	raw, err := os.ReadFile(filepath.Join(dir, ".env"))
	if err != nil {
		return ""
	}
	value := ""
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
	return value
}

var notProjectChar = regexp.MustCompile(`[^a-z0-9_-]`)

// ProjectName is the name Compose derives from a directory.
func ProjectName(dir string) string {
	s := notProjectChar.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "")
	return strings.TrimLeft(s, "_-")
}
