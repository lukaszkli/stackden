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
