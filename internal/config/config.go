// Package config reads the optional stackden.toml of a project and remembers
// which versions of it the user has approved.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
)

// FileName is the project file, kept next to the compose file.
const FileName = "stackden.toml"

// Config is the whole project file. Every key is optional.
type Config struct {
	Up     string   `toml:"up"`     // command that brings the stack up
	Setup  []string `toml:"setup"`  // commands run once in every new den
	Copy   []string `toml:"copy"`   // git-ignored files a new worktree takes from the main checkout
	Memory string   `toml:"memory"` // memory limit of the den, for example "8g"
	GPU    bool     `toml:"gpu"`
	Image  string   `toml:"image"` // image to use instead of the default one

	Path string `toml:"-"`
	Hash string `toml:"-"`
}

var memoryRe = regexp.MustCompile(`^[1-9][0-9]*[mg]$`)

// Load reads dir/stackden.toml. A missing file is an empty Config.
func Load(dir string) (Config, error) {
	path := filepath.Join(dir, FileName)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	var c Config
	meta, err := toml.Decode(string(raw), &c)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if extra := meta.Undecoded(); len(extra) > 0 {
		return Config{}, fmt.Errorf("%s: unknown key %q (known keys: up, setup, copy, memory, gpu, image)", path, extra[0].String())
	}
	if c.Memory != "" && !ValidMemory(c.Memory) {
		return Config{}, fmt.Errorf("%s: memory must look like \"8g\" or \"512m\"", path)
	}
	for _, p := range c.Copy {
		if !filepath.IsLocal(p) {
			return Config{}, fmt.Errorf("%s: copy path %q must stay inside the project", path, p)
		}
	}
	sum := sha256.Sum256(raw)
	c.Path, c.Hash = path, hex.EncodeToString(sum[:])
	return c, nil
}

func ValidMemory(s string) bool { return memoryRe.MatchString(s) }

// NeedsTrust reports whether the file can run commands or pick an image, which
// a freshly cloned repository should not do without the user's approval.
func (c Config) NeedsTrust() bool {
	return c.Up != "" || len(c.Setup) > 0 || c.Image != ""
}

// Describe lists what approving the file allows.
func (c Config) Describe() string {
	var b strings.Builder
	for _, s := range c.Setup {
		fmt.Fprintf(&b, "  setup: %s\n", visible(s))
	}
	if c.Up != "" {
		fmt.Fprintf(&b, "  up:    %s\n", visible(c.Up))
	}
	if c.Image != "" {
		fmt.Fprintf(&b, "  image: %s\n", visible(c.Image))
	}
	return b.String()
}

// visible keeps terminal codes and line breaks in a command from hiding what the
// user is asked to approve.
func visible(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(s)
	}
	return s
}

var composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// ComposeFile returns the compose file Docker would pick in dir, or "". When .env
// lists files in COMPOSE_FILE, it is the first of them.
func ComposeFile(dir string) string {
	names := composeFiles
	if v := dotenv(dir, "COMPOSE_FILE"); v != "" {
		sep := dotenv(dir, "COMPOSE_PATH_SEPARATOR")
		if sep == "" {
			sep = ":"
		}
		names = append(strings.Split(v, sep)[:1], composeFiles...)
	}
	for _, f := range names {
		if !filepath.IsAbs(f) {
			f = filepath.Join(dir, f)
		}
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			return f
		}
	}
	return ""
}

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

var topLevelName = regexp.MustCompile(`(?m)^name:[ \t]*["']?([^"'\s#]*)`)

// DefaultProject is the project name `docker compose` in dir uses, or "" without a
// compose file. Compose names volumes, and so databases, after it.
func DefaultProject(dir string) string {
	if name := dotenv(dir, "COMPOSE_PROJECT_NAME"); name != "" {
		return name
	}
	f := ComposeFile(dir)
	if f == "" {
		return ""
	}
	if raw, err := os.ReadFile(f); err == nil {
		if m := topLevelName.FindSubmatch(raw); m != nil {
			return string(m[1])
		}
	}
	return ProjectName(filepath.Dir(f))
}

var notProjectChar = regexp.MustCompile(`[^a-z0-9_-]`)

// ProjectName is the name Compose derives from a directory.
func ProjectName(dir string) string {
	s := notProjectChar.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "")
	return strings.TrimLeft(s, "_-")
}
