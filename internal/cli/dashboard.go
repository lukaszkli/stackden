package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/dash"
	"github.com/lukaszkli/stackden/internal/engine"
)

const (
	defaultPort = 21000
	labelPort   = "stackden.port"
)

// dashboard is the running dashboard container, seen from the CLI.
type dashboard struct {
	port int
	http http.Client
}

func (d dashboard) url() string { return fmt.Sprintf("http://localhost:%d", d.port) }

// call sends one request to the dashboard's API.
func (d dashboard) call(ctx context.Context, method, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", d.port, path), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var e struct{ Error string }
		_ = json.NewDecoder(res.Body).Decode(&e)
		return fmt.Errorf("dashboard: %s", e.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (d dashboard) state(ctx context.Context) (api.State, error) {
	var st api.State
	err := d.call(ctx, "GET", "/api/state?fresh", nil, &st)
	return st, err
}

var errNoDash = errors.New("the dashboard is not running")

// findDash returns the running dashboard.
func (a *app) findDash() (dashboard, engine.Container, error) {
	cs, err := a.engine.Containers(a.ctx, api.LabelRole+"=dashboard")
	if err != nil {
		return dashboard{}, engine.Container{}, err
	}
	for _, c := range cs {
		port, err := strconv.Atoi(c.Labels[labelPort])
		if err != nil {
			continue
		}
		d := dashboard{port: port, http: http.Client{Timeout: 20 * time.Second}}
		if c.State != "running" {
			return d, c, errNoDash
		}
		return d, c, nil
	}
	return dashboard{}, engine.Container{}, errNoDash
}

// ensureDash starts the dashboard, or replaces one of another version.
func (a *app) ensureDash() (dashboard, error) {
	d, c, err := a.findDash()
	if err != nil && !errors.Is(err, errNoDash) {
		return d, err
	}
	image, ierr := a.engine.ImageID(a.ctx, a.m.Image())
	if err == nil && c.Labels[api.LabelVersion] == a.version && (ierr != nil || image == c.ImageID) {
		return d, nil
	}
	port := defaultPort
	if d.port != 0 {
		port = d.port
	}
	if v := os.Getenv("STACKDEN_PORT"); v != "" {
		if port, err = strconv.Atoi(v); err != nil || port < 1 || port > 65535 {
			return d, problem{msg: "STACKDEN_PORT must be a port number", code: exitUsage}
		}
	}
	if err := a.m.EnsureImage(a.ctx); err != nil {
		return d, err
	}
	if image, err = a.engine.ImageID(a.ctx, a.m.Image()); err != nil {
		return d, err
	}
	if c.ID != "" {
		if err := a.removeDash(c); err != nil {
			return d, err
		}
	}
	return a.runDash(port, image)
}

func (a *app) removeDash(c engine.Container) error {
	if err := a.engine.Stop(a.ctx, c.ID, 2*time.Second); err != nil && !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	return a.engine.Remove(a.ctx, c.ID)
}

func (a *app) runDash(port int, image string) (dashboard, error) {
	d := dashboard{port: port, http: http.Client{Timeout: 20 * time.Second}}
	if _, err := a.engine.Volume(a.ctx, api.Dashboard); errors.Is(err, engine.ErrNotFound) {
		if err := a.engine.CreateVolume(a.ctx, api.Dashboard, map[string]string{api.LabelRole: "dashboard-state"}); err != nil {
			return d, err
		}
	}
	args := []string{"run", "--detach", "--pull=never", "--name", api.Dashboard,
		"--network", "host", "--restart", "unless-stopped",
		"--read-only", "--cap-drop", "ALL", "--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges",
		"--log-opt", "max-size=5m", "--log-opt", "max-file=2",
		"--label", api.LabelRole + "=dashboard",
		"--label", api.LabelVersion + "=" + a.version,
		"--label", labelPort + "=" + strconv.Itoa(port),
		"--env", "STACKDEN_PORT=" + strconv.Itoa(port),
		"--env", "STACKDEN_UID=" + strconv.Itoa(os.Getuid()),
		"--env", "STACKDEN_IMAGE_ID=" + image,
		"--volume", a.engine.Socket + ":/var/run/docker.sock",
		"--volume", api.Dashboard + ":/state"}
	if p := windowsDrive(); p != "" {
		args = append(args, "--volume", p+":"+dash.WindowsMount+":ro")
	}
	out, err := a.docker(append(args, a.m.Image(), "_dash")...).CombinedOutput()
	if err != nil {
		return d, fmt.Errorf("cannot start the dashboard: %s", strings.TrimSpace(string(out)))
	}
	for range 75 {
		if _, err = d.state(a.ctx); err == nil {
			return d, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	log, _ := a.engine.Logs(a.ctx, api.Dashboard, 3, "")
	if strings.Contains(log, "address already in use") {
		_ = a.engine.Remove(a.ctx, api.Dashboard)
		return d, problem{msg: fmt.Sprintf("port %d for the dashboard is used by another program", port), try: "STACKDEN_PORT=21500 stackden dash"}
	}
	return d, fmt.Errorf("the dashboard does not answer: %v\n%s", err, strings.TrimSpace(log))
}

// docker prepares a docker command against the daemon stackden uses.
func (a *app) docker(args ...string) *exec.Cmd {
	return a.dockerFor(context.Background(), args...)
}

// dockerFor is docker for a command that ends with ctx.
func (a *app) dockerFor(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST=unix://"+a.engine.Socket)
	return cmd
}

func (a *app) dash(args []string) error {
	f := flags("dash [stop]", "Start the dashboard if needed and print its address. The dashboard also\nforwards ports from localhost into the dens; `dash stop` turns both off.")
	pos, err := parse(f, args, 1)
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		if pos[0] != "stop" {
			return problem{msg: fmt.Sprintf("unknown argument %q", pos[0]), try: "stackden dash --help", code: exitUsage}
		}
		_, c, err := a.findDash()
		if c.ID == "" {
			return err
		}
		return a.removeDash(c)
	}
	d, err := a.ensureDash()
	if err != nil {
		return err
	}
	fmt.Println(d.url())
	return nil
}

func (a *app) build(args []string) error {
	if _, err := parse(flags("build", "Build the den image on this machine instead of downloading it."), args, 0); err != nil {
		return err
	}
	if err := a.m.Build(a.ctx); err != nil {
		return err
	}
	fmt.Println(a.m.Image())
	return nil
}
