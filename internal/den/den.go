// Package den creates and manages dens: privileged containers that each run
// their own Docker daemon for one project directory.
package den

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/engine"
	"github.com/lukaszkli/stackden/internal/gitinfo"
)

// StopGrace is how long a den may take to stop its databases. It stays below
// the 90 seconds systemd gives Docker when the machine shuts down.
const StopGrace = 75 * time.Second

// Spec is everything needed to create the container again.
type Spec struct {
	Dir     string `json:"dir"`
	Project string `json:"project,omitempty"` // COMPOSE_PROJECT_NAME, when it must differ from the directory name
	Memory  string `json:"memory,omitempty"`
	GPU     bool   `json:"gpu,omitempty"`
	Image   string `json:"image,omitempty"` // custom image; empty means the default one
	UID     int    `json:"uid"`
	GID     int    `json:"gid"`
	Token   string `json:"token"`

	GitName  string `json:"git_name,omitempty"`
	GitEmail string `json:"git_email,omitempty"`
}

// ComposeProject is the project name Compose uses for the den's stack, unless the
// compose file sets one itself. Volumes, and so databases, are named after it.
func (s Spec) ComposeProject() string {
	if s.Project != "" {
		return s.Project
	}
	return config.ProjectName(s.Dir)
}

// Den is one den container on this machine.
type Den struct {
	Name    string
	ID      string
	ImageID string
	State   string // Docker's state: running, exited, restarting, created
	IP      string
	Spec    Spec
}

// Container is the name of the den's container.
func Container(name string) string { return "stackden-" + name }

// Helper containers. Den names have no capital letters, so these cannot be the
// name of another den.
func previous(name string) string { return Container(name) + "-PREVIOUS" }
func copier(name string) string   { return Container(name) + "-COPY" }

// DataVolume holds the den's /var/lib/docker: images, containers, databases.
func DataVolume(name string) string { return "stackden-" + name + "-data" }

// HomeVolume holds /home/dev: logins, caches, shell history.
func HomeVolume(name string) string { return "stackden-" + name + "-home" }

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,40}$`)

// CheckName validates a den name given by the user.
func CheckName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid den name %q: use lowercase letters, digits, dots, dashes and underscores", name)
	}
	if name == "dash" {
		return errors.New(`the name "dash" is reserved for the dashboard`)
	}
	return nil
}

var slugRe = regexp.MustCompile(`[^a-z0-9_.-]+`)

// Slug turns any text into a valid den name.
func Slug(s string) string {
	s = strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-_.")
	if len(s) > 32 {
		s = strings.Trim(s[:32], "-_.")
	}
	if s == "" || s == "dash" {
		s = "den"
	}
	return s
}

// List returns all dens, sorted by name.
func List(ctx context.Context, e *engine.Client) ([]Den, error) {
	cs, err := e.Containers(ctx, api.LabelDen)
	if err != nil {
		return nil, err
	}
	dens := make([]Den, 0, len(cs))
	for _, c := range cs {
		d := Den{Name: c.Labels[api.LabelDen], ID: c.ID, ImageID: c.ImageID, State: c.State}
		if c.Name() != Container(d.Name) {
			continue // set aside while its replacement is made, see Recreate
		}
		if err := json.Unmarshal([]byte(c.Labels[api.LabelSpec]), &d.Spec); err != nil {
			continue // not something this version of stackden made
		}
		if n, ok := c.NetworkSettings.Networks[api.Network]; ok {
			d.IP = n.IPAddress
		}
		dens = append(dens, d)
	}
	sort.Slice(dens, func(i, j int) bool { return dens[i].Name < dens[j].Name })
	return dens, nil
}

// ByName finds a den in a list.
func ByName(dens []Den, name string) (Den, bool) {
	for _, d := range dens {
		if d.Name == name {
			return d, true
		}
	}
	return Den{}, false
}

// ForDir finds the den responsible for a directory: the one created for the
// directory itself or its closest parent. A linked git worktree is a checkout of
// its own, so the search never leaves it to pick the den of the main checkout.
func ForDir(dens []Den, dir string) (Den, bool) {
	for {
		for _, d := range dens {
			if d.Spec.Dir == dir {
				return d, true
			}
		}
		if r, ok := gitinfo.At(dir); ok && r.Worktree {
			return Den{}, false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Den{}, false
		}
		dir = parent
	}
}

// UniqueName makes a second den of the same name possible. The same directory
// always gets the same one.
func UniqueName(base, dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return base + "-" + hex.EncodeToString(sum[:2])
}

// NewToken returns the secret the dashboard uses to talk to a den.
func NewToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Leftover is data kept from a den whose container was removed.
type Leftover struct {
	Name    string `json:"name"`
	Dir     string `json:"dir"`
	Project string `json:"-"` // Compose project the data was made with
}

// Leftovers lists kept data without a den.
func Leftovers(ctx context.Context, e *engine.Client, dens []Den) ([]Leftover, error) {
	vols, err := e.Volumes(ctx, api.LabelDen, api.LabelKind+"=data")
	if err != nil {
		return nil, err
	}
	var out []Leftover
	for _, v := range vols {
		name := v.Labels[api.LabelDen]
		if _, ok := ByName(dens, name); !ok {
			out = append(out, Leftover{Name: name, Dir: v.Labels[api.LabelDir], Project: v.Labels[api.LabelProject]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CreateArgs builds the `docker create` arguments for a den. The process list
// shows arguments to every user of the machine, so the two that contain the token
// are left to the caller: a label file on stdin and the variable's value.
func CreateArgs(name string, s Spec, imageRef, version string) (args []string, labelFile string, err error) {
	spec, err := json.Marshal(s)
	if err != nil {
		return nil, "", err
	}
	a := []string{"create", "--pull=never",
		"--name", Container(name), "--hostname", name,
		// Docker can be configured to give containers the host's cgroups. The den's
		// containers would then escape its memory limit.
		"--privileged", "--cgroupns", "private", "--init", "--restart", "unless-stopped",
		"--network", api.Network,
		"--stop-timeout", fmt.Sprint(int(StopGrace.Seconds())),
		// A limit of 0 is ignored when the kernel pipes core dumps to a program,
		// as WSL does. A limit of 1 byte works in both cases.
		"--ulimit", "core=1:1",
		"--shm-size", "1g",
		"--log-opt", "max-size=10m", "--log-opt", "max-file=2",
		"--label", api.LabelDen + "=" + name,
		"--label", api.LabelDir + "=" + s.Dir,
		"--label-file", "/dev/stdin",
		"--label", api.LabelVersion + "=" + version,
		"--env", api.EnvName + "=" + name,
		"--env", api.EnvDir + "=" + s.Dir,
		"--env", api.EnvToken,
		"--env", fmt.Sprintf("STACKDEN_UID=%d", s.UID),
		"--env", fmt.Sprintf("STACKDEN_GID=%d", s.GID),
		"--volume", DataVolume(name) + ":/var/lib/docker",
		"--volume", HomeVolume(name) + ":/home/dev",
	}
	if s.GitName != "" && s.GitEmail != "" {
		a = append(a, "--env", "STACKDEN_GIT_NAME="+s.GitName, "--env", "STACKDEN_GIT_EMAIL="+s.GitEmail)
	}
	for _, m := range mounts(s.Dir) {
		a = append(a, "--mount", bind(m, m, false))
	}
	if s.Project != "" {
		a = append(a, "--env", "COMPOSE_PROJECT_NAME="+s.Project)
	}
	if s.Memory != "" {
		a = append(a, "--memory", s.Memory, "--memory-swap", s.Memory)
	}
	if s.GPU {
		if wslGPU() {
			a = append(a, "--mount", bind("/usr/lib/wsl", "/usr/lib/wsl", true))
		} else {
			a = append(a, "--gpus", "all")
		}
	}
	return append(a, imageRef, "_init"), api.LabelSpec + "=" + string(spec) + "\n", nil
}

// ExposesHome reports whether a den with this directory mounted could change
// everything the user has: it is the home directory or contains it.
func ExposesHome(dir string) bool {
	if dir == "/" {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	return home == dir || inside(home, dir)
}

// mounts lists the host paths a den needs, each mounted at the same path inside.
// Usually that is one directory. A linked worktree also needs the git directory
// it shares with its main checkout, and a subfolder of a repository needs the
// whole checkout. A repository that is the home directory itself (people keep
// their dotfiles that way) stays outside.
func mounts(dir string) []string {
	want := []string{dir}
	if r, ok := gitinfo.Find(dir); ok && !ExposesHome(r.Dir) {
		want = append(want, r.Dir, r.CommonDir)
	}
	var out []string
	for i, p := range want {
		covered := false
		for j, q := range want {
			if i != j && (inside(p, q) || (p == q && j < i)) {
				covered = true
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	return out
}

// inside reports whether p is strictly below dir.
func inside(p, dir string) bool {
	return p != dir && strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// bind returns a --mount value. The flag is parsed as CSV, so paths with commas
// or quotes need quoting.
func bind(src, dst string, readonly bool) string {
	fields := []string{"type=bind", "source=" + src, "target=" + dst}
	if readonly {
		fields = append(fields, "readonly")
	}
	var b strings.Builder
	w := csv.NewWriter(&b)
	_ = w.Write(fields)
	w.Flush()
	return strings.TrimSuffix(b.String(), "\n")
}

func wslGPU() bool {
	_, dev := os.Stat("/dev/dxg")
	_, lib := os.Stat("/usr/lib/wsl/lib")
	return dev == nil && lib == nil
}
