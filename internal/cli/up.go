package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/gitinfo"
)

const defaultUp = "docker compose up -d"

const upHelp = `Create the den of a project if there is none, start it, bring the stack up and
print the URLs. Safe to repeat: it is also how you apply a changed compose file.

The stack comes up with ` + "`" + defaultUp + "`" + `, or with the "up" command of the
project's stackden.toml. Data of a den that was removed earlier is used again.`

func (a *app) up(args []string) error {
	f := flags("up [DIR] [flags]", upHelp)
	name := f.String("name", "", "name of a new den (default: the directory's name)")
	from := f.String("from", "", "fill a new den with a copy of this den's databases, images and caches")
	pause := f.Bool("pause-source", false, "with --from: stop the source den during the copy if it is running")
	adopt := f.Bool("adopt", false, "take over the den or kept data of a project that was moved here")
	memory := f.String("memory", "", "memory limit of a new den, for example 8g")
	gpu := f.Bool("gpu", false, "give a new den access to the GPU")
	empty := f.Bool("no-stack", false, "do not bring the stack up")
	asJSON := f.Bool("json", false, "print the result as JSON")
	pos, err := parse(f, args, 1)
	if err != nil {
		return err
	}
	if inDen() {
		other := len(pos) > 0
		f.Visit(func(fl *flag.Flag) { other = other || fl.Name != "json" && fl.Name != "no-stack" })
		if other {
			return problem{msg: "inside a den, `stackden up` only takes --json and --no-stack", code: exitUsage}
		}
		return upInside(*empty, *asJSON)
	}
	if *memory != "" && !config.ValidMemory(*memory) {
		return problem{msg: "--memory must look like 8g or 512m", code: exitUsage}
	}
	dir, err := workingDir()
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		if dir, err = realDir(pos[0]); err != nil {
			return err
		}
	}

	dens, d, dir, unlock, err := a.claim(dir)
	if err != nil {
		return err
	}
	defer unlock()
	exists := d.Name != ""
	if exists && (*name != "" && *name != d.Name || *from != "" || *memory != "" && *memory != d.Spec.Memory || *gpu && !d.Spec.GPU) {
		return problem{msg: fmt.Sprintf("this project already has the den %q, and --name, --from, --memory and --gpu only apply to a new one", d.Name),
			try: "stackden up, or `stackden upgrade --memory 8g` to change the limits", code: exitUsage}
	}
	cfg, err := a.config(dir)
	if err != nil {
		return err
	}
	if err := copyIgnored(dir, cfg.Copy); err != nil {
		return err
	}

	if exists {
		if d.State == "running" && a.replaced(d) {
			note("%s was replaced while den %s was running; restarting the den to pick up the new one", dir, d.Name)
			if err := a.m.Stop(a.ctx, d); err != nil {
				return err
			}
			d.State = "exited"
		}
		if d.State != "running" {
			note("starting den %s", d.Name)
		}
		if err := a.m.Start(a.ctx, d); err != nil {
			return err
		}
	} else if d, err = a.create(dens, dir, cfg, newDen{*name, *from, *memory, *pause, *adopt, *gpu}); err != nil {
		return err
	}

	board, err := a.ensureDash()
	if err != nil {
		note("warning: %v", err)
	}
	if err := a.setup(d, cfg); err != nil {
		return err
	}
	if !*empty {
		if err := a.stack(d, cfg); err != nil {
			return err
		}
	}
	unlock()
	if board.port != 0 {
		if err := board.call(a.ctx, "POST", "/api/claim", map[string]string{"den": d.Name}, nil); err != nil {
			note("warning: %v", err)
		}
	}
	v, err := a.settle(d.Name, time.Minute)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(v)
	}
	v.print(os.Stdout)
	if v.Dashboard != "" {
		fmt.Printf("\nDashboard: %s\n", v.Dashboard)
	}
	a.suggestAgent()
	return nil
}

// claim finds the den a directory belongs to, or the directory a new den is for.
// Until unlock, no other stackden process changes that den: several agents in one
// project tend to run `stackden up` at the same moment.
func (a *app) claim(from string) (dens []den.Den, d den.Den, dir string, unlock func(), err error) {
	locked := ""
	for {
		if dens, err = den.List(a.ctx, a.engine); err != nil {
			break
		}
		var ok bool
		if d, ok = den.ForDir(dens, from); !ok {
			dir = projectDir(from)
			d, ok = den.ForDir(dens, dir)
		}
		if ok {
			dir = d.Spec.Dir
		}
		if dir == locked {
			return dens, d, dir, unlock, nil
		}
		if unlock != nil {
			unlock()
		}
		// Look again with the lock: the den may be new, or gone.
		if unlock, err = a.lock(dir); err != nil {
			return nil, d, "", nil, err
		}
		locked = dir
	}
	if unlock != nil {
		unlock()
	}
	return nil, d, "", nil, err
}

// lock makes stackden processes that change the den of dir take turns.
func (a *app) lock(dir string) (unlock func(), err error) {
	sum := sha256.Sum256([]byte(dir))
	return config.Lock(a.ctx, hex.EncodeToString(sum[:8]), func() {
		note("waiting for another stackden command that works on %s", dir)
	})
}

// replaced reports whether the project directory is no longer the one a running
// den has mounted, for example after it was deleted and cloned again.
func (a *app) replaced(d den.Den) bool {
	var in api.Inside
	return a.inspect(d, &in) == nil && in.DirID != "" && in.DirID != api.DirID(d.Spec.Dir)
}

func realDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(real); err != nil || !st.IsDir() {
		return "", problem{msg: fmt.Sprintf("%s is not a directory", p), code: exitUsage}
	}
	return real, nil
}

// config loads the project file and makes sure the user approved it.
func (a *app) config(dir string) (config.Config, error) {
	cfg, err := config.Load(dir)
	if err != nil {
		return cfg, err
	}
	key := approvalKey(dir)
	if cfg.Trusted(key) {
		return cfg, nil
	}
	if !interactive() {
		try := "stackden trust --yes"
		if wd, err := workingDir(); err != nil || projectDir(wd) != dir {
			try = "cd " + quote(dir) + " && " + try
		}
		return cfg, problem{msg: fmt.Sprintf("%s contains commands nobody has approved yet:\n%sIf you are an agent, show them to the user and ask before approving.", cfg.Path, cfg.Describe()), try: try}
	}
	note("%s wants to run:\n%s", cfg.Path, cfg.Describe())
	if !confirm("Allow this for the project? It asks again when the file changes.") {
		return cfg, errors.New("not approved")
	}
	return cfg, cfg.Trust(key)
}

// mainCheckout is where a directory of a linked worktree is in the main checkout.
// Other directories are their own.
func mainCheckout(dir string) string {
	if r, ok := gitinfo.Find(dir); ok {
		if rel, err := filepath.Rel(r.Dir, dir); err == nil {
			return filepath.Join(r.MainDir(), rel)
		}
	}
	return dir
}

// approvalKey identifies a project: all worktrees of a repository share their
// approvals, also those of a bare repository, which has no main checkout.
func approvalKey(dir string) string {
	if r, ok := gitinfo.Find(dir); ok && r.Worktree && r.MainDir() == r.Dir {
		if rel, err := filepath.Rel(r.Dir, dir); err == nil {
			return filepath.Join(r.CommonDir, rel)
		}
	}
	return mainCheckout(dir)
}

type newDen struct {
	name, from, memory string
	pause, adopt, gpu  bool
}

// create makes a den for dir. The caller has checked that there is none.
func (a *app) create(dens []den.Den, dir string, cfg config.Config, o newDen) (den.Den, error) {
	info, err := a.engine.Info(a.ctx)
	if err != nil {
		return den.Den{}, err
	}
	if p := unsupported(info); p != "" {
		return den.Den{}, problem{msg: p, try: "stackden doctor"}
	}
	if den.ExposesHome(dir) {
		return den.Den{}, problem{msg: "refusing to create a den for " + dir + ", because the den could change everything in your home directory",
			try: "cd into a project first"}
	}
	left, err := a.leftovers(dens)
	if err != nil {
		return den.Den{}, err
	}
	repo, isRepo := gitinfo.Find(dir)
	name := o.name
	switch {
	case name != "":
	case o.adopt:
		name = usualName(dir, repo)
	default:
		name = pickName(dens, left, dir, repo)
		if o.from == "" {
			if err := checkMoved(dens, left, name, usualName(dir, repo)); err != nil {
				return den.Den{}, err
			}
		}
	}
	if err := den.CheckName(name); err != nil {
		return den.Den{}, problem{msg: err.Error(), code: exitUsage}
	}
	// The data to use again, if any: from a removed den, or from one whose project
	// has moved here.
	data, reuse := keptData(left, name)
	kept := config.Remembered()[name]
	old, taken := den.ByName(dens, name)
	if taken {
		if !o.adopt || !missing(old.Spec.Dir) {
			return den.Den{}, problem{msg: fmt.Sprintf("the name %q is taken by the den of %s", name, old.Spec.Dir), try: "stackden up --name OTHER"}
		}
		data, reuse = den.Leftover{Name: name, Dir: old.Spec.Dir, Project: old.Spec.ComposeProject()}, true
		kept = config.Kept{Memory: old.Spec.Memory, GPU: old.Spec.GPU}
	}
	if !reuse {
		kept = config.Kept{}
	}
	if o.adopt && !reuse {
		return den.Den{}, problem{msg: fmt.Sprintf("there is no den and no kept data named %q to adopt", name), try: "stackden ls", code: exitNoDen}
	}
	if reuse && o.from != "" {
		return den.Den{}, problem{msg: fmt.Sprintf("den %q already has data, so nothing can be copied into it", name),
			try: fmt.Sprintf("another --name, or `stackden rm --purge %s` to delete that data", name)}
	}
	if reuse && data.Dir != dir && !o.adopt {
		return den.Den{}, problem{msg: den.ErrOtherDir{Name: name, Dir: data.Dir}.Error(), try: "stackden up --name OTHER, or --adopt if you moved the project"}
	}

	spec := den.Spec{Dir: dir, Memory: cmp.Or(o.memory, cfg.Memory, kept.Memory), GPU: cfg.GPU || o.gpu || kept.GPU, Image: cfg.Image,
		UID: os.Getuid(), GID: os.Getgid(), Token: den.NewToken(),
		GitName: gitConfig(dir, "user.name"), GitEmail: gitConfig(dir, "user.email")}
	if spec.Image != "" {
		if err := a.pullCustom(spec.Image); err != nil {
			return den.Den{}, err
		}
	}
	// Compose names volumes after the directory. Kept data, a copy of another den,
	// and a worktree that may get a copy later must be found under the old name.
	project := ""
	if isRepo && repo.Worktree {
		project = config.ProjectName(mainCheckout(dir))
	}
	if reuse {
		project = data.Project
	}
	warnDisk()
	if o.from != "" {
		src, ok := den.ByName(dens, o.from)
		if !ok {
			return den.Den{}, problem{msg: fmt.Sprintf("there is no den named %q", o.from), try: "stackden ls", code: exitNoDen}
		}
		spec.Project = projectFor(dir, src.Spec.ComposeProject())
		if err := a.copyFrom(src, name, spec, o.pause); err != nil {
			return den.Den{}, err
		}
	} else {
		spec.Project = projectFor(dir, project)
	}
	if taken {
		if err := a.m.Remove(a.ctx, old); err != nil {
			return den.Den{}, err
		}
	}
	note("creating den %s", name)
	if _, err := a.m.Create(a.ctx, name, spec, reuse); err != nil {
		return den.Den{}, err
	}
	if reuse {
		note("using the data kept from the earlier den %s", name)
	}
	a.remember(name, spec)
	return a.find(name)
}

// projectFor returns the project name to set for a stack in dir so that it finds
// the volumes of project want, or "" when Compose gets there by itself.
func projectFor(dir, want string) string {
	if want == config.ProjectName(dir) || config.NamesProject(dir) {
		return ""
	}
	return want
}

func (a *app) remember(name string, s den.Spec) {
	if err := config.Remember(name, config.Kept{Dir: s.Dir, Memory: s.Memory, GPU: s.GPU}); err != nil {
		note("warning: cannot save the settings of den %s: %v", name, err)
	}
}

// leftovers lists kept data with the directory it was last used in.
func (a *app) leftovers(dens []den.Den) ([]den.Leftover, error) {
	left, err := den.Leftovers(a.ctx, a.engine, dens)
	seen := config.Remembered()
	for i := range left {
		if k, ok := seen[left[i].Name]; ok {
			left[i].Dir = k.Dir
		}
	}
	return left, err
}

func keptData(left []den.Leftover, name string) (den.Leftover, bool) {
	for _, l := range left {
		if l.Name == name {
			return l, true
		}
	}
	return den.Leftover{}, false
}

// checkMoved looks for dens whose directory is gone. A project that was moved
// would otherwise get a new den, and its databases would seem to be lost.
func checkMoved(dens []den.Den, left []den.Leftover, name, usual string) error {
	if _, ok := keptData(left, name); ok {
		return nil // found by its directory
	}
	for _, d := range dens {
		left = append(left, den.Leftover{Name: d.Name, Dir: d.Spec.Dir})
	}
	var gone []string
	for _, l := range left {
		if !missing(l.Dir) {
			continue
		}
		if l.Name == usual {
			return problem{msg: fmt.Sprintf("den %q belongs to %s, which no longer exists. If you moved the project, the den can move along with its databases", l.Name, l.Dir),
				try: fmt.Sprintf("stackden up --name %s --adopt, or `stackden up --name OTHER` for a new den", l.Name)}
		}
		gone = append(gone, l.Name)
	}
	if len(gone) > 0 {
		note("note: the directories of these dens are gone: %s. If one of them is this project under its old name, cancel and run: stackden up --name NAME --adopt", strings.Join(gone, ", "))
	}
	return nil
}

// pickName chooses the name of a new den: the one its kept data has, or one made
// from the directory.
func pickName(dens []den.Den, left []den.Leftover, dir string, repo gitinfo.Repo) string {
	taken := map[string]bool{}
	for _, d := range dens {
		taken[d.Name] = true
	}
	for _, l := range left {
		if l.Dir == dir {
			return l.Name
		}
		taken[l.Name] = true
	}
	if usual := usualName(dir, repo); !taken[usual] {
		return usual
	}
	return den.UniqueName(usualName(dir, repo), dir)
}

// usualName is the name of a project's den unless another den has it. Worktree
// folders often have generic names, so those get the project's name in front.
func usualName(dir string, repo gitinfo.Repo) string {
	if !repo.Worktree {
		return den.Slug(filepath.Base(dir))
	}
	base, main := den.Slug(filepath.Base(repo.Dir)), den.Slug(filepath.Base(repo.MainDir()))
	if strings.HasPrefix(base, main) {
		return base
	}
	return den.Slug(main + "-" + base)
}

func (a *app) pullCustom(ref string) error {
	if _, err := a.engine.ImageID(a.ctx, ref); err == nil {
		return nil
	}
	note("downloading %s", ref)
	cmd := a.docker("pull", ref)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("cannot download the image %s named in %s", ref, config.FileName)
	}
	return nil
}

// copyFrom fills the data volume of a new den. Whatever happens, a source den that
// was running runs again afterwards.
func (a *app) copyFrom(src den.Den, name string, spec den.Spec, pause bool) (err error) {
	// Several worktrees can start from one den at the same time.
	unlock, err := a.lock(src.Spec.Dir)
	if err != nil {
		return err
	}
	defer unlock()
	if src, err = a.find(src.Name); err != nil {
		return err
	}
	running := src.State == "running"
	if running {
		if !pause && interactive() {
			pause = confirm(fmt.Sprintf("Den %q is running. Stop it while its data is copied?", src.Name))
		}
		if !pause {
			return problem{msg: fmt.Sprintf("den %q is running, and its databases can only be copied while it is stopped", src.Name),
				try: fmt.Sprintf("stackden up --from %s --pause-source", src.Name), code: exitUsage}
		}
	}
	ctx, stop := signal.NotifyContext(a.ctx, os.Interrupt)
	defer stop()
	if running {
		had := a.runningContainers(src)
		defer func() {
			note("starting den %s again", src.Name)
			always := context.WithoutCancel(ctx)
			serr := a.m.Stop(always, src) // it may still be busy with an interrupted stop
			src.State = "exited"
			if serr = errors.Join(serr, a.m.Start(always, src)); serr == nil {
				a.startContainers(src, had)
			}
			err = errors.Join(err, serr)
		}()
		note("stopping den %s for the copy", src.Name)
		if err := a.m.Stop(ctx, src); err != nil {
			if ctx.Err() != nil {
				err = errors.New("interrupted")
			}
			return err
		}
	}
	return a.m.CopyData(ctx, src, name, spec)
}

// runningContainers and startContainers bring a stack back after its den was
// restarted. Only containers with a restart policy return on their own.
func (a *app) runningContainers(d den.Den) []string {
	out, err := a.docker("exec", d.ID, "docker", "ps", "--quiet", "--no-trunc").Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

func (a *app) startContainers(d den.Den, ids []string) {
	if len(ids) == 0 {
		return
	}
	if out, err := a.docker(append([]string{"exec", d.ID, "docker", "start"}, ids...)...).CombinedOutput(); err != nil {
		note("warning: not every container of %s came back: %s", d.Name, strings.TrimSpace(string(out)))
	}
}

// copyIgnored gives a linked worktree the files git does not carry over. The
// .env next to the compose file is always taken along, because without it a stack
// tends to start with wrong settings instead of failing.
func copyIgnored(dir string, extra []string) error {
	r, ok := gitinfo.Find(dir)
	if !ok || !r.Worktree {
		return nil
	}
	mainDir := mainCheckout(dir)
	if mainDir == dir || missing(mainDir) {
		return nil
	}
	from, err := os.OpenRoot(mainDir)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer to.Close()
	for _, p := range append([]string{".env"}, extra...) {
		p = filepath.Clean(p)
		if _, err := to.Lstat(p); err == nil {
			continue
		}
		if _, err := from.Lstat(p); err != nil {
			if p != ".env" {
				note("warning: %s, listed in %s, does not exist in %s", p, config.FileName, mainDir)
			}
			continue
		}
		if err := copyTree(from, to, p); err != nil {
			return fmt.Errorf("copying %s from the main checkout: %w", p, err)
		}
		note("copied %s from the main checkout", p)
		if _, err := to.Stat(p); err != nil {
			note("warning: %s is a link to something a den cannot see; replace it with a copy of the file", p)
		}
	}
	return nil
}

// copyTree copies a file or directory. It appears under its name when it is
// complete, so an interrupted copy is not taken for the real thing next time.
func copyTree(from, to *os.Root, p string) error {
	tmp := p + ".stackden-copy"
	if err := to.RemoveAll(tmp); err != nil {
		return err
	}
	if err := to.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := copyEntry(from, to, p, tmp); err != nil {
		_ = to.RemoveAll(tmp)
		return err
	}
	return to.Rename(tmp, p)
}

// copyEntry copies symbolic links as links. Following them could pull files from
// outside of the repository into it, and would break virtual environments.
func copyEntry(from, to *os.Root, src, dst string) error {
	info, err := from.Lstat(src)
	if err != nil {
		return err
	}
	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		target, err := from.Readlink(src)
		if err != nil {
			return err
		}
		return to.Symlink(target, dst)
	case mode.IsDir():
		if err := to.Mkdir(dst, mode.Perm()|0o700); err != nil {
			return err
		}
		dir, err := from.Open(src)
		if err != nil {
			return err
		}
		names, err := dir.Readdirnames(-1)
		dir.Close()
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := copyEntry(from, to, filepath.Join(src, n), filepath.Join(dst, n)); err != nil {
				return err
			}
		}
	case mode.IsRegular():
		in, err := from.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := to.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
	return nil
}

func (a *app) setup(d den.Den, cfg config.Config) error {
	if len(cfg.Setup) == 0 {
		return nil
	}
	args := append([]string{"exec", "--workdir", d.Spec.Dir, d.ID, "stackden", "_setup", cfg.Hash, "dev"}, cfg.Setup...)
	return a.quietly("the setup commands of "+config.FileName, a.docker(args...))
}

// stack brings the project's containers up.
func (a *app) stack(d den.Den, cfg config.Config) error {
	cmd := cfg.Up
	if cmd == "" {
		if config.ComposeFile(d.Spec.Dir) == "" {
			note("no compose file in %s, so there is no stack to start; run anything with `stackden exec`", d.Spec.Dir)
			return nil
		}
		cmd = defaultUp
	}
	if config.ComposeFile(d.Spec.Dir) != "" {
		a.seed(d)
	}
	note("running: %s", cmd)
	return a.quietly("`"+cmd+"`", a.docker(execArgs(d, d.Spec.Dir, nil, nil, []string{"bash", "-c", cmd})...))
}

// quietly shows live output to people. Agents and scripts pay for every line, so
// they only get the end of the output, and only when the command fails.
func (a *app) quietly(what string, cmd *exec.Cmd) error {
	var tail bytes.Buffer
	if isTerminal(os.Stderr) {
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	} else {
		cmd.Stdout, cmd.Stderr = &tail, &tail
	}
	err := a.wait(cmd)
	if err == nil {
		return nil
	}
	const keep = 40
	lines := strings.Split(strings.TrimRight(tail.String(), "\n"), "\n")
	if len(lines) > keep {
		lines = append([]string{fmt.Sprintf("(%d earlier lines left out)", len(lines)-keep)}, lines[len(lines)-keep:]...)
	}
	for _, l := range lines {
		// Progress bars redraw one line with carriage returns.
		fmt.Fprintln(os.Stderr, l[strings.LastIndex(strings.TrimRight(l, "\r"), "\r")+1:])
	}
	return fmt.Errorf("%s failed (%v)", what, err)
}

// upInside is `stackden up` typed inside a den: only the stack is left to do.
func upInside(empty, asJSON bool) error {
	dir := os.Getenv(api.EnvDir)
	cfg, err := config.Load(dir)
	if err != nil {
		return err
	}
	if !empty {
		line := cmp.Or(cfg.Up, defaultUp)
		note("running: %s", line)
		cmd := exec.Command("bash", "-c", line)
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("`%s` failed (%w)", line, err)
		}
	}
	v, err := insideView()
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(v)
	}
	v.print(os.Stdout)
	return nil
}

func gitConfig(dir, key string) string {
	out, err := exec.Command("git", "-C", dir, "config", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(st, null)
}

// interactive reports whether there is a person who can answer questions.
func interactive() bool { return isTerminal(os.Stdin) && isTerminal(os.Stderr) }

func confirm(question string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}
