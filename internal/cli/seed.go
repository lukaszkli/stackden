package cli

import (
	"encoding/json"
	"os/exec"
	"strings"

	"github.com/lukaszkli/stackden/internal/den"
)

// seed gives a den the images its stack needs and this machine's own Docker
// already has. That saves the download, and works for images from a registry the
// den is not logged in to. It is only a shortcut: `up` pulls what is missing and
// reports what is wrong with the compose file.
func (a *app) seed(d den.Den) {
	raw, err := a.dockerFor(a.ctx, execArgs(d, d.Spec.Dir, nil, nil, []string{"docker", "compose", "config", "--format", "json"})...).Output()
	if err != nil {
		return
	}
	have, err := a.dockerFor(a.ctx, "exec", d.ID, "docker", "images", "--format", "{{.Repository}}:{{.Tag}}").Output()
	if err != nil {
		return
	}
	for _, ref := range missingImages(raw, string(have)) {
		if _, err := a.engine.ImageID(a.ctx, ref); err != nil {
			continue
		}
		note("copying image %s from this machine's Docker", ref)
		if err := a.copyImage(ref, d); a.ctx.Err() != nil {
			return
		} else if err != nil {
			note("warning: that did not work (%v); it will be downloaded", err)
		}
	}
}

// missingImages lists the images of a resolved compose file that a den lacks.
// Images the stack builds itself are left out: the host may have an old build
// under the same name.
func missingImages(compose []byte, have string) []string {
	var cfg struct {
		Services map[string]struct {
			Image string          `json:"image"`
			Build json.RawMessage `json:"build"`
		} `json:"services"`
	}
	if json.Unmarshal(compose, &cfg) != nil {
		return nil
	}
	seen := map[string]bool{}
	for _, ref := range strings.Fields(have) {
		seen[ref] = true
	}
	var out []string
	for _, s := range cfg.Services {
		ref := shortRef(s.Image)
		if s.Image == "" || s.Build != nil || strings.Contains(ref, "@") || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

// shortRef writes an image name the way `docker images` does.
func shortRef(ref string) string {
	ref = strings.TrimPrefix(strings.TrimPrefix(ref, "docker.io/"), "library/")
	if !strings.Contains(ref, "@") && !strings.Contains(ref[strings.LastIndex(ref, "/")+1:], ":") {
		ref += ":latest"
	}
	return ref
}

func (a *app) copyImage(ref string, d den.Den) error {
	save, load := a.dockerFor(a.ctx, "save", ref), a.dockerFor(a.ctx, "exec", "--interactive", d.ID, "docker", "load", "--quiet")
	pipe, err := save.StdoutPipe()
	if err != nil {
		return err
	}
	load.Stdin = pipe
	for _, cmd := range []*exec.Cmd{save, load} {
		if err := cmd.Start(); err != nil {
			return err
		}
	}
	loadErr := load.Wait()
	if err := save.Wait(); err != nil {
		return err
	}
	return loadErr
}
