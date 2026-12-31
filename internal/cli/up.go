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
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/gitinfo"
)

const defaultUp = "docker compose up -d"

const upHelp = `Create the den of a project if there is none, start it, bring the stack up and
print the URLs. Safe to repeat: it is also how you apply a changed compose file.
After a change to code that is built into an image, run:

  stackden exec docker compose up -d --build

The stack comes up with ` + "`" + defaultUp + "`" + `, or with the "up" command of the
project's stackden.toml. Data of a den that was removed earlier is used again, and
the den of a project that was moved comes along.`

func (a *app) up(args []string) error {
	f := flags("up [DIR] [flags]", upHelp)
	name := f.String("name", "", "name of a new den (default: the directory's name)")
	from := f.String("from", "", "fill a new den with a copy of this den's volumes (databases etc.), images and caches")
	pause := f.Bool("pause-source", false, "with --from: stop the source den during the copy if it is running")
	adopt := f.Bool("adopt", false, "take over the den or kept data of a project that was moved here or cloned again")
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
		return a.upInside(*empty, *asJSON)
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

	o := newDen{*name, *from, *memory, *pause, *adopt, *gpu}
	p, unlock, err := a.claim(dir, o)
	if err != nil {
		return err
	}
	defer unlock()
	dir = p.dir
	if p.inner != "" {
		note("%s is inside of %s, so this brings up the stack of den %s; for a den of its own: stackden up --name NAME", p.inner, p.dir, p.found.Name)
	}
	d, exists, err := a.decide(p, &o)
	if err != nil {
		return err
	}
	if exists && *adopt && *name != "" && *name != d.Name {
		return problem{msg: fmt.Sprintf("this directory already has the den %q, so it cannot take over %q as well", d.Name, *name),
			try: fmt.Sprintf("stackden rm %s, then stackden up --name %s --adopt", d.Name, *name), code: exitUsage}
	}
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
		d, err = a.revive(d, cfg)
	} else {
		d, err = a.create(p, cfg, o)
	}
	if err != nil {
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

// project is a directory and the den or kept data that belongs to it.
type project struct {
	dir   string // where its den is or would be made for
	inner string // a project of its own in there that the caller is in, if any
	found den.Found
	dens  []den.Den
	left  []den.Leftover
}

// survey finds the project that a directory is part of.
func (a *app) survey(from string) (p project, err error) {
	if p.dens, err = den.List(a.ctx, a.engine); err != nil {
		return p, err
	}
	if p.left, err = a.leftovers(p.dens); err != nil {
		return p, err
	}
	p.locate(from)
	return p, nil
}

// locate fills in what the dens and the kept data say about a directory.
func (p *project) locate(from string) {
	p.dir = projectDir(from)
	p.found = den.Locate(homes(p.dens, nil), from)
	// Kept data goes before the den of a directory further up, but says nothing about
	// a project of its own further down.
	all := den.Locate(homes(p.dens, p.left), from)
	near := all.At == p.dir || !isProject(p.dir)
	if all.Kept && (all.At == p.found.At || near && (p.found.Place == den.Nowhere || all.Place != den.Replaced)) {
		p.found = all
	}
	if p.found.Place != den.Nowhere {
		p.dir = p.found.At
		for d := from; strings.HasPrefix(d, p.dir+"/"); d = filepath.Dir(d) {
			if isProject(d) {
				if own := projectDir(d); strings.HasPrefix(own, p.dir+"/") {
					p.inner = own
				}
				break
			}
		}
	}
}

// split leaves the den of the project around the inner one alone if the flags of `up`
// ask for a new den.
func (p project) split(o newDen) project {
	if p.inner != "" && (o.from != "" || o.name != "" && o.name != p.found.Name) {
		p.dir, p.inner, p.found = p.inner, "", den.Found{}
	}
	return p
}

// homes lists the directories that dens and kept data belong to.
func homes(dens []den.Den, left []den.Leftover) []den.Home {
	seen := config.Remembered()
	var out []den.Home
	add := func(name, dir string, kept bool) {
		h := den.Home{Name: name, Dir: dir, Kept: kept}
		if k := seen[name]; k.Dir == dir {
			h.DirID, h.Tree, h.Used = k.DirID, k.Tree, k.Used
		}
		out = append(out, h)
	}
	for _, d := range dens {
		add(d.Name, d.Spec.Dir, false)
	}
	for _, l := range left {
		add(l.Name, l.Dir, true)
	}
	return out
}

// home is the directory of one den.
func home(name, dir string) den.Home {
	return homes([]den.Den{{Name: name, Spec: den.Spec{Dir: dir}}}, nil)[0]
}

// claim is survey for commands that make or change the project's den. Until unlock,
// no other stackden process does that: several agents in one project tend to run
// `stackden up` at the same moment.
func (a *app) claim(from string, o newDen) (p project, unlock func(), err error) {
	locked := ""
	for {
		if p, err = a.survey(from); err != nil {
			break
		}
		p = p.split(o)
		if p.dir == locked {
			return p, unlock, nil
		}
		if unlock != nil {
			unlock()
		}
		// Look again with the lock: the den may be new, or gone.
		if unlock, err = a.lock(p.dir); err != nil {
			return p, nil, err
		}
		locked = p.dir
	}
	if unlock != nil {
		unlock()
	}
	return p, nil, err
}

// decide settles which den a project gets: the one it returns, or a new one, for
// which it may complete o with the name of the data to use.
func (a *app) decide(p project, o *newDen) (d den.Den, exists bool, err error) {
	f := p.found
	d, exists = den.ByName(p.dens, f.Name)
	other := o.name != "" && o.name != f.Name
	switch {
	case f.Place == den.Replaced && other, f.Place == den.Moved && (other || o.from != ""):
		exists = false // the den stays with its own directory
	case f.Place == den.Replaced:
		// Nobody can move back what was deleted. That leaves the project that is here now.
		if !o.adopt && !(exists && a.deleted(d)) {
			return d, false, replaced(f.Home)
		}
		o.name, o.adopt = f.Name, true
	case f.Place == den.Moved:
		note("the project was moved here from %s; its den %s comes along", f.Dir, f.Name)
		o.name, o.adopt, exists = f.Name, true, false // the container has to be made again
	case f.Kept && o.name == "":
		if len(f.Rival) > 0 {
			return d, false, problem{msg: fmt.Sprintf("there is kept data of several dens for this directory: %s", strings.Join(append(f.Rival, f.Name), ", ")),
				try: "stackden up --name NAME"}
		}
		o.name = f.Name
	}
	if r, ok := gitinfo.Find(p.dir); ok && r.Broken {
		if !exists {
			return d, false, brokenLink(r)
		}
		note("warning: %v, so git does not work in the den\n  try: %s", brokenLink(r), brokenLink(r).try)
	}
	return d, exists, nil
}

// replaced is what to say when another directory is where the den's was.
func replaced(h den.Home) problem {
	return problem{msg: fmt.Sprintf("den %q belongs to another directory that was at %s before", h.Name, h.Dir),
		try: "`stackden up --adopt` if this is the same project, for example cloned again, or `stackden up --name OTHER` for a new den"}
}

func brokenLink(r gitinfo.Repo) problem {
	return problem{msg: fmt.Sprintf("this git worktree has lost its repository: %s is gone", r.CommonDir),
		try: "git worktree repair " + quote(r.Dir) + ", run in the repository's new place"}
}

// deleted reports whether the directory that a running den has mounted does not
// exist any more, not even under another path.
func (a *app) deleted(d den.Den) bool {
	var in api.Inside
	return d.State == "running" && a.inspect(d, &in) == nil && in.DirGone
}

// revive starts the den of a project, or lets a running one follow what has changed
// around it.
func (a *app) revive(d den.Den, cfg config.Config) (den.Den, error) {
	r, _ := gitinfo.Find(d.Spec.Dir)
	remade := home(d.Name, d.Spec.Dir).Remade()
	if d.BindsChanged() && !(r.Broken && d.State == "running") {
		note("the directories that den %s needs have changed; making it again with the same data", d.Name)
		if err := a.recreate(d, d.Spec, cfg); err != nil {
			return d, err
		}
		var err error
		if d, err = a.find(d.Name); err != nil {
			return d, err
		}
		remade = false
	}
	if d.State == "running" && (remade || a.stale(d)) {
		note("%s was replaced while den %s was running; restarting the den to pick up the new one", d.Spec.Dir, d.Name)
		a.warnJobs(d)
		if err := a.m.Stop(a.ctx, d); err != nil {
			return d, err
		}
		d.State = "exited"
	}
	if d.State != "running" {
		note("starting den %s", d.Name)
	}
	return d, a.startOwn(d)
}

// startOwn starts a den whose directory is the right one.
func (a *app) startOwn(d den.Den) error {
	if err := a.m.Start(a.ctx, d); err != nil {
		return err
	}
	a.remember(d.Name, d.Spec, true)
	return nil
}

// lock makes stackden processes that change the den of dir take turns.
func (a *app) lock(dir string) (unlock func(), err error) {
	sum := sha256.Sum256([]byte(dir))
	return config.Lock(a.ctx, hex.EncodeToString(sum[:8]), func() {
		note("waiting for another stackden command that works on %s", dir)
	})
}

// stale reports whether the project directory is no longer the one a running den
// has mounted, for example after it was deleted and cloned again.
func (a *app) stale(d den.Den) bool {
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

// create makes the den of a project. The caller has checked that there is none.
func (a *app) create(p project, cfg config.Config, o newDen) (den.Den, error) {
	dir := p.dir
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
	repo, isRepo := gitinfo.Find(dir)
	name, usual := o.name, usualName(dir, repo)
	if name != "" {
		if err := den.CheckName(name); err != nil {
			return den.Den{}, problem{msg: err.Error(), code: exitUsage}
		}
	}
	// Projects with the same folder name can come up at the same moment.
	p, held, release, err := a.reserve(p, cmp.Or(name, usual), name != "" || o.adopt)
	if err != nil {
		return den.Den{}, err
	}
	defer release()
	if name == "" {
		name = usual
		for n := 0; !o.adopt && (p.uses(name) || !held && name == usual); n++ {
			name = den.UniqueName(usual, fmt.Sprint(dir, n))
		}
	}
	if o.name == "" && !o.adopt && o.from == "" {
		if err := checkMoved(homes(p.dens, p.left), name, usual); err != nil {
			return den.Den{}, err
		}
	}
	// The data to use again, if any: from a removed den, or from one whose project
	// has moved here.
	data, reuse := keptData(p.left, name)
	kept := config.Remembered()[name]
	old, taken := den.ByName(p.dens, name)
	if taken {
		if away := home(name, old.Spec.Dir).Away(); !o.adopt || !away {
			try := "stackden up --name OTHER"
			if away {
				try += ", or --adopt if you moved the project"
			}
			return den.Den{}, problem{msg: fmt.Sprintf("the name %q is taken by the den of %s", name, old.Spec.Dir), try: try}
		}
		data, reuse = den.Leftover{Name: name, Dir: old.Spec.Dir}, true
		kept = config.Kept{Dir: old.Spec.Dir, Project: old.Spec.Project, Memory: old.Spec.Memory, GPU: old.Spec.GPU, Copied: kept.Copied}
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
	if reuse && !o.adopt && (data.Dir != dir || home(name, dir).Away()) {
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
	warnDisk()
	switch {
	case o.from != "":
		src, ok := den.ByName(p.dens, o.from)
		if !ok {
			return den.Den{}, problem{msg: fmt.Sprintf("there is no den named %q", o.from), try: "stackden ls", code: exitNoDen}
		}
		spec.Project = inheritName(dir, home(src.Name, src.Spec.Dir), src.Spec.Project)
		if err := a.copyFrom(src, name, spec, o.pause); err != nil {
			return den.Den{}, err
		}
		kept.Copied = true
	case reuse && kept.Dir == dir:
		spec.Project = kept.Project
	case reuse:
		spec.Project = inheritName(dir, home(name, data.Dir), kept.Project)
	case isRepo && repo.Worktree:
		// Containers and volumes have the same names in every checkout.
		if main := config.StackName(dir, mainCheckout(dir)); main != config.StackName(dir, dir) {
			spec.Project = main
		}
	}
	// From here on it takes seconds, and Ctrl-C in between must not leave a den that
	// nobody remembers.
	defer a.holdInterrupt()()
	if taken {
		a.warnJobs(old)
		if err := a.m.Remove(a.ctx, old); err != nil {
			return den.Den{}, err
		}
	}
	a.remember(name, spec, true)
	a.setCopied(name, kept.Copied)
	note("creating den %s", name)
	_, err = a.m.Create(a.ctx, name, spec, reuse)
	if a.ctx.Err() != nil {
		err = context.Cause(a.ctx)
	}
	if err != nil {
		return den.Den{}, err
	}
	if reuse {
		note("using the data kept from the earlier den %s", name)
	}
	return a.find(name)
}

// holdInterrupt makes Ctrl-C end what uses a.ctx instead of the program, so that it
// can clean up. The function it returns goes back to normal. After a Ctrl-C there is
// no normal: a.ctx stays as it is, and nothing new begins.
func (a *app) holdInterrupt() (release func()) {
	outer := a.ctx
	ctx, stop := endOn(outer, os.Interrupt)
	a.ctx = ctx
	return func() {
		stop()
		if a.signal() == 0 {
			a.ctx = outer
		}
	}
}

// inheritName returns the Compose project name with which the stack in dir finds the
// data that a stack made in the directory was, or "" if Compose picks it anyway. set
// is the name that stack was given for the same reason.
func inheritName(dir string, was den.Home, set string) string {
	files := was.Dir
	if was.Away() {
		files = dir // the project has moved here
	}
	name := cmp.Or(set, config.StackName(files, was.Dir))
	if name == config.StackName(dir, dir) {
		return ""
	}
	return name
}

// remember saves what the next den on the same data needs to know. checked says that
// the directory at that path is the den's own, not one that has taken its place.
func (a *app) remember(name string, s den.Spec, checked bool) {
	a.keep(name, func(k *config.Kept) {
		if checked || k.Dir != s.Dir || k.DirID == "" {
			k.DirID, k.Tree = api.LastingID(s.Dir), den.TreeID(s.Dir)
		}
		k.Dir, k.Project, k.Memory, k.GPU, k.Used = s.Dir, s.Project, s.Memory, s.GPU, time.Now()
	})
}

// setCopied notes whether the den has the images of another den's checkout.
func (a *app) setCopied(name string, copied bool) {
	if config.Remembered()[name].Copied != copied {
		a.keep(name, func(k *config.Kept) { k.Copied = copied })
	}
}

func (a *app) keep(name string, change func(*config.Kept)) {
	if err := config.Remember(name, change); err != nil {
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

// checkMoved looks for dens that may belong to this project although its directory
// is another one, for example after a move to another disk. The project would get a
// new den, and its volumes would seem to be lost.
func checkMoved(all []den.Home, name, usual string) error {
	var names []string
	for _, h := range all {
		if !h.Missing() {
			continue
		}
		if h.Name == usual {
			return problem{msg: fmt.Sprintf("den %q belongs to %s, which no longer exists. If you moved the project, the den can move along with its volumes", h.Name, h.Dir),
				try: fmt.Sprintf("stackden up --name %s --adopt, or `stackden up --name OTHER` for a new den", h.Name)}
		}
		names = append(names, h.Name)
	}
	if len(names) > 0 {
		note("note: the directories of these dens are gone: %s. If this project had one of them, run: stackden rm %s, then stackden up --name OLDNAME --adopt", strings.Join(names, ", "), name)
	}
	return nil
}

// reserve keeps the name of a den from other stackden processes until release, and
// looks at the dens again. If it does not wait, another process can hold the name.
func (a *app) reserve(p project, name string, wait bool) (_ project, held bool, release func(), err error) {
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	if !wait {
		cancel()
	}
	release, err = config.Lock(ctx, "name-"+name, func() {
		if wait {
			note("waiting for another stackden command that makes the den %s", name)
		}
	})
	if err != nil {
		if wait || a.ctx.Err() != nil {
			return p, false, nil, err
		}
		return p, false, func() {}, nil
	}
	now, err := a.survey(p.dir)
	if err != nil {
		release()
		return p, false, nil, err
	}
	p.dens, p.left = now.dens, now.left
	return p, true, release, nil
}

// uses reports whether a den or kept data has this name.
func (p project) uses(name string) bool {
	return slices.ContainsFunc(homes(p.dens, p.left), func(h den.Home) bool { return h.Name == name })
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
			return problem{msg: fmt.Sprintf("den %q is running, and its volumes can only be copied while it is stopped", src.Name),
				try: fmt.Sprintf("stackden up --from %s --pause-source", src.Name), code: exitUsage}
		}
		if home(src.Name, src.Spec.Dir).Away() || src.BindsChanged() {
			return problem{msg: fmt.Sprintf("den %q could not start again after the copy, because its project or the repository of its project was moved", src.Name),
				try: "stackden up, in the place where the project of that den is now"}
		}
		if jobs := a.runningJobs(src); len(jobs) > 0 {
			return problem{msg: fmt.Sprintf("den %q cannot be stopped now without cutting off its running jobs: %s", src.Name, strings.Join(jobs, ", ")),
				try: fmt.Sprintf("stackden job wait %s --den %s", jobs[0], src.Name)}
		}
	}
	// Not while the source is stopped: a download can take minutes.
	if err := a.m.EnsureImage(a.ctx); err != nil {
		return err
	}
	defer a.holdInterrupt()()
	ctx, copied := a.ctx, false
	defer func() {
		if err == nil {
			err = context.Cause(ctx)
		}
		if err != nil && copied { // or the next attempt would find data and refuse
			err = errors.Join(err, a.m.Purge(context.WithoutCancel(ctx), name))
		}
	}()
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
			return cmp.Or(context.Cause(ctx), err)
		}
	}
	err = a.m.CopyData(ctx, src, name, spec)
	copied = err == nil
	return err
}

// runningContainers and startContainers bring a stack back after its den was
// restarted. Only containers with a restart policy return on their own.
// Ctrl-C does not reach them, because they run in a process group of their own.
func (a *app) runningContainers(d den.Den) []string {
	cmd := a.docker("exec", d.ID, "docker", "ps", "--quiet", "--no-trunc")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

func (a *app) startContainers(d den.Den, ids []string) {
	if len(ids) == 0 {
		return
	}
	cmd := a.docker(append([]string{"exec", d.ID, "docker", "start"}, ids...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		note("warning: not every container of %s came back: %s", d.Name, strings.TrimSpace(string(out)))
	}
}

// warnJobs names the jobs that are about to be cut off by a stop.
func (a *app) warnJobs(d den.Den) {
	if jobs := a.runningJobs(d); len(jobs) > 0 {
		note("warning: this cuts off the running jobs of den %s: %s", d.Name, strings.Join(jobs, ", "))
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
		info, err := from.Lstat(p)
		if err != nil {
			if p != ".env" {
				note("warning: %s, listed in %s, does not exist in %s", p, config.FileName, mainDir)
			}
			continue
		}
		if t := info.Mode().Type(); t != 0 && t != fs.ModeDir && t != fs.ModeSymlink {
			note("warning: %s in %s is not a regular file and was not copied; this checkout needs its own", p, mainDir)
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
	id := runID()
	args := append([]string{"exec", "--workdir", d.Spec.Dir, d.ID, "stackden", "_run", id, "stackden", "_setup", cfg.Hash, "dev"}, cfg.Setup...)
	return a.quietly("the setup commands of "+config.FileName, d, id, a.docker(args...))
}

// stack brings the project's containers up.
func (a *app) stack(d den.Den, cfg config.Config) error {
	cmd := cfg.Up
	// The images of a copy were built from the code of another checkout.
	copied := config.Remembered()[d.Name].Copied
	if cmd == "" {
		if config.ComposeFile(d.Spec.Dir) == "" {
			note("no compose file in %s, so there is no stack to start; run anything with `stackden exec`", d.Spec.Dir)
			return nil
		}
		cmd = defaultUp
		if copied {
			cmd += " --build"
		}
	}
	if config.ComposeFile(d.Spec.Dir) != "" {
		a.seed(d)
	}
	if err := context.Cause(a.ctx); err != nil {
		return err
	}
	note("running: %s", cmd)
	id := runID()
	if err := a.quietly("`"+cmd+"`", d, id, a.docker(execArgs(d, d.Spec.Dir, nil, nil, []string{"stackden", "_run", id, "bash", "-c", cmd})...)); err != nil {
		return err
	}
	if copied {
		if !strings.Contains(cmd, "--build") {
			note("note: the images were copied with the data. If this checkout has other code in them, build them again, for example: stackden exec docker compose up -d --build")
		}
		a.setCopied(d.Name, false)
	}
	return nil
}

// quietly runs one step of `up`; see supervise for id. People see the output live.
// Agents and scripts pay for every line, so they only get the end of it, and only
// when the command fails.
func (a *app) quietly(what string, d den.Den, id string, cmd *exec.Cmd) error {
	if err := context.Cause(a.ctx); err != nil {
		return err
	}
	var tail bytes.Buffer
	if isTerminal(os.Stderr) {
		_, w := outputs()
		cmd.Stdout, cmd.Stderr = w, w
	} else {
		cmd.Stdout, cmd.Stderr = &tail, &tail
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	sig, err := a.supervise(d, id, cmd, false)
	if sig != 0 {
		note("interrupted")
		return exitStatus(128 + int(sig)) // also if the command ended well: the rest of `up` is not wanted
	}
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
func (a *app) upInside(empty, asJSON bool) error {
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
		if err := a.wait(cmd); err != nil {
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
func interactive() bool {
	return isTerminal(os.Stdin) && isTerminal(os.Stderr) && foreground(os.Stdin)
}

// inScriptBackground says that a script has started stackden with &. It looks like any
// other command on the terminal then, except that shells switch off Ctrl-C for it.
var inScriptBackground = signal.Ignored(syscall.SIGINT)

// foreground reports whether this process may read from a terminal. The kernel stops
// background processes that try, such as those started with & or by timeout.
func foreground(terminal *os.File) bool {
	if inScriptBackground {
		return false
	}
	owner, err := unix.IoctlGetInt(int(terminal.Fd()), unix.TIOCGPGRP)
	return err != nil || owner == unix.Getpgrp()
}

func confirm(question string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}
