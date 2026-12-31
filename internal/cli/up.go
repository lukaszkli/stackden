package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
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
	adopt := f.Bool("adopt", false, "use the kept data of a den that had another directory")
	memory := f.String("memory", "", "memory limit of a new den, for example 8g")
	gpu := f.Bool("gpu", false, "give a new den access to the GPU")
	empty := f.Bool("no-stack", false, "do not bring the stack up")
	asJSON := f.Bool("json", false, "print the result as JSON")
	pos, err := parse(f, args, 1)
	if err != nil {
		return err
	}
	if inDen() {
		return upInside()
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

	dens, err := den.List(a.ctx, a.engine)
	if err != nil {
		return err
	}
	d, exists := den.ForDir(dens, dir)
	if !exists {
		dir = projectDir(dir)
		d, exists = den.ForDir(dens, dir)
	}
	if exists {
		dir = d.Spec.Dir
		if *name != "" && *name != d.Name || *from != "" || *memory != "" && *memory != d.Spec.Memory || *gpu && !d.Spec.GPU {
			return problem{msg: fmt.Sprintf("this project already has the den %q, and --name, --from, --memory and --gpu only apply to a new one", d.Name),
				try: "stackden up, or `stackden upgrade --memory 8g` to change the limits", code: exitUsage}
		}
	}
	cfg, err := a.config(dir)
	if err != nil {
		return err
	}
	if err := copyIgnored(dir, cfg.Copy); err != nil {
		return err
	}

	if exists {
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
	key := trustKey(dir)
	if cfg.Trusted(key) {
		return cfg, nil
	}
	if !interactive() {
		return cfg, problem{msg: fmt.Sprintf("%s contains commands nobody has approved yet:\n%sIf you are an agent, show them to the user and ask before approving.", cfg.Path, cfg.Describe()),
			try: "stackden trust --yes"}
	}
	note("%s wants to run:\n%s", cfg.Path, cfg.Describe())
	if !confirm("Allow this for the project? It asks again when the file changes.") {
		return cfg, errors.New("not approved")
	}
	return cfg, cfg.Trust(key)
}

// trustKey identifies a project: all worktrees of a repository share one approval.
func trustKey(dir string) string {
	if r, ok := gitinfo.Find(dir); ok {
		if rel, err := filepath.Rel(r.Dir, dir); err == nil {
			return filepath.Join(r.MainDir(), rel)
		}
	}
	return dir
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
	if home, err := os.UserHomeDir(); err == nil && (dir == home || dir == "/") {
		return den.Den{}, problem{msg: "refusing to create a den for " + dir + ", because the den could change everything in it",
			try: "cd into a project first"}
	}
	left, err := den.Leftovers(a.ctx, a.engine, dens)
	if err != nil {
		return den.Den{}, err
	}
	repo, isRepo := gitinfo.Find(dir)
	name := o.name
	if name == "" {
		name = pickName(dens, left, dir, repo)
	}
	if err := den.CheckName(name); err != nil {
		return den.Den{}, problem{msg: err.Error(), code: exitUsage}
	}
	if other, ok := den.ByName(dens, name); ok {
		return den.Den{}, problem{msg: fmt.Sprintf("the name %q is taken by the den of %s", name, other.Spec.Dir), try: "stackden up --name OTHER"}
	}

	spec := den.Spec{Dir: dir, Memory: cfg.Memory, GPU: cfg.GPU || o.gpu, Image: cfg.Image,
		UID: os.Getuid(), GID: os.Getgid(), Token: den.NewToken(),
		GitName: gitConfig(dir, "user.name"), GitEmail: gitConfig(dir, "user.email")}
	if o.memory != "" {
		spec.Memory = o.memory
	}
	if spec.Image != "" {
		if err := a.pullCustom(spec.Image); err != nil {
			return den.Den{}, err
		}
	}
	// Compose names volumes after the directory. A copy of another den, or a
	// worktree that may get one later, must find its volumes under the old name.
	if !config.NamesProject(dir) && isRepo && repo.Worktree {
		if want := config.ProjectName(trustKey(dir)); want != config.ProjectName(dir) {
			spec.Project = want
		}
	}
	if o.from != "" {
		src, ok := den.ByName(dens, o.from)
		if !ok {
			return den.Den{}, problem{msg: fmt.Sprintf("there is no den named %q", o.from), try: "stackden ls", code: exitNoDen}
		}
		if want := projectName(src); !config.NamesProject(dir) && want != config.ProjectName(dir) {
			spec.Project = want
		}
		if err := a.copyFrom(src, name, dir, o.pause); err != nil {
			return den.Den{}, err
		}
	}
	warnDisk()
	note("creating den %s", name)
	reused, err := a.m.Create(a.ctx, name, spec, o.adopt)
	var other den.ErrOtherDir
	if errors.As(err, &other) {
		return den.Den{}, problem{msg: err.Error(), try: "stackden up --name OTHER, or --adopt if you moved the project"}
	}
	if err != nil {
		return den.Den{}, err
	}
	if reused && o.from == "" {
		note("using the data kept from the earlier den %s", name)
	}
	dens, err = den.List(a.ctx, a.engine)
	if err != nil {
		return den.Den{}, err
	}
	d, ok := den.ByName(dens, name)
	if !ok {
		return den.Den{}, fmt.Errorf("den %q disappeared", name)
	}
	return d, nil
}

// pickName chooses the name of a new den: the one its kept data has, or one made
// from the directory. Worktree folders often have generic names, so those get the
// project's name in front.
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
	label := dir
	if repo.Worktree {
		main := den.Slug(filepath.Base(repo.MainDir()))
		if base := den.Slug(filepath.Base(repo.Dir)); !strings.HasPrefix(base, main) {
			label = filepath.Join(dir, main+"-"+base)
		} else {
			label = repo.Dir
		}
	}
	return den.DefaultName(label, func(n string) bool { return taken[n] })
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

func (a *app) copyFrom(src den.Den, name, dir string, pause bool) error {
	wasRunning := src.State == "running"
	var had []string
	if wasRunning {
		if !pause && interactive() {
			pause = confirm(fmt.Sprintf("Den %q is running. Stop it while its data is copied?", src.Name))
		}
		if !pause {
			return problem{msg: fmt.Sprintf("den %q is running, and its databases can only be copied while it is stopped", src.Name),
				try: fmt.Sprintf("stackden up --from %s --pause-source", src.Name), code: exitUsage}
		}
		had = a.runningContainers(src)
		note("stopping den %s for the copy", src.Name)
		if err := a.m.Stop(a.ctx, src); err != nil {
			return err
		}
		src.State = "exited"
	}
	err := a.m.CopyData(a.ctx, src, name, dir)
	if wasRunning {
		note("starting den %s again", src.Name)
		if serr := a.m.Start(a.ctx, src); serr != nil {
			return errors.Join(err, serr)
		}
		a.startContainers(src, had)
	}
	return err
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
	mainDir := trustKey(dir)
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
		if _, err := from.Stat(p); err != nil {
			if p != ".env" {
				note("warning: %s, listed in %s, does not exist in %s", p, config.FileName, mainDir)
			}
			continue
		}
		if err := copyTree(from, to, p); err != nil {
			return fmt.Errorf("copying %s from the main checkout: %w", p, err)
		}
		note("copied %s from the main checkout", p)
	}
	return nil
}

// copyTree copies a file or directory. os.Root keeps symbolic links in a
// repository from pointing the copy at files outside of it.
func copyTree(from, to *os.Root, p string) error {
	return fs.WalkDir(from.FS(), filepath.ToSlash(p), func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := from.Stat(p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return to.MkdirAll(p, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if err := to.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		src, err := from.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := to.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			dst.Close()
			return err
		}
		return dst.Close()
	})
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
	err := cmd.Run()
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
func upInside() error {
	dir := os.Getenv(api.EnvDir)
	cfg, err := config.Load(dir)
	if err != nil {
		return err
	}
	line := cfg.Up
	if line == "" {
		line = defaultUp
	}
	note("running: %s", line)
	cmd := exec.Command("bash", "-c", line)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("`%s` failed (%w)", line, err)
	}
	v, err := insideView()
	if err != nil {
		return err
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
	return err == nil && st.Mode()&os.ModeCharDevice != 0 && st.Name() != "null"
}

// interactive reports whether there is a person who can answer questions.
func interactive() bool { return isTerminal(os.Stdin) && isTerminal(os.Stderr) }

func confirm(question string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}
