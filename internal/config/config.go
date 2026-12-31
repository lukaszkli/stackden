// Package config reads the optional stackden.toml of a project and remembers
// which versions of it the user has approved.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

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
		fmt.Fprintf(&b, "  setup: %s\n", s)
	}
	if c.Up != "" {
		fmt.Fprintf(&b, "  up:    %s\n", c.Up)
	}
	if c.Image != "" {
		fmt.Fprintf(&b, "  image: %s\n", c.Image)
	}
	return b.String()
}

func trustFile() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "stackden", "trusted.json")
}

func readTrust() map[string]string {
	m := map[string]string{}
	if raw, err := os.ReadFile(trustFile()); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	return m
}

// Trusted reports whether this exact file content was approved for the project.
// project is the main checkout, so all worktrees share one approval.
func (c Config) Trusted(project string) bool {
	return !c.NeedsTrust() || readTrust()[project] == c.Hash
}

// Trust records approval of the current file content.
func (c Config) Trust(project string) error {
	m := readTrust()
	m[project] = c.Hash
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := trustFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// ComposeFile returns the compose file Docker would pick in dir, or "".
func ComposeFile(dir string) string {
	for _, f := range composeFiles {
		p := filepath.Join(dir, f)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

var (
	topLevelName = regexp.MustCompile(`(?m)^name:`)
	envName      = regexp.MustCompile(`(?m)^\s*(export\s+)?COMPOSE_PROJECT_NAME=`)
)

// NamesProject reports whether the project fixes its Compose project name itself,
// in the compose file or in .env.
func NamesProject(dir string) bool {
	if f := ComposeFile(dir); f != "" {
		if raw, err := os.ReadFile(f); err == nil && topLevelName.Match(raw) {
			return true
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".env"))
	return err == nil && envName.Match(raw)
}

var notProjectChar = regexp.MustCompile(`[^a-z0-9_-]`)

// ProjectName is the name Compose derives from a directory.
func ProjectName(dir string) string {
	s := notProjectChar.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "")
	return strings.TrimLeft(s, "_-")
}
