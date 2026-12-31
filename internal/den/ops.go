package den

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszkli/stackden/image"
	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/engine"
)

// Repository is where released images live.
const Repository = "ghcr.io/lukaszkli/stackden"

// Manager changes dens. Progress goes to Log, one line per message.
type Manager struct {
	Engine  *engine.Client
	Version string
	Log     func(format string, args ...any)
	Out     io.Writer // output of long docker commands
}

// Image is the reference of the image that belongs to this version.
func (m *Manager) Image() string {
	if v := os.Getenv("STACKDEN_IMAGE"); v != "" {
		return v
	}
	if strings.HasPrefix(m.Version, "dev") {
		return "stackden:dev"
	}
	return Repository + ":" + m.Version
}

func (m *Manager) imageFor(s Spec) string {
	if s.Image != "" {
		return s.Image
	}
	return m.Image()
}

// docker runs the CLI, for what needs its client side: create, pull and build.
func (m *Manager) docker(ctx context.Context, show bool, args ...string) (string, error) {
	cmd := m.command(ctx, args...)
	if show && m.Out != nil {
		cmd.Stdout, cmd.Stderr = m.Out, m.Out
	}
	return output(cmd)
}

func (m *Manager) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST=unix://"+m.Engine.Socket, "DOCKER_BUILDKIT=1")
	return cmd
}

// output runs a command and returns what it printed, or its message as an error.
func output(cmd *exec.Cmd) (string, error) {
	var out, errb strings.Builder
	if cmd.Stdout == nil {
		cmd.Stdout, cmd.Stderr = &out, &errb
	}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(strings.TrimPrefix(msg, "docker: "))
	}
	return strings.TrimSpace(out.String()), nil
}

// EnsureImage makes the default image available: released versions are pulled,
// development builds are built from the files inside this binary.
func (m *Manager) EnsureImage(ctx context.Context) error {
	ref := m.Image()
	if _, err := m.Engine.ImageID(ctx, ref); err == nil {
		return nil
	} else if !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	if ref == "stackden:dev" {
		return m.Build(ctx)
	}
	m.Log("downloading %s (once per version)", ref)
	if _, err := m.docker(ctx, true, "pull", ref); err != nil {
		return fmt.Errorf("cannot download %s; `stackden build` builds it on this machine instead", ref)
	}
	return nil
}

// Build builds the image locally. The image contains this very binary.
func (m *Manager) Build(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "stackden-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.CopyFS(dir, image.Files); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	bin, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	platform := filepath.Join(dir, "linux", runtime.GOARCH)
	if err := os.MkdirAll(platform, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(platform, "stackden"), bin, 0o755); err != nil {
		return err
	}
	m.Log("building %s", m.Image())
	if _, err := m.docker(ctx, true, "build", "--tag", m.Image(), "--label", api.LabelVersion+"="+m.Version, dir); err != nil {
		return fmt.Errorf("image build failed")
	}
	return nil
}

func (m *Manager) ensureNetwork(ctx context.Context) error {
	var n struct{ Labels map[string]string }
	err := m.Engine.Do(ctx, "GET", "/networks/"+api.Network, nil, nil, &n)
	if err == nil {
		if n.Labels[api.LabelRole] != "network" {
			return fmt.Errorf("a Docker network named %q exists but was not created by stackden; rename or remove it", api.Network)
		}
		return nil
	}
	if !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	// Dens reach the internet and the host reaches dens, but one den cannot
	// connect to another.
	_, err = m.docker(ctx, false, "network", "create", "--label", api.LabelRole+"=network",
		"--opt", "com.docker.network.bridge.enable_icc=false", api.Network)
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil // another stackden process was faster
	}
	return err
}

// ErrOtherDir means kept data belongs to a different directory.
type ErrOtherDir struct{ Name, Dir string }

func (e ErrOtherDir) Error() string {
	return fmt.Sprintf("data of den %q belongs to %s", e.Name, e.Dir)
}

// ensureVolumes creates the den's volumes or checks that existing ones are its own.
// It reports whether data from an earlier den is being reused.
func (m *Manager) ensureVolumes(ctx context.Context, name string, s Spec, adopt bool) (reused bool, err error) {
	for _, v := range []struct{ name, kind string }{{DataVolume(name), "data"}, {HomeVolume(name), "home"}} {
		vol, err := m.Engine.Volume(ctx, v.name)
		if errors.Is(err, engine.ErrNotFound) {
			err = m.Engine.CreateVolume(ctx, v.name, map[string]string{
				api.LabelDen: name, api.LabelDir: s.Dir, api.LabelKind: v.kind})
			if err != nil {
				return false, err
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if vol.Labels[api.LabelDen] != name {
			return false, fmt.Errorf("volume %q exists but was not created by stackden; choose another name with --name", v.name)
		}
		if was := vol.Labels[api.LabelDir]; was != s.Dir && !adopt {
			return false, ErrOtherDir{Name: name, Dir: was}
		}
		if v.kind == "data" {
			reused = true
		}
	}
	return reused, nil
}

// Create makes and starts a den. adopt allows reusing data of another directory.
func (m *Manager) Create(ctx context.Context, name string, s Spec, adopt bool) (reused bool, err error) {
	if err := CheckName(name); err != nil {
		return false, err
	}
	if s.Image == "" {
		if err := m.EnsureImage(ctx); err != nil {
			return false, err
		}
	}
	if err := m.ensureNetwork(ctx); err != nil {
		return false, err
	}
	if err := m.notCopying(ctx, name); err != nil {
		return false, err
	}
	reused, err = m.ensureVolumes(ctx, name, s, adopt)
	if err != nil {
		return false, err
	}
	return reused, m.run(ctx, name, s)
}

// run makes the den's container, starts it and waits until it is usable.
func (m *Manager) run(ctx context.Context, name string, s Spec) error {
	args, labels, err := CreateArgs(name, s, m.imageFor(s), m.Version)
	if err != nil {
		return err
	}
	id, err := m.create(ctx, args, labels, api.EnvToken+"="+s.Token)
	if err != nil {
		if strings.Contains(err.Error(), "is already in use by container") {
			err = errors.New("another process has just created it; try again")
		}
		return fmt.Errorf("cannot create den %q: %w", name, err)
	}
	if err := m.Engine.Start(ctx, id); err != nil {
		_ = m.Engine.Remove(context.WithoutCancel(ctx), id)
		return fmt.Errorf("cannot start den %q: %w", name, err)
	}
	return m.WaitReady(ctx, name)
}

// create makes a container and returns its id. That takes a moment only. It is not
// interrupted, because the container it leaves would hold the name and nobody would
// know its id.
func (m *Manager) create(ctx context.Context, args []string, stdin string, env ...string) (id string, err error) {
	cmd := m.command(context.WithoutCancel(ctx), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = strings.NewReader(stdin)
	return output(cmd)
}

// helper runs this image for a short task and returns what it printed. ready is
// called when the container exists but does not run yet.
func (m *Manager) helper(ctx context.Context, args []string, ready func() error) (string, error) {
	id, err := m.create(ctx, append([]string{"create", "--rm", "--pull=never", "--network", "none"}, args...), "")
	if err != nil {
		return "", err
	}
	defer func() { _ = m.Engine.Remove(context.WithoutCancel(ctx), id) }()
	if err := ready(); err != nil {
		return "", err
	}
	out, err := m.docker(ctx, false, "start", "--attach", id)
	if ctx.Err() != nil {
		err = errors.New("interrupted")
	}
	return out, err
}

// Stacks reads which Compose stacks a den has, whether it runs, is stopped or is
// removed.
func (m *Manager) Stacks(ctx context.Context, name string) (s api.Stacks, err error) {
	if err := m.EnsureImage(ctx); err != nil {
		return s, err
	}
	out, err := m.helper(ctx, []string{"--volume", DataVolume(name) + ":/src:ro", m.Image(), "_stacks"}, func() error { return nil })
	if err == nil {
		err = json.Unmarshal([]byte(out), &s)
	}
	if err != nil {
		err = fmt.Errorf("cannot read the data of den %q: %w", name, err)
	}
	return s, err
}

// WaitReady waits until the den's Docker daemon answers.
func (m *Manager) WaitReady(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	c := Container(name)
	first := -1
	for {
		st, restarts, err := m.Engine.State(ctx, c)
		if err != nil {
			return err
		}
		if first < 0 {
			first = restarts
		}
		if st.Running && st.Status == "running" {
			if log, err := m.Engine.Logs(ctx, c, 50, unixTime(st.StartedAt)); err == nil && strings.Contains(log, api.ReadyLine) {
				return nil
			}
		}
		if restarts > first+1 || (!st.Running && st.Status == "exited") {
			log, _ := m.Engine.Logs(ctx, c, 15, "")
			return fmt.Errorf("den %q does not start:\n%s", name, strings.TrimSpace(log))
		}
		select {
		case <-ctx.Done():
			log, _ := m.Engine.Logs(context.Background(), c, 15, "")
			return fmt.Errorf("den %q was not ready after 2 minutes:\n%s", name, strings.TrimSpace(log))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func unixTime(rfc string) string {
	t, err := time.Parse(time.RFC3339Nano, rfc)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

// Start starts a stopped den and waits for it.
func (m *Manager) Start(ctx context.Context, d Den) error {
	if err := m.notCopying(ctx, d.Name); err != nil {
		return err
	}
	if d.State != "running" {
		if err := m.Engine.Start(ctx, d.ID); err != nil {
			return fmt.Errorf("cannot start den %q: %w", d.Name, err)
		}
	}
	return m.WaitReady(ctx, d.Name)
}

// Stop shuts a den down, giving its databases time to finish.
func (m *Manager) Stop(ctx context.Context, d Den) error {
	before, _, err := m.Engine.State(ctx, d.ID)
	if err != nil || !before.Running {
		return err
	}
	if err := m.Engine.Stop(ctx, d.ID, StopGrace); err != nil {
		return err
	}
	const killed = 137
	if st, _, err := m.Engine.State(ctx, d.ID); err == nil && st.ExitCode == killed && before.Status == "running" {
		m.Log("warning: den %s did not finish within %s and was killed; its databases may need a recovery on the next start", d.Name, StopGrace)
	}
	return nil
}

// Remove deletes the container and keeps both volumes.
func (m *Manager) Remove(ctx context.Context, d Den) error {
	if err := m.Stop(ctx, d); err != nil {
		return err
	}
	return m.Engine.Remove(ctx, d.ID)
}

// removeHelpers deletes containers that an interrupted copy or upgrade left. They
// would keep the volumes in use.
func (m *Manager) removeHelpers(ctx context.Context, name string) error {
	for c, label := range map[string]string{previous(name): api.LabelDen, copier(name): api.LabelCopying} {
		value, err := m.Engine.Label(ctx, c, label)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err == nil && value == "" {
			err = fmt.Errorf("container %q was not created by stackden", c)
		}
		if err == nil {
			err = m.Engine.Remove(ctx, c)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Purge deletes the volumes of a den whose container is already gone.
func (m *Manager) Purge(ctx context.Context, name string) error {
	if err := m.removeHelpers(ctx, name); err != nil {
		return err
	}
	// The data goes last. As long as it is there, an interrupted purge can be repeated.
	for _, v := range []string{HomeVolume(name), DataVolume(name)} {
		vol, err := m.Engine.Volume(ctx, v)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if vol.Labels[api.LabelDen] != name {
			return fmt.Errorf("volume %q was not created by stackden; leaving it alone", v)
		}
		if err := m.Engine.RemoveVolume(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// Recreate replaces the container, for example after an image update or a change
// of its settings. Data and home stay. If the new container does not work, the old
// one comes back.
func (m *Manager) Recreate(ctx context.Context, d Den, s Spec) error {
	if s.Image == "" {
		if err := m.EnsureImage(ctx); err != nil {
			return err
		}
	} else if _, err := m.Engine.ImageID(ctx, s.Image); err != nil {
		return fmt.Errorf("image %s: %w", s.Image, err)
	}
	if err := m.notCopying(ctx, d.Name); err != nil {
		return err
	}
	if err := m.removeHelpers(ctx, d.Name); err != nil {
		return err
	}
	always := context.WithoutCancel(ctx)
	err := m.Stop(ctx, d)
	if err == nil {
		if err = m.Engine.Rename(always, d.ID, previous(d.Name)); err == nil {
			if err = m.run(ctx, d.Name, s); err == nil {
				return m.Engine.Remove(always, d.ID)
			}
			if fresh, lerr := m.Engine.Label(always, Container(d.Name), api.LabelDen); lerr == nil && fresh == d.Name {
				_ = m.Engine.Remove(always, Container(d.Name))
			}
			if rerr := m.Engine.Rename(always, d.ID, Container(d.Name)); rerr != nil {
				return errors.Join(err, rerr)
			}
		}
	}
	if d.State == "running" {
		m.Log("bringing the den back as it was")
		// An interrupted stop may still be going on.
		if serr := errors.Join(m.Stop(always, d), m.Engine.Start(always, d.ID), m.WaitReady(always, d.Name)); serr != nil {
			return errors.Join(err, serr)
		}
	}
	return err
}

func (m *Manager) notCopying(ctx context.Context, name string) error {
	cs, err := m.Engine.Containers(ctx, api.LabelCopying+"="+name)
	if err != nil {
		return err
	}
	for _, c := range cs {
		// A copy that was killed can leave a container that never started.
		if c.State != "created" || time.Since(time.Unix(c.Created, 0)) < time.Minute {
			return fmt.Errorf("the data of den %q is being copied; try again when the copy is done", name)
		}
		if err := m.Engine.Remove(ctx, c.ID); err != nil {
			return err
		}
	}
	return nil
}

// CopyData fills the data volume of a new den with a copy of a stopped den's data.
func (m *Manager) CopyData(ctx context.Context, src Den, name string, s Spec) error {
	if err := CheckName(name); err != nil {
		return err
	}
	stopped := func() error {
		st, _, err := m.Engine.State(ctx, src.ID)
		if err == nil && st.Running {
			err = fmt.Errorf("den %q is running", src.Name)
		}
		return err
	}
	if err := stopped(); err != nil {
		return err
	}
	if _, err := m.Engine.Volume(ctx, DataVolume(name)); err == nil {
		return fmt.Errorf("den %q already has data; remove it first with `stackden rm %s --purge`", name, name)
	}
	if err := m.EnsureImage(ctx); err != nil {
		return err
	}
	if _, err := m.ensureVolumes(ctx, name, s, false); err != nil {
		return err
	}
	m.Log("copying the data of %s to %s", src.Name, name)
	// Docker's layer metadata lives in trusted.* attributes, which cp can only
	// see and keep with CAP_SYS_ADMIN.
	// The source is looked at again, because it can have been started from the
	// dashboard. As soon as the copy container exists, it cannot, see notCopying.
	_, err := m.helper(ctx, []string{"--name", copier(name), "--label", api.LabelCopying + "=" + src.Name, "--cap-add", "SYS_ADMIN",
		"--volume", DataVolume(src.Name) + ":/src:ro", "--volume", DataVolume(name) + ":/dst", m.Image(), "_copy"}, stopped)
	if err == nil {
		return nil
	}
	if perr := m.Purge(context.WithoutCancel(ctx), name); perr != nil {
		err = errors.Join(err, perr)
	}
	return fmt.Errorf("copying failed: %w", err)
}
