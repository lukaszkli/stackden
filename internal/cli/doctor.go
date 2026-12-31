package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lukaszkli/stackden/internal/dash"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/engine"
)

// lowDisk is when a full disk becomes a matter of days, or of one image build.
const lowDisk = 10 << 30

func isWSL() bool {
	raw, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.Contains(strings.ToLower(string(raw)), "microsoft")
}

// windowsDrive returns a folder on the Windows drive that holds the WSL disk.
func windowsDrive() string {
	if !isWSL() {
		return ""
	}
	for _, p := range []string{"/mnt/c/Users/Public", "/mnt/c"} {
		if !missing(p) {
			return p
		}
	}
	return ""
}

// unsupported names the reason why dens cannot work with this Docker, if any.
func unsupported(i engine.Info) string {
	switch {
	case strings.Contains(i.OperatingSystem, "Docker Desktop"):
		return "Docker Desktop is not supported; stackden needs Docker Engine, on Linux or inside WSL"
	case i.CgroupVersion != "" && i.CgroupVersion != "2":
		return "this machine uses cgroup v1; stackden needs cgroup v2"
	}
	for _, o := range i.SecurityOptions {
		if strings.Contains(o, "name=rootless") {
			return "rootless Docker cannot run dens, because they need privileged containers"
		}
		if strings.Contains(o, "name=userns") {
			return "this Docker daemon remaps user ids (userns-remap), which rules out privileged containers"
		}
	}
	return ""
}

func warnDisk() {
	for _, d := range disks("") {
		if d.free < lowDisk {
			note("warning: only %s free on the %s", bytesText(d.free), d.name)
		}
	}
}

type diskSpace struct {
	name string
	free uint64
}

func disks(dockerRoot string) []diskSpace {
	var out []diskSpace
	if dockerRoot == "" || missing(dockerRoot) {
		dockerRoot = "/"
	}
	if d := dash.DiskAt("Linux disk", dockerRoot); d != nil {
		out = append(out, diskSpace{d.Name, d.Free})
	}
	if p := windowsDrive(); p != "" {
		if d := dash.DiskAt("Windows drive", p); d != nil {
			out = append(out, diskSpace{d.Name, d.Free})
		}
	}
	return out
}

func sysctl(name string) int {
	raw, err := os.ReadFile(filepath.Join("/proc/sys", strings.ReplaceAll(name, ".", "/")))
	if err != nil {
		return -1
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return -1
	}
	return n
}

func (a *app) doctor(args []string) error {
	if _, err := parse(flags("doctor", "Check whether this machine can run dens, and what might cause trouble soon."), args, 0); err != nil {
		return err
	}
	bad := false
	line := func(mark, format string, args ...any) { fmt.Printf("%-5s %s\n", mark, fmt.Sprintf(format, args...)) }
	fail := func(format string, args ...any) { bad = true; line("FAIL", format, args...) }

	root := ""
	if err := a.connect(); err != nil {
		fail("%v", err)
		var p problem
		if errors.As(err, &p) && p.try != "" {
			line("", "try: %s", p.try)
		}
	} else if info, err := a.engine.Info(a.ctx); err != nil {
		fail("%v", err)
	} else {
		root = info.DockerRootDir
		if why := unsupported(info); why != "" {
			fail("%s", why)
		} else {
			line("ok", "Docker Engine %s, cgroup v%s", info.ServerVersion, info.CgroupVersion)
		}
		if _, err := a.engine.ImageID(a.ctx, a.m.Image()); err == nil {
			line("ok", "den image %s", a.m.Image())
		} else {
			line("note", "den image %s is not here yet; the first `stackden up` gets it", a.m.Image())
		}
		if d, _, err := a.findDash(); err == nil {
			if _, err := d.state(a.ctx); err != nil {
				fail("the dashboard at %s does not answer: %v", d.url(), err)
			} else {
				line("ok", "dashboard at %s", d.url())
			}
		} else {
			line("note", "the dashboard is not running; `stackden up` starts it")
		}
		if dens, err := den.List(a.ctx, a.engine); err == nil {
			for _, d := range dens {
				switch {
				case d.State == "restarting":
					fail("den %s keeps restarting; see `stackden logs --den %s`", d.Name, d.Name)
				case missing(d.Spec.Dir):
					line("warn", "den %s belongs to %s, which is gone", d.Name, d.Spec.Dir)
				}
			}
		}
	}
	if _, err := exec.LookPath("docker"); err != nil {
		fail("the docker command is not on your PATH")
	}
	for _, d := range disks(root) {
		if d.free < lowDisk {
			line("warn", "only %s free on the %s; `stackden gc --all` may help", bytesText(d.free), d.name)
			if d.name == "Windows drive" {
				line("", "WSL crashes when this drive is full")
			}
		} else {
			line("ok", "%s free on the %s", bytesText(d.free), d.name)
		}
	}
	// Every den runs its own dockerd, containerd and init systems, and all of them
	// share these per-user limits. Running out looks like "too many open files".
	for _, l := range []struct {
		name string
		want int
	}{{"fs.inotify.max_user_instances", 512}, {"fs.inotify.max_user_watches", 65536}} {
		if n := sysctl(l.name); n >= 0 && n < l.want {
			line("warn", "%s is %d, which is low for several dens", l.name, n)
			line("", "try: echo %s=%d | sudo tee -a /etc/sysctl.d/60-stackden.conf && sudo sysctl --system", l.name, l.want)
		} else if n >= 0 {
			line("ok", "%s is %d", l.name, n)
		}
	}
	line("ok", "Claude Code plugin %s, skill for other agents %s", installed(claudeInstalled()), installed(!missing(sharedSkill())))
	if bad {
		return exitStatus(exitError)
	}
	return nil
}
