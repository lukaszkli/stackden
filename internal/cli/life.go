package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/den"
)

// pick returns the dens a lifecycle command applies to.
func (a *app) pick(names []string, all bool) ([]den.Den, error) {
	if all {
		return den.List(a.ctx, a.engine)
	}
	if len(names) == 0 {
		names = []string{""}
	}
	var out []den.Den
	for _, n := range names {
		d, err := a.find(n)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

const manyArgs = 100

// each changes several dens. A den that fails does not keep the others from their turn.
func (a *app) each(dens []den.Den, change func(den.Den) error) error {
	var errs []error
	for _, d := range dens {
		if a.ctx.Err() != nil {
			break
		}
		errs = append(errs, change(d))
	}
	return errors.Join(append(errs, context.Cause(a.ctx))...)
}

// locked runs a change of one den while no other stackden command works on it, and
// with the state it has then: between two dens, minutes can pass.
func (a *app) locked(d den.Den, change func(den.Den) error) error {
	unlock, err := a.lock(d.Spec.Dir)
	if err != nil {
		return err
	}
	defer unlock()
	if d, err = a.find(d.Name); err != nil {
		return err
	}
	return change(d)
}

func (a *app) start(args []string) error {
	f := flags("start [DEN...] [--all]", "Start a den. Containers with a restart policy come back with it; `stackden up`\nbrings back the whole stack.")
	all := f.Bool("all", false, "start every den")
	pos, err := parse(f, args, manyArgs)
	if err != nil {
		return err
	}
	dens, err := a.pick(pos, *all)
	if err != nil {
		return err
	}
	if err := a.each(dens, func(d den.Den) error {
		if err := a.locked(d, a.startOnly); err != nil {
			return err
		}
		fmt.Printf("%s is running\n", d.Name)
		return nil
	}); err != nil {
		return err
	}
	_, err = a.ensureDash()
	return err
}

// startOnly starts a den without looking after its project, which is up to `up`.
func (a *app) startOnly(d den.Den) error {
	h := home(d.Name, d.Spec.Dir)
	msg := ""
	switch {
	case h.Missing():
		return problem{msg: fmt.Sprintf("the directory of den %q is gone: %s", d.Name, h.Dir), try: "stackden up, in the project's new place"}
	case h.Away():
		msg = replaced(h).msg
	case d.State != "running" && d.BindsChanged():
		msg = fmt.Sprintf("the directories that den %q needs have changed", d.Name)
	}
	if msg != "" {
		return problem{msg: msg, try: "stackden up " + quote(d.Spec.Dir)}
	}
	if d.State == "running" {
		return a.m.Start(a.ctx, d) // it may not be ready yet
	}
	return a.startOwn(d)
}

func (a *app) stop(args []string) error {
	f := flags("stop [DEN...] [--all]", "Stop a den and free its memory. Databases get time to shut down properly, and\nnothing is deleted.")
	all := f.Bool("all", false, "stop every den")
	pos, err := parse(f, args, manyArgs)
	if err != nil {
		return err
	}
	dens, err := a.pick(pos, *all)
	if err != nil {
		return err
	}
	return a.each(dens, func(d den.Den) error {
		if d.State != "running" && d.State != "restarting" {
			return nil
		}
		a.warnJobs(d)
		if err := a.m.Stop(a.ctx, d); err != nil {
			return err
		}
		fmt.Printf("%s is stopped\n", d.Name)
		return nil
	})
}

func (a *app) remove(args []string) error {
	f := flags("rm [DEN...] [--purge]", "Remove a den. Its volumes (databases etc.), images and home directory are kept, and\nthe next `stackden up` in the same directory uses them again. Your project files are\nnever touched.")
	purge := f.Bool("purge", false, "also delete the den's volumes (databases etc.), images and home directory for good")
	yes := f.Bool("yes", false, "with --purge: do not ask")
	pos, err := parse(f, args, manyArgs)
	if err != nil {
		return err
	}
	dens, err := den.List(a.ctx, a.engine)
	if err != nil {
		return err
	}
	left, err := a.leftovers(dens)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		d, err := a.findOwn("")
		if err != nil {
			return err
		}
		pos = []string{d.Name}
	}
	// Check every name first, so that a typo in the last one changes nothing.
	for _, n := range pos {
		_, isLeft := keptData(left, n)
		if _, ok := den.ByName(dens, n); ok || *purge && isLeft {
			continue
		}
		p := problem{msg: fmt.Sprintf("there is no den named %q", n), try: "stackden ls", code: exitNoDen}
		if isLeft {
			p = problem{msg: fmt.Sprintf("den %q is already removed; only its data is left", n), try: "stackden rm --purge " + n}
		}
		return p
	}
	if *purge && !*yes {
		what := fmt.Sprintf("This deletes all volumes (databases etc.), images and the home directory of: %s.", strings.Join(pos, ", "))
		if !interactive() {
			return problem{msg: what + " It cannot be undone.", try: "ask the user, then repeat the command with --yes", code: exitUsage}
		}
		if !confirm(what + " It cannot be undone. Continue?") {
			return fmt.Errorf("nothing was deleted")
		}
	}
	var those []den.Den
	for _, n := range pos {
		d, ok := den.ByName(dens, n)
		if !ok {
			data, _ := keptData(left, n)
			d = den.Den{Name: n, Spec: den.Spec{Dir: data.Dir}}
		}
		those = append(those, d)
	}
	return a.each(those, func(d den.Den) error { return a.removeOne(d.Name, d.Spec.Dir, *purge) })
}

func (a *app) removeOne(name, dir string, purge bool) error {
	unlock, err := a.lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	dens, err := den.List(a.ctx, a.engine)
	if err != nil {
		return err
	}
	if d, ok := den.ByName(dens, name); ok {
		a.remember(name, d.Spec, false)
		a.warnJobs(d)
		if err := a.m.Remove(a.ctx, d); err != nil {
			return err
		}
	}
	if !purge {
		fmt.Printf("%s is removed; its data is kept\n", name)
		return nil
	}
	if err := a.m.Purge(a.ctx, name); err != nil {
		return err
	}
	if err := config.Forget(name); err != nil {
		return err
	}
	fmt.Printf("%s and its data are deleted\n", name)
	return nil
}

func (a *app) use(args []string) error {
	f := flags("use [DEN] [--release]", "Give a den the original port numbers on this machine, so that its web app is at\nlocalhost:3000 again. One den at a time has them. The den's other addresses keep\nworking.")
	release := f.Bool("release", false, "let no den have them")
	pos, err := parse(f, args, 1)
	if err != nil {
		return err
	}
	board, err := a.ensureDash()
	if err != nil {
		return err
	}
	if *release {
		return board.call(a.ctx, "POST", "/api/release", struct{}{}, nil)
	}
	d, err := a.running(first(pos))
	if err != nil {
		return err
	}
	if err := board.call(a.ctx, "POST", "/api/use", map[string]string{"den": d.Name}, nil); err != nil {
		return err
	}
	v, err := a.view(d.Name)
	if err != nil {
		return err
	}
	v.print(os.Stdout)
	return nil
}

func (a *app) upgrade(args []string) error {
	f := flags("upgrade [DEN...] [--all] [--memory 8g] [--gpu]", "Recreate a den with the current image, the current stackden.toml and new limits.\nVolumes (databases etc.), images and the home directory stay. Packages installed by\nhand with apt are lost; list them under \"setup\" in stackden.toml instead.")
	all := f.Bool("all", false, "upgrade every den")
	memory := f.String("memory", "", "new memory limit, for example 8g; \"none\" removes it")
	gpu := f.Bool("gpu", false, "give the den access to the GPU")
	force := f.Bool("force", false, "recreate the den even if nothing changed")
	pos, err := parse(f, args, manyArgs)
	if err != nil {
		return err
	}
	if *memory != "" && *memory != "none" && !config.ValidMemory(*memory) {
		return problem{msg: "--memory must look like 8g or 512m", code: exitUsage}
	}
	dens, err := a.pick(pos, *all)
	if err != nil {
		return err
	}
	if err := a.m.EnsureImage(a.ctx); err != nil {
		return err
	}
	current, err := a.engine.ImageID(a.ctx, a.m.Image())
	if err != nil {
		return err
	}
	err = a.each(dens, func(d den.Den) error {
		if h := home(d.Name, d.Spec.Dir); h.Missing() {
			note("%s: skipped, its directory %s is gone", d.Name, d.Spec.Dir)
			return nil
		} else if h.Away() {
			note("%s: skipped. %s", d.Name, replaced(h).msg)
			return nil
		}
		cfg, err := a.config(d.Spec.Dir)
		if err != nil {
			return err
		}
		if cfg.Image != "" {
			if err := a.pullCustom(cfg.Image); err != nil {
				return err
			}
		}
		return a.locked(d, func(d den.Den) error {
			spec := d.Spec
			spec.Image, spec.GPU = cfg.Image, spec.GPU || cfg.GPU || *gpu
			spec.Memory = strings.TrimPrefix(cmp.Or(*memory, cfg.Memory, spec.Memory), "none")
			if spec == d.Spec && (spec.Image != "" || d.ImageID == current) && !d.BindsChanged() && !*force {
				fmt.Printf("%s is up to date\n", d.Name)
				return nil
			}
			if err := a.recreate(d, spec, cfg); err != nil {
				return err
			}
			fmt.Printf("%s is upgraded\n", d.Name)
			return nil
		})
	})
	if err != nil {
		return err
	}
	_, err = a.ensureDash()
	return err
}

// recreate replaces a den's container and leaves it as it was: stopped, or
// running with the same containers.
func (a *app) recreate(d den.Den, spec den.Spec, cfg config.Config) error {
	// Ctrl-C must not leave the project without its den.
	defer a.holdInterrupt()()
	ctx := a.ctx
	var had []string
	if d.State == "running" {
		a.warnJobs(d)
		had = a.runningContainers(d)
	}
	if err := a.m.Recreate(ctx, d, spec); err != nil {
		a.startContainers(d, had) // the old one is back
		if ctx.Err() != nil {
			err = fmt.Errorf("interrupted (%w)", err)
		}
		return err
	}
	a.remember(d.Name, spec, true)
	fresh, err := a.find(d.Name)
	if err != nil {
		return err
	}
	serr := a.setup(fresh, cfg)
	if d.State != "running" {
		return errors.Join(serr, a.m.Stop(context.WithoutCancel(ctx), fresh))
	}
	a.startContainers(fresh, had)
	if serr != nil {
		return serr
	}
	_, err = a.settle(d.Name, time.Minute)
	return err
}

func (a *app) gc(args []string) error {
	f := flags("gc [DEN...] [--all]", "Free disk space in running dens: images without a tag and the build cache.\nContainers, volumes and tagged images stay.")
	all := f.Bool("all", false, "clean every running den, and den images of older stackden versions")
	pos, err := parse(f, args, manyArgs)
	if err != nil {
		return err
	}
	dens, err := a.pick(pos, *all)
	if err != nil {
		return err
	}
	for _, d := range dens {
		if d.State != "running" {
			if !*all {
				return problem{msg: fmt.Sprintf("den %q is stopped", d.Name), try: "stackden start " + d.Name, code: exitNotRunning}
			}
			continue
		}
		for _, what := range []string{"image", "builder"} {
			out, err := a.docker("exec", d.ID, "docker", what, "prune", "--force").Output()
			if err != nil {
				return fmt.Errorf("cleaning %s: %w", d.Name, err)
			}
			fmt.Printf("%s: %s: %s\n", d.Name, map[string]string{"image": "untagged images", "builder": "build cache"}[what], freed(string(out)))
		}
	}
	if *all {
		return a.oldImages(dens)
	}
	return nil
}

// freed picks the last line of a prune, "Total reclaimed space: 1.2GB".
func freed(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	_, size, ok := strings.Cut(lines[len(lines)-1], ":")
	if !ok {
		return "0B"
	}
	return strings.TrimSpace(size)
}

// oldImages removes den images that neither a den nor this version uses.
func (a *app) oldImages(dens []den.Den) error {
	out, err := a.docker("images", "--no-trunc", "--quiet", "--filter", "label="+api.LabelVersion).Output()
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, d := range dens {
		keep[d.ImageID] = true
	}
	if id, err := a.engine.ImageID(a.ctx, a.m.Image()); err == nil {
		keep[id] = true
	}
	if _, c, _ := a.findDash(); c.ImageID != "" {
		keep[c.ImageID] = true
	}
	for _, id := range strings.Fields(string(out)) {
		if keep[id] {
			continue
		}
		keep[id] = true // listed once per tag
		if msg, err := a.docker("image", "rm", id).CombinedOutput(); err != nil {
			note("warning: old image %s: %s", id[:19], strings.TrimSpace(string(msg)))
			continue
		}
		fmt.Printf("removed old image %s\n", id[:19])
	}
	return nil
}
